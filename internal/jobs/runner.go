// Package jobs — возобновляемый планировщик фоновых задач (Шаг 18).
//
// Длительные операции (многостраничное клонирование, пакетное обезличивание)
// выполняются как задачи с именованными шагами. После каждой обработанной
// страницы/секции шаг вызывает StepContext.Checkpoint, и раннер атомарно
// (storage.WriteJSONAtomic) сохраняет чекпойнт в job_state.json: прерванную
// задачу (отмена через контекст или падение процесса) можно возобновить через
// Runner.Resume без повторного прогона готовых этапов — текущий шаг
// продолжится с числа юнитов, зафиксированного в чекпойнте (StepContext.
// ResumeFrom). Прогресс, живой лог и итоговые статусы транслируются
// подписчикам событиями Event, готовыми к отправке через Server-Sent Events
// (FormatSSEEvent; HTTP-эндпоинт SSE — Шаг 19). Для каждой задачи раннер
// ведёт учёт входных (prompt) и выходных (completion) токенов по каждому
// слоту провайдера (worker/architect) с сохранением в чекпойнте.
package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"siteforge/internal/storage"
)

// stateVersion — версия схемы файла job_state.json (строгий контроль при
// загрузке: неизвестные поля и чужие версии отклоняются).
const stateVersion = 1

// subBuffer — размер буфера канала подписчика.
const subBuffer = 256

// Status — жизненный статус задачи.
type Status string

const (
	// StatusRunning — задача выполняется в данный момент.
	StatusRunning Status = "running"
	// StatusSucceeded — все шаги завершены успешно.
	StatusSucceeded Status = "succeeded"
	// StatusFailed — шаг вернул ошибку; задача остановлена.
	StatusFailed Status = "failed"
	// StatusCanceled — задача отменена через контекст (чекпойнт сохранён,
	// доступно возобновление).
	StatusCanceled Status = "canceled"
	// StatusInterrupted — статус, обнаруживаемый при загрузке состояния:
	// процесс завершился до записи итогового статуса (аварийное завершение);
	// задача доступна для возобновления.
	StatusInterrupted Status = "interrupted"
)

// ErrCanceled — итоговый результат отменённой задачи (возвращается Handle.Wait).
var ErrCanceled = errors.New("jobs: задача отменена")

// EventType — тип события задачи. Имена используются как поле `event`
// SSE-кадров и как ключи фильтрации в UI (Шаг 19).
type EventType string

const (
	// EventJobStarted — задача отправлена в исполнение (Submit).
	EventJobStarted EventType = "job.started"
	// EventJobResumed — возобновление прерванной задачи с чекпойнта (Resume).
	EventJobResumed EventType = "job.resumed"
	// EventJobProgress — чекпойнт шага сохранён: Done/Total обработанных
	// юнитов текущего шага (страницы/секции).
	EventJobProgress EventType = "job.progress"
	// EventJobLog — строка живого лога, переданная шагом через StepContext.Log.
	EventJobLog EventType = "job.log"
	// EventJobStepDone — шаг завершён успешно; Done/Total — итог шага.
	EventJobStepDone EventType = "job.step_done"
	// EventJobSucceeded — задача завершена успешно.
	EventJobSucceeded EventType = "job.succeeded"
	// EventJobFailed — шаг вернул ошибку; Message содержит её текст.
	EventJobFailed EventType = "job.failed"
	// EventJobCanceled — задача отменена через контекст.
	EventJobCanceled EventType = "job.canceled"
)

// SlotTokens — учёт входных (prompt) и выходных (completion) токенов одного
// слота провайдера (worker/architect) по задаче.
type SlotTokens struct {
	Prompt     int `json:"prompt"`
	Completion int `json:"completion"`
}

// Event — событие задачи для подписчиков (живой лог и прогресс UI).
// Готов к сериализации в SSE-кадр через FormatSSEEvent.
type Event struct {
	JobID   string                `json:"job_id"`
	Type    EventType             `json:"type"`
	Step    string                `json:"step,omitempty"`
	Message string                `json:"message,omitempty"`
	Done    int                   `json:"done,omitempty"`
	Total   int                   `json:"total,omitempty"`
	Tokens  map[string]SlotTokens `json:"tokens,omitempty"`
	At      time.Time             `json:"at"`
}

