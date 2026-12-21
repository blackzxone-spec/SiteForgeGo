package server

// Тесты HTTP-эндпоинтов деплоя (Шаг 28b). Zero-Mock: реальное хранилище
// storage.Manager в t.TempDir; реальные HTTP-вызовы через ServeMux.
// SSH-соединение не поднимается: проверяются контракты валидации (400/404)
// и 502 на недостижимый хост.

import (
	"net/http"
	"net/http/httptest"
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
