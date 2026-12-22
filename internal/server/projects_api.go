package server

// projects_api.go — P1-3 (v1.0.1): HTTP-эндпоинты создания проекта и
// запуска захвата донора (ранее — только библиотечный уровень
// storage.Manager.Init и scraper.Capture). Контракты паритет с
// существующими: фоновая задача — 202 + job_id (статус/ошибки через
// GET /api/jobs/{id} и SSE /api/events), параллельный запуск того же
// типа — 409, валидация входов — 400, проект — 404.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"siteforge/internal/jobs"
	"siteforge/internal/storage"
)

// jobKindCapture — тип фоновой задачи «Захват донора».
const jobKindCapture = "capture_donor"

// CaptureFunc — функция захвата донора: в проде инжектируется обёртка над
// scraper.Capture из cmd/siteforge. Пакет server НЕ может импортировать
// scraper напрямую: тесты краулера импортируют server (crawler_test.go),
// и прямой импорт даёт «import cycle not allowed in test» в тестовом
// бинарнике пакета scraper.
type CaptureFunc func(ctx context.Context, target, outDir string) (warnings []string, writtenCount int, err error)

// captureHandle — задача захвата вместе с проектом-владельцем: отмена
// (/jobs/capture/cancel) ищет задачу по проекту, а не «первая попавшаяся»:
// параллельных захватов не бывает (409), но без владельца отмена чужого
// проекта была бы тихой ошибкой.
type captureHandle struct {
	handle  *jobs.Handle
	project string
}

// ProjectsAPI — эндпоинты управления проектами: список, создание и запуск
// захвата с отменой.
type ProjectsAPI struct {
	mgr     *storage.Manager
	runner  *jobs.Runner
	capture CaptureFunc
	mu      sync.Mutex
	handles map[string]*captureHandle
}

// NewProjectsAPI создаёт API проектов для хранилища mgr, раннера задач и
// функции захвата донора.
func NewProjectsAPI(mgr *storage.Manager, runner *jobs.Runner, capture CaptureFunc) *ProjectsAPI {
	return &ProjectsAPI{mgr: mgr, runner: runner, capture: capture, handles: map[string]*captureHandle{}}
}

// Register монтирует эндпоинты проектов на маршрутизатор (до APIServer.Start:
// маршруты /api/* наследуют X-SF-Token и Host/Origin).
func (a *ProjectsAPI) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/projects", a.handleList)
	mux.HandleFunc("POST /api/projects", a.handleCreate)
	mux.HandleFunc("POST /api/projects/{project}/jobs/capture", a.handleJobCapture)
	mux.HandleFunc("POST /api/projects/{project}/jobs/capture/cancel", a.handleJobCancel)
}

// --- DTO -------------------------------------------------------------------

type projectCreateRequest struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	SourceURL string `json:"source_url"`
}

type projectCreateResponse struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	SourceURL string `json:"source_url"`
	Rev       int    `json:"rev"`
	CreatedAt string `json:"created_at"`
}

type captureRequest struct {
	// URL — адрес донора; пусто — source_url проекта (project.json).
	URL string `json:"url"`
}

