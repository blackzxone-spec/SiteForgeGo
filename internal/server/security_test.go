package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// SSRF: фильтр адресов
// ---------------------------------------------------------------------------

func TestCheckIPBlocksPrivateAndServiceRanges(t *testing.T) {
	c := NewSSRFChecker()
	blocked := []string{
		// loopback
		"127.0.0.1", "127.8.8.8", "::1",
		// private (RFC 1918 + ULA)
		"10.0.0.1", "172.16.0.1", "192.168.1.1", "fc00::1", "fd12:3456:789a::1",
		// link-local (cloud metadata)
		"169.254.169.254", "fe80::1",
		// multicast
		"224.0.0.1", "ff02::1",
		// unspecified и broadcast
		"0.0.0.0", "::", "255.255.255.255",
		// RFC 6598 shared space (Aliyun metadata 100.100.100.200)
		"100.64.0.1", "100.100.100.200",
	}
	for _, addr := range blocked {
		ip := net.ParseIP(addr)
		if ip == nil {
			t.Fatalf("тестовый адрес %q не распознан", addr)
		}
		if err := c.CheckIP(ip); err == nil {
			t.Errorf("%s: адрес обязан блокироваться", addr)
		}
	}
}

func TestCheckIPAllowsPublic(t *testing.T) {
	c := NewSSRFChecker()
	public := []string{"8.8.8.8", "1.1.1.1", "93.184.216.34", "2606:4700::1111"}
	for _, addr := range public {
		if err := c.CheckIP(net.ParseIP(addr)); err != nil {
			t.Errorf("%s: публичный адрес обязан разрешаться: %v", addr, err)
		}
	}
}

func TestCheckIPIPv4MappedBlocked(t *testing.T) {
	c := NewSSRFChecker()
	// ::ffff:127.0.0.1 — обёртка loopback в IPv6-вид: фильтрация не должна
	// обходиться через IPv4-mapped адреса.
	if err := c.CheckIP(net.ParseIP("::ffff:127.0.0.1")); err == nil {
		t.Error("IPv4-mapped loopback обязан блокироваться")
	}
}

func TestCheckIPAllowlist(t *testing.T) {
	c := NewSSRFChecker()
	if err := c.Allow("127.0.0.1/32"); err != nil {
		t.Fatalf("Allow: %v", err)
	}
	if err := c.CheckIP(net.ParseIP("127.0.0.1")); err != nil {
		t.Errorf("явно разрешённый адрес обязан проходить: %v", err)
	}
	if err := c.CheckIP(net.ParseIP("127.0.0.2")); err == nil {
		t.Error("allowlist не должен расширяться за пределы CIDR")
	}
	if err := c.Allow("not-a-cidr"); err == nil {
		t.Error("некорректный CIDR обязан отклоняться")
	}
}

// ---------------------------------------------------------------------------
// SSRF: реальные соединения через Transport
// ---------------------------------------------------------------------------

func TestTransportBlocksLoopbackDial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("запрос к loopback не должен достигать обработчика")
	}))
	defer srv.Close()

	client := NewSSRFChecker().Client(5 * time.Second)
	resp, err := client.Get(srv.URL + "/")
	if err == nil {
		resp.Body.Close()
		t.Fatal("SSRF-клиент обязан блокировать loopback-адрес")
	}
	if !strings.Contains(err.Error(), "ssrf") {
		t.Errorf("ошибка обязана указывать на SSRF-фильтр: %v", err)
	}
}

func TestTransportBlocksIPv6Loopback(t *testing.T) {
	// ::1 без слушателя: Control блокирует адрес ДО создания сокета,
	// поэтому ошибка — SSRF, а не «connection refused».
	client := NewSSRFChecker().Client(5 * time.Second)
	resp, err := client.Get("http://[::1]:9/")
	if err == nil {
		resp.Body.Close()
		t.Fatal("SSRF-клиент обязан блокировать IPv6 loopback")
	}
	if !strings.Contains(err.Error(), "loopback") {
		t.Errorf("ошибка обязана указывать на loopback-блокировку: %v", err)
	}
}

func TestTransportAllowlistPermitsFixture(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("fixture-ok"))
	}))
	defer srv.Close()

	checker := NewSSRFChecker()
	if err := checker.Allow("127.0.0.1/32"); err != nil {
		t.Fatalf("Allow: %v", err)
	}
	client := checker.Client(5 * time.Second)
	resp, err := client.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("запрос к разрешённой фикстуре: %v", err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 32)
	n, err := resp.Body.Read(buf)
	if err != nil && n == 0 {
		t.Fatalf("чтение тела: %v", err)
	}
	if string(buf[:n]) != "fixture-ok" {
		t.Errorf("тело = %q, хочу fixture-ok", buf[:n])
	}
}

