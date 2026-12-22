// Package ai — универсальный OpenAI-совместимый клиент LLM (Шаг 13,
// SPEC_v3.md §3, CRITICAL_REQUIREMENTS.md §4): маршрутизация запросов по
// слотам конфигурации (локальный Worker, облачный Architect и прочие
// настроенные слоты), SSE-стриминг с передачей прогресса в UI и подсчётом
// токенов, строгая валидация структурированных ответов, таймауты попыток и
// экспоненциальные ретраи при сетевых сбоях.
package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	openai "github.com/sashabaranov/go-openai"

	"siteforge/internal/config"
)

const (
	// DefaultMaxAttempts — «до 2 попыток» при сетевых сбоях (Шаг 13):
	// первичная попытка и один повтор с экспоненциальной паузой.
	DefaultMaxAttempts = 2

	// DefaultTimeoutSec — таймаут одной попытки, если в слоте не задан
	// timeout_sec.
	DefaultTimeoutSec = 120

	// defaultBackoffBase — базовая пауза экспоненциальных ретраев
	// (попытка n ждёт base * 2^(n-1)).
	defaultBackoffBase = 500 * time.Millisecond
)

// Роли сообщений диалога (совпадают с ролями OpenAI-совместимого API).
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// Понятные ошибки клиента: вызывающий код классифицирует исход запроса
// через errors.Is (например, эскалация чанка в architect — Шаг 15).
var (
	// ErrSlotNotConfigured — слот отсутствует в конфигурации или не имеет base_url.
	ErrSlotNotConfigured = errors.New("ai: слот не настроен")

	// ErrEndpointUnavailable — эндпоинт недоступен после всех попыток
	// (сетевой сбой: обрыв соединения, ошибка транспорта, устойчивые 5xx/429).
	ErrEndpointUnavailable = errors.New("ai: эндпоинт недоступен")

	// ErrResponseTruncated — finish_reason == "length": ответ отбрасывается
	// целиком; автопочинка обрезанного JSON запрещена (CRITICAL_REQUIREMENTS.md §4).
	ErrResponseTruncated = errors.New("ai: ответ модели обрезан (finish_reason=length)")

	// ErrBadFinishReason — finish_reason отличен от "stop" (content_filter,
	// tool_calls, отсутствие финальной причины и т.п.): жёсткий отказ.
	ErrBadFinishReason = errors.New("ai: неожиданный finish_reason")

	// ErrStrictJSON — ответ модели не удовлетворяет строгому JSON-контракту:
	// невалидный JSON, лишние поля (DisallowUnknownFields) или данные после
	// JSON-значения.
	ErrStrictJSON = errors.New("ai: ответ модели не соответствует строгому JSON-контракту")
)

// Usage — счётчик использованных токенов из ответа сервера.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
}

// Result — итог успешного запроса к слоту.
type Result struct {
	// Content — полный текст ответа модели (для CompleteJSON — исходная
	// строка до строгого декодирования).
	Content string
	// Usage — токены, засчитанные сервером (для стрима — из финального
	// usage-чанка при stream_options.include_usage).
	Usage Usage
	// Attempts — число фактических попыток запроса (с ретраями).
	Attempts int
}

// Message — сообщение диалога.
type Message struct {
	Role    string // RoleSystem / RoleUser / RoleAssistant
	Content string
}

// Request — универсальный запрос к слоту.
type Request struct {
	// Messages — полный диалог в порядке от system кuser.
	Messages []Message
	// ReasoningEffort переопределяет reasoning_effort слота; «low»
	// используется для коротких правок (Шаг 13). Пустое значение —
	// берётся из конфигурации слота.
	ReasoningEffort string
	// MaxTokens — потолок генерации в токенах (0 — не задавать серверу).
	MaxTokens int
}

// Client — клиент одного слота провайдера LLM (локальный Worker, облачный
// Architect и т.д.). Базовый адрес, ключ, модель и таймаут берутся из
// конфигурации слота; имена моделей в коде не хардкодятся (SPEC_v3.md §3).
type Client struct {
	slot        string
	provider    config.Provider
	client      *openai.Client
	maxAttempts int
	// backoff — задержка перед n-й повторной попыткой; в тестах заменяется
	// на ускоренную (package-внутреннее поле).
	backoff func(retry int) time.Duration
}

