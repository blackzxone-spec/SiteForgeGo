package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"siteforge/internal/httpretry"
)

// autoDetectTimeout — короткий таймаут опроса GET {base_url}/models (Шаг 02).
const autoDetectTimeout = 2 * time.Second

// DetectStatus — статус подключения одного слота провайдера для отображения
// в UI (SPEC_v3.md §3: «отображает фактический статус подключения в UI»).
type DetectStatus struct {
	Provider  string // имя слота в карте providers
	ModelID   string // фактический model_id после автодетекта
	Reachable bool   // сервер ответил HTTP 200 и корректным JSON
	Err       error  // ошибка статуса; nil если всё в порядке
}

// modelsResponse — минимальная схема OpenAI-совместимого GET /v1/models.
type modelsResponse struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

// AutoDetectProviders опрашивает GET {base_url}/models для всех слотов
// провайдеров (порядок — по алфавиту имён слотов, детерминированно) с таймаутом
// 2 секунды и заполняет model_id там, где он не задан вручную. Вручную заданный
// model_id не перезаписывается, но проверяется на наличие в списке сервера.
// Ошибки не проглатываются: статус каждого слота возвращается вызывающему коду.
func AutoDetectProviders(ctx context.Context, cfg *Config) []DetectStatus {
	if cfg == nil {
		return nil
	}
	names := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)

	statuses := make([]DetectStatus, 0, len(names))
	for _, name := range names {
		statuses = append(statuses, detectOne(ctx, cfg, name))
	}
	return statuses
}

func detectOne(ctx context.Context, cfg *Config, name string) DetectStatus {
	provider := cfg.Providers[name]
	status := DetectStatus{Provider: name, ModelID: provider.ModelID}

	if strings.TrimSpace(provider.BaseURL) == "" {
		status.Err = errors.New("base_url не задан")
		return status
	}

	models, err := fetchModels(ctx, provider)
	if err != nil {
		status.Err = err
		return status
	}
	status.Reachable = true

	if len(models) == 0 {
		status.Err = errors.New("сервер вернул пустой список моделей")
		return status
	}

	if strings.TrimSpace(provider.ModelID) == "" {
		provider.ModelID = models[0]
		cfg.Providers[name] = provider
		status.ModelID = provider.ModelID
		return status
	}

	// Модель задана вручную: проверяем, что сервер её действительно отдаёт.
	if !containsModel(models, provider.ModelID) {
		status.Err = fmt.Errorf("модель %q не найдена в списке сервера", provider.ModelID)
	}
	return status
}

// fetchModels выполняет GET {base_url}/models с учётом контекста и таймаута
// одной попытки (autoDetectTimeout), повторяя временные сбои 429/500/503
// не более одного раза (internal/httpretry, P3-6), и возвращает список
// идентификаторов моделей (пустые id отбрасываются).
func fetchModels(ctx context.Context, provider Provider) ([]string, error) {
	endpoint := strings.TrimRight(provider.BaseURL, "/") + "/models"
	resp, err := httpretry.Do(ctx, httpretry.Options{Attempts: 2}, func() (*http.Response, error) {
		reqCtx, cancel := context.WithTimeout(ctx, autoDetectTimeout)
		defer cancel()

		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, fmt.Errorf("не удалось создать запрос к %s: %w", endpoint, err)
		}
		if provider.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+provider.APIKey)
		}

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("GET %s: %w", endpoint, err)
		}
		return resp, nil
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", endpoint, resp.StatusCode)
	}

	var parsed modelsResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("не удалось разобрать ответ %s: %w", endpoint, err)
	}

	ids := make([]string, 0, len(parsed.Data))
	for _, item := range parsed.Data {
		if strings.TrimSpace(item.ID) != "" {
			ids = append(ids, item.ID)
		}
	}
	return ids, nil
}

func containsModel(models []string, id string) bool {
	for _, m := range models {
		if m == id {
			return true
		}
	}
	return false
}
