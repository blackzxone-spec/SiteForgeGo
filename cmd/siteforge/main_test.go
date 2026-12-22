package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"siteforge"
	"siteforge/internal/server"
	"siteforge/internal/storage"
)

func TestParseOptionsDefaults(t *testing.T) {
	opts, err := parseOptions(nil)
	if err != nil {
		t.Fatalf("parseOptions: %v", err)
	}
	if !opts.desktop {
		t.Error("режим по умолчанию обязан быть десктопным")
	}
	if opts.serverMode {
		t.Error("серверный режим не должен включаться по умолчанию")
	}
	if opts.port != DefaultPort || DefaultPort != 8787 {
		t.Errorf("порт по умолчанию = %d, хочу 8787", opts.port)
	}
}

func TestParseOptionsExplicitDesktop(t *testing.T) {
	opts, err := parseOptions([]string{"--desktop"})
	if err != nil {
		t.Fatalf("parseOptions: %v", err)
	}
	if !opts.desktop || opts.serverMode {
		t.Errorf("режимы: desktop=%v server=%v", opts.desktop, opts.serverMode)
	}
}

func TestParseOptionsMutuallyExclusive(t *testing.T) {
	if _, err := parseOptions([]string{"--desktop", "--server"}); err == nil {
		t.Fatal("--desktop и --server обязаны быть взаимоисключающими")
	}
}

func TestParseOptionsHelp(t *testing.T) {
	_, err := parseOptions([]string{"--help"})
	if !errors.Is(err, flag.ErrHelp) {
		t.Errorf("--help обязан возвращать flag.ErrHelp, получено: %v", err)
	}
}

func TestParseOptionsUnknownFlag(t *testing.T) {
	if _, err := parseOptions([]string{"--bogus"}); err == nil {
		t.Fatal("неизвестный флаг обязан отклоняться")
	}
}

func TestParseOptionsServerRequiresAuth(t *testing.T) {
	if _, err := parseOptions([]string{"--server"}); err == nil {
		t.Error("серверный режим без --auth-user обязан отклоняться (Basic Auth обязательна)")
	}
	if _, err := parseOptions([]string{"--server", "--auth-user", "admin"}); err == nil {
		t.Error("серверный режим без --auth-pass обязан отклоняться")
	}
	if _, err := parseOptions([]string{"--server", "--auth-user", "admin", "--auth-pass", "secret"}); err != nil {
		t.Errorf("полный набор флагов серверного режима: %v", err)
	}
}

func TestParseOptionsPortValidation(t *testing.T) {
	base := []string{"--server", "--auth-user", "u", "--auth-pass", "p"}

	cases := []struct {
		name string
		args []string
	}{
		{"порт 8080 запрещён (локальный LLM)", append([]string{"--port", "8080"}, base...)},
		{"нулевой порт", append([]string{"--port", "0"}, base...)},
		{"порт за диапазоном", append([]string{"--port", "70000"}, base...)},
		{"нечисловой порт", append([]string{"--port", "abc"}, base...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseOptions(tc.args); err == nil {
				t.Errorf("ожидалась ошибка: %v", tc.args)
			}
		})
	}

	opts, err := parseOptions(append([]string{"--port", "9000"}, base...))
	if err != nil {
		t.Fatalf("parseOptions: %v", err)
	}
	if opts.port != 9000 {
		t.Errorf("порт = %d, хочу 9000", opts.port)
	}
}

func TestBasicAuth(t *testing.T) {
	reached := false
	handler := basicAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}), "admin", "secret")
	srv := httptest.NewServer(handler)
	defer srv.Close()

	// Без учёта — 401 и заголовок WWW-Authenticate.
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("статус без учёта = %d, хочу 401", resp.StatusCode)
	}
	if resp.Header.Get("WWW-Authenticate") == "" {
		t.Error("отсутствует заголовок WWW-Authenticate")
	}
	if reached {
		t.Error("внутренний обработчик не должен вызываться без учёта")
	}

	// Неверный пароль — 401.
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.SetBasicAuth("admin", "wrong")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("статус с неверным паролем = %d, хочу 401", resp.StatusCode)
	}

	// Верные учётные данные — 200.
	req, err = http.NewRequest(http.MethodGet, srv.URL+"/", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.SetBasicAuth("admin", "secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("статус с верными учётными данными = %d, хочу 200", resp.StatusCode)
	}
	if !reached {
		t.Error("внутренний обработчик не вызван при верном учёте")
	}
}

