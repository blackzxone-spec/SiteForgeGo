package server

// Тесты SEO API и API настроек ИИ-слотов (Шаг 24a). Zero-Mock: реальное
// хранилище storage.Manager в t.TempDir, реальные HTTP-соединения через
// APIServer с сессионным токеном и middleware Host/Origin, mock-LLM —
// локальный httptest-сервер (GET /v1/models — JSON, POST /v1/chat/completions
// — SSE-стрим OpenAI-совместимого контракта), конфигурация ИИ — реальный
// файл в t.TempDir.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"siteforge/internal/config"
	"siteforge/internal/storage"
)

// --- Стенд SEO API ---------------------------------------------------------------

const seoAPIIndexHTML = `<!DOCTYPE html><html><head><title>Главная</title>
<meta name="description" content="Школа на https://donor.example/about">
</head><body>
<a href="about.html#form">О нас</a>
<a href="https://donor.example/courses">Курсы донора</a>
</body></html>`

const seoAPIAboutHTML = `<!DOCTYPE html><html><head><title>О нас</title></head>
<body><a href="index.html">Домой</a></body></html>`

func seedSEOAPIProject(t *testing.T, m *storage.Manager, id string) {
	t.Helper()
	if _, err := m.Init(id, "Тест SEO API", "https://donor.example/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	umap := storage.URLMap{Pages: []storage.URLPage{
		{OriginalURL: "https://donor.example/", LocalFile: "working/index.html", SEOSlug: "index", Status: storage.URLStatusCaptured, Title: "Главная"},
		{OriginalURL: "https://donor.example/about", LocalFile: "working/about.html", SEOSlug: "about", Status: storage.URLStatusCaptured},
	}}
	err := m.Mutate(id, "build_working", func(tx *storage.Tx) error {
		if err := tx.WriteFile("working/index.html", []byte(seoAPIIndexHTML), 0o644); err != nil {
			return err
		}
		if err := tx.WriteFile("working/about.html", []byte(seoAPIAboutHTML), 0o644); err != nil {
			return err
		}
		return tx.WriteJSON(storage.FileURLMap, &umap)
	})
	if err != nil {
		t.Fatalf("Mutate(build_working): %v", err)
	}
}

type seoAPIStack struct {
	baseURL string
	token   string
	mgr     *storage.Manager
	project string
}

func startSEOAPIStack(t *testing.T) *seoAPIStack {
	t.Helper()
	m := storage.NewManagerAt(t.TempDir())
	const projectID = "seo-proj"
	seedSEOAPIProject(t, m, projectID)
	mux := http.NewServeMux()
	NewSEOAPI(m).Register(mux)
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
	return &seoAPIStack{baseURL: "http://" + srv.Addr(), token: srv.Token(), mgr: m, project: projectID}
}

func seoDoJSON(t *testing.T, method, url, token string, body any) (*http.Response, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("маршалидация запроса: %v", err)
		}
		rdr = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, url, rdr)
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
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("чтение ответа: %v", err)
	}
	var out map[string]any
	// Ответы 401/403 middleware APIServer — текст, не JSON: разбираем
	// только application/json.
	if len(data) > 0 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("разбор JSON %s %s (статус %d, тело %q): %v", method, url, resp.StatusCode, string(data), err)
		}
	}
	return resp, out
}

func TestSEOAPIGet(t *testing.T) {
	s := startSEOAPIStack(t)
	resp, body := seoDoJSON(t, http.MethodGet, s.baseURL+"/api/projects/"+s.project+"/seo", s.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /seo: статус %d, тело %v", resp.StatusCode, body)
	}
	pages, _ := body["pages"].([]any)
	if len(pages) != 2 {
		t.Fatalf("ожидалось 2 страницы, получено %d: %v", len(pages), body["pages"])
	}
	leaks, _ := body["donor_leaks"].([]any)
	if len(leaks) != 2 {
		t.Errorf("ожидалось 2 утечки донора (meta description + ссылка), получено %d: %v", len(leaks), body["donor_leaks"])
	}
	// Без токена — 401 (tokenGate APIServer).
	resp2, _ := seoDoJSON(t, http.MethodGet, s.baseURL+"/api/projects/"+s.project+"/seo", "", nil)
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Errorf("запрос без токена: статус %d, ожидался 401", resp2.StatusCode)
	}
}