func TestRedirectToCloudMetadataBlocked(t *testing.T) {
	// Сценарий атаки: «публичная» страница ведёт редирект на cloud metadata.
	// Второй хоп обязан быть заблокирован фильтром ДО соединения
	// (на любой машине — даже в облаке — запрос к метаданным не уходит).
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer srv.Close()

	checker := NewSSRFChecker()
	if err := checker.Allow("127.0.0.1/32"); err != nil {
		t.Fatalf("Allow: %v", err)
	}
	client := checker.Client(5 * time.Second)
	resp, err := client.Get(srv.URL + "/")
	if err == nil {
		resp.Body.Close()
		t.Fatal("редирект на cloud metadata обязан блокироваться")
	}
	if hits != 1 {
		t.Errorf("источник редиректа вызван %d раз, хочу 1", hits)
	}
	if !strings.Contains(err.Error(), "ssrf") {
		t.Errorf("ошибка обязана указывать на SSRF-фильтр: %v", err)
	}
}

func TestRedirectToPrivateBlocked(t *testing.T) {
	// Редирект на приватный адрес: блокировка на Control второго хопа.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://10.0.0.1:9/internal", http.StatusFound)
	}))
	defer srv.Close()

	checker := NewSSRFChecker()
	if err := checker.Allow("127.0.0.1/32"); err != nil {
		t.Fatalf("Allow: %v", err)
	}
	client := checker.Client(5 * time.Second)
	resp, err := client.Get(srv.URL + "/")
	if err == nil {
		resp.Body.Close()
		t.Fatal("редирект на приватный адрес обязан блокироваться")
	}
	if !strings.Contains(err.Error(), "ssrf") {
		t.Errorf("ошибка обязана указывать на SSRF-фильтр: %v", err)
	}
}

// ---------------------------------------------------------------------------
// API-сервер: токен, Host, Origin
// ---------------------------------------------------------------------------

func newTestAPIServer(t *testing.T, app http.Handler) *APIServer {
	t.Helper()
	api, err := NewAPIServer("127.0.0.1:0")
	if err != nil {
		t.Fatalf("NewAPIServer: %v", err)
	}
	if err := api.Start(app); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		// См. комментарий в TestPreviewServesWorkingDir: idle-соединения клиента
		// закрываются до Shutdown (Issue 22682: grace StateNew до 5с > дедлайна).
		if tr, ok := http.DefaultTransport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := api.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	return api
}

func requestWithToken(t *testing.T, url, token, hostOverride string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("X-SF-Token", token)
	}
	if hostOverride != "" {
		req.Host = hostOverride
	}
	return http.DefaultClient.Do(req)
}

