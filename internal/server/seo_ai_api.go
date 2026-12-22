package server

// SEO API и API настроек ИИ-слотов (Шаг 24a, steps/24_seo_url_ai_settings.md):
// чтение/правка SEO страниц проекта (slug, мета-теги, детектор остатков
// домена донора) через patcher.ApplySEO под контролем base_rev и управление
// настройками слотов провайдеров LLM (base_url, api_key, model_id) с
// опросом списка моделей, проверкой соединения и счётчиком токенов.
//
// Эндпоинты монтируются на тот же ServeMux, что и встроенный UI, и проходят
// через middleware APIServer: префикс /api/ обязателен для X-SF-Token
// (tokenGate) и проверки Host/Origin (validateOrigin) — дополнительных
// механизмов авторизации здесь нет (модель безопасности Шага 05).
//
// Безопасность api_key: сырой ключ никогда не возвращается в GET/ошибках и
// не логируется; в ответах — только маска (•••• + последние 4 символа) и
// признак заполненности. Отправка маски в PUT отклоняется (иначе маскированное
// значение затёрло бы настоящий ключ).
//
// Безопасность сетевых вызовов (POST /api/ai/models, /api/ai/test): base_url
// — данные пользователя (граница доверия), поэтому запросы выполняются
// SSRF-безопасным клиентом (SSRFChecker): приватные диапазоны, link-local
// (cloud metadata), CGNAT и multicast заблокированы; loopback явно разрешён —
// локальный сервер инференса является штатным сценарием (дефолтный worker-слот
// config.Default).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"siteforge/internal/ai"
	"siteforge/internal/config"
	"siteforge/internal/httpretry"
	"siteforge/internal/patcher"
	"siteforge/internal/storage"
)

// --- SEO API ---------------------------------------------------------------------

// SEOAPI — HTTP-эндпоинты SEO-редактора страниц проекта (Шаг 24a).
type SEOAPI struct {
	mgr *storage.Manager
}

// NewSEOAPI создаёт SEO API для хранилища проектов.
func NewSEOAPI(mgr *storage.Manager) *SEOAPI {
	return &SEOAPI{mgr: mgr}
}

// Register монтирует эндпоинты SEO на маршрутизатор (до Start: маршруты
// /api/* наследуют X-SF-Token и Host/Origin от APIServer).
func (a *SEOAPI) Register(mux *http.ServeMux) {
	base := "/api/projects/{project}"
	mux.HandleFunc("GET "+base+"/seo", a.handleGet)
	mux.HandleFunc("PUT "+base+"/seo", a.handlePut)
}

// --- DTO-контракты SEO -----------------------------------------------------------

type seoPageView struct {
	OriginalURL   string `json:"original_url"`
	LocalFile     string `json:"local_file,omitempty"`
	Slug          string `json:"slug"`
	Status        string `json:"status"`
	Title         string `json:"title,omitempty"`
	Description   string `json:"description,omitempty"`
	OGTitle       string `json:"og_title,omitempty"`
	OGDescription string `json:"og_description,omitempty"`
	OGImage       string `json:"og_image,omitempty"`
	Canonical     string `json:"canonical,omitempty"`
}

type seoGetResponse struct {
	Project    string              `json:"project"`
	Rev        int                 `json:"rev"`
	Pages      []seoPageView       `json:"pages"`
	DonorLeaks []patcher.DonorLeak `json:"donor_leaks"`
}

type seoPageEditRequest struct {
	OriginalURL   string `json:"original_url"`
	Slug          string `json:"slug,omitempty"`
	Title         string `json:"title,omitempty"`
	Description   string `json:"description,omitempty"`
	OGTitle       string `json:"og_title,omitempty"`
	OGDescription string `json:"og_description,omitempty"`
	OGImage       string `json:"og_image,omitempty"`
	Canonical     string `json:"canonical,omitempty"`
}

type seoPutRequest struct {
	BaseRev int                  `json:"base_rev"`
	Pages   []seoPageEditRequest `json:"pages"`
}

type seoPutResponse struct {
	Rev        int                 `json:"rev"`
	Pages      []seoPageView       `json:"pages"`
	DonorLeaks []patcher.DonorLeak `json:"donor_leaks"`
}