func TestUIMuxServesEmbeddedIndex(t *testing.T) {
	beats := &heartbeatTracker{}
	// Тесты выполняются в каталоге cmd/siteforge: ../.. — корень репозитория.
	repoRoot := filepath.Join("..", "..")
	if _, err := os.Stat(filepath.Join(repoRoot, "web", "index.html")); err != nil {
		t.Skipf("web/index.html недоступен из тестового каталога: %v", err)
	}
	mux, err := newUIMux(os.DirFS(repoRoot), beats)
	if err != nil {
		t.Fatalf("newUIMux: %v", err)
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("статус GET / = %d, хочу 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("чтение тела: %v", err)
	}
	if !strings.Contains(string(body), "SiteForge Go") {
		t.Error("во встроенном index.html нет заголовка SiteForge Go")
	}
}

func TestHeartbeatEndpoint(t *testing.T) {
	beats := &heartbeatTracker{}
	mux, err := newUIMux(os.DirFS(filepath.Join("..", "..")), beats)
	if err != nil {
		t.Fatalf("newUIMux: %v", err)
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/heartbeat")
	if err != nil {
		t.Fatalf("GET /heartbeat: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("статус /heartbeat = %d, хочу 204", resp.StatusCode)
	}
	if silent := beats.SilentFor(); silent > time.Second {
		t.Errorf("молчание после Beat() = %v, хочу < 1s", silent)
	}
}

func TestHeartbeatExpired(t *testing.T) {
	cases := []struct {
		silent, timeout time.Duration
		want            bool
	}{
		{1 * time.Second, 15 * time.Second, false},
		{14 * time.Second, 15 * time.Second, false},
		{15 * time.Second, 15 * time.Second, false}, // строго больше допуска
		{16 * time.Second, 15 * time.Second, true},
	}
	for _, tc := range cases {
		if got := heartbeatExpired(tc.silent, tc.timeout); got != tc.want {
			t.Errorf("heartbeatExpired(%v, %v) = %v, хочу %v", tc.silent, tc.timeout, got, tc.want)
		}
	}
}

func TestHeartbeatTrackerBeat(t *testing.T) {
	beats := &heartbeatTracker{}
	if silent := beats.SilentFor(); silent < 0 {
		t.Errorf("молчание до первого Beat() = %v, хочу >= 0", silent)
	}
	beats.Beat()
	if silent := beats.SilentFor(); silent > time.Second {
		t.Errorf("молчание сразу после Beat() = %v, хочу < 1s", silent)
	}
}

func TestStartServerAndShutdown(t *testing.T) {
	beats := &heartbeatTracker{}
	mux, err := newUIMux(os.DirFS(filepath.Join("..", "..")), beats)
	if err != nil {
		t.Fatalf("newUIMux: %v", err)
	}
	srv, ln, err := startServer("127.0.0.1:0", mux)
	if err != nil {
		t.Fatalf("startServer: %v", err)
	}

	resp, err := http.Get("http://" + ln.Addr().String() + "/heartbeat")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("статус = %d, хочу 204", resp.StatusCode)
	}

	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// После закрытия порт освобождается.
	if _, _, err := startServer(ln.Addr().String(), mux); err != nil {
		t.Errorf("порт не освобождён после Close: %v", err)
	}
}

func TestWebFSStep19Assets(t *testing.T) {
	// Production-путь Шага 19: настоящие //go:embed all:web-файлы каркаса UI
	// (siteforge.WebFS), а не каталог на диске: index.html + styles.css +
	// app.js обязаны быть вшиты в бинарник и отдаваться маршрутизатором UI.
	mux, err := newUIMux(siteforge.WebFS, &heartbeatTracker{})
	if err != nil {
		t.Fatalf("newUIMux: %v", err)
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cases := []struct {
		path        string
		contentType string
		wantInBody  []string
	}{
		{"/", "text/html", []string{"SiteForge Go", "Живой лог", "Deploy Gate", "/app.js"}},
		{"/styles.css", "text/css", []string{"--bg", ".logs-panel", ".viewport-toggle"}},
		{"/app.js", "javascript", []string{"X-SF-Token", "/api/events", "/heartbeat"}},
	}
	for _, c := range cases {
		resp, err := http.Get(srv.URL + c.path)
		if err != nil {
			t.Fatalf("GET %s: %v", c.path, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("чтение %s: %v", c.path, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: статус = %d, хочу 200", c.path, resp.StatusCode)
			continue
		}
		if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, c.contentType) {
			t.Errorf("%s: Content-Type = %q, хочу %q", c.path, ct, c.contentType)
		}
		for _, want := range c.wantInBody {
			if !strings.Contains(string(body), want) {
				t.Errorf("%s: в ответе нет %q", c.path, want)
			}
		}
	}
}

// --- Шаг 20b: выдача previewNonce/previewOrigin под X-SF-Token ---------------

// newPreviewConfigStack собирает полный десктопный контур Шага 20b:
// PreviewServer (:0) + uiMux с /api/preview-config + APIServer (:0) поверх.
// Возвращает базовый URL API, токен и nonce превью.
func newPreviewConfigStack(t *testing.T) (base, token, nonce, origin string) {
	t.Helper()
	preview, err := server.NewPreviewServer("127.0.0.1:0", t.TempDir(), "http://127.0.0.1:8787")
	if err != nil {
		t.Fatalf("NewPreviewServer: %v", err)
	}
	if err := preview.Start(); err != nil {
		t.Fatalf("preview Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := preview.Shutdown(ctx); err != nil {
			t.Errorf("preview Shutdown: %v", err)
		}
	})

	mux, err := newUIMux(siteforge.WebFS, &heartbeatTracker{})
	if err != nil {
		t.Fatalf("newUIMux: %v", err)
	}
	origin = "http://" + preview.Addr()
	registerPreviewConfig(mux, preview, origin, "")

	api, err := server.NewAPIServer("127.0.0.1:0")
	if err != nil {
		t.Fatalf("NewAPIServer: %v", err)
	}
	if err := api.Start(mux); err != nil {
		t.Fatalf("api Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := api.Shutdown(ctx); err != nil {
			t.Errorf("api Shutdown: %v", err)
		}
	})
	return "http://" + api.Addr(), api.Token(), preview.SessionNonce(), origin
}

func TestPreviewConfigEndpoint(t *testing.T) {
	base, token, nonce, origin := newPreviewConfigStack(t)

	// Без X-SF-Token эндпоинт закрыт: nonce не утекает.
	resp, err := http.Get(base + "/api/preview-config")
	if err != nil {
		t.Fatalf("GET без токена: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("статус без токена = %d, хочу 401", resp.StatusCode)
	}
	if strings.Contains(string(body), nonce) {
		t.Error("nonce утечёт в ответ без токена")
	}

	// С токеном — 200 и точные значения сессии превью.
	req, err := http.NewRequest(http.MethodGet, base+"/api/preview-config", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("X-SF-Token", token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET с токеном: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус с токеном = %d, хочу 200: %s", resp.StatusCode, body)
	}
	var cfg struct {
		Nonce   string `json:"nonce"`
		Origin  string `json:"origin"`
		Project string `json:"project"`
	}
	if err := json.Unmarshal(body, &cfg); err != nil {
		t.Fatalf("разбор JSON: %v (%s)", err, body)
	}
	if cfg.Nonce != nonce {
		t.Errorf("nonce = %q, хочу сессионный %q", cfg.Nonce, nonce)
	}
	if cfg.Origin != origin {
		t.Errorf("origin = %q, хочу %q", cfg.Origin, origin)
	}
	// F2/UX-03: проект в конфиге легален и пуст (стенд не привязывает
	// превью к проекту) — поле присутствует, значение пустое.
	if cfg.Project != "" {
		t.Errorf("project = %q, хочу пустое (стенд без проекта)", cfg.Project)
	}

	// Точка /session не раскрывает preview-nonce (разделение каналов).
	resp, err = http.Get(base + "/session")
	if err != nil {
		t.Fatalf("GET /session: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), nonce) {
		t.Error("/session раскрывает preview-nonce")
	}
}

func TestPreviewConfigHostOriginGuards(t *testing.T) {
	base, token, _, _ := newPreviewConfigStack(t)
	url := base + "/api/preview-config"

	// Чужой Host (DNS rebinding) — 403 даже с валидным токеном.
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("X-SF-Token", token)
	req.Host = "evil.example.com"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET с чужим Host: %v", err)
	}
	// Тело вычитывается полностью: ранний Body.Close() без вычитывания
	// оставляет keep-alive соединение в полуоткрытом состоянии, и
	// APIServer.Shutdown не может закрыть его (гонка завершения стенда).
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("статус с чужим Host = %d, хочу 403", resp.StatusCode)
	}

	// Чужой Origin (cross-site) — 403.
	req, err = http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("X-SF-Token", token)
	req.Header.Set("Origin", "http://evil.example.com")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET с чужим Origin: %v", err)
	}
	io.Copy(io.Discard, resp.Body) // см. комментарий выше: вычитывание тела
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("статус с чужим Origin = %d, хочу 403", resp.StatusCode)
	}
}

// TestPreviewConfigProjectField — F2/UX-03: preview-config отдаёт project
// (проект, к которому десктопный режим привязал превью) наряду с nonce
// и origin; APIServer-контур здесь не нужен — проверяется только JSON.
func TestPreviewConfigProjectField(t *testing.T) {
	preview, err := server.NewPreviewServer("127.0.0.1:0", t.TempDir(), "http://127.0.0.1:8787")
	if err != nil {
		t.Fatalf("NewPreviewServer: %v", err)
	}
	mux, err := newUIMux(siteforge.WebFS, &heartbeatTracker{})
	if err != nil {
		t.Fatalf("newUIMux: %v", err)
	}
	registerPreviewConfig(mux, preview, "http://127.0.0.1:9999", "donor-school.ru")
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/preview-config")
	if err != nil {
		t.Fatalf("GET /api/preview-config: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус = %d, хочу 200: %s", resp.StatusCode, body)
	}
	var cfg struct {
		Nonce   string `json:"nonce"`
		Origin  string `json:"origin"`
		Project string `json:"project"`
	}
	if err := json.Unmarshal(body, &cfg); err != nil {
		t.Fatalf("разбор JSON: %v (%s)", err, body)
	}
	if cfg.Nonce != preview.SessionNonce() {
		t.Errorf("nonce = %q, хочу сессионный %q", cfg.Nonce, preview.SessionNonce())
	}
	if cfg.Origin != "http://127.0.0.1:9999" {
		t.Errorf("origin = %q, хочу %q", cfg.Origin, "http://127.0.0.1:9999")
	}
	if cfg.Project != "donor-school.ru" {
		t.Errorf("project = %q, хочу %q", cfg.Project, "donor-school.ru")
	}
}

// writeMetaUpdatedAt подменяет updated_at в project.json: тесты выбора
// проекта детерминированы без ожидания перехода секунды (сравнение
// UpdatedAt — лексикографическое, RFC3339 UTC).
func writeMetaUpdatedAt(t *testing.T, m *storage.Manager, id, ts string) {
	t.Helper()
	p := filepath.Join(m.ProjectDir(id), storage.FileProjectMeta)
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("чтение %s: %v", p, err)
	}
	var meta map[string]any
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatalf("разбор %s: %v", p, err)
	}
	meta["updated_at"] = ts
	out, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("сборка %s: %v", p, err)
	}
	if err := os.WriteFile(p, out, 0o644); err != nil {
		t.Fatalf("запись %s: %v", p, err)
	}
}

