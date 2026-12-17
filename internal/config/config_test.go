package config

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// workerSlotConfig возвращает базовую конфигурацию с изменённым слотом
// local_default (в Go нельзя присваивать поле структуры внутри map напрямую).
func workerSlotConfig(mutate func(*Provider)) *Config {
	cfg := Default()
	slot := cfg.Providers[DefaultWorkerSlot]
	mutate(&slot)
	cfg.Providers[DefaultWorkerSlot] = slot
	return cfg
}

// statusFor возвращает статус указанного слота из среза статусов автодетекта.
func statusFor(t *testing.T, statuses []DetectStatus, provider string) DetectStatus {
	t.Helper()
	for _, s := range statuses {
		if s.Provider == provider {
			return s
		}
	}
	t.Fatalf("отсутствует статус для слота %q", provider)
	return DetectStatus{}
}

// modelsServer — httptest-сервер, имитирующий OpenAI-совместимый /v1/models.
func modelsServer(t *testing.T, ids []string, statusCode int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusCode)
		data := make([]map[string]string, 0, len(ids))
		for _, id := range ids {
			data = append(data, map[string]string{"id": id})
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"data": data,
		}); err != nil {
			t.Errorf("запись ответа тестового сервера: %v", err)
		}
	}))
}

func TestDefaultIsValid(t *testing.T) {
	cfg := Default()

	if cfg.UIAddr != "127.0.0.1:8787" {
		t.Errorf("ui_addr = %q, хочу 127.0.0.1:8787", cfg.UIAddr)
	}
	if cfg.PreviewAddr != "127.0.0.1:8788" {
		t.Errorf("preview_addr = %q, хочу 127.0.0.1:8788", cfg.PreviewAddr)
	}
	if cfg.BrowserPath != "" {
		t.Errorf("browser_path по умолчанию обязан быть пустым, получил %q", cfg.BrowserPath)
	}
	if cfg.ExtraFlags == nil || len(cfg.ExtraFlags) != 0 {
		t.Errorf("extra_flags по умолчанию — пустой слайс, получил %#v", cfg.ExtraFlags)
	}

	worker, ok := cfg.Providers[DefaultWorkerSlot]
	if !ok {
		t.Fatalf("в базовой конфигурации нет слота %q", DefaultWorkerSlot)
	}
	if worker.BaseURL != "http://127.0.0.1:8080/v1" {
		t.Errorf("base_url worker = %q, хочу http://127.0.0.1:8080/v1", worker.BaseURL)
	}
	if worker.ModelID != "" {
		t.Errorf("model_id обязан заполняться автодетектом, а не хардкодиться, получил %q", worker.ModelID)
	}
	if cfg.Roles.Worker != DefaultWorkerSlot || cfg.Roles.Architect != DefaultArchitectSlot {
		t.Errorf("roles = %+v, хочу worker/architect по умолчанию", cfg.Roles)
	}

	if err := cfg.Validate(); err != nil {
		t.Fatalf("Default() обязан быть валидным: %v", err)
	}
}

func TestResolvePathPriority(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(EnvConfig, "")

	got, err := ResolvePath("")
	want := filepath.Join(home, ".config", "siteforge", "config.json")
	if err != nil {
		t.Fatalf("ResolvePath: %v", err)
	}
	if got != want {
		t.Errorf("путь по умолчанию = %q, хочу %q", got, want)
	}

	t.Setenv(EnvConfig, "/tmp/env-config.json")
	got, err = ResolvePath("")
	if err != nil {
		t.Fatalf("ResolvePath(env): %v", err)
	}
	if got != "/tmp/env-config.json" {
		t.Errorf("$%s не переопределил путь: %q", EnvConfig, got)
	}

	got, err = ResolvePath("/tmp/cli-config.json")
	if err != nil {
		t.Fatalf("ResolvePath(cli): %v", err)
	}
	if got != "/tmp/cli-config.json" {
		t.Errorf("CLI-путь обязан иметь высший приоритет: %q", got)
	}
}

func TestResolvePathHomeError(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv(EnvConfig, "")
	if _, err := ResolvePath(""); err == nil {
		t.Fatal("ожидалась ошибка при недоступном домашнем каталоге")
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "config.json")

	cfg := Default()
	cfg.BrowserPath = "/usr/bin/chromium"
	cfg.ExtraFlags = []string{"--test-flag"}
	workerSlot := cfg.Providers[DefaultWorkerSlot]
	workerSlot.ModelID = "qwen4-35b-a3b"
	workerSlot.ReasoningEffort = "medium"
	cfg.Providers[DefaultWorkerSlot] = workerSlot

	if err := cfg.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("права файла = %o, хочу 600 (файл содержит api_key)", perm)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(loaded, cfg) {
		t.Errorf("конфигурация после round-trip отличается:\n получено %+v\n хочу     %+v", loaded, cfg)
	}
}

func TestSaveLoadDefaultPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(EnvConfig, "")

	cfg := Default()
	if err := cfg.Save(""); err != nil {
		t.Fatalf("Save(\"\"): %v", err)
	}
	defaultPath := filepath.Join(home, ".config", "siteforge", "config.json")
	if _, err := os.Stat(defaultPath); err != nil {
		t.Fatalf("файл по умолчанию не создан: %v", err)
	}

	loaded, err := Load("")
	if err != nil {
		t.Fatalf("Load(\"\"): %v", err)
	}
	if loaded.UIAddr != DefaultUIAddr || loaded.PreviewAddr != DefaultPreviewAddr {
		t.Errorf("адреса после round-trip: %q / %q", loaded.UIAddr, loaded.PreviewAddr)
	}
}

func TestLoadMissingFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(EnvConfig, "")

	// Путь по умолчанию отсутствует — базовая конфигурация без ошибки.
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("отсутствие конфигурации по умолчанию не должно быть ошибкой: %v", err)
	}
	if cfg.UIAddr != DefaultUIAddr {
		t.Errorf("ui_addr = %q, хочу дефолт", cfg.UIAddr)
	}

	// Явно указанный отсутствующий путь — ошибка.
	if _, err := Load(filepath.Join(home, "missing.json")); err == nil {
		t.Fatal("явно указанный отсутствующий файл обязан возвращать ошибку")
	}

	// $SITEFORGE_CONFIG указан, но файл отсутствует — ошибка.
	t.Setenv(EnvConfig, filepath.Join(home, "env-missing.json"))
	if _, err := Load(""); err == nil {
		t.Fatal("отсутствующий файл из $SITEFORGE_CONFIG обязан возвращать ошибку")
	}
}

func TestLoadAppliesDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	minimal := `{
	  "ui_addr": "127.0.0.1:9000",
	  "providers": {
	    "local_default": {"base_url": "http://127.0.0.1:8080/v1", "timeout_sec": 30},
	    "cloud_architect": {"type": "openai_compatible", "base_url": "https://api.example.com/v1"}
	  },
	  "roles": {"worker": "local_default", "architect": "cloud_architect"}
	}`
	if err := os.WriteFile(path, []byte(minimal), 0o600); err != nil {
		t.Fatalf("запись минимального конфига: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.PreviewAddr != DefaultPreviewAddr {
		t.Errorf("preview_addr не заполнен дефолтом: %q", cfg.PreviewAddr)
	}
	if got := cfg.Providers["local_default"].Type; got != DefaultProviderType {
		t.Errorf("type провайдера не заполнен дефолтом: %q", got)
	}
	if cfg.ExtraFlags == nil {
		t.Error("extra_flags обязан быть непустым слайсом после дефолтов")
	}
}

func TestValidateRejectsPort8080(t *testing.T) {
	cfg := Default()
	cfg.UIAddr = "127.0.0.1:8080"
	if err := cfg.Validate(); err == nil {
		t.Fatal("бинд UI на порт 8080 обязан отклоняться (занят локальным LLM)")
	}

	cfg2 := Default()
	cfg2.PreviewAddr = "127.0.0.1:8080"
	if err := cfg2.Validate(); err == nil {
		t.Fatal("бинд Preview на порт 8080 обязан отклоняться")
	}
}

func TestValidateRejectsSameAddr(t *testing.T) {
	cfg := Default()
	cfg.PreviewAddr = cfg.UIAddr
	if err := cfg.Validate(); err == nil {
		t.Fatal("ui_addr == preview_addr обязан отклоняться (изоляция Origins)")
	}
}

func TestValidateRejectsBadBaseURL(t *testing.T) {
	cfg := workerSlotConfig(func(p *Provider) { p.BaseURL = "ftp://127.0.0.1:8080/v1" })
	if err := cfg.Validate(); err == nil {
		t.Fatal("base_url со схемой кроме http/https обязан отклоняться")
	}
}

func TestValidateRejectsUnknownRoleSlot(t *testing.T) {
	cfg := Default()
	cfg.Roles.Worker = "nonexistent"
	if err := cfg.Validate(); err == nil {
		t.Fatal("роль на отсутствующий слот обязана отклоняться")
	}
}