func seoPageViewOf(p patcher.PageSEO) seoPageView {
	return seoPageView{
		OriginalURL: p.OriginalURL, LocalFile: p.LocalFile, Slug: p.Slug, Status: p.Status,
		Title: p.Title, Description: p.Description, OGTitle: p.OGTitle,
		OGDescription: p.OGDescription, OGImage: p.OGImage, Canonical: p.Canonical,
	}
}

func seoPagesView(pages []patcher.PageSEO) []seoPageView {
	out := make([]seoPageView, 0, len(pages))
	for _, p := range pages {
		out = append(out, seoPageViewOf(p))
	}
	return out
}

// --- Обработчики SEO ---------------------------------------------------------------

func (a *SEOAPI) handleGet(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	meta, ok := wizardRequireProject(a.mgr, w, project)
	if !ok {
		return
	}
	pages, err := patcher.ReadSEO(a.mgr, project)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	leaks, err := patcher.DetectDonorLeaks(a.mgr, project)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, seoGetResponse{Project: project, Rev: meta.Rev, Pages: seoPagesView(pages), DonorLeaks: leaks})
}

func (a *SEOAPI) handlePut(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	var req seoPutRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, ok := wizardRequireProject(a.mgr, w, project); !ok {
		return
	}
	if req.BaseRev < 1 {
		writeJSONError(w, http.StatusBadRequest, "seo: base_rev обязателен (целое >= 1)")
		return
	}
	if len(req.Pages) == 0 {
		writeJSONError(w, http.StatusBadRequest, "seo: запрос не содержит ни одной страницы")
		return
	}
	edits := make([]patcher.SEOPageEdit, 0, len(req.Pages))
	for _, p := range req.Pages {
		edits = append(edits, patcher.SEOPageEdit{
			OriginalURL: p.OriginalURL, Slug: p.Slug, Title: p.Title, Description: p.Description,
			OGTitle: p.OGTitle, OGDescription: p.OGDescription, OGImage: p.OGImage, Canonical: p.Canonical,
		})
	}
	report, err := patcher.ApplySEO(a.mgr, project, req.BaseRev, edits)
	if err != nil {
		switch {
		case errors.Is(err, patcher.ErrRevisionConflict):
			current := 0
			if meta, mErr := a.mgr.ReadMeta(project); mErr == nil {
				current = meta.Rev
			}
			// WR-01/WR-02: человеческий итог вместо внутреннего префикса патчера.
			writeJSONErrorExtra(
				w, http.StatusConflict,
				fmt.Sprintf("Проект уже изменён (ревизия %d). Повторите действие.", current),
				current,
			)
		case errors.Is(err, patcher.ErrSEOPageNotFound):
			writeJSONError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, patcher.ErrSEOSlugInvalid), errors.Is(err, patcher.ErrSEOSlugCollision):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	// Mutate на успехе увеличивает ревизию ровно на 1 (контракт storage).
	writeJSON(w, seoPutResponse{Rev: req.BaseRev + 1, Pages: seoPagesView(report.Pages), DonorLeaks: report.DonorLeaks})
}

// --- API настроек ИИ-слотов --------------------------------------------------------

const (
	// apiKeyMaskPrefix — префикс маскировки api_key в ответах UI.
	apiKeyMaskPrefix = "••••"
	// aiModelsBodyLimit — потолок тела ответа GET /v1/models.
	aiModelsBodyLimit = 4 << 20
	// aiTestTimeout — потолок проверки соединения (список моделей + пробный запрос).
	aiTestTimeout = 30 * time.Second
)

// AISettingsAPI — HTTP-эндпоинты управления настройками слотов провайдеров
// LLM: чтение/запись конфигурации (api_key маскируется), опрос списка
// моделей ({base_url}/models), проверка соединения со счётчиком токенов.
// Состояние хранится только в файле конфигурации (cfgPath); живой пул LLM
// (ai.Pool) пересоберётся при следующем старте приложения.
type AISettingsAPI struct {
	cfgPath string
	mu      sync.Mutex
	client  *http.Client // SSRF-безопасный клиент для base_url пользователя
}

// NewAISettingsAPI создаёт API настроек ИИ. cfgPath — путь файла конфигурации
// (config.ResolvePath). Сетевые запросы к base_url пользователя выполняются
// через SSRFChecker: loopback разрешён явно (локальный сервер инференса —
// штатный сценарий, дефолтный worker-слот config.Default), приватные
// диапазоны, link-local (cloud metadata), CGNAT и multicast заблокированы.
func NewAISettingsAPI(cfgPath string) *AISettingsAPI {
	chk := NewSSRFChecker()
	_ = chk.Allow("127.0.0.0/8")
	_ = chk.Allow("::1/128")
	// Общий таймаут http.Client не устанавливается: длительность ограничивает
	// контекст запроса (aiTestTimeout) и таймаут попытки провайдера.
	return &AISettingsAPI{cfgPath: cfgPath, client: &http.Client{Transport: chk.Transport()}}
}

// Register монтирует эндпоинты настроек ИИ на маршрутизатор.
func (a *AISettingsAPI) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/ai/settings", a.handleSettingsGet)
	mux.HandleFunc("PUT /api/ai/settings", a.handleSettingsPut)
	mux.HandleFunc("POST /api/ai/models", a.handleModels)
	mux.HandleFunc("POST /api/ai/test", a.handleTest)
}

