package server

// JobsAPI — HTTP-эндпоинты управления задачами и живой лог (SSE) поверх
// готового планировщика jobs.Runner (Шаг 19). Эндпоинты монтируются на тот
// же ServeMux, что и встроенный UI, и проходят через middleware APIServer:
// префикс /api/ обязателен для X-SF-Token (tokenGate), Host/Origin
// проверяются validateOrigin — дополнительных механизмов авторизации здесь
// нет (модель безопасности Шага 05, security_test.go).
//
// Эндпоинты:
//
//	GET /api/jobs       — список задач (Runner.Jobs, сортировка по времени создания);
//	GET /api/jobs/{id}  — снимок одной задачи (Runner.Get; 404 — задача неизвестна);
//	GET /api/events     — поток Server-Sent Events: первым кадром снимок
//	                      текущего состояния (Runner.Jobs), затем живые
//	                      события (Runner.Subscribe + jobs.FormatSSEEvent).
//
// Отправка/отмена задач по HTTP на Шаге 19 намеренно не реализованы: типы
// задач (клонирование, обезличивание) появятся в последующих шагах, а
// Handle раннера создаётся в коде, подающем спецификацию шагов.

import (
	"encoding/json"
	"fmt"
	"net/http"

	"siteforge/internal/jobs"
)

// JobsAPI — привязка HTTP-обработчиков к экземпляру раннера задач.
type JobsAPI struct {
	runner *jobs.Runner
}

// NewJobsAPI создаёт слой HTTP-управления задачами для раннера r.
func NewJobsAPI(r *jobs.Runner) *JobsAPI {
	return &JobsAPI{runner: r}
}

// Register монтирует эндпоинты задач на маршрутизатор. Вызывать до Start:
// маршруты /api/* автоматически получают проверка X-SF-Token и Host/Origin
// от APIServer.Handler.
func (a *JobsAPI) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/jobs", a.handleJobs)
	mux.HandleFunc("GET /api/jobs/{id}", a.handleJobGet)
	mux.HandleFunc("GET /api/events", a.handleEvents)
}

// handleJobs отдаёт список всех задач: {"jobs": [...]}.
func (a *JobsAPI) handleJobs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"jobs": a.runner.Jobs()})
}

// handleJobGet отдаёт снимок задачи по идентификатору из пути; неизвестная
// задача — 404.
func (a *JobsAPI) handleJobGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	j, ok := a.runner.Get(id)
	if !ok {
		// JSON-конверт (а не plain-text http.Error): клиент показывает data.error,
		// а не фолбэк «(HTTP 404)».
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("задача %q не найдена", id))
		return
	}
	writeJSON(w, j)
}

// snapshotEvent — тип SSE-кадра снимка состояния (отличается от живых
// событий job.*: UI восстанавливает по нему полный список задач при
// подключении и переподключении).
const snapshotEvent = "snapshot"

// handleEvents — поток Server-Sent Events живого лога и прогресса.
//
// Порядок кадров: сначала СНИМОК текущего состояния (список задач с
// актуальными статусами), затем живые события раннера. Подписка
// оформляется ДО снимка: событие, опубликованное между снимком и
// подпиской, не теряется — поэтому UI не может «зависнуть» на статусе
// running, если задача завершилась в момент подключения (иный порядок
// давал бы окно потери терминального события job.succeeded/failed).
//
// Подписка закрывается при любом выходе из обработчика: отмена
// r.Context() (клиент закрыл соединение), ошибка записи или закрытие
// канала раннером — defer вызывает функцию отписки Subscribe.
func (a *JobsAPI) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, sanitizeUserMessage("server: потоковая отправка не поддерживается"), http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	// Прокси-заголовок: ответ всегда локальный (127.0.0.1), буферизация
	// отключена на случай промежуточных прокси.
	h.Set("X-Accel-Buffering", "no")

	ch, unsubscribe := a.runner.Subscribe()
	defer unsubscribe()

	// Кадр 1: снимок текущего состояния задач.
	snap, err := json.Marshal(map[string]any{"jobs": a.runner.Jobs()})
	if err != nil {
		http.Error(w, sanitizeUserMessage("server: не удалось сериализовать снимок состояния"), http.StatusInternalServerError)
		return
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", snapshotEvent, snap); err != nil {
		return // клиент уже отключился
	}
	flusher.Flush()

	// КадрЫ 2..N: живые события раннера до отключения клиента.
	for {
		select {
		case <-r.Context().Done():
			return // клиент отключился: defer отпишет подписку
		case ev, ok := <-ch:
			if !ok {
				return // канал закрыт отпиской (defense-in-depth)
			}
			frame, err := jobs.FormatSSEEvent(ev)
			if err != nil {
				// Событие — простая структура; ошибка сериализации не
				// должна рвать поток: пропускаем событие и продолжаем.
				continue
			}
			if _, err := w.Write(frame); err != nil {
				return // клиент отключился посреди записи
			}
			flusher.Flush()
		}
	}
}

// writeJSON — общий способ ответа: application/json + отформатированный
// JSON (человекочитаемый ответ эндпоинтов управления задачами).
func writeJSON(w http.ResponseWriter, v any) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		http.Error(w, sanitizeUserMessage("server: не удалось сериализовать ответ"), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(append(data, '\n'))
}