func TestAPIServerTokenGate(t *testing.T) {
	app := http.NewServeMux()
	app.HandleFunc("/api/data", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("secret-data"))
	})
	api := newTestAPIServer(t, app)
	base := "http://" + api.Addr()

	// Без токена — 401.
	resp, err := requestWithToken(t, base+"/api/data", "", "")
	if err != nil {
		t.Fatalf("запрос: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("статус без токена = %d, хочу 401", resp.StatusCode)
	}

	// Неверный токен — 401.
	resp, err = requestWithToken(t, base+"/api/data", "wrong-token", "")
	if err != nil {
		t.Fatalf("запрос: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("статус с неверным токеном = %d, хочу 401", resp.StatusCode)
	}

	// Верный токен — 200.
	resp, err = requestWithToken(t, base+"/api/data", api.Token(), "")
	if err != nil {
		t.Fatalf("запрос: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("статус с верным токеном = %d, хочу 200", resp.StatusCode)
	}

	// /api/ping: с токеном — pong, без — 401.
	resp, err = requestWithToken(t, base+"/api/ping", api.Token(), "")
	if err != nil {
		t.Fatalf("запрос: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/api/ping статус = %d, хочу 200", resp.StatusCode)
	}
	resp, err = requestWithToken(t, base+"/api/ping", "", "")
	if err != nil {
		t.Fatalf("запрос: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("/api/ping без токена = %d, хочу 401", resp.StatusCode)
	}
}

func TestAPIServerSessionEndpoint(t *testing.T) {
	api := newTestAPIServer(t, http.NewServeMux())

	resp, err := http.Get("http://" + api.Addr() + "/session")
	if err != nil {
		t.Fatalf("GET /session: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус /session = %d, хочу 200", resp.StatusCode)
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("разбор /session: %v", err)
	}
	if body.Token != api.Token() {
		t.Error("токен из /session не совпадает с токеном сервера")
	}
	if len(body.Token) < 32 {
		t.Errorf("длина токена = %d, ожидаются криптографически стойкие 32+ символа", len(body.Token))
	}
}

func TestAPIServerHostCheck(t *testing.T) {
	api := newTestAPIServer(t, http.NewServeMux())
	base := "http://" + api.Addr()

	// Чужой Host (сценарий DNS rebinding: домен атакующего резолвится
	// в 127.0.0.1) — 403 даже с верным токеном.
	resp, err := requestWithToken(t, base+"/api/ping", api.Token(), "evil.example.com")
	if err != nil {
		t.Fatalf("запрос: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("статус с чужим Host = %d, хочу 403", resp.StatusCode)
	}
}

func TestAPIServerOriginCheck(t *testing.T) {
	api := newTestAPIServer(t, http.NewServeMux())
	base := "http://" + api.Addr()

	cases := []struct {
		name   string
		origin string
		want   int
	}{
		{"чужой Origin", "http://evil.example.com", http.StatusForbidden},
		{"Origin null (sandboxed iframe)", "null", http.StatusForbidden},
		{"верный Origin", "http://" + api.Addr(), http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, base+"/api/ping", nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.Header.Set("X-SF-Token", api.Token())
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("запрос: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Errorf("Origin=%q: статус = %d, хочу %d", tc.origin, resp.StatusCode, tc.want)
			}
		})
	}

	// Запрос без Origin (same-origin GET из браузера) — разрешён.
	resp, err := requestWithToken(t, base+"/api/ping", api.Token(), "")
	if err != nil {
		t.Fatalf("запрос: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("запрос без Origin = %d, хочу 200", resp.StatusCode)
	}
}

func TestAPIServerSessionOriginProtected(t *testing.T) {
	api := newTestAPIServer(t, http.NewServeMux())

	req, err := http.NewRequest(http.MethodGet, "http://"+api.Addr()+"/session", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Origin", "http://evil.example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("запрос: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("/session с чужим Origin = %d, хочу 403", resp.StatusCode)
	}
}

func TestNewAPIServerTokensAreUnique(t *testing.T) {
	a, err := NewAPIServer("127.0.0.1:0")
	if err != nil {
		t.Fatalf("NewAPIServer: %v", err)
	}
	b, err := NewAPIServer("127.0.0.1:0")
	if err != nil {
		t.Fatalf("NewAPIServer: %v", err)
	}
	if a.Token() == b.Token() {
		t.Error("сессионные токены двух серверов совпали — генерация не криптографическая")
	}
}

// ---------------------------------------------------------------------------
// Preview-сервер: статика working/, CSP, path traversal
// ---------------------------------------------------------------------------

func TestPreviewServesWorkingDir(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "working")
	if err := os.MkdirAll(filepath.Join(root, "assets"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("<html>preview</html>"), 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "assets", "app.css"), []byte("body{}"), 0o644); err != nil {
		t.Fatalf("write css: %v", err)
	}
	// Файл ВНЕ working/ — недостижим из превью.
	outside := filepath.Join(base, "outside.txt")
	if err := os.WriteFile(outside, []byte("SECRET-CONTENT"), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}

	ps, err := NewPreviewServer("127.0.0.1:0", root, "http://127.0.0.1:8787")
	if err != nil {
		t.Fatalf("NewPreviewServer: %v", err)
	}
	if err := ps.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		// Транспорт http.Get оставляет в пуле idle-соединения (включая заранее
		// выбранное под следующий запрос); Shutdown stdlib до 5 секунд считает
		// такие соединения StateNew активным (Issue 22682), что больше тестового
		// дедлайна. Закрываем idle-соединения клиента перед остановкой сервера.
		if tr, ok := http.DefaultTransport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := ps.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	baseURL := "http://" + ps.Addr()

	// Корневой файл.
	resp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body := make([]byte, 256)
	n, _ := resp.Body.Read(body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body[:n]), "preview") {
		t.Errorf("GET / = %d %q", resp.StatusCode, body[:n])
	}

	// CSP-заголовок frame-ancestors.
	if csp := resp.Header.Get("Content-Security-Policy"); csp != "frame-ancestors http://127.0.0.1:8787" {
		t.Errorf("CSP = %q", csp)
	}

	// Вложенный статический файл.
	resp, err = http.Get(baseURL + "/assets/app.css")
	if err != nil {
		t.Fatalf("GET /assets/app.css: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("статус CSS = %d, хочу 200", resp.StatusCode)
	}

	// Path traversal: файлы вне working/ недоступны.
	for _, path := range []string{"/../outside.txt", "/..%2Foutside.txt", "/../../outside.txt"} {
		resp, err := http.Get(baseURL + path)
		if err != nil {
			// Ошибка транспорта тоже безопасна, если сервер отклонил путь.
			continue
		}
		buf := make([]byte, 256)
		n, _ := resp.Body.Read(buf)
		resp.Body.Close()
		if strings.Contains(string(buf[:n]), "SECRET-CONTENT") {
			t.Errorf("путь %q отдал файл вне working/", path)
		}
		if resp.StatusCode == http.StatusOK && path != "/" {
			// 200 допустим только для законных путей; traversal-пути — нет.
			t.Errorf("traversal-путь %q вернул 200", path)
		}
	}
}

func TestNewPreviewServerRejectsBadInput(t *testing.T) {
	if _, err := NewPreviewServer("127.0.0.1:0", filepath.Join(t.TempDir(), "no-such"), "http://x"); err == nil {
		t.Error("отсутствующий каталог превью обязан отклоняться")
	}
	file := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("подготовка: %v", err)
	}
	if _, err := NewPreviewServer("127.0.0.1:0", file, "http://x"); err == nil {
		t.Error("файл вместо каталога обязан отклоняться")
	}
	dir := t.TempDir()
	if _, err := NewPreviewServer("127.0.0.1:0", dir, ""); err == nil {
		t.Error("пустой apiOrigin обязан отклоняться (CSP frame-ancestors)")
	}
}