func TestAutoDetectFillsModelID(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{{"id": "qwen4-35b-a3b"}, {"id": "other-model"}},
		}); err != nil {
			t.Errorf("запись ответа: %v", err)
		}
	}))
	defer srv.Close()

	cfg := workerSlotConfig(func(p *Provider) { p.BaseURL = srv.URL + "/v1" })
	// cloud_architect остаётся с пустым base_url — слот не настроен.

	statuses := AutoDetectProviders(context.Background(), cfg)
	if len(statuses) != 2 {
		t.Fatalf("ожидалось 2 статуса, получено %d", len(statuses))
	}

	worker := statusFor(t, statuses, DefaultWorkerSlot)
	if !worker.Reachable {
		t.Error("local_default: ожидался Reachable")
	}
	if worker.Err != nil {
		t.Errorf("local_default: неожиданная ошибка: %v", worker.Err)
	}
	if worker.ModelID != "qwen4-35b-a3b" {
		t.Errorf("model_id = %q, хочу qwen4-35b-a3b (первая модель списка)", worker.ModelID)
	}
	if cfg.Providers[DefaultWorkerSlot].ModelID != "qwen4-35b-a3b" {
		t.Error("обнаруженная модель не записана в конфигурацию")
	}
	if gotAuth != "Bearer local" {
		t.Errorf("Authorization = %q, хочу Bearer local", gotAuth)
	}

	architect := statusFor(t, statuses, DefaultArchitectSlot)
	if architect.Reachable {
		t.Error("слот с пустым base_url не может быть Reachable")
	}
	if architect.Err == nil {
		t.Error("пустой base_url обязан давать ошибку в статусе")
	}
}

func TestAutoDetectUnreachable(t *testing.T) {
	srv := modelsServer(t, []string{"a"}, http.StatusInternalServerError)
	defer srv.Close()

	cfg := workerSlotConfig(func(p *Provider) { p.BaseURL = srv.URL + "/v1" })

	statuses := AutoDetectProviders(context.Background(), cfg)
	worker := statusFor(t, statuses, DefaultWorkerSlot)
	if worker.Reachable {
		t.Error("HTTP 500 не может считаться Reachable")
	}
	if worker.Err == nil {
		t.Fatal("HTTP 500 обязан фиксироваться в статусе")
	}
	if worker.ModelID != "" {
		t.Errorf("model_id не обязан меняться при недоступности: %q", worker.ModelID)
	}
}

func TestAutoDetectConnectionRefused(t *testing.T) {
	cfg := workerSlotConfig(func(p *Provider) { p.BaseURL = "http://127.0.0.1:1/v1" })

	statuses := AutoDetectProviders(context.Background(), cfg)
	worker := statusFor(t, statuses, DefaultWorkerSlot)
	if worker.Reachable || worker.Err == nil {
		t.Errorf("отказ соединения обязан давать Reachable=false и ошибку: %+v", worker)
	}
}

func TestAutoDetectKeepsManualModel(t *testing.T) {
	srv := modelsServer(t, []string{"a", "b"}, http.StatusOK)
	defer srv.Close()

	// Вручную заданная модель, отсутствующая в списке сервера.
	cfg := workerSlotConfig(func(p *Provider) {
		p.BaseURL = srv.URL + "/v1"
		p.ModelID = "manual-model"
	})

	s := statusFor(t, AutoDetectProviders(context.Background(), cfg), DefaultWorkerSlot)
	if !s.Reachable {
		t.Error("сервер доступен — Reachable=true")
	}
	if s.ModelID != "manual-model" {
		t.Errorf("вручную заданный model_id не должен перезаписываться: %q", s.ModelID)
	}
	if s.Err == nil {
		t.Fatal("модель, отсутствующая в списке сервера, обязана сообщаться в статусе")
	}

	// Вручную заданная модель, присутствующая в списке — без ошибки.
	cfg2 := workerSlotConfig(func(p *Provider) {
		p.BaseURL = srv.URL + "/v1"
		p.ModelID = "a"
	})
	s2 := statusFor(t, AutoDetectProviders(context.Background(), cfg2), DefaultWorkerSlot)
	if s2.Err != nil {
		t.Errorf("существующая модель не обязана давать ошибку: %v", s2.Err)
	}
	if s2.ModelID != "a" {
		t.Errorf("model_id = %q, хочу a", s2.ModelID)
	}
}

func TestAutoDetectEmptyModelsList(t *testing.T) {
	srv := modelsServer(t, []string{}, http.StatusOK)
	defer srv.Close()

	cfg := workerSlotConfig(func(p *Provider) { p.BaseURL = srv.URL + "/v1" })

	s := statusFor(t, AutoDetectProviders(context.Background(), cfg), DefaultWorkerSlot)
	if !s.Reachable {
		t.Error("HTTP 200 с пустым списком — сервер доступен")
	}
	if s.Err == nil {
		t.Fatal("пустой список моделей обязан сообщаться в статусе")
	}
	if s.ModelID != "" {
		t.Errorf("model_id не обязан заполняться из пустого списка: %q", s.ModelID)
	}
}

func TestAutoDetectNilConfig(t *testing.T) {
	if statuses := AutoDetectProviders(context.Background(), nil); statuses != nil {
		t.Errorf("nil-конфигурация обязан давать nil-статусы, получено %+v", statuses)
	}
}