// FormatSSEEvent сериализует событие в кадр Server-Sent Events
// («event: <type>\ndata: <json>\n\n») для эндпоинта живого лога (Шаг 19).
func FormatSSEEvent(ev Event) ([]byte, error) {
	data, err := json.Marshal(ev)
	if err != nil {
		return nil, fmt.Errorf("jobs: не удалось сериализовать событие: %w", err)
	}
	return []byte("event: " + string(ev.Type) + "\ndata: " + string(data) + "\n\n"), nil
}

// Job — снимок состояния задачи (то, чтоUI и раннер видят о задаче).
// Steps — имена шагов в порядке исполнения (контракт возобновления:
// Resume требует тот же состав шагов, что зафиксирован в чекпойнте).
type Job struct {
	ID         string                `json:"id"`
	Kind       string                `json:"kind"`
	Label      string                `json:"label"`
	Status     Status                `json:"status"`
	Steps      []string              `json:"steps"`
	StepIndex  int                   `json:"step_index"`
	UnitsDone  int                   `json:"units_done"`
	UnitsTotal int                   `json:"units_total"`
	Tokens     map[string]SlotTokens `json:"tokens,omitempty"`
	Error      string                `json:"error,omitempty"`
	CreatedAt  time.Time             `json:"created_at"`
	UpdatedAt  time.Time             `json:"updated_at"`
}

// StepFunc — выполнение одного шага задачи. Шаг обязан следить за ctx
// (проверять ctx.Err() в циклах и выбирать из ctx.Done() в длительных
// операциях) и после каждой обработанной странице/секции вызывать
// StepContext.Checkpoint(done, total) — именно этот вызов фиксирует
// чекпойнт для возобновления. При возобновлении шагу передаётся
// StepContext.ResumeFrom — число уже выполненных юнитов текущего шага:
// шаг обязан начать обработку с этого числа и не повторять готовую работу.
type StepFunc func(ctx context.Context, sc *StepContext) error

// Step — именованный шаг задачи. Имя должно быть непустым и уникальным
// в пределах задачи (по имени чекпойнт связывается с составом шагов).
type Step struct {
	Name string
	Run  StepFunc
}

// JobSpec — спецификация задачи: тип, отображаемая метка и шаги.
type JobSpec struct {
	Kind  string
	Label string
	Steps []Step
}

// StepContext — контекст шага, передаваемый StepFunc. Все методы потокобезопасны.
type StepContext struct {
	// JobID — идентификатор задачи, владельцем которой является шаг.
	JobID string
	// ResumeFrom — число юнитов текущего шага, выполненных до прерывания
	// (0 при первом запуске). Шаг начинает обработку с этого номера.
	ResumeFrom int

	r    *Runner
	step string
}

// Log отправляет строку живого лога подписчикам (событие job.log).
// Формат и аргументы — как у fmt.Sprintf. После завершения задачи вызов
// игнорируется (лог больше ни к чему не привязан).
func (sc *StepContext) Log(format string, args ...any) {
	msg := format
	if len(args) > 0 {
		msg = fmt.Sprintf(format, args...)
	}
	sc.r.mu.Lock()
	defer sc.r.mu.Unlock()
	j := sc.r.jobs[sc.JobID]
	if j == nil || j.Status != StatusRunning {
		return
	}
	sc.r.publishLocked(Event{Type: EventJobLog, JobID: sc.JobID, Step: sc.step, Message: msg})
}

// Checkpoint фиксирует прогресс шага: done обработанных юнитов из total
// (страницы/секции). Состояние задачи атомарно сохраняется в job_state.json
// (storage.WriteJSONAtomic), подписчикам отправляется событие job.progress
// с учётом токенов. Возвращает ошибку валидации или ошибки записи; при
// отказе запись чекпойнта не выполнена — шаг должен остановиться.
func (sc *StepContext) Checkpoint(done, total int) error {
	if done < 0 || total < 0 || done > total {
		return fmt.Errorf("jobs: некорректный чекпойнт %d/%d задачи %s", done, total, sc.JobID)
	}
	sc.r.mu.Lock()
	defer sc.r.mu.Unlock()
	j := sc.r.jobs[sc.JobID]
	if j == nil {
		return fmt.Errorf("jobs: задача %s не найдена", sc.JobID)
	}
	if j.Status != StatusRunning {
		return fmt.Errorf("jobs: чекпойнт задачи %s отклонён: статус %s", sc.JobID, j.Status)
	}
	j.UnitsDone, j.UnitsTotal = done, total
	j.UpdatedAt = time.Now().UTC()
	if err := sc.r.saveLocked(); err != nil {
		return err
	}
	sc.r.publishLocked(Event{Type: EventJobProgress, JobID: sc.JobID, Step: sc.step,
		Done: done, Total: total, Tokens: tokenCopy(j.Tokens)})
	return nil
}