func TestSEOAPIPut(t *testing.T) {
	s := startSEOAPIStack(t)
	_, get := seoDoJSON(t, http.MethodGet, s.baseURL+"/api/projects/"+s.project+"/seo", s.token, nil)
	rev := int(get["rev"].(float64))
	resp, body := seoDoJSON(t, http.MethodPut, s.baseURL+"/api/projects/"+s.project+"/seo", s.token, map[string]any{
		"base_rev": rev,
		"pages": []map[string]any{{
			"original_url": "https://donor.example/about",
			"slug":         "contacts-us",
			"title":        "Контакты нашей школы",
			"description":  "Как нас найти",
			"canonical":    "https://school.example/contacts-us",
		}},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /seo: статус %d, тело %v", resp.StatusCode, body)
	}
	if body["rev"].(float64) != float64(rev+1) {
		t.Errorf("rev: ожидался %d, получен %v", rev+1, body["rev"])
	}
	// Файл переименован, ссылки переписаны на всех страницах.
	projDir := s.mgr.ProjectDir(s.project)
	if _, err := os.Stat(filepath.Join(projDir, "working/contacts-us.html")); err != nil {
		t.Errorf("working/contacts-us.html не создан: %v", err)
	}
	indexData, err := os.ReadFile(filepath.Join(projDir, "working/index.html"))
	if err != nil {
		t.Fatalf("чтение index.html: %v", err)
	}
	if !strings.Contains(string(indexData), `href="contacts-us.html#form"`) {
		t.Errorf("ссылка не переписана: %s", indexData)
	}
}

func TestSEOAPIPutConflictAndErrors(t *testing.T) {
	s := startSEOAPIStack(t)
	_, get := seoDoJSON(t, http.MethodGet, s.baseURL+"/api/projects/"+s.project+"/seo", s.token, nil)
	rev := int(get["rev"].(float64))

	// Устаревший base_rev → 409 + current_rev.
	resp, body := seoDoJSON(t, http.MethodPut, s.baseURL+"/api/projects/"+s.project+"/seo", s.token, map[string]any{
		"base_rev": rev - 1,
		"pages":    []map[string]any{{"original_url": "https://donor.example/about", "title": "Новое"}},
	})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("устаревший base_rev: статус %d, ожидался 409", resp.StatusCode)
	}
	if body["current_rev"] == nil {
		t.Errorf("409 без current_rev: %v", body)
	}

	// Неизвестная страница → 404.
	resp2, _ := seoDoJSON(t, http.MethodPut, s.baseURL+"/api/projects/"+s.project+"/seo", s.token, map[string]any{
		"base_rev": rev,
		"pages":    []map[string]any{{"original_url": "https://donor.example/nope", "title": "Новое"}},
	})
	if resp2.StatusCode != http.StatusNotFound {
		t.Errorf("неизвестная страница: статус %d, ожидался 404", resp2.StatusCode)
	}
	// Невалидный slug → 400.
	resp3, _ := seoDoJSON(t, http.MethodPut, s.baseURL+"/api/projects/"+s.project+"/seo", s.token, map[string]any{
		"base_rev": rev,
		"pages":    []map[string]any{{"original_url": "https://donor.example/about", "slug": "../etc"}},
	})
	if resp3.StatusCode != http.StatusBadRequest {
		t.Errorf("невалидный slug: статус %d, ожидался 400", resp3.StatusCode)
	}
	// Пустой список страниц → 400.
	resp4, _ := seoDoJSON(t, http.MethodPut, s.baseURL+"/api/projects/"+s.project+"/seo", s.token, map[string]any{
		"base_rev": rev,
		"pages":    []map[string]any{},
	})
	if resp4.StatusCode != http.StatusBadRequest {
		t.Errorf("пустой список страниц: статус %d, ожидался 400", resp4.StatusCode)
	}
	// Чужой проект → 404.
	resp5, _ := seoDoJSON(t, http.MethodGet, s.baseURL+"/api/projects/no-such-project/seo", s.token, nil)
	if resp5.StatusCode != http.StatusNotFound {
		t.Errorf("чужой проект: статус %d, ожидался 404", resp5.StatusCode)
	}
}

// --- Стенд API настроек ИИ ----------------------------------------------------------

const aiTestKey = "super-secret-key-1234"

// writeAISettingsConfig пишет файл конфигурации с worker-слотом (ключ) и
// cloud_architect (mock-сервер) и возвращает путь к файлу.
func writeAISettingsConfig(t *testing.T, mockURL string) string {
	t.Helper()
	cfg := config.Default()
	worker := cfg.Providers[config.DefaultWorkerSlot]
	worker.APIKey = aiTestKey
	cfg.Providers[config.DefaultWorkerSlot] = worker
	cfg.Providers[config.DefaultArchitectSlot] = config.Provider{
		Type: config.DefaultProviderType, BaseURL: mockURL + "/v1",
		APIKey: "test-key", ModelID: "test-model", TimeoutSec: 5,
	}
	path := filepath.Join(t.TempDir(), "config.json")
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatalf("маршалидация конфигурации: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("запись конфигурации: %v", err)
	}
	return path
}

type aiStack struct {
	baseURL string
	token   string
	cfgPath string
}