// NewClient создаёт клиент слота. Слот обязан иметь base_url и model_id
// (пустой model_id заполняется автодетектом config.AutoDetectProviders до
// создания клиента). Общий таймаут http.Client не устанавливается — он
// обрезал бы длинные SSE-стримы; таймаут одной попытки применяется контекстом
// (provider.TimeoutSec).
func NewClient(slot string, provider config.Provider) (*Client, error) {
	return NewClientWithHTTPClient(slot, provider, nil)
}

// NewClientWithHTTPClient создаёт клиент слота с внешним HTTP-клиентом
// (Шаг 24a: SSRF-защита — вызывающий код передаёт клиент с SSRFChecker, и
// тогда КАЖДЫЙ запрос к base_url, включая редиректы completions, валидируется
// перед каждым diaлом; без внешнего клиента действует стандартный http.Client
// openai.DefaultConfig). httpClient == nil — стандартный клиент.
func NewClientWithHTTPClient(slot string, provider config.Provider, httpClient *http.Client) (*Client, error) {
	if strings.TrimSpace(slot) == "" {
		return nil, errors.New("ai: NewClient: имя слота пустое")
	}
	if err := validateProvider(slot, provider); err != nil {
		return nil, err
	}
	ocfg := openai.DefaultConfig(provider.APIKey)
	ocfg.BaseURL = provider.BaseURL
	if httpClient != nil {
		ocfg.HTTPClient = httpClient
	}
	return &Client{
		slot:        slot,
		provider:    provider,
		client:      openai.NewClientWithConfig(ocfg),
		maxAttempts: DefaultMaxAttempts,
		backoff:     defaultBackoff,
	}, nil
}

// Slot возвращает имя слота, к которому привязан клиент (для логов и UI).
func (c *Client) Slot() string { return c.slot }

// validateProvider проверяет описание слота до создания клиента.
func validateProvider(slot string, provider config.Provider) error {
	if provider.Type != "" && provider.Type != config.DefaultProviderType {
		return fmt.Errorf("ai: слот %q: неподдерживаемый тип провайдера %q (ожидается %q)",
			slot, provider.Type, config.DefaultProviderType)
	}
	if strings.TrimSpace(provider.BaseURL) == "" {
		return fmt.Errorf("ai: слот %q: не задан base_url", slot)
	}
	if _, err := url.ParseRequestURI(provider.BaseURL); err != nil {
		return fmt.Errorf("ai: слот %q: некорректный base_url: %w", slot, err)
	}
	if strings.TrimSpace(provider.ModelID) == "" {
		return fmt.Errorf("ai: слот %q: не задан model_id (выполните автодетект config.AutoDetectProviders)", slot)
	}
	if provider.TimeoutSec < 0 {
		return fmt.Errorf("ai: слот %q: timeout_sec не может быть отрицательным", slot)
	}
	return nil
}

// Pool — маршрутизация запросов по слотам провайдеров конфигурации
// (AGENTS.md §2: роли worker/architect; прочие настроенные слоты — по имени).
type Pool struct {
	clients map[string]*Client
	roles   config.Roles
}

// NewPool создаёт пул клиентов по всем настроенным слотам конфигурации.
// Слот с пустым base_url считается ненастроенным (например, облачный слот до
// заполнения пользователем в UI — Шаг 24) и в пул не попадает: Pool.Client
// для него вернёт ErrSlotNotConfigured. Слот с заданным base_url обязан
// иметь model_id: перед созданием пула выполните config.AutoDetectProviders
// (SPEC_v3.md §3), иначе NewPool вернёт ошибку.
//
// shortcut: клиенты пула создаются через NewClient (стандартный http.Client
// без SSRFChecker): base_url пула — данные конфигурации, а не тела HTTP-запроса.
// Base_url из запроса защищён SSRF в /api/ai/models и /api/ai/test (Шаг 24a).
// Расширять SSRF на пул стоит, если источник config.json станет недоверенным.
func NewPool(cfg *config.Config) (*Pool, error) {
	if cfg == nil {
		return nil, errors.New("ai: NewPool: конфигурация не передана (nil)")
	}
	pool := &Pool{clients: make(map[string]*Client, len(cfg.Providers)), roles: cfg.Roles}
	names := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		provider := cfg.Providers[name]
		if strings.TrimSpace(provider.BaseURL) == "" {
			continue // слот не настроен — заполняется пользователем (Шаг 24)
		}
		client, err := NewClient(name, provider)
		if err != nil {
			return nil, err
		}
		pool.clients[name] = client
	}
	return pool, nil
}