// AddTokens накапливает учёт токенов слота провайдера: prompt — входные,
// completion — выходные токены запроса к слоту (worker/architect). Значения
// сохраняются в чекпойнте и переживают прерывание с возобновлением задачи
// (повторный учёт за уже выполненные юниты не производится).
func (sc *StepContext) AddTokens(slot string, prompt, completion int) error {
	if strings.TrimSpace(slot) == "" {
		return errors.New("jobs: не задано имя слота провайдера")
	}
	if prompt < 0 || completion < 0 {
		return fmt.Errorf("jobs: отрицательное число токенов слота %q", slot)
	}
	sc.r.mu.Lock()
	defer sc.r.mu.Unlock()
	j := sc.r.jobs[sc.JobID]
	if j == nil {
		return fmt.Errorf("jobs: задача %s не найдена", sc.JobID)
	}
	if j.Status != StatusRunning {
		return fmt.Errorf("jobs: учёт токенов задачи %s отклонён: статус %s", sc.JobID, j.Status)
	}
	if j.Tokens == nil {
		j.Tokens = make(map[string]SlotTokens, 2)
	}
	t := j.Tokens[slot]
	t.Prompt += prompt
	t.Completion += completion
	j.Tokens[slot] = t
	j.UpdatedAt = time.Now().UTC()
	return sc.r.saveLocked()
}

// Handle — управление запущенной (или возобновлённой) задачей.
type Handle struct {
	id     string
	cancel context.CancelFunc
	done   chan error
}

// ID возвращает идентификатор задачи.
func (h *Handle) ID() string { return h.id }

// Cancel отменяет задачу через контекст: шаги обязаны прекращать работу
// (чекпойнт к этому моменту сохранён — задача перейдёт в статус canceled и
// доступна для Resume). Повторный вызов и вызов после завершения — no-op.
func (h *Handle) Cancel() { h.cancel() }

// Wait ждёт завершения задачи и возвращает итоговый результат: nil — успех,
// ErrCanceled — отмена через контекст, иначе — ошибка шага.
func (h *Handle) Wait() error { return <-h.done }

// Runner — планировщик фоновых задач с персистентными чекпойнтами
// (job_state.json). Все методы потокобезопасны; состояние файла и
// подписчики защищены одним мьютексом, запись состояния — атомарная.
type Runner struct {
	path string

	mu   sync.Mutex
	jobs map[string]*Job
	seq  int
	subs map[chan Event]struct{}
}

// stateFile — схема job_state.json.
type stateFile struct {
	Version int   `json:"version"`
	Jobs    []Job `json:"jobs"`
}

