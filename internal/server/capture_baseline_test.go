package server

// Тест связки боевого capture и Split-View (закрытие finding 409): после
// успешной задачи POST /api/projects/{id}/jobs/capture пост-обработка
// захвата гарантирует donor/index.html и базовую копию working/index.html,
// поэтому POST /visual-diff отвечает 200 (детерминированный подставной
// Screenshotter: 4% расхождения при пороге 15%); при удалении working/ —
// честный 409 именно про working/index.html.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"siteforge/internal/jobs"
	"siteforge/internal/storage"
)

const captureBaselineHTML = `<!DOCTYPE html>
<html><head><title>Донор</title></head>
<body><p>Боевой захват → Split-View</p></body></html>
`

// TestCaptureBaselineThenVisualDiff — детерминированная связка «захват
// завершён → POST /visual-diff → 200» и уточнённый 409 без working/.
// Zero-Mock: реальные storage.Manager и jobs.Runner; функция захвата —
// подставная (пишет donor/page.html, как scraper.WriteArtifacts), съёмка —
// подставной Screenshotter из splitview_api_test.go.
func TestCaptureBaselineThenVisualDiff(t *testing.T) {
	m := storage.NewManagerAt(t.TempDir())
	runner, err := jobs.NewRunner(t.TempDir() + "/job_state.json")
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	capture := func(_ context.Context, _, outDir string) ([]string, int, error) {
		page := filepath.Join(outDir, storage.DirDonor, "page.html")
		if err := storage.WriteAtomic(page, []byte(captureBaselineHTML), 0o644); err != nil {
			return nil, 0, err
		}
		return nil, 1, nil
	}
	mux := http.NewServeMux()
	NewProjectsAPI(m, runner, capture).Register(mux)
	shot := &splitViewShot{t: t}
	splitAPI := NewSplitViewAPI(m)
	splitAPI.SetScreenshotter(shot)
	splitAPI.Register(mux)

	const project = "capture-proj"
	if _, err := m.Init(project, "Связка capture/Split-View", "https://donor.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Запуск захвата: 202 + job_id; задача детерминированно succeeds.
	w := postProjectsJSON(t, mux, "/api/projects/"+project+"/jobs/capture", "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("запуск захвата: код %d, ждали 202: %s", w.Code, w.Body.String())
	}
	var sub struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &sub); err != nil || sub.JobID == "" {
		t.Fatalf("ответ запуска: %s (%v)", w.Body.String(), err)
	}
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
	if !known || j.Status != jobs.StatusSucceeded {
		t.Fatalf("статус задачи захвата: %s, известна=%v, err=%q", j.Status, known, j.Error)
	}

	// Пост-обработка: donor/index.html и working/index.html — копия page.html.
	projDir := m.ProjectDir(project)
	pageData, err := os.ReadFile(filepath.Join(projDir, storage.DirDonor, "page.html"))
	if err != nil {
		t.Fatalf("чтение donor/page.html: %v", err)
	}
	for _, rel := range []string{
		filepath.Join(storage.DirDonor, "index.html"),
		filepath.Join(storage.DirWorking, "index.html"),
	} {
		data, rErr := os.ReadFile(filepath.Join(projDir, rel))
		if rErr != nil {
			t.Fatalf("чтение %s: %v", rel, rErr)
		}
		if string(data) != string(pageData) {
			t.Errorf("%s: не копия page.html (%d байт против %d)", rel, len(data), len(pageData))
		}
	}

	// POST /visual-diff → 200: съёмка donor+working выполнена, расхождение
	// 4% (подставной Screenshotter) при пороге по умолчанию 15% — passed.
	diffReq := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/projects/"+project+"/visual-diff",
			strings.NewReader(`{"widths":[1440]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	w = diffReq()
	if w.Code != http.StatusOK {
		t.Fatalf("visual-diff после захвата: код %d, ждали 200: %s", w.Code, w.Body.String())
	}
	var diffResp struct {
		Passed    bool `json:"passed"`
		Viewports []struct {
			Width       int     `json:"width"`
			DiffPercent float64 `json:"diff_percent"`
			Passed      bool    `json:"passed"`
		} `json:"viewports"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &diffResp); err != nil {
		t.Fatalf("JSON visual-diff: %v (%s)", err, w.Body.String())
	}
	if !diffResp.Passed || len(diffResp.Viewports) != 1 || !diffResp.Viewports[0].Passed {
		t.Fatalf("visual-diff: %+v", diffResp)
	}
	if shot.calls != 2 {
		t.Errorf("съёмок %d, ожидалось 2 (donor+working)", shot.calls)
	}

	// Без рабочей копии — честный 409 именно про working/index.html.
	if err := os.Remove(filepath.Join(projDir, storage.DirWorking, "index.html")); err != nil {
		t.Fatalf("удаление working/index.html: %v", err)
	}
	callsBefore := shot.calls
	w = diffReq()
	if w.Code != http.StatusConflict {
		t.Fatalf("visual-diff без working/: код %d, ждали 409: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "working/index.html") {
		t.Errorf("тело 409 без указания working/index.html: %s", w.Body.String())
	}
	if shot.calls != callsBefore {
		t.Errorf("съёмка вызвана при отсутствии working/ (%d → %d)", callsBefore, shot.calls)
	}
}
