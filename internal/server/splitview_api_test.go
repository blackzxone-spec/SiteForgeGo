package server

// Тесты HTTP-эндпоинтов Split-View и donor-маршрута превью (Шаг 23a).
// Zero-Mock: реальное хранилище storage.Manager в t.TempDir, реальные
// HTTP-соединения через APIServer с сессионным токеном и middleware
// Host/Origin; съёмка скриншотов — подставной локальный Screenshotter
// (детерминированные PNG, генерируемые в тесте); дефолтный rod-путь
// проверяется через 503 при отсутствующем браузере.

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"siteforge/internal/storage"
)

// --- Тестовый проект -----------------------------------------------------------

const splitViewHTML = `<!DOCTYPE html>
<html><head><title>Split</title></head>
<body><p class="sf-blk-001">Донор и копия</p></body></html>
`

// seedSplitViewProject создаёт проект с файлами в donor/ и working/.
func seedSplitViewProject(t *testing.T, m *storage.Manager, id string, withDonor bool) {
	t.Helper()
	if _, err := m.Init(id, "Тест split-view", "https://donor.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(m.ProjectDir(id), storage.DirWorking, "index.html"), []byte(splitViewHTML), 0o644); err != nil {
		t.Fatalf("write working/index.html: %v", err)
	}
	if withDonor {
		if err := os.WriteFile(filepath.Join(m.ProjectDir(id), storage.DirDonor, "index.html"), []byte(splitViewHTML), 0o644); err != nil {
			t.Fatalf("write donor/index.html: %v", err)
		}
	}
}

// splitViewShot — подставной Screenshotter: возвращает детерминированные
// PNG (50×50 белый фон; у working — чёрный прямоугольник 10×10 = 4% площади).
type splitViewShot struct {
	t     *testing.T
	calls int
}