// Client возвращает клиент настроенного слота по имени; ErrSlotNotConfigured
// — если слот отсутствует в конфигурации или не имеет base_url.
func (p *Pool) Client(slot string) (*Client, error) {
	client, ok := p.clients[slot]
	if !ok {
		return nil, fmt.Errorf("%w: слот %q (отсутствует в providers или не задан base_url)",
			ErrSlotNotConfigured, slot)
	}
	return client, nil
}

// Worker возвращает клиент слота роли worker (основная рабочая модель).
func (p *Pool) Worker() (*Client, error) { return p.Client(p.roles.Worker) }

// Architect возвращает клиент слота роли architect (старшая модель).
func (p *Pool) Architect() (*Client, error) { return p.Client(p.roles.Architect) }

// CompleteText выполняет запрос к слоту со SSE-стримингом (Шаг 13): каждый
// текстовый чанк передаётся в onDelta (допускается nil) для отображения
// прогресса в UI; итог — склеенный текст и счётчик токенов из usage сервера.
// При finish_reason != "stop" ответ отбрасывается целиком (ErrResponseTruncated
// для "length", ErrBadFinishReason для прочих причин). При сетевом сбое
// выполняются экспоненциальные ретраи (до DefaultMaxAttempts попыток); при
// ретрае генерация начинается заново, поэтому получатель onDelta должен быть
// готов к повторной выдаче текста с начала.
func (c *Client) CompleteText(ctx context.Context, req Request, onDelta func(string)) (*Result, error) {
	return c.call(ctx, req, true, onDelta)
}

// CompleteJSON выполняет запрос к слоту и строго декодирует ответ модели в
// out: json.NewDecoder с DisallowUnknownFields() (лишние поля — ошибка),
// запрет любых данных после JSON-значения, никакой автопочинки обрезанного
// ответа. Ошибки строгого разбора оборачивают ErrStrictJSON и ретраю не
// подлежат (это сбой модели, а не сети).
func (c *Client) CompleteJSON(ctx context.Context, req Request, out any) (*Result, error) {
	if out == nil {
		return nil, errors.New("ai: CompleteJSON: не задан указатель на результат (out == nil)")
	}
	res, err := c.call(ctx, req, false, nil)
	if err != nil {
		return nil, err
	}
	if err := decodeStrictJSON(c.slot, res.Content, out); err != nil {
		return nil, err
	}
	return res, nil
}

// call — общий механизм запроса: валидация, таймаут попытки из конфигурации
// слота, экспоненциальные ретраи только при сетевых сбоях.
func (c *Client) call(ctx context.Context, req Request, stream bool, onDelta func(string)) (*Result, error) {
	if err := validateRequest(req); err != nil {
		return nil, fmt.Errorf("ai: слот %q: %w", c.slot, err)
	}
	var lastErr error
	attempts := 0
	for attempt := 1; attempt <= c.maxAttempts; attempt++ {
		attempts = attempt
		if attempt > 1 {
			// Экспоненциальная пауза перед повторной попыткой (Шаг 13).
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("ai: слот %q: прервано перед попыткой %d: %w", c.slot, attempt, ctx.Err())
			case <-time.After(c.backoff(attempt - 1)):
			}
		}
		res, err := c.once(ctx, req, stream, onDelta)
		if err == nil {
			res.Attempts = attempts
			return res, nil
		}
		lastErr = err
		if ctx.Err() != nil || !isRetriable(err) {
			break
		}
	}
	return nil, decorateError(c, attempts, lastErr)
}

// once выполняет одну попытку запроса с таймаутом из конфигурации слота.
func (c *Client) once(ctx context.Context, req Request, stream bool, onDelta func(string)) (*Result, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()

	oreq := c.buildRequest(req, stream)
	if stream {
		return c.streamOnce(attemptCtx, oreq, onDelta)
	}
	return c.completeOnce(attemptCtx, oreq)
}

