// Package config — конфигурация приложения SiteForge Go: слоты провайдеров
// LLM без захардкоженных имён моделей, разделение портов 8787/8788 и
// авто-детект локального сервера инференса (Шаг 02, SPEC_v3.md §3).
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const (
	// EnvConfig — переменная окружения, переопределяющая путь к конфигу
	// (Шаг 02: $SITEFORGE_CONFIG; CLI-флаг --config передаётся в ResolvePath).
	EnvConfig = "SITEFORGE_CONFIG"

	// DefaultUIAddr и DefaultPreviewAddr — разделение Origins: редактор/API
	// и сервер превью клонированных сайтов (SPEC_v3.md §2).
	DefaultUIAddr       = "127.0.0.1:8787"
	DefaultPreviewAddr  = "127.0.0.1:8788"
	ForbiddenServerPort = "8080" // занят локальным сервером инференса LLM

	DefaultProviderType  = "openai_compatible"
	DefaultWorkerSlot    = "local_default"
	DefaultArchitectSlot = "cloud_architect"
)

// Config — верхнеуровневый файл конфигурации (~/.config/siteforge/config.json).
type Config struct {
	UIAddr      string              `json:"ui_addr"`
	PreviewAddr string              `json:"preview_addr"`
	BrowserPath string              `json:"browser_path"`
	ExtraFlags  []string            `json:"extra_flags"`
	Providers   map[string]Provider `json:"providers"`
	Roles       Roles               `json:"roles"`
}

// Provider — слот провайдера LLM. Имя модели не хардкодится: пустой ModelID
// заполняется AutoDetectProviders по результату опроса GET {base_url}/models.
type Provider struct {
	Type            string `json:"type"`
	BaseURL         string `json:"base_url"`
	APIKey          string `json:"api_key"`
	ModelID         string `json:"model_id"`
	TimeoutSec      int    `json:"timeout_sec"`
	ReasoningEffort string `json:"reasoning_effort"`
}

// Roles — соответствие ролей слотам провайдеров (AGENTS.md §2).
type Roles struct {
	Worker    string `json:"worker"`
	Architect string `json:"architect"`
}

// Default возвращает базовую конфигурацию: порты 8787/8788, слот local_default
// с адресом локального сервера инференса (модель подставляется автодетектом,
// в коде не хардкодится) и пустой слот cloud_architect для архитектора.
func Default() *Config {
	return &Config{
		UIAddr:      DefaultUIAddr,
		PreviewAddr: DefaultPreviewAddr,
		ExtraFlags:  []string{},
		Providers: map[string]Provider{
			DefaultWorkerSlot: {
				Type:            DefaultProviderType,
				BaseURL:         "http://127.0.0.1:8080/v1",
				APIKey:          "local",
				ModelID:         "", // автодетект через GET /v1/models
				TimeoutSec:      600,
				ReasoningEffort: "low",
			},
			DefaultArchitectSlot: {
				Type:       DefaultProviderType,
				BaseURL:    "", // заполняется пользователем в UI (Шаг 24)
				APIKey:     "",
				ModelID:    "",
				TimeoutSec: 180,
			},
		},
		Roles: Roles{Worker: DefaultWorkerSlot, Architect: DefaultArchitectSlot},
	}
}

// ResolvePath определяет путь к файлу конфигурации по приоритету:
// CLI-флаг (--config) > $SITEFORGE_CONFIG > ~/.config/siteforge/config.json.
func ResolvePath(cliPath string) (string, error) {
	if strings.TrimSpace(cliPath) != "" {
		return cliPath, nil
	}
	if env := strings.TrimSpace(os.Getenv(EnvConfig)); env != "" {
		return env, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("config: не удалось определить домашний каталог: %w", err)
	}
	return filepath.Join(home, ".config", "siteforge", "config.json"), nil
}

// Load читает конфигурацию. Если файл отсутствует по пути УМОЛЧАНИЯ (без
// CLI-флага и без $SITEFORGE_CONFIG), возвращается базовая конфигурация;
// явно указанный путь обязан существовать. После чтения применяются
// значения по умолчанию и валидация (включая запрет порта 8080).
func Load(cliPath string) (*Config, error) {
	path, err := ResolvePath(cliPath)
	if err != nil {
		return nil, err
	}
	explicit := strings.TrimSpace(cliPath) != "" || strings.TrimSpace(os.Getenv(EnvConfig)) != ""

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && !explicit {
			return Default(), nil
		}
		return nil, fmt.Errorf("config: не удалось прочитать %s: %w", path, err)
	}

	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("config: не удалось разобрать %s: %w", path, err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config: %s: %w", path, err)
	}
	return &cfg, nil
}