func splitViewPNG(t *testing.T, withRect bool) []byte {
	t.Helper()
	white := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	img := image.NewNRGBA(image.Rect(0, 0, 50, 50))
	for y := 0; y < 50; y++ {
		for x := 0; x < 50; x++ {
			img.SetNRGBA(x, y, white)
		}
	}
	if withRect {
		black := color.NRGBA{A: 255}
		for y := 0; y < 10; y++ {
			for x := 0; x < 10; x++ {
				img.SetNRGBA(x, y, black)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func (s *splitViewShot) Screenshot(_ context.Context, pageURL string, _ int) ([]byte, error) {
	s.calls++
	// donor/ — чистый холст; working/ — расхождение 10×10 из 50×50 (4%).
	return splitViewPNG(s.t, !strings.Contains(pageURL, "/donor/")), nil
}

type splitViewStack struct {
	baseURL string
	token   string
	mgr     *storage.Manager
	shot    *splitViewShot
	project string
}

func startSplitViewStack(t *testing.T) *splitViewStack {
	t.Helper()
	m := storage.NewManagerAt(t.TempDir())
	const projectID = "split-proj"
	seedSplitViewProject(t, m, projectID, true)

	shot := &splitViewShot{t: t}
	mux := http.NewServeMux()
	api := NewSplitViewAPI(m)
	api.SetScreenshotter(shot)
	api.Register(mux)
	srv, err := NewAPIServer("127.0.0.1:0")
	if err != nil {
		t.Fatalf("NewAPIServer: %v", err)
	}
	if err := srv.Start(srv.Handler(mux)); err != nil {
		t.Fatalf("APIServer.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	})
	return &splitViewStack{baseURL: "http://" + srv.Addr(), token: srv.Token(), mgr: m, shot: shot, project: projectID}
}

func (s *splitViewStack) request(t *testing.T, method, path, token string, body []byte) (*http.Response, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, s.baseURL+path, rdr)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("X-SF-Token", token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("чтение ответа: %v", err)
	}
	var out map[string]any
	ct := resp.Header.Get("Content-Type")
	if len(data) > 0 && strings.Contains(ct, "application/json") {
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("разбор JSON (%d, %q): %v", resp.StatusCode, string(data), err)
		}
	}
	return resp, out
}

// --- Авторизация и 404 ----------------------------------------------------------

func TestSplitViewAuth(t *testing.T) {
	s := startSplitViewStack(t)
	// 401: без сессионного токена.
	resp, _ := s.request(t, http.MethodGet, "/api/projects/"+s.project+"/splitview", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("без токена: статус %d, ожидалось 401", resp.StatusCode)
	}
	// 401: неверный токен.
	resp, _ = s.request(t, http.MethodGet, "/api/projects/"+s.project+"/splitview", "bad-token", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("неверный токен: статус %d, ожидалось 401", resp.StatusCode)
	}
	// 403: чужой Host (DNS rebinding).
	req, _ := http.NewRequest(http.MethodGet, s.baseURL+"/api/projects/"+s.project+"/splitview", nil)
	req.Header.Set("X-SF-Token", s.token)
	req.Host = "evil.example"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("запрос с чужим Host: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("чужой Host: статус %d, ожидалось 403", resp.StatusCode)
	}
	// 403: сторонний Origin.
	req2, _ := http.NewRequest(http.MethodGet, s.baseURL+"/api/projects/"+s.project+"/splitview", nil)
	req2.Header.Set("X-SF-Token", s.token)
	req2.Header.Set("Origin", "https://evil.example")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("запрос с чужим Origin: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("чужой Origin: статус %d, ожидалось 403", resp2.StatusCode)
	}
}

func TestSplitViewNotFound(t *testing.T) {
	s := startSplitViewStack(t)
	resp, _ := s.request(t, http.MethodGet, "/api/projects/no-such-proj/splitview", s.token, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("неизвестный проект: статус %d, ожидалось 404", resp.StatusCode)
	}
	resp, _ = s.request(t, http.MethodPost, "/api/projects/no-such-proj/visual-diff", s.token, []byte("{}"))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("неизвестный проект (visual-diff): статус %d, ожидалось 404", resp.StatusCode)
	}
	// 400: идентификатор с запрещёнными символами.
	resp, _ = s.request(t, http.MethodGet, "/api/projects/a..b/splitview", s.token, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("плохой project ID: статус %d, ожидалось 400", resp.StatusCode)
	}
}

// --- GET splitview ----------------------------------------------------------------

func TestSplitViewGet(t *testing.T) {
	s := startSplitViewStack(t)
	resp, body := s.request(t, http.MethodGet, "/api/projects/"+s.project+"/splitview", s.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус %d", resp.StatusCode)
	}
	if body["project"] != s.project {
		t.Fatalf("project = %v", body["project"])
	}
	widths, ok := body["widths"].([]any)
	if !ok || len(widths) != 3 {
		t.Fatalf("widths = %v", body["widths"])
	}
	for i, want := range []float64{1440, 768, 390} {
		if widths[i] != want {
			t.Fatalf("widths[%d] = %v, ожидалось %v", i, widths[i], want)
		}
	}
	if body["donor_path"] != "/__sf-donor/" || body["working_path"] != "/" {
		t.Fatalf("пути: %v / %v", body["donor_path"], body["working_path"])
	}
	if avail, _ := body["donor_available"].(bool); !avail {
		t.Fatal("donor_available = false при непустом donor/")
	}
	// Проект с пустым donor/: donor_available = false.
	m2 := storage.NewManagerAt(t.TempDir())
	seedSplitViewProject(t, m2, "empty-donor", false)
	mux2 := http.NewServeMux()
	NewSplitViewAPI(m2).Register(mux2)
	srv2, err := NewAPIServer("127.0.0.1:0")
	if err != nil {
		t.Fatalf("NewAPIServer: %v", err)
	}
	if err := srv2.Start(srv2.Handler(mux2)); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv2.Shutdown(context.Background())
	req, _ := http.NewRequest(http.MethodGet, "http://"+srv2.Addr()+"/api/projects/empty-donor/splitview", nil)
	req.Header.Set("X-SF-Token", srv2.Token())
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("запрос: %v", err)
	}
	defer resp2.Body.Close()
	var body2 map[string]any
	json.NewDecoder(resp2.Body).Decode(&body2)
	if avail, _ := body2["donor_available"].(bool); avail {
		t.Fatal("donor_available = true при пустом donor/")
	}
}

// --- POST visual-diff -------------------------------------------------------------

func TestVisualDiffWidthsValidation(t *testing.T) {
	s := startSplitViewStack(t)
	// Недопустимая ширина.
	resp, _ := s.request(t, http.MethodPost, "/api/projects/"+s.project+"/visual-diff", s.token,
		[]byte(`{"widths":[1440,800]}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("ширина 800: статус %d, ожидалось 400", resp.StatusCode)
	}
	// Недопустимый порог.
	for _, bad := range []string{`{"max_diff_percent":0}`, `{"max_diff_percent":101}`, `{"max_diff_percent":-5}`} {
		resp, _ = s.request(t, http.MethodPost, "/api/projects/"+s.project+"/visual-diff", s.token, []byte(bad))
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: статус %d, ожидалось 400", bad, resp.StatusCode)
		}
	}
	// Невалидный JSON.
	resp, _ = s.request(t, http.MethodPost, "/api/projects/"+s.project+"/visual-diff", s.token, []byte(`{oops`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("битый JSON: статус %d, ожидалось 400", resp.StatusCode)
	}
	// Неизвестное поле — отклоняется (политика decodeJSONBody).
	resp, _ = s.request(t, http.MethodPost, "/api/projects/"+s.project+"/visual-diff", s.token, []byte(`{"extra":1}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("лишнее поле: статус %d, ожидалось 400", resp.StatusCode)
	}
}

// TestVisualDiffMissingSnapshot — регрессия 32b (прогон 32a): проект, у которого
// донорский снапшот искусственно отсутствует (donor/index.html пишется краулером
// при захвате, P1-2; захват не выполнялся или не завершён) либо нет рабочей
// копии, обязан получать понятный 409 вместо 502 ERR_FILE_NOT_FOUND,
// и съёмка не вызывается.
func TestVisualDiffMissingSnapshot(t *testing.T) {
	m := storage.NewManagerAt(t.TempDir())
	shot := &splitViewShot{t: t}
	mux := http.NewServeMux()
	api := NewSplitViewAPI(m)
	api.SetScreenshotter(shot)
	api.Register(mux)
	srv, err := NewAPIServer("127.0.0.1:0")
	if err != nil {
		t.Fatalf("NewAPIServer: %v", err)
	}
	if err := srv.Start(srv.Handler(mux)); err != nil {
		t.Fatalf("APIServer.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	})
	base := "http://" + srv.Addr()
	request := func(project, body string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, base+"/api/projects/"+project+"/visual-diff", strings.NewReader(body))
		req.Header.Set("X-SF-Token", srv.Token())
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("запрос: %v", err)
		}
		return resp
	}

	// Снапшот отсутствует: working/ есть, donor/ нет (захват не выполнялся
	// или не завершён).
	seedSplitViewProject(t, m, "crawler-proj", false)
	resp := request("crawler-proj", `{"widths":[1440]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("краулер-проект: статус %d, ожидалось 409", resp.StatusCode)
	}
	if shot.calls != 0 {
		t.Errorf("съёмка вызвана %d раз(а) при отсутствии снапшота", shot.calls)
	}

	// Проект без рабочей копии (donor/ есть).
	if _, err := m.Init("empty-proj", "Пустой", "https://donor.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(m.ProjectDir("empty-proj"), storage.DirDonor, "index.html"), []byte(splitViewHTML), 0o644); err != nil {
		t.Fatalf("write donor: %v", err)
	}
	resp = request("empty-proj", `{"widths":[1440]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("пустой проект: статус %d, ожидалось 409", resp.StatusCode)
	}
}

func TestVisualDiffNoBrowser(t *testing.T) {
	// Дефолтный rod-путь без браузера: 503. SITEFORGE_BROWSER указывает на
	// несуществующий файл — FindBrowser гарантированно ошибка.
	t.Setenv("SITEFORGE_BROWSER", filepath.Join(t.TempDir(), "no-such-browser"))
	m := storage.NewManagerAt(t.TempDir())
	seedSplitViewProject(t, m, "nb-proj", true)
	mux := http.NewServeMux()
	NewSplitViewAPI(m).Register(mux) // Screenshotter НЕ подставлен → rod
	srv, err := NewAPIServer("127.0.0.1:0")
	if err != nil {
		t.Fatalf("NewAPIServer: %v", err)
	}
	if err := srv.Start(srv.Handler(mux)); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Shutdown(context.Background())
	req, _ := http.NewRequest(http.MethodPost, "http://"+srv.Addr()+"/api/projects/nb-proj/visual-diff",
		strings.NewReader(`{"widths":[1440]}`))
	req.Header.Set("X-SF-Token", srv.Token())
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("запрос: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("статус %d, ожидалось 503", resp.StatusCode)
	}
}

func TestVisualDiffPercent(t *testing.T) {
	s := startSplitViewStack(t)
	// Подставной Screenshotter: 4% расхождения (100 из 2500 пикселей).
	resp, body := s.request(t, http.MethodPost, "/api/projects/"+s.project+"/visual-diff", s.token,
		[]byte(`{"widths":[1440,390],"max_diff_percent":15}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус %d", resp.StatusCode)
	}
	if passed, _ := body["passed"].(bool); !passed {
		t.Fatalf("passed = %v", body["passed"])
	}
	if maxPct, _ := body["max_diff_percent"].(float64); maxPct != 15 {
		t.Fatalf("max_diff_percent = %v", body["max_diff_percent"])
	}
	viewports, ok := body["viewports"].([]any)
	if !ok || len(viewports) != 2 {
		t.Fatalf("viewports = %v", body["viewports"])
	}
	for i, item := range viewports {
		v := item.(map[string]any)
		pct, _ := v["diff_percent"].(float64)
		if math.Abs(pct-4.0) > 0.05 {
			t.Fatalf("вьюпорт %d: diff_percent = %v, ожидалось ~4.0", i, pct)
		}
		if p, _ := v["passed"].(bool); !p {
			t.Fatalf("вьюпорт %d: passed = false", i)
		}
		donor := v["donor_size"].(map[string]any)
		if donor["width"].(float64) != 50 || donor["height"].(float64) != 50 {
			t.Fatalf("donor_size = %v", donor)
		}
		sections := v["sections"].([]any)
		if len(sections) != 1 {
			t.Fatalf("секции 50×50 (автополоса): %v", sections)
		}
	}
	if s.shot.calls != 4 {
		t.Fatalf("съёмок %d, ожидалось 4 (2 ширины × donor+working)", s.shot.calls)
	}
	// Строгий порог: те же 4% при max_diff_percent = 1 → passed = false.
	resp2, body2 := s.request(t, http.MethodPost, "/api/projects/"+s.project+"/visual-diff", s.token,
		[]byte(`{"max_diff_percent":1}`))
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("статус %d", resp2.StatusCode)
	}
	if passed, _ := body2["passed"].(bool); passed {
		t.Fatal("4% при пороге 1%: passed = true")
	}
	// Ширины по умолчанию: 3 вьюпорта.
	vps := body2["viewports"].([]any)
	if len(vps) != 3 {
		t.Fatalf("вьюпортов по умолчанию %d, ожидалось 3", len(vps))
	}
}

// --- Donor-маршрут превью: изоляция и path traversal ------------------------------

func TestDonorRouteIsolation(t *testing.T) {
	tmp := t.TempDir()
	working := filepath.Join(tmp, "working")
	donor := filepath.Join(tmp, "donor")
	for _, dir := range []string{working, donor} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	secretOutside := "секрет вне донора"
	if err := os.WriteFile(filepath.Join(tmp, "secret.txt"), []byte(secretOutside), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(donor, "index.html"), []byte("<html><body>донор</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(working, "index.html"), []byte(splitViewHTML), 0o644); err != nil {
		t.Fatal(err)
	}

	// Сервер БЕЗ донора: /__sf-donor/ → 404.
	pv, err := NewPreviewServer("127.0.0.1:0", working, "http://127.0.0.1:8787")
	if err != nil {
		t.Fatalf("NewPreviewServer: %v", err)
	}
	srv := httptest.NewServer(pv.Handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/__sf-donor/index.html")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("без SetDonorDir: статус %d, ожидалось 404", resp.StatusCode)
	}

	// С донором: отдача, no-store, CSP, БЕЗ инжекции.
	if err := pv.SetDonorDir(donor); err != nil {
		t.Fatalf("SetDonorDir: %v", err)
	}
	resp, err = http.Get(srv.URL + "/__sf-donor/index.html")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "донор") {
		t.Fatalf("тело = %q", string(body))
	}
	if strings.Contains(string(body), InjectorPath) {
		t.Fatal("донорская страница получила инжекцию /__sf-injector.js")
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q", cc)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); csp != "frame-ancestors http://127.0.0.1:8787" {
		t.Fatalf("CSP = %q", csp)
	}
	// Редирект без слэша (без авто-следования: фиксируем сам 301).
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err = noRedirect.Get(srv.URL + DonorPath)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently {
		t.Fatalf("редирект: статус %d, ожидалось 301", resp.StatusCode)
	}
	// Рабочая страница по-прежнему инжектируется.
	resp, err = http.Get(srv.URL + "/index.html")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), InjectorPath) {
		t.Fatal("working-страница не получила инжекцию")
	}

	// Path traversal: все варианты — без утечки содержимого вне донора.
	for _, path := range []string{
		"/__sf-donor/../secret.txt",
		"/__sf-donor/..%2Fsecret.txt",
		"/__sf-donor/%2e%2e/secret.txt",
		"/__sf-donor/../../etc/passwd",
	} {
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		// RawPath: сохранить %2F/%2e как есть (клиент не нормализует запрос).
		req.URL.Opaque = strings.TrimPrefix(path, srv.URL)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && (strings.Contains(string(body), secretOutside) ||
			strings.Contains(string(body), "root:")) {
			t.Fatalf("%s: утечка содержимого вне донора (статус %d)", path, resp.StatusCode)
		}
	}
	// POST на донор — 405 (read-only).
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/__sf-donor/index.html", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST donor: статус %d, ожидалось 405", resp.StatusCode)
	}
}