// NewRunner создаёт раннер, читая существующее состояние по пути statePath.
// Отсутствующий файл — пустое состояние (первый запуск). Задачи со статусом
// running, обнаруженные при загрузке, означают падение процесса и переводятся
// в interrupted (доступны для Resume). Невалидный или чужой по схеме файл —
// ошибка (fail-fast: тихий сброс состояния недопустим).
func NewRunner(statePath string) (*Runner, error) {
	if strings.TrimSpace(statePath) == "" {
		return nil, errors.New("jobs: не задан путь файла состояния job_state.json")
	}
	r := &Runner{path: statePath, jobs: make(map[string]*Job), subs: make(map[chan Event]struct{})}
	data, err := os.ReadFile(statePath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return r, nil
	case err != nil:
		return nil, fmt.Errorf("jobs: не удалось прочитать %s: %w", statePath, err)
	}
	var st stateFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil {
		return nil, fmt.Errorf("jobs: некорректный файл состояния %s: %w", statePath, err)
	}
	if st.Version != stateVersion {
		return nil, fmt.Errorf("jobs: файл состояния %s: версия %d, поддерживается только %d",
			statePath, st.Version, stateVersion)
	}
	seen := make(map[string]bool, len(st.Jobs))
	changed := false
	for _, j := range st.Jobs {
		if strings.TrimSpace(j.ID) == "" || seen[j.ID] {
			return nil, fmt.Errorf("jobs: файл состояния %s: некорректный или дублирующийся идентификатор задачи %q",
				statePath, j.ID)
		}
		seen[j.ID] = true
		if !validStatus(j.Status) {
			return nil, fmt.Errorf("jobs: файл состояния %s: неизвестный статус задачи %s: %q",
				statePath, j.ID, j.Status)
		}
		if j.StepIndex < 0 || j.StepIndex > len(j.Steps) {
			return nil, fmt.Errorf("jobs: файл состояния %s: задача %s: step_index %d вне диапазона шагов (%d)",
				statePath, j.ID, j.StepIndex, len(j.Steps))
		}
		if j.UnitsDone < 0 || j.UnitsTotal < 0 || j.UnitsDone > j.UnitsTotal {
			return nil, fmt.Errorf("jobs: файл состояния %s: задача %s: некорректный чекпойнт %d/%d",
				statePath, j.ID, j.UnitsDone, j.UnitsTotal)
		}
		for _, name := range j.Steps {
			if strings.TrimSpace(name) == "" {
				return nil, fmt.Errorf("jobs: файл состояния %s: задача %s: пустое имя шага", statePath, j.ID)
			}
		}
		if j.Status == StatusRunning {
			// Процесс завершился до записи итогового статуса — аварийное
			// завершение: задача прервана и доступна для возобновления.
			j.Status = StatusInterrupted
			changed = true
		}
		if n, err := strconv.Atoi(strings.TrimPrefix(j.ID, "job-")); err == nil && n > r.seq {
			r.seq = n
		}
		jc := j
		r.jobs[jc.ID] = &jc
	}
	if changed {
		if err := r.saveLocked(); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// Submit валидирует спецификацию, сохраняет начальное состояние задачи и
// запускает её исполнение в фоновой горутине. Возвращает Handle для отмены
// (Cancel) и ожидания результата (Wait).
func (r *Runner) Submit(ctx context.Context, spec JobSpec) (*Handle, error) {
	if ctx == nil {
		return nil, errors.New("jobs: контекст не передан (nil)")
	}
	if err := validateSpec(spec); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.seq++
	id := fmt.Sprintf("job-%04d", r.seq)
	now := time.Now().UTC()
	j := &Job{
		ID: id, Kind: spec.Kind, Label: spec.Label, Status: StatusRunning,
		Steps: stepNames(spec.Steps), Tokens: make(map[string]SlotTokens),
		CreatedAt: now, UpdatedAt: now,
	}
	r.jobs[id] = j
	if err := r.saveLocked(); err != nil {
		delete(r.jobs, id)
		r.seq--
		r.mu.Unlock()
		return nil, fmt.Errorf("jobs: не удалось сохранить состояние задачи %s: %w", id, err)
	}
	r.publishLocked(Event{Type: EventJobStarted, JobID: id, Message: spec.Label})
	r.mu.Unlock()
	return r.start(ctx, id, spec, 0, 0, false), nil
}

// Resume возобновляет прерванную задачу (canceled или interrupted) с
// сохранённого чекпойнта: шаги до StepIndex не выполняются повторно, текущий
// шаг получает ResumeFrom = сохранённый UnitsDone. Спецификация шагов должна
// совпадать с зафиксированной в чекпойнте (состав и порядок имён) — иначе
// чекпойнт неинтерпретируем и возвращается ошибка.
func (r *Runner) Resume(ctx context.Context, id string, spec JobSpec) (*Handle, error) {
	if ctx == nil {
		return nil, errors.New("jobs: контекст не передан (nil)")
	}
	if err := validateSpec(spec); err != nil {
		return nil, err
	}
	r.mu.Lock()
	j := r.jobs[id]
	if j == nil {
		r.mu.Unlock()
		return nil, fmt.Errorf("jobs: задача %q не найдена", id)
	}
	if j.Status != StatusCanceled && j.Status != StatusInterrupted {
		r.mu.Unlock()
		return nil, fmt.Errorf("jobs: задача %q в статусе %s не подлежит возобновлению", id, j.Status)
	}
	if !sameStepNames(j.Steps, spec.Steps) {
		r.mu.Unlock()
		return nil, fmt.Errorf("jobs: состав шагов задачи %q не совпадает с чекпойнтом (%v против %v)",
			id, stepNames(spec.Steps), j.Steps)
	}
	startIdx := j.StepIndex
	resumeFrom := j.UnitsDone
	if startIdx < len(spec.Steps) {
		j.Status = StatusRunning
		j.Error = ""
		j.UpdatedAt = time.Now().UTC()
		if err := r.saveLocked(); err != nil {
			r.mu.Unlock()
			return nil, fmt.Errorf("jobs: не удалось подготовить возобновление задачи %s: %w", id, err)
		}
	}
	r.mu.Unlock()
	return r.start(ctx, id, spec, startIdx, resumeFrom, true), nil
}

// Jobs возвращает снимки всех известных задач, отсортированные по времени
// создания (ранние — первыми).
func (r *Runner) Jobs() []Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Job, 0, len(r.jobs))
	for _, j := range r.jobs {
		out = append(out, *j)
	}
	sort.Slice(out, func(i, k int) bool {
		if out[i].CreatedAt.Equal(out[k].CreatedAt) {
			return out[i].ID < out[k].ID
		}
		return out[i].CreatedAt.Before(out[k].CreatedAt)
	})
	return out
}

