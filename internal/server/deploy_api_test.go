package server

// Тесты HTTP-эндпоинтов деплоя (Шаг 28b). Zero-Mock: реальное хранилище
// storage.Manager в t.TempDir; реальные HTTP-вызовы через ServeMux.
// SSH-соединение не поднимается: проверяются контракты валидации (400/404)
// и 502 на недостижимый хост.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"siteforge/internal/storage"
)

func newDeployTestMux(t *testing.T) (*http.ServeMux, *storage.Manager) {
	t.Helper()
	m := storage.NewManagerAt(t.TempDir())
	if _, err := m.Init("proj1", "Тест деплоя", "https://donor.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	mux := http.NewServeMux()
	NewDeployAPI(m).Register(mux)
	return mux, m
}

func postDeploy(t *testing.T, mux *http.ServeMux, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func TestDeployAPI_UnknownProject(t *testing.T) {
	mux, _ := newDeployTestMux(t)
	for _, p := range []string{"/deploy/build", "/deploy/ssh", "/deploy/rollback"} {
		w := postDeploy(t, mux, "/api/projects/nope"+p, `{"domain":"ok.ru"}`)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: код %d, ждали 404", p, w.Code)
		}
	}
}

func TestDeployAPI_BuildValidation(t *testing.T) {
	mux, _ := newDeployTestMux(t)
	// Неверный домен → 400 (валидация до Gate и до записи на диск).
	w := postDeploy(t, mux, "/api/projects/proj1/deploy/build", `{"domain":"ok.ru; rm -rf /"}`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("код %d, ждали 400: %s", w.Code, w.Body.String())
	}
	// Битый JSON → 400.
	w = postDeploy(t, mux, "/api/projects/proj1/deploy/build", `{`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("битый JSON: код %d, ждали 400", w.Code)
	}
}

// TestDeployAPI_BuildBlockedStructured — регрессия 32b: блокировка Gate
// отдаёт структурированный 400 (короткий error + counts + список блокеров),
// а не склеенную строку из всех причин.
func TestDeployAPI_BuildBlockedStructured(t *testing.T) {
	mux, m := newDeployTestMux(t)
	if err := os.MkdirAll(filepath.Join(m.ProjectDir("proj1"), "working"), 0o755); err != nil {
		t.Fatalf("mkdir working: %v", err)
	}
	body := []byte(`<!DOCTYPE html><html><body><a href="https://vk.com/donor">ВК</a></body></html>`)
	if err := os.WriteFile(filepath.Join(m.ProjectDir("proj1"), "working", "index.html"), body, 0o644); err != nil {
		t.Fatalf("write index.html: %v", err)
	}
	w := postDeploy(t, mux, "/api/projects/proj1/deploy/build", `{"domain":"ok.ru"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("код %d, ждали 400: %s", w.Code, w.Body.String())
	}
	if w.Body.Len() > 4000 {
		t.Errorf("ответ раздут: %d байт", w.Body.Len())
	}
	var resp struct {
		Error    string           `json:"error"`
		Counts   map[string]int   `json:"counts"`
		Blockers []map[string]any `json:"blockers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if !strings.Contains(resp.Error, "Gate заблокирован") {
		t.Errorf("error: %q", resp.Error)
	}
	if len(resp.Blockers) == 0 || resp.Counts["links"] == 0 {
		t.Errorf("структура: %+v", resp)
	}
}

// TestDeployAPI_BuildBlockedAggregated — регрессия RC-1 (P1-1): большой
// список блокеров в 400-ответе агрегируется по (category, file, reason) в
// одну группу с count, выборкой sample_block_ids и флагом truncated;
// полная выгрузка — ?blockers=full.
func TestDeployAPI_BuildBlockedAggregated(t *testing.T) {
	mux, m := newDeployTestMux(t)
	if err := os.MkdirAll(filepath.Join(m.ProjectDir("proj1"), "working"), 0o755); err != nil {
		t.Fatalf("mkdir working: %v", err)
	}
	if err := os.WriteFile(filepath.Join(m.ProjectDir("proj1"), "working", "index.html"),
		[]byte(`<!DOCTYPE html><html lang="ru"><body><p>ok</p></body></html>`), 0o644); err != nil {
		t.Fatalf("write index.html: %v", err)
	}
	// 50 неподтверждённых фактов одного kind — одна группа (category, file, reason).
	facts := make([]map[string]any, 0, 50)
	for i := 1; i <= 50; i++ {
		facts = append(facts, map[string]any{
			"id": fmt.Sprintf("sf-fact-%03d", i), "block_id": fmt.Sprintf("sf-blk-%03d", i),
			"kind": "phone", "text": "+7 900 000-00-00", "verified": false,
		})
	}
	factsJSON, err := json.Marshal(map[string]any{"facts": facts})
	if err != nil {
		t.Fatalf("marshal facts: %v", err)
	}
	if err := os.WriteFile(filepath.Join(m.ProjectDir("proj1"), storage.FileFactRegistry), factsJSON, 0o644); err != nil {
		t.Fatalf("write facts.json: %v", err)
	}

	w := postDeploy(t, mux, "/api/projects/proj1/deploy/build", `{"domain":"ok.ru"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("код %d, ждали 400: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Error     string           `json:"error"`
		Counts    map[string]int   `json:"counts"`
		Blockers  []map[string]any `json:"blockers"`
		Truncated bool             `json:"truncated"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if resp.Counts["facts"] != 50 {
		t.Errorf("counts.facts = %d, ждали 50", resp.Counts["facts"])
	}
	if len(resp.Blockers) != 1 || !resp.Truncated {
		t.Fatalf("ожидали 1 группу и truncated=true: %+v", resp)
	}
	g := resp.Blockers[0]
	if g["count"] != float64(50) || g["category"] != "facts" || g["file"] != "facts.json" {
		t.Errorf("группа: %+v", g)
	}
	ids, _ := g["sample_block_ids"].([]any)
	if len(ids) != 5 || ids[0] != "sf-blk-001" || ids[4] != "sf-blk-005" {
		t.Errorf("sample_block_ids: %v", ids)
	}
	if aggBytes := w.Body.Len(); aggBytes > 2000 {
		t.Errorf("агрегированный ответ раздут: %d байт", aggBytes)
	}

	// ?blockers=full — полная выгрузка: 50 блокеров без сжатия.
	wFull := postDeploy(t, mux, "/api/projects/proj1/deploy/build?blockers=full", `{"domain":"ok.ru"}`)
	if wFull.Code != http.StatusBadRequest {
		t.Fatalf("full: код %d, ждали 400", wFull.Code)
	}
	var respFull struct {
		Blockers  []map[string]any `json:"blockers"`
		Truncated bool             `json:"truncated"`
	}
	if err := json.Unmarshal(wFull.Body.Bytes(), &respFull); err != nil {
		t.Fatalf("JSON full: %v", err)
	}
	if len(respFull.Blockers) != 50 || respFull.Truncated {
		t.Errorf("full: %d блокеров, truncated=%v", len(respFull.Blockers), respFull.Truncated)
	}
	if wFull.Body.Len() <= w.Body.Len() {
		t.Errorf("полная выгрузка не больше агрегированной: %d против %d", wFull.Body.Len(), w.Body.Len())
	}
}

func TestDeployAPI_SSHValidationAndUnreachable(t *testing.T) {
	mux, _ := newDeployTestMux(t)
	// Инъекция в домен → 400 (контракт 28a).
	w := postDeploy(t, mux, "/api/projects/proj1/deploy/ssh", `{"domain":"ok.ru\nserver{}","host":"u@h"}`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("домен-инъекция: код %d, ждали 400", w.Code)
	}
	// Битый CertbotEmail → 400.
	w = postDeploy(t, mux, "/api/projects/proj1/deploy/ssh", `{"domain":"ok.ru","host":"u@h","certbot_email":"a@b.c; id"}`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("email-инъекция: код %d, ждали 400", w.Code)
	}
	// Валидные параметры, недостижимый хост → 502 (ошибка SSH, не 500).
	w = postDeploy(t, mux, "/api/projects/proj1/deploy/ssh", `{"domain":"ok.ru","host":"u@127.0.0.1:1"}`)
	if w.Code != http.StatusBadGateway {
		t.Errorf("недостижимый хост: код %d, ждали 502: %s", w.Code, w.Body.String())
	}
}

func TestDeployAPI_RollbackValidation(t *testing.T) {
	mux, _ := newDeployTestMux(t)
	w := postDeploy(t, mux, "/api/projects/proj1/deploy/rollback", `{"domain":"bad domain"}`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("код %d, ждали 400", w.Code)
	}
	// Валидный домен, нет SSH-сервера → 502 (ensureRemote отказывает).
	w = postDeploy(t, mux, "/api/projects/proj1/deploy/rollback", `{"domain":"ok.ru","host":"u@127.0.0.1:1"}`)
	if w.Code != http.StatusBadGateway {
		t.Errorf("код %d, ждали 502: %s", w.Code, w.Body.String())
	}
}