func startAIStack(t *testing.T, cfgPath string) *aiStack {
	t.Helper()
	mux := http.NewServeMux()
	NewAISettingsAPI(cfgPath).Register(mux)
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
	return &aiStack{baseURL: "http://" + srv.Addr(), token: srv.Token(), cfgPath: cfgPath}
}

// aiMockServer — mock OpenAI-совместимого сервера: GET /v1/models и
// POST /v1/chat/completions (SSE-стрим с usage).
func aiMockServer(t *testing.T) *httptest.Server {
	t.Helper()
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[{"id":"test-model"},{"id":"other-model"}]}`))
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			chunk, _ := json.Marshal(map[string]any{
				"id": "1", "object": "chat.completion.chunk", "created": 1700000000, "model": "test-model",
				"choices": []any{map[string]any{
					"index": 0, "delta": map[string]any{"role": "assistant", "content": "pong"}, "finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
			})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(mock.Close)
	return mock
}

func TestAISettingsGetMasksKey(t *testing.T) {
	mock := aiMockServer(t)
	s := startAIStack(t, writeAISettingsConfig(t, mock.URL))
	resp, body := seoDoJSON(t, http.MethodGet, s.baseURL+"/api/ai/settings", s.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/ai/settings: статус %d", resp.StatusCode)
	}
	raw, _ := json.Marshal(body)
	if strings.Contains(string(raw), aiTestKey) {
		t.Errorf("сырой api_key просочился в ответ GET: %s", raw)
	}
	slots, _ := body["slots"].([]any)
	var foundWorker, foundArchitect bool
	for _, item := range slots {
		slot := item.(map[string]any)
		switch slot["name"] {
		case config.DefaultWorkerSlot:
			foundWorker = true
			if slot["api_key_set"] != true || slot["api_key_masked"] != "••••1234" {
				t.Errorf("worker-слот: маска/признак неверны: %v", slot)
			}
		case config.DefaultArchitectSlot:
			foundArchitect = true
			if slot["api_key_masked"] != "••••-key" {
				t.Errorf("architect-слот: маска неверна: %v", slot)
			}
		}
	}
	if !foundWorker || !foundArchitect {
		t.Errorf("в ответе нет обоих слотов: %v", slots)
	}
}

func TestAISettingsPutValidation(t *testing.T) {
	mock := aiMockServer(t)
	cfgPath := writeAISettingsConfig(t, mock.URL)
	s := startAIStack(t, cfgPath)

	// Отправка маски в PUT отклоняется (иначе ключ затёрся бы маской).
	resp, _ := seoDoJSON(t, http.MethodPut, s.baseURL+"/api/ai/settings", s.token, map[string]any{
		"slots": []map[string]any{{"name": config.DefaultWorkerSlot, "api_key": "••••1234"}},
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("PUT с маскированным ключом: статус %d, ожидался 400", resp.StatusCode)
	}
	// Несуществующий слот → 400.
	resp2, _ := seoDoJSON(t, http.MethodPut, s.baseURL+"/api/ai/settings", s.token, map[string]any{
		"slots": []map[string]any{{"name": "no-such-slot", "base_url": "http://127.0.0.1:9999/v1"}},
	})
	if resp2.StatusCode != http.StatusBadRequest {
		t.Errorf("PUT неизвестного слота: статус %d, ожидался 400", resp2.StatusCode)
	}
	// Неблокирующая ошибка валидации конфигурации (плохой base_url) → 400.
	resp3, _ := seoDoJSON(t, http.MethodPut, s.baseURL+"/api/ai/settings", s.token, map[string]any{
		"slots": []map[string]any{{"name": config.DefaultArchitectSlot, "base_url": "not-a-url"}},
	})
	if resp3.StatusCode != http.StatusBadRequest {
		t.Errorf("PUT некорректного base_url: статус %d, ожидался 400", resp3.StatusCode)
	}
	// Успешная запись нового ключа: файл обновлён, GET по-прежнему маскирует.
	newKey := "brand-new-key-9876"
	resp4, body4 := seoDoJSON(t, http.MethodPut, s.baseURL+"/api/ai/settings", s.token, map[string]any{
		"slots": []map[string]any{{"name": config.DefaultWorkerSlot, "api_key": newKey}},
	})
	if resp4.StatusCode != http.StatusOK {
		t.Fatalf("PUT нового ключа: статус %d, тело %v", resp4.StatusCode, body4)
	}
	raw4, _ := json.Marshal(body4)
	if strings.Contains(string(raw4), newKey) {
		t.Errorf("новый сырой ключ просочился в ответ PUT: %s", raw4)
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("чтение конфигурации: %v", err)
	}
	if !strings.Contains(string(data), newKey) {
		t.Errorf("новый ключ не сохранён в файле конфигурации")
	}
	if strings.Contains(string(data), aiTestKey) {
		t.Errorf("старый ключ остался в файле после замены")
	}
	// Без токена — 401.
	resp5, _ := seoDoJSON(t, http.MethodGet, s.baseURL+"/api/ai/settings", "", nil)
	if resp5.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET без токена: статус %d, ожидался 401", resp5.StatusCode)
	}
}

func TestAIModelsAndTest(t *testing.T) {
	mock := aiMockServer(t)
	s := startAIStack(t, writeAISettingsConfig(t, mock.URL))

	// Список моделей по сохранённому слоту.
	resp, body := seoDoJSON(t, http.MethodPost, s.baseURL+"/api/ai/models", s.token, map[string]any{
		"slot": config.DefaultArchitectSlot,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/ai/models: статус %d, тело %v", resp.StatusCode, body)
	}
	models, _ := body["models"].([]any)
	if len(models) != 2 {
		t.Errorf("ожидалось 2 модели, получено %v", body["models"])
	}
	raw, _ := json.Marshal(body)
	if strings.Contains(string(raw), "test-key") {
		t.Errorf("api_key просочился в ответ models: %s", raw)
	}

	// Проверка соединения: SSE-стрим с usage → счётчик токенов.
	resp2, body2 := seoDoJSON(t, http.MethodPost, s.baseURL+"/api/ai/test", s.token, map[string]any{
		"slot": config.DefaultArchitectSlot,
	})
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/ai/test: статус %d, тело %v", resp2.StatusCode, body2)
	}
	if body2["ok"] != true || body2["status"] != "ok" {
		t.Errorf("статус проверки: %v", body2)
	}
	if body2["models_count"].(float64) != 2 {
		t.Errorf("models_count: %v", body2["models_count"])
	}
	usage, _ := body2["usage"].(map[string]any)
	if usage == nil || usage["total_tokens"].(float64) != 15 || usage["prompt_tokens"].(float64) != 10 {
		t.Errorf("счётчик токенов: %v", body2["usage"])
	}
	raw2, _ := json.Marshal(body2)
	if strings.Contains(string(raw2), "test-key") {
		t.Errorf("api_key просочился в ответ test: %s", raw2)
	}

	// Ad-hoc проверка без сохранения: base_url из запроса (mock).
	resp3, body3 := seoDoJSON(t, http.MethodPost, s.baseURL+"/api/ai/models", s.token, map[string]any{
		"base_url": mock.URL + "/v1",
	})
	if resp3.StatusCode != http.StatusOK {
		t.Errorf("ad-hoc models: статус %d, тело %v", resp3.StatusCode, body3)
	}
}

func TestAIModelsSSRFProtection(t *testing.T) {
	mock := aiMockServer(t)
	s := startAIStack(t, writeAISettingsConfig(t, mock.URL))
	for _, base := range []string{"http://169.254.169.254/v1", "http://10.0.0.1/v1", "http://192.168.1.1/v1"} {
		resp, body := seoDoJSON(t, http.MethodPost, s.baseURL+"/api/ai/models", s.token, map[string]any{
			"base_url": base,
		})
		if resp.StatusCode != http.StatusBadGateway {
			t.Errorf("base_url %s: статус %d, ожидался 502 (SSRF-блок)", base, resp.StatusCode)
			continue
		}
		errMsg, _ := body["error"].(string)
		if !strings.Contains(errMsg, "ssrf") {
			t.Errorf("base_url %s: ошибка без признака SSRF-блока: %v", base, body["error"])
		}
	}
	// Некорректная схема отклоняется до сети (400).
	resp2, _ := seoDoJSON(t, http.MethodPost, s.baseURL+"/api/ai/models", s.token, map[string]any{
		"base_url": "ftp://example.invalid/v1",
	})
	if resp2.StatusCode != http.StatusBadRequest {
		t.Errorf("ftp base_url: статус %d, ожидался 400", resp2.StatusCode)
	}
}

// TestAITestSSRFOnCompletions: SSRF-защита распространяется и на пробный
// completions — редирект mock-сервера на заблокированный link-local адрес
// обрывается SSRFChecker'ом (внешний клиент передаётся в
// ai.NewClientWithHTTPClient), ответ — 502 с признаком SSRF-блока.
func TestAITestSSRFOnCompletions(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
		case "/v1/chat/completions":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(mock.Close)
	s := startAIStack(t, writeAISettingsConfig(t, mock.URL))
	resp, body := seoDoJSON(t, http.MethodPost, s.baseURL+"/api/ai/test", s.token, map[string]any{
		"slot": config.DefaultArchitectSlot,
	})
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("test с SSRF-редиректом: статус %d, ожидался 502, тело %v", resp.StatusCode, body)
	}
	errMsg, _ := body["error"].(string)
	if !strings.Contains(errMsg, "ssrf") {
		t.Errorf("ошибка без признака SSRF-блока: %v", body["error"])
	}
}
