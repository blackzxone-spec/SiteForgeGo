package server

// Тесты HTTP-эндпоинтов деплоя (Шаг 28b). Zero-Mock: реальное хранилище
// storage.Manager в t.TempDir; реальные HTTP-вызовы через ServeMux.
// SSH-соединение не поднимается: проверяются контракты валидации (400/404)
// и 502 на недостижимый хост.

import (
	"encoding/json"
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