// projectView — строка списка проектов (GET /api/projects, F2/UX-01):
// поля project.json, достаточные для селектора UI.
type projectView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	SourceURL string `json:"source_url"`
	Rev       int    `json:"rev"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// handleList отдаёт список проектов хранилища: {"projects":[...]},
// сортировка по id (детерминизм ответа). Каталог проектов ещё не создан
// или проектов нет — пустой список (200), а не ошибка: UI на пустом списке
// показывает мастер создания. Нечитаемый project.json в список не входит.
func (a *ProjectsAPI) handleList(w http.ResponseWriter, r *http.Request) {
	entries, err := os.ReadDir(a.mgr.BaseDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSONStatus(w, http.StatusOK, map[string]any{"projects": []projectView{}})
			return
		}
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("не удалось прочитать каталог проектов: %v", err))
		return
	}
	views := make([]projectView, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		meta, err := a.mgr.ReadMeta(e.Name())
		if err != nil {
			continue // битый project.json — не проект для списка
		}
		views = append(views, projectView{
			ID: meta.ID, Name: meta.Name, SourceURL: meta.SourceURL,
			Rev: meta.Rev, CreatedAt: meta.CreatedAt, UpdatedAt: meta.UpdatedAt,
		})
	}
	sort.Slice(views, func(i, j int) bool { return views[i].ID < views[j].ID })
	writeJSONStatus(w, http.StatusOK, map[string]any{"projects": views})
}

// validateSourceURL — схема http/https и непустой хост: единый контракт
// создания проекта и захвата (Deploy Gate требует хост донора,
// scraper.Capture допускает только http/https).
func validateSourceURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("source_url/url должен быть корректным http/https-адресом с хостом")
	}
	return nil
}

// projectIDFromURL — идентификатор проекта по хосту донора (строчные
// латиница/цифры/«.-»): «https://Donor-School.ru/x» → «donor-school.ru».
func projectIDFromURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, r := range strings.ToLower(u.Hostname()) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '-' {
			b.WriteRune(r)
		}
	}
	id := strings.Trim(b.String(), ".-")
	if id == ".." {
		return ""
	}
	return id
}

// --- обработчики ------------------------------------------------------------

// handleCreate создаёт проект (storage.Manager.Init): поддиректории donor/,
// working/, snapshots/, exports/ и пустые документы. Пустой id выводится
// из хоста source_url; занятый идентификатор — 409.
func (a *ProjectsAPI) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req projectCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "некорректное тело запроса")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeJSONError(w, http.StatusBadRequest, "не задано имя проекта")
		return
	}
	if err := validateSourceURL(req.SourceURL); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	id := strings.TrimSpace(req.ID)
	if id == "" {
		if id = projectIDFromURL(req.SourceURL); id == "" {
			writeJSONError(w, http.StatusBadRequest, "не удалось вывести идентификатор из source_url — задайте id явно")
			return
		}
	}
	if err := storage.ValidateProjectID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	metaPath := filepath.Join(a.mgr.ProjectDir(id), storage.FileProjectMeta)
	if _, err := os.Stat(metaPath); err == nil {
		writeJSONError(w, http.StatusConflict, fmt.Sprintf("проект %q уже существует", id))
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("не удалось проверить проект %q: %v", id, err))
		return
	}
	meta, err := a.mgr.Init(id, req.Name, strings.TrimSpace(req.SourceURL))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSONStatus(w, http.StatusCreated, projectCreateResponse{
		ID: meta.ID, Name: meta.Name, SourceURL: meta.SourceURL,
		Rev: meta.Rev, CreatedAt: meta.CreatedAt,
	})
}

// handleJobCapture запускает фоновую задачу захвата донора через jobs.Runner:
// инжектированная функция захвата (scraper.Capture) пишет артефакты в
// <каталог проекта>/donor/. Контекст задачи
// фоновый (не привязан к жизни HTTP-запроса); отмена — POST /api/jobs/{id}/cancel.
// Параллельный запуск захвата отклоняется (409): браузер и запись donor/
// рассчитаны на последовательный цикл.
func (a *ProjectsAPI) handleJobCapture(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	meta, ok := wizardRequireProject(a.mgr, w, project)
	if !ok {
		return
	}
	var req captureRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "некорректное тело запроса")
		return
	}
	target := strings.TrimSpace(req.URL)
	if target == "" {
		target = meta.SourceURL
	}
	if err := validateSourceURL(target); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	outDir := a.mgr.ProjectDir(project)
	spec := jobs.JobSpec{
		Kind:  jobKindCapture,
		Label: "Захват донора",
		Steps: []jobs.Step{{Name: "capture", Run: func(ctx context.Context, sc *jobs.StepContext) error {
			sc.Log("захват: %s", target)
			warnings, written, err := a.capture(ctx, target, outDir)
			if err != nil {
				return err
			}
			// Некритичные сбои очистки (закрытие браузера, снятие инъекции) —
			// в лог задачи: артефакты сохранены, но пользователь обязан узнать.
			for _, warn := range warnings {
				sc.Log("предупреждение: %s", warn)
			}
			// Пост-обработка (finding 409): Split-View ожидает donor/index.html
			// и working/index.html, а захват пишет только donor/page.html —
			// гарантируем базовую копию до success-статуса задачи.
			if err := a.ensureSplitViewBaseline(project, sc); err != nil {
				sc.Log("предупреждение: базовая копия Split-View: %v", err)
			}
			sc.Log("захват завершён: артефактов %d", written)
			return sc.Checkpoint(1, 1)
		}}},
	}
	// Проверка «уже выполняется» и Submit атомарны под общим мьютексом
	// (паритет с handleJobAnonymize); карта handles подрезается от задач,
	// вышедших из статуса running.
	a.mu.Lock()
	for id := range a.handles {
		if j, ok := a.runner.Get(id); !ok || j.Status != jobs.StatusRunning {
			delete(a.handles, id)
		}
	}
	conflictID := ""
	for _, j := range a.runner.Jobs() {
		if j.Kind == jobKindCapture && j.Status == jobs.StatusRunning {
			conflictID = j.ID
			break
		}
	}
	var handle *jobs.Handle
	var submitErr error
	if conflictID == "" {
		handle, submitErr = a.runner.Submit(context.Background(), spec)
		if submitErr == nil {
			a.handles[handle.ID()] = &captureHandle{handle: handle, project: project}
		}
	}
	a.mu.Unlock()
	switch {
	case conflictID != "":
		writeJSONError(w, http.StatusConflict, fmt.Sprintf("захват уже выполняется: %s", conflictID))
	case submitErr != nil:
		writeJSONError(w, http.StatusInternalServerError, submitErr.Error())
	default:
		writeJSONStatus(w, http.StatusAccepted, jobSubmitResponse{JobID: handle.ID()})
	}
}

// ensureSplitViewBaseline гарантирует базовую копию Split-View после захвата
// (закрытие finding 409): POST /visual-diff ожидает donor/index.html и
// working/index.html, а захват (scraper.WriteArtifacts) пишет только
// donor/page.html и скриншоты. Создаёт donor/index.html (копия page.html) и
// working/index.html (базовая копия для сравнения «ДО/ПОСЛЕ»), не трогая
// существующие файлы (донорский снапшот краулера, собранная рабочая копия).
// Запись — через storage.Mutate (WAL + ревизия). Отсутствие donor/page.html —
// предупреждение в лог задачи без ошибки: артефакты захвата сохранены.
func (a *ProjectsAPI) ensureSplitViewBaseline(project string, sc *jobs.StepContext) error {
	dir := a.mgr.ProjectDir(project)
	html, err := os.ReadFile(filepath.Join(dir, storage.DirDonor, "page.html"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			sc.Log("предупреждение: donor/page.html отсутствует — базовая копия Split-View не создана")
			return nil
		}
		return err
	}
	_, donorErr := os.Stat(filepath.Join(dir, storage.DirDonor, "index.html"))
	_, workingErr := os.Stat(filepath.Join(dir, storage.DirWorking, "index.html"))
	donorMissing, workingMissing := donorErr != nil, workingErr != nil
	if !donorMissing && !workingMissing {
		return nil
	}
	return a.mgr.Mutate(project, "capture_baseline", func(tx *storage.Tx) error {
		if donorMissing {
			if err := tx.WriteFile(filepath.Join(storage.DirDonor, "index.html"), html, 0o644); err != nil {
				return err
			}
		}
		if workingMissing {
			if err := tx.WriteFile(filepath.Join(storage.DirWorking, "index.html"), html, 0o644); err != nil {
				return err
			}
		}
		return nil
	})
}

// handleJobCancel отменяет выполняющийся захват проекта через jobs.Runner
// (контракт парит с POST /api/jobs/{id}/cancel мастера WizardAPI, область —
// задачи захвата конкретного проекта). У проекта нет выполняющегося
// захвата (в том числе уже завершённого) — 404.
func (a *ProjectsAPI) handleJobCancel(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	if _, ok := wizardRequireProject(a.mgr, w, project); !ok {
		return
	}
	a.mu.Lock()
	var target *jobs.Handle
	for id, ch := range a.handles {
		if ch.project != project {
			continue
		}
		if j, ok := a.runner.Get(id); ok && j.Status == jobs.StatusRunning {
			target = ch.handle
		}
	}
	a.mu.Unlock()
	if target == nil {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("у проекта %q нет выполняющегося захвата для отмены", project))
		return
	}
	target.Cancel()
	writeJSON(w, jobCancelResponse{JobID: target.ID(), Canceled: true})
}