// TestSelectStartupProject — F2/UX-02: выбор проекта для проводки превью:
// пустое хранилище — пустой выбор; единственный проект — он; больший
// UpdatedAt побеждает; при равенстве UpdatedAt — тай-break по большему id.
func TestSelectStartupProject(t *testing.T) {
	// Каталог проектов ещё не создан — пустой выбор без ошибки.
	empty := storage.NewManagerAt(filepath.Join(t.TempDir(), "projects"))
	if id, err := selectStartupProject(empty); err != nil || id != "" {
		t.Fatalf("пустое хранилище: id=%q err=%v", id, err)
	}

	// Единственный проект — он и есть выбор.
	one := storage.NewManagerAt(t.TempDir())
	if _, err := one.Init("only", "Единственный", "https://only.invalid/"); err != nil {
		t.Fatalf("Init only: %v", err)
	}
	if id, err := selectStartupProject(one); err != nil || id != "only" {
		t.Fatalf("единственный проект: id=%q err=%v", id, err)
	}

	// Более свежий UpdatedAt побеждает, даже если проект лексикографически младше.
	m := storage.NewManagerAt(t.TempDir())
	if _, err := m.Init("aaa", "А", "https://aaa.invalid/"); err != nil {
		t.Fatalf("Init aaa: %v", err)
	}
	if _, err := m.Init("zzz", "З", "https://zzz.invalid/"); err != nil {
		t.Fatalf("Init zzz: %v", err)
	}
	writeMetaUpdatedAt(t, m, "aaa", "2026-01-01T00:00:00Z")
	writeMetaUpdatedAt(t, m, "zzz", "2026-02-01T00:00:00Z")
	if id, err := selectStartupProject(m); err != nil || id != "zzz" {
		t.Errorf("свежий UpdatedAt: id=%q err=%v, хочу zzz", id, err)
	}

	// Равные UpdatedAt — тай-break по большему id («zzz» > «aaa»);
	// смена лидера по UpdatedAt возвращает выбор на «aaa».
	writeMetaUpdatedAt(t, m, "zzz", "2026-01-01T00:00:00Z")
	if id, err := selectStartupProject(m); err != nil || id != "zzz" {
		t.Errorf("равные UpdatedAt: id=%q err=%v, хочу тай-break по id (zzz)", id, err)
	}
	writeMetaUpdatedAt(t, m, "aaa", "2026-03-01T00:00:00Z")
	if id, err := selectStartupProject(m); err != nil || id != "aaa" {
		t.Errorf("лидер по UpdatedAt сменился: id=%q err=%v, хочу aaa", id, err)
	}
}