// timeout возвращает таймаут одной попытки из конфигурации слота.
func (c *Client) timeout() time.Duration {
	if c.provider.TimeoutSec > 0 {
		return time.Duration(c.provider.TimeoutSec) * time.Second
	}
	return DefaultTimeoutSec * time.Second
}

// buildRequest собирает OpenAI-совместимый запрос из слота и запроса вызывающего кода.
func (c *Client) buildRequest(req Request, stream bool) openai.ChatCompletionRequest {
	messages := make([]openai.ChatCompletionMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		messages = append(messages, openai.ChatCompletionMessage{Role: m.Role, Content: m.Content})
	}
	effort := strings.TrimSpace(req.ReasoningEffort)
	if effort == "" {
		effort = strings.TrimSpace(c.provider.ReasoningEffort)
	}
	oreq := openai.ChatCompletionRequest{
		Model:           c.provider.ModelID,
		Messages:        messages,
		MaxTokens:       req.MaxTokens,
		ReasoningEffort: effort,
		Stream:          stream,
	}
	if stream {
		// Подсчёт токенов стрима: сервер присылает usage финальным чанком.
		oreq.StreamOptions = &openai.StreamOptions{IncludeUsage: true}
	}
	return oreq
}

// completeOnce — однократный (непотоковый) запрос с контролем finish_reason.
func (c *Client) completeOnce(ctx context.Context, oreq openai.ChatCompletionRequest) (*Result, error) {
	resp, err := c.client.CreateChatCompletion(ctx, oreq)
	if err != nil {
		return nil, err
	}
	if len(resp.Choices) == 0 {
		return nil, fmt.Errorf("ai: слот %q: сервер вернул ответ без вариантов completions", c.slot)
	}
	choice := resp.Choices[0]
	if choice.FinishReason != openai.FinishReasonStop {
		return nil, c.finishReasonError(choice.FinishReason)
	}
	return &Result{
		Content: choice.Message.Content,
		Usage: Usage{
			PromptTokens:     resp.Usage.PromptTokens,
			CompletionTokens: resp.Usage.CompletionTokens,
			TotalTokens:      resp.Usage.TotalTokens,
		},
	}, nil
}

// streamOnce — однократный SSE-стриминг: чанки прогресса уходят в onDelta,
// текст склеивается, токены берутся из usage-чанка; стрим без финального
// finish_reason или с finish_reason != "stop" отклоняется целиком.
func (c *Client) streamOnce(ctx context.Context, oreq openai.ChatCompletionRequest, onDelta func(string)) (*Result, error) {
	stream, err := c.client.CreateChatCompletionStream(ctx, oreq)
	if err != nil {
		return nil, err
	}
	defer stream.Close()

	var content strings.Builder
	usage := Usage{}
	finishReason := ""
	sawFinish := false
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("ai: слот %q: сбой чтения стрима: %w", c.slot, err)
		}
		if chunk.Usage != nil {
			usage = Usage{
				PromptTokens:     chunk.Usage.PromptTokens,
				CompletionTokens: chunk.Usage.CompletionTokens,
				TotalTokens:      chunk.Usage.TotalTokens,
			}
		}
		for _, choice := range chunk.Choices {
			if choice.FinishReason != "" {
				sawFinish = true
				finishReason = string(choice.FinishReason)
			}
			if choice.Delta.Content == "" {
				continue
			}
			content.WriteString(choice.Delta.Content)
			if onDelta != nil {
				onDelta(choice.Delta.Content)
			}
		}
	}
	if !sawFinish {
		return nil, fmt.Errorf("%w: слот %q: стрим завершился без finish_reason", ErrBadFinishReason, c.slot)
	}
	if openai.FinishReason(finishReason) != openai.FinishReasonStop {
		return nil, c.finishReasonError(openai.FinishReason(finishReason))
	}
	return &Result{Content: content.String(), Usage: usage}, nil
}

