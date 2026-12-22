package server

// Тесты эндпоинтов создания проекта и запуска захвата (P1-3, RC-3).
// Zero-Mock: реальные storage.Manager и jobs.Runner в t.TempDir. Задача
// захвата завершается ошибкой без браузера (кандидаты chromium в PATH
// отсутствуют) либо навигацией на недостижимый хост (.invalid) — тест
// проверяет контракты API, а не сам захват.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"siteforge/internal/jobs"
	"siteforge/internal/scraper"
	"siteforge/internal/storage"
)

func newProjectsTestStack(t *testing.T) (*http.ServeMux, *storage.Manager, *jobs.Runner) {
	t.Helper()
	m := storage.NewManagerAt(t.TempDir())
	runner, err := jobs.NewRunner(t.TempDir() + "/job_state.json")
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	mux := http.NewServeMux()
	// Реальный scraper.Capture инжектируется как функция (server не импортирует
	// scraper — import cycle через тесты краулера). Тест проверяет контракты
	// API, а не сам захват: без браузера / на хосте .invalid задача завершается
	// ошибкой — поведение то же, что до инжекции.
	capture := func(ctx context.Context, target, outDir string) ([]string, int, error) {
		res, err := scraper.Capture(ctx, scraper.CaptureOptions{
			URL:     target,
			OutDir:  outDir,
			Browser: scraper.BrowserOptions{Headless: true},
		})
		if err != nil {
			return nil, 0, err
		}
		return res.Warnings, len(res.WrittenPaths), nil
	}
	NewProjectsAPI(m, runner, capture).Register(mux)
	return mux, m, runner
}