// TestWebFSStep20BridgeAsset — web/js/bridge.js вшит //go:embed all:web
// (директива all: покрывает новые подкаталоги) и отдаётся маршрутизатором UI.
func TestWebFSStep20BridgeAsset(t *testing.T) {
	mux, err := newUIMux(siteforge.WebFS, &heartbeatTracker{})
	if err != nil {
		t.Fatalf("newUIMux: %v", err)
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/js/bridge.js")
	if err != nil {
		t.Fatalf("GET /js/bridge.js: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("чтение тела: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("статус = %d, хочу 200", resp.StatusCode)
	}
	for _, want := range []string{"SFPreviewBridge", "attachPreviewBridge", "SF_VIEWPORT_READY"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("в bridge.js нет %q", want)
		}
	}
}

// TestWebFSStep21InspectorAsset — web/js/inspector.js (панель правки блока,
// Шаг 21b) вшит //go:embed all:web и отдаётся маршрутизатором UI.
func TestWebFSStep21InspectorAsset(t *testing.T) {
	mux, err := newUIMux(siteforge.WebFS, &heartbeatTracker{})
	if err != nil {
		t.Fatalf("newUIMux: %v", err)
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/js/inspector.js")
	if err != nil {
		t.Fatalf("GET /js/inspector.js: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("чтение тела: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("статус = %d, хочу 200", resp.StatusCode)
	}
	for _, want := range []string{"SFInspector", "onBlockSelected", "insp-diff-before", "insp-apply-btn"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("в inspector.js нет %q", want)
		}
	}
}

// TestWebFSStep22WizardAuditAssets — web/js/school_wizard.js (мастер профиля
// школы) и web/js/audit_panel.js (панель аудита + индикатор Deploy Gate,
// Шаг 22b) вшиты //go:embed all:web и отдаются маршрутизатором UI.
func TestWebFSStep22WizardAuditAssets(t *testing.T) {
	mux, err := newUIMux(siteforge.WebFS, &heartbeatTracker{})
	if err != nil {
		t.Fatalf("newUIMux: %v", err)
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()

	for _, asset := range []struct {
		path string
		want []string
	}{
		{
			"/js/school_wizard.js",
			[]string{"SFSchoolWizard", "wiz-anon-btn", "wiz-md-input", "/jobs/anonymize"},
		},
		{
			"/js/audit_panel.js",
			[]string{"SFAuditPanel", "audit-gate", "audit-assets-filter", "/assets/replace"},
		},
	} {
		resp, err := http.Get(srv.URL + asset.path)
		if err != nil {
			t.Fatalf("GET %s: %v", asset.path, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("чтение тела %s: %v", asset.path, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: статус = %d, хочу 200", asset.path, resp.StatusCode)
		}
		for _, want := range asset.want {
			if !strings.Contains(string(body), want) {
				t.Errorf("в %s нет %q", asset.path, want)
			}
		}
	}
}

// TestWebFSStep23SplitViewAsset — web/js/split_view.js (вкладка Split-View
// «ДО / ПОСЛЕ», Шаг 23b) вшит //go:embed all:web и отдаётся маршрутизатором UI.
func TestWebFSStep23SplitViewAsset(t *testing.T) {
	mux, err := newUIMux(siteforge.WebFS, &heartbeatTracker{})
	if err != nil {
		t.Fatalf("newUIMux: %v", err)
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/js/split_view.js")
	if err != nil {
		t.Fatalf("GET /js/split_view.js: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("чтение тела: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("статус = %d, хочу 200", resp.StatusCode)
	}
	for _, want := range []string{"SFSplitView", "SF_TEST_STATE", "splitview-working-frame", "visual-diff"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("в split_view.js нет %q", want)
		}
	}
}

// TestWebFSStep24SeoSettingsAsset — web/js/seo_settings.js (вкладка «SEO и URL»:
// редактор slug/мета-тегов, детектор утечек донора и настройки слотов ИИ,
// Шаг 24b) вшит //go:embed all:web, отдаётся маршрутизатором UI и подключён
// в index.html.
func TestWebFSStep24SeoSettingsAsset(t *testing.T) {
	mux, err := newUIMux(siteforge.WebFS, &heartbeatTracker{})
	if err != nil {
		t.Fatalf("newUIMux: %v", err)
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/js/seo_settings.js")
	if err != nil {
		t.Fatalf("GET /js/seo_settings.js: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("чтение тела: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("статус = %d, хочу 200", resp.StatusCode)
	}
	for _, want := range []string{"SFSeoSettings", "seo-root", "/api/ai/settings", "donor_leaks"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("в seo_settings.js нет %q", want)
		}
	}

	// index.html обязан подключать модуль вкладки SEO/ИИ.
	indexResp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	indexBody, err := io.ReadAll(indexResp.Body)
	indexResp.Body.Close()
	if err != nil {
		t.Fatalf("чтение index.html: %v", err)
	}
	if !strings.Contains(string(indexBody), "/js/seo_settings.js") {
		t.Error("в index.html нет подключения /js/seo_settings.js")
	}
}