// Get возвращает снимок состояния задачи по идентификатору.
func (r *Runner) Get(id string) (Job, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.jobs[id]
	if !ok {
		return Job{}, false
	}
	return *j, true
}

// Subscribe возвращает канал событий раннера и функцию отписки. Канал
// буферизован (subBuffer); при переполнении медленного подписчика события
// отбрасываются, горунок задачи при этом не блокируют. Отписка закрывает
// канал (получатель завершает range).
func (r *Runner) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, subBuffer)
	r.mu.Lock()
	r.subs[ch] = struct{}{}
	r.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.subs, ch)
			close(ch)
			r.mu.Unlock()
		})
	}
}

// start запускает горутину исполнения задачи.
func (r *Runner) start(ctx context.Context, id string, spec JobSpec, startIdx, resumeFrom int, resumed bool) *Handle {
	jobCtx, cancel := context.WithCancel(ctx)
	h := &Handle{id: id, cancel: cancel, done: make(chan error, 1)}
	go func() {
		defer cancel()
		r.run(jobCtx, id, spec, startIdx, resumeFrom, resumed, h)
	}()
	return h
}

// run — цикл исполнения задачи в горутине: шаги с startIdx, чекпойнты и
// отмена внутри шага — по контракту StepFunc; итоговый статус и событие
// записываются раннером.
func (r *Runner) run(jobCtx context.Context, id string, spec JobSpec, startIdx, resumeFrom int, resumed bool, h *Handle) {
	if resumed {
		stepName := ""
		if startIdx < len(spec.Steps) {
			stepName = spec.Steps[startIdx].Name
		}
		r.mu.Lock()
		total := 0
		if j := r.jobs[id]; j != nil {
			total = j.UnitsTotal
		}
		r.publishLocked(Event{Type: EventJobResumed, JobID: id, Step: stepName,
			Done: resumeFrom, Total: total})
		r.mu.Unlock()
	}

	var result error
	for i := startIdx; i < len(spec.Steps); i++ {
		if err := jobCtx.Err(); err != nil {
			result = ErrCanceled
			break
		}
		step := spec.Steps[i]
		sc := &StepContext{r: r, JobID: id, step: step.Name}
		if i == startIdx {
			sc.ResumeFrom = resumeFrom
		}
		if err := step.Run(jobCtx, sc); err != nil {
			if jobCtx.Err() != nil {
				// Шаг завершился ошибкой из-за отмены — это отмена, а не сбой.
				result = ErrCanceled
			} else {
				result = err
			}
			break
		}
		if jobCtx.Err() != nil {
			result = ErrCanceled
			break
		}
		r.mu.Lock()
		j := r.jobs[id]
		doneUnits, totalUnits := j.UnitsDone, j.UnitsTotal
		j.StepIndex = i + 1
		j.UnitsDone, j.UnitsTotal = 0, 0
		j.UpdatedAt = time.Now().UTC()
		if err := r.saveLocked(); err != nil {
			result = fmt.Errorf("jobs: не удалось сохранить состояние после шага %q задачи %s: %w", step.Name, id, err)
			r.mu.Unlock()
			break
		}
		r.publishLocked(Event{Type: EventJobStepDone, JobID: id, Step: step.Name,
			Done: doneUnits, Total: totalUnits, Tokens: tokenCopy(j.Tokens)})
		r.mu.Unlock()
	}

	r.mu.Lock()
	j := r.jobs[id]
	finalErr := result
	switch {
	case result == nil:
		j.Status = StatusSucceeded
		j.Error = ""
	case errors.Is(result, ErrCanceled):
		j.Status = StatusCanceled
		j.Error = ""
	default:
		j.Status = StatusFailed
		j.Error = result.Error()
	}
	j.UpdatedAt = time.Now().UTC()
	if err := r.saveLocked(); err != nil {
		finalErr = fmt.Errorf("jobs: не удалось сохранить итоговое состояние задачи %s: %w", id, err)
	}
	var evType EventType
	var msg string
	switch j.Status {
	case StatusSucceeded:
		evType, msg = EventJobSucceeded, "задача завершена успешно"
	case StatusCanceled:
		evType, msg = EventJobCanceled, "задача отменена"
	default:
		evType, msg = EventJobFailed, j.Error
	}
	r.publishLocked(Event{Type: evType, JobID: id, Message: msg, Tokens: tokenCopy(j.Tokens)})
	r.mu.Unlock()

	h.done <- finalErr
}