// finishReasonError формует ошибку жёсткого отказа по finish_reason.
func (c *Client) finishReasonError(reason openai.FinishReason) error {
	if reason == openai.FinishReasonLength {
		// Шаг 13 / CRITICAL_REQUIREMENTS.md §4: обрезанный ответ отбрасывается
		// целиком; автопочинка частичного JSON запрещена.
		return fmt.Errorf("%w: слот %q", ErrResponseTruncated, c.slot)
	}
	shown := strings.TrimSpace(string(reason))
	if shown == "" {
		shown = "(пусто)"
	}
	return fmt.Errorf("%w: слот %q, получен %q", ErrBadFinishReason, c.slot, shown)
}

// decodeStrictJSON декодирует строку ответа модели как строгий JSON:
// DisallowUnknownFields и запрет любых данных после первого значения.
func decodeStrictJSON(slot, content string, out any) error {
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("%w: слот %q: пустой ответ модели", ErrStrictJSON, slot)
	}
	dec := json.NewDecoder(strings.NewReader(content))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("%w: слот %q: %w", ErrStrictJSON, slot, err)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: слот %q: после JSON-значения следуют лишние данные", ErrStrictJSON, slot)
	}
	return nil
}

// validateRequest проверяет запрос до отправки (экономия попыток и понятные ошибки).
func validateRequest(req Request) error {
	if len(req.Messages) == 0 {
		return errors.New("пустой список сообщений")
	}
	for i, m := range req.Messages {
		if strings.TrimSpace(m.Role) == "" {
			return fmt.Errorf("сообщение #%d: пуста роль", i)
		}
	}
	return nil
}

// defaultBackoff — экспоненциальная пауза с равным джиттером: попытка n ждёт
// около base * 2^(n-1), равномерно в [d/2, d) — джиттер гасит одновременные
// повторы параллельных слотов (P3-6).
//
// shortcut: go-openai APIError/RequestError не несут заголовков ответа, поэтому
// Retry-After сервера здесь не учитывается (экспоненциальная пауза его
// заменяет); апгрейд — при появлении заголовков в библиотеке или собственном
// RoundTripper, сохраняющем Retry-After.
func defaultBackoff(retry int) time.Duration {
	d := defaultBackoffBase
	for i := 1; i < retry; i++ {
		d *= 2
	}
	half := d / 2
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

// isRetriable классифицирует ошибку попытки. Ретраю (Шаг 13: «при сетевых
// сбоях») подлежат: обрывы соединения и сетевые таймауты транспорта, обрывы
// стрима, ответы 5xx и 429. Не ретраятся: отмена/дедлайн контекста, ошибки
// валидности ответа и клиентские ошибки 4xx.
func isRetriable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, ErrResponseTruncated) || errors.Is(err, ErrBadFinishReason) || errors.Is(err, ErrStrictJSON) {
		return false
	}
	var apiErr *openai.APIError
	if errors.As(err, &apiErr) {
		return retriableStatus(apiErr.HTTPStatusCode)
	}
	var reqErr *openai.RequestError
	if errors.As(err, &reqErr) {
		return retriableStatus(reqErr.HTTPStatusCode)
	}
	// Сетевые ошибки транспорта: connection refused, DNS, i/o timeout,
	// обрыв соединения в середине стрима (включая *url.Error).
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe)
}

// retriableStatus — ретраю подлежат 429 (исчерпание лимита) и 5xx (сбой сервера).
func retriableStatus(code int) bool {
	return code == http.StatusTooManyRequests || code >= http.StatusInternalServerError
}

// decorateError оборачивает итоговую ошибку понятным контекстом слота:
// недоступность эндпоинта после исчерпания попыток — отдельный sentinel.
func decorateError(c *Client, attempts int, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrResponseTruncated) || errors.Is(err, ErrBadFinishReason) || errors.Is(err, ErrStrictJSON) {
		return err // ошибка уже содержит контекст слота
	}
	if isRetriable(err) && attempts >= c.maxAttempts {
		return fmt.Errorf("%w: слот %q (%s), попыток: %d, последняя ошибка: %w",
			ErrEndpointUnavailable, c.slot, c.provider.BaseURL, attempts, err)
	}
	return fmt.Errorf("ai: слот %q (%s): %w", c.slot, c.provider.BaseURL, err)
}