func postProjectsJSON(t *testing.T, mux *http.ServeMux, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(http.MethodPost, path, rdr)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func TestProjectsAPI_Create(t *testing.T) {
	mux, m, _ := newProjectsTestStack(t)
	// Валидное создание: id выводится из хоста source_url (строчные, .-).
	w := postProjectsJSON(t, mux, "/api/projects", `{"name":"Школа Ромашка","source_url":"https://Donor-School.ru/index.html"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("создание: код %d, ждали 201: %s", w.Code, w.Body.String())
	}
	var got projectCreateResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if got.ID != "donor-school.ru" || got.Rev != 1 || got.Name != "Школа Ромашка" {
		t.Errorf("ответ: %+v", got)
	}
	meta, err := m.ReadMeta("donor-school.ru")
	if err != nil || meta.SourceURL != "https://Donor-School.ru/index.html" {
		t.Fatalf("метаданные проекта: %v %+v", err, meta)
	}
	// Явный id.
	if w := postProjectsJSON(t, mux, "/api/projects", `{"id":"proj-x","name":"Щит","source_url":"http://sh1t.invalid/"}`); w.Code != http.StatusCreated {
		t.Fatalf("явный id: код %d: %s", w.Code, w.Body.String())
	}
	if _, err := m.ReadMeta("proj-x"); err != nil {
		t.Errorf("проект proj-x не создан: %v", err)
	}
	// Занятый идентификатор → 409.
	if w := postProjectsJSON(t, mux, "/api/projects", `{"id":"proj-x","name":"Дубликат","source_url":"http://dup.invalid/"}`); w.Code != http.StatusConflict {
		t.Errorf("дубликат: код %d, ждали 409: %s", w.Code, w.Body.String())
	}
	// Валидация входов: битый JSON, пустое имя, адрес без схемы/хоста,
	// запрещённая схема, path traversal в id, пустое тело — всё 400.
	for _, body := range []string{
		`{`,
		`{"name":"","source_url":"https://ok.invalid/"}`,
		`{"name":"Без схемы","source_url":"donor.invalid"}`,
		`{"name":"FTP","source_url":"ftp://donor.invalid/"}`,
		`{"id":"../escape","name":"Побег","source_url":"https://ok.invalid/"}`,
		``,
	} {
		if w := postProjectsJSON(t, mux, "/api/projects", body); w.Code != http.StatusBadRequest {
			t.Errorf("код %d для тела %q: %s", w.Code, body, w.Body.String())
		}
	}
}

func TestProjectsAPI_JobCapture(t *testing.T) {
	mux, m, runner := newProjectsTestStack(t)
	if _, err := m.Init("proj1", "Тест захвата", "https://donor.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	// Неизвестный проект → 404.
	if w := postProjectsJSON(t, mux, "/api/projects/nope/jobs/capture", ""); w.Code != http.StatusNotFound {
		t.Errorf("неизвестный проект: код %d, ждали 404", w.Code)
	}
	// Битый JSON → 400; невалидный url → 400.
	if w := postProjectsJSON(t, mux, "/api/projects/proj1/jobs/capture", `{`); w.Code != http.StatusBadRequest {
		t.Errorf("битый JSON: код %d, ждали 400", w.Code)
	}
	if w := postProjectsJSON(t, mux, "/api/projects/proj1/jobs/capture", `{"url":"ftp://donor.invalid/"}`); w.Code != http.StatusBadRequest {
		t.Errorf("ftp-схема: код %d, ждали 400: %s", w.Code, w.Body.String())
	}
	// Валидный запуск без тела (цель — source_url проекта) → 202 + job_id.
	w := postProjectsJSON(t, mux, "/api/projects/proj1/jobs/capture", "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("запуск захвата: код %d, ждали 202: %s", w.Code, w.Body.String())
	}
	var sub struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &sub); err != nil || sub.JobID == "" {
		t.Fatalf("ответ запуска: %v (%v)", w.Body.String(), err)
	}
	// Задача завершается ошибкой (браузер отсутствует / хост .invalid
	// недостижим): статус терминальный, текст ошибки непустой.
	deadline := time.Now().Add(20 * time.Second)
	var j jobs.Job
	var known bool
	for time.Now().Before(deadline) {
		j, known = runner.Get(sub.JobID)
		if known && j.Status != jobs.StatusRunning {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !known || j.Status != jobs.StatusFailed {
		t.Fatalf("статус задачи захвата: %s, известна=%v: %+v", j.Status, known, j)
	}
	if j.Error == "" {
		t.Errorf("задача упала без текста ошибки: %+v", j)
	}
	// Повторный запуск с явным url: 202 (или 409, если предыдущая задача
	// ещё выполнялась — контракт параллельного отклонения).
	if w := postProjectsJSON(t, mux, "/api/projects/proj1/jobs/capture", `{"url":"https://donor2.invalid/"}`); w.Code != http.StatusAccepted && w.Code != http.StatusConflict {
		t.Errorf("повторный запуск: код %d, ждали 202/409: %s", w.Code, w.Body.String())
	}
}

// TestProjectsAPI_JobCaptureParallel409 — детерминированная проверка 409 при
// параллельном запуске захвата (RC-6): функция захвата блокируется до release,
// поэтому первая задача гарантированно остаётся running и второй запуск
// детерминированно наталкивается на конфликт (гонка планировщика исключена).
func TestProjectsAPI_JobCaptureParallel409(t *testing.T) {
	m := storage.NewManagerAt(t.TempDir())
	runner, err := jobs.NewRunner(t.TempDir() + "/job_state.json")
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	release := make(chan struct{})
	started := make(chan struct{}, 2)
	capture := func(ctx context.Context, target, outDir string) ([]string, int, error) {
		started <- struct{}{}
		select {
		case <-release:
			return nil, 0, errors.New("тест: захват освобождён")
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
	mux := http.NewServeMux()
	NewProjectsAPI(m, runner, capture).Register(mux)
	if _, err := m.Init("proj1", "Тест 409", "https://donor.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Первый запуск: 202 + job_id; захват стартовал и заблокирован на release.
	w := postProjectsJSON(t, mux, "/api/projects/proj1/jobs/capture", "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("первый запуск: код %d, ждали 202: %s", w.Code, w.Body.String())
	}
	var sub struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &sub); err != nil || sub.JobID == "" {
		t.Fatalf("ответ запуска: %s (%v)", w.Body.String(), err)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("захват не стартовал за 10s")
	}

	// Параллельный запуск того же типа: детерминированные 409 с id занявшей задачи.
	w = postProjectsJSON(t, mux, "/api/projects/proj1/jobs/capture", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("параллельный запуск: код %d, ждали 409: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "захват уже выполняется") {
		t.Errorf("тело 409 без указания занявшей задачи: %s", w.Body.String())
	}

	// Освобождение: первая задача терминальна — новый запуск снова проходит.
	close(release)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if j, ok := runner.Get(sub.JobID); ok && j.Status != jobs.StatusRunning {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if j, ok := runner.Get(sub.JobID); !ok || j.Status == jobs.StatusRunning {
		t.Fatalf("первая задача не завершилась после release: %+v", j)
	}
	if w := postProjectsJSON(t, mux, "/api/projects/proj1/jobs/capture", ""); w.Code != http.StatusAccepted {
		t.Errorf("запуск после завершения: код %d, ждали 202: %s", w.Code, w.Body.String())
	}
}