// --- DTO-контракты ИИ -------------------------------------------------------------

type aiSlotView struct {
	Name            string `json:"name"`
	Type            string `json:"type"`
	BaseURL         string `json:"base_url,omitempty"`
	ModelID         string `json:"model_id,omitempty"`
	TimeoutSec      int    `json:"timeout_sec,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	APIKeySet       bool   `json:"api_key_set"`
	APIKeyMasked    string `json:"api_key_masked,omitempty"`
}

type aiSettingsResponse struct {
	Roles config.Roles `json:"roles"`
	Slots []aiSlotView `json:"slots"`
}

type aiSlotPutRequest struct {
	Name            string  `json:"name"`
	BaseURL         string  `json:"base_url,omitempty"`
	APIKey          *string `json:"api_key,omitempty"` // nil/«» — ключ сохраняется
	ModelID         string  `json:"model_id,omitempty"`
	TimeoutSec      *int    `json:"timeout_sec,omitempty"`
	ReasoningEffort string  `json:"reasoning_effort,omitempty"`
}

type aiSettingsPutRequest struct {
	Slots []aiSlotPutRequest `json:"slots"`
}

type aiSlotRequest struct {
	Slot    string `json:"slot,omitempty"`
	BaseURL string `json:"base_url,omitempty"`
	APIKey  string `json:"api_key,omitempty"`
}

type aiModelsResponse struct {
	Slot    string   `json:"slot,omitempty"`
	BaseURL string   `json:"base_url"`
	Models  []string `json:"models"`
}

type aiTestRequest struct {
	Slot    string `json:"slot,omitempty"`
	BaseURL string `json:"base_url,omitempty"`
	APIKey  string `json:"api_key,omitempty"`
	ModelID string `json:"model_id,omitempty"`
}

type aiUsageView struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type aiTestResponse struct {
	OK          bool        `json:"ok"`
	Status      string      `json:"status"`
	Slot        string      `json:"slot,omitempty"`
	BaseURL     string      `json:"base_url"`
	ModelID     string      `json:"model_id"`
	ModelsCount int         `json:"models_count"`
	Usage       aiUsageView `json:"usage"`
}

// maskAPIKey возвращает безопасное представление ключа для UI: префикс маски
// и последние 4 символа (короткие ключи полностью скрываются). Сырой ключ не
// возвращается ни при каких условиях.
func maskAPIKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 4 {
		return apiKeyMaskPrefix
	}
	return apiKeyMaskPrefix + key[len(key)-4:]
}

func aiSlotViewOf(name string, p config.Provider) aiSlotView {
	return aiSlotView{
		Name: name, Type: p.Type, BaseURL: p.BaseURL, ModelID: p.ModelID,
		TimeoutSec: p.TimeoutSec, ReasoningEffort: p.ReasoningEffort,
		APIKeySet: strings.TrimSpace(p.APIKey) != "", APIKeyMasked: maskAPIKey(p.APIKey),
	}
}

// loadConfig читает конфигурацию с диска; отсутствующий файл — базовая
// конфигурация по умолчанию (слог cloud_architect заполняется пользователем).
func (a *AISettingsAPI) loadConfig() (*config.Config, error) {
	cfg, err := config.Load(a.cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return config.Default(), nil
		}
		return nil, err
	}
	return cfg, nil
}

func (a *AISettingsAPI) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cfg, err := a.loadConfig()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	names := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	slots := make([]aiSlotView, 0, len(names))
	for _, name := range names {
		slots = append(slots, aiSlotViewOf(name, cfg.Providers[name]))
	}
	writeJSON(w, aiSettingsResponse{Roles: cfg.Roles, Slots: slots})
}

// handleSettingsPut обновляет существующие слоты (создание новых слотов не
// предусмотрено контрактом): пустые строковые поля не изменяются, api_key
// nil/«» сохраняет ключ, маска отклоняется. Итог валидируется и сохраняется
// атомарно (config.Save: temp + fsync + rename, права 0600 — файл с ключами).
func (a *AISettingsAPI) handleSettingsPut(w http.ResponseWriter, r *http.Request) {
	var req aiSettingsPutRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Slots) == 0 {
		writeJSONError(w, http.StatusBadRequest, "ai-settings: запрос не содержит слотов")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	cfg, err := a.loadConfig()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, s := range req.Slots {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			writeJSONError(w, http.StatusBadRequest, "ai-settings: поле name обязательно")
			return
		}
		p, ok := cfg.Providers[name]
		if !ok {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("ai-settings: слот %q не существует", name))
			return
		}
		if v := strings.TrimSpace(s.BaseURL); v != "" {
			p.BaseURL = v
		}
		if v := strings.TrimSpace(s.ModelID); v != "" {
			p.ModelID = v
		}
		if s.APIKey != nil {
			k := strings.TrimSpace(*s.APIKey)
			if strings.HasPrefix(k, apiKeyMaskPrefix) {
				writeJSONError(w, http.StatusBadRequest, "ai-settings: api_key нельзя отправлять в маскированном виде")
				return
			}
			if k != "" {
				p.APIKey = k
			}
		}
		if s.TimeoutSec != nil {
			if *s.TimeoutSec < 0 {
				writeJSONError(w, http.StatusBadRequest, "ai-settings: timeout_sec не может быть отрицательным")
				return
			}
			p.TimeoutSec = *s.TimeoutSec
		}
		if v := strings.TrimSpace(s.ReasoningEffort); v != "" {
			p.ReasoningEffort = v
		}
		cfg.Providers[name] = p
	}
	if err := cfg.Validate(); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := cfg.Save(a.cfgPath); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	names := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	slots := make([]aiSlotView, 0, len(names))
	for _, name := range names {
		slots = append(slots, aiSlotViewOf(name, cfg.Providers[name]))
	}
	writeJSON(w, aiSettingsResponse{Roles: cfg.Roles, Slots: slots})
}

// resolveProvider строит эффективный провайдер запроса: поля base_url/api_key
// запроса перекрывают сохранённый слот; без base_url в запросе обязателен
// существующий слот с заданным base_url. Возвращаемый api_key используется
// только заголовком запроса — в ответах и ошибках он не оказывается.
func (a *AISettingsAPI) resolveProvider(req aiSlotRequest) (string, config.Provider, error) {
	if strings.TrimSpace(req.BaseURL) != "" {
		name := strings.TrimSpace(req.Slot)
		if name == "" {
			name = "adhoc"
		}
		return name, config.Provider{
			Type: config.DefaultProviderType, BaseURL: strings.TrimSpace(req.BaseURL), APIKey: req.APIKey,
		}, nil
	}
	name := strings.TrimSpace(req.Slot)
	if name == "" {
		return "", config.Provider{}, errors.New("ai-settings: укажите slot или base_url")
	}
	cfg, err := a.loadConfig()
	if err != nil {
		return "", config.Provider{}, err
	}
	p, ok := cfg.Providers[name]
	if !ok {
		return "", config.Provider{}, fmt.Errorf("ai-settings: слот %q не существует", name)
	}
	if strings.TrimSpace(p.BaseURL) == "" {
		return "", config.Provider{}, fmt.Errorf("ai-settings: слот %q не имеет base_url", name)
	}
	return name, p, nil
}

// fetchModels опрашивает GET {base_url}/models SSRF-безопасным клиентом и
// возвращает список идентификаторов моделей. Временные сбои 429/500/503
// повторяются не более одного раза (internal/httpretry, P3-6); длительность
// ограничивает контекст запроса. Ошибки не содержат api_key.
func (a *AISettingsAPI) fetchModels(ctx context.Context, p config.Provider) ([]string, error) {
	base := strings.TrimSpace(p.BaseURL)
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("ai-settings: некорректный base_url (ожидается http/https с хостом)")
	}
	endpoint := strings.TrimRight(base, "/") + "/models"
	resp, err := httpretry.Do(ctx, httpretry.Options{Attempts: 2}, func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, fmt.Errorf("ai-settings: не удалось создать запрос: %w", err)
		}
		if key := strings.TrimSpace(p.APIKey); key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := a.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("ai-settings: запрос %s не выполнен: %w", endpoint, err)
		}
		return resp, nil
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ai-settings: GET %s: HTTP %d", endpoint, resp.StatusCode)
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, aiModelsBodyLimit)).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("ai-settings: не удалось разобрать ответ %s: %w", endpoint, err)
	}
	ids := make([]string, 0, len(parsed.Data))
	for _, item := range parsed.Data {
		if id := strings.TrimSpace(item.ID); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("ai-settings: сервер вернул пустой список моделей")
	}
	return ids, nil
}

// checkProviderBaseURL проверяет base_url до сетевого вызова: http/https
// с хостом (иначе — ошибка запроса, 400, а не сетевая 502).
func checkProviderBaseURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("ai-settings: base_url должен быть http/https URL с хостом")
	}
	return nil
}

func (a *AISettingsAPI) handleModels(w http.ResponseWriter, r *http.Request) {
	var req aiSlotRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	name, p, err := a.resolveProvider(req)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := checkProviderBaseURL(p.BaseURL); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), aiTestTimeout)
	defer cancel()
	models, err := a.fetchModels(ctx, p)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, aiModelsResponse{Slot: name, BaseURL: p.BaseURL, Models: models})
}

// handleTest проверяет соединение со слотом: список моделей + пробный
// запрос к completions со счётчиком токенов из usage сервера. Ошибки сети и
// модели — 502; параметры (нет base_url/slot, нет model_id) — 400.
func (a *AISettingsAPI) handleTest(w http.ResponseWriter, r *http.Request) {
	var req aiTestRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	slotReq := aiSlotRequest{Slot: req.Slot, BaseURL: req.BaseURL, APIKey: req.APIKey}
	name, p, err := a.resolveProvider(slotReq)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := checkProviderBaseURL(p.BaseURL); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if modelID := strings.TrimSpace(req.ModelID); modelID != "" {
		p.ModelID = modelID
	}
	if strings.TrimSpace(p.ModelID) == "" {
		writeJSONError(w, http.StatusBadRequest, "ai-settings: model_id не задан (укажите в запросе или в настройках слота)")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), aiTestTimeout)
	defer cancel()
	models, err := a.fetchModels(ctx, p)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	// SSRF-защита распространяется и на completions (не только на /models):
	// внешним клиентом передаётся SSRFChecker, поэтому редиректы и DNS
	// пробного запроса валидируются перед каждым diaлом.
	client, err := ai.NewClientWithHTTPClient(name, p, a.client)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := client.CompleteText(ctx, ai.Request{
		Messages:  []ai.Message{{Role: ai.RoleUser, Content: "ping"}},
		MaxTokens: 16,
	}, nil)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "ai-settings: проверка соединения не выполнена: "+err.Error())
		return
	}
	writeJSON(w, aiTestResponse{
		OK: true, Status: "ok", Slot: name, BaseURL: p.BaseURL, ModelID: p.ModelID,
		ModelsCount: len(models),
		Usage: aiUsageView{
			PromptTokens: res.Usage.PromptTokens, CompletionTokens: res.Usage.CompletionTokens, TotalTokens: res.Usage.TotalTokens,
		},
	})
}