// applyDefaults подставляет значения по умолчанию для незаполненных полей.
func (c *Config) applyDefaults() {
	if strings.TrimSpace(c.UIAddr) == "" {
		c.UIAddr = DefaultUIAddr
	}
	if strings.TrimSpace(c.PreviewAddr) == "" {
		c.PreviewAddr = DefaultPreviewAddr
	}
	if c.Providers == nil {
		c.Providers = map[string]Provider{}
	}
	for name, p := range c.Providers {
		if strings.TrimSpace(p.Type) == "" {
			p.Type = DefaultProviderType
		}
		c.Providers[name] = p
	}
	if c.ExtraFlags == nil {
		c.ExtraFlags = []string{}
	}
}

// Validate проверяет согласованность конфигурации: адреса серверов приложения,
// запрет порта 8080 (занят локальным LLM), корректность base_url слотов и
// существование слотов, на которые ссылаются роли worker/architect.
func (c *Config) Validate() error {
	addrs := []struct {
		field string
		value string
	}{
		{"ui_addr", c.UIAddr},
		{"preview_addr", c.PreviewAddr},
	}
	for _, a := range addrs {
		host, port, err := net.SplitHostPort(a.value)
		if err != nil {
			return fmt.Errorf("%s: некорректный адрес %q: %w", a.field, a.value, err)
		}
		if host == "" {
			return fmt.Errorf("%s: пустой хост в %q", a.field, a.value)
		}
		if port == ForbiddenServerPort {
			return fmt.Errorf("%s: порт %s запрещён для серверов приложения (занят локальным LLM, SPEC_v3.md §2)", a.field, ForbiddenServerPort)
		}
	}
	if c.UIAddr == c.PreviewAddr {
		return fmt.Errorf("ui_addr и preview_addr должны различаться (изоляция Origins, SPEC_v3.md §2)")
	}

	for name, p := range c.Providers {
		if strings.TrimSpace(p.Type) == "" {
			return fmt.Errorf("провайдер %q: не задан type", name)
		}
		if p.BaseURL != "" {
			u, err := url.Parse(p.BaseURL)
			if err != nil {
				return fmt.Errorf("провайдер %q: некорректный base_url: %w", name, err)
			}
			if u.Scheme != "http" && u.Scheme != "https" {
				return fmt.Errorf("провайдер %q: base_url должен иметь scheme http/https", name)
			}
		}
		if p.TimeoutSec < 0 {
			return fmt.Errorf("провайдер %q: timeout_sec не может быть отрицательным", name)
		}
	}

	if _, ok := c.Providers[c.Roles.Worker]; c.Roles.Worker == "" || !ok {
		return fmt.Errorf("roles.worker: слот %q не найден в providers", c.Roles.Worker)
	}
	if _, ok := c.Providers[c.Roles.Architect]; c.Roles.Architect == "" || !ok {
		return fmt.Errorf("roles.architect: слот %q не найден в providers", c.Roles.Architect)
	}
	return nil
}

// Save атомарно записывает конфигурацию (временный файл в том же каталоге +
// fsync + os.Rename — CRITICAL_REQUIREMENTS.md §6). Файл создаётся с правами
// 0600 (os.CreateTemp), поскольку содержит значения api_key.
func (c *Config) Save(path string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	target, err := ResolvePath(path)
	if err != nil {
		return err
	}

	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("config: не удалось сериализовать конфигурацию: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("config: не удалось создать каталог %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".siteforge-config-*.json")
	if err != nil {
		return fmt.Errorf("config: не удалось создать временный файл: %w", err)
	}
	tmpName := tmp.Name()

	wrote := false
	defer func() {
		if !wrote {
			// Best-effort очистка временного файла на пути ошибки;
			// ошибка самой очистки не должна маскировать основную.
			os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("config: не удалось записать временный файл: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("config: не удалось выполнить fsync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("config: не удалось закрыть временный файл: %w", err)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("config: не удалось переместить конфигурацию в %s: %w", target, err)
	}
	wrote = true
	return nil
}