// saveLocked атомарно записывает всё состояние раннера в job_state.json.
// Вызывается под mu.
func (r *Runner) saveLocked() error {
	jobs := make([]Job, 0, len(r.jobs))
	for _, j := range r.jobs {
		jobs = append(jobs, *j)
	}
	sort.Slice(jobs, func(i, k int) bool { return jobs[i].ID < jobs[k].ID })
	return storage.WriteJSONAtomic(r.path, stateFile{Version: stateVersion, Jobs: jobs}, 0o644)
}

// publishLocked рассылает событие всем подписчикам без блокировок: канал
// переполнен — событие отбрасывается. Вызывается под mu.
func (r *Runner) publishLocked(ev Event) {
	ev.At = time.Now().UTC()
	// shortcut: живой лог допускает потерю событий при переполненном буфере
	// подписчика; при требовании гарантированной доставки — очередь на подписчика.
	for ch := range r.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func validateSpec(spec JobSpec) error {
	if len(spec.Steps) == 0 {
		return errors.New("jobs: спецификация задачи не содержит шагов")
	}
	seen := make(map[string]bool, len(spec.Steps))
	for i, s := range spec.Steps {
		if strings.TrimSpace(s.Name) == "" {
			return fmt.Errorf("jobs: шаг %d: не задано имя", i)
		}
		if seen[s.Name] {
			return fmt.Errorf("jobs: дублирующееся имя шага %q", s.Name)
		}
		if s.Run == nil {
			return fmt.Errorf("jobs: шаг %q: не задана функция выполнения", s.Name)
		}
		seen[s.Name] = true
	}
	return nil
}

func stepNames(steps []Step) []string {
	names := make([]string, len(steps))
	for i, s := range steps {
		names[i] = s.Name
	}
	return names
}

func sameStepNames(saved []string, steps []Step) bool {
	if len(saved) != len(steps) {
		return false
	}
	names := stepNames(steps)
	for i := range saved {
		if saved[i] != names[i] {
			return false
		}
	}
	return true
}

func validStatus(s Status) bool {
	switch s {
	case StatusRunning, StatusSucceeded, StatusFailed, StatusCanceled, StatusInterrupted:
		return true
	}
	return false
}

func tokenCopy(src map[string]SlotTokens) map[string]SlotTokens {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]SlotTokens, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
