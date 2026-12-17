package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"siteforge/internal/config"
)

// Тесты Шага 13 работают исключительно на локальных httptest-серверах:
// реальные запросы на :8080 (локальный сервер инференса) и в облако из
// тестов запрещены.

const testJSONResponse = `{"name":"Школа №1","phone":"+7 000 000-00-00"}`

// patchResult — тестовая структура строгого JSON-ответа модели.
type patchResult struct {
	Name  string `json:"name"`
	Phone string `json:"phone"`
}

// testProvider — провайдер тестового слота, нацеленный на локальный
// httptest-сервер (base_url вида http://127.0.0.1:PORT/v1).
func testProvider(baseURL string) config.Provider {
	return config.Provider{
		Type:            config.DefaultProviderType,
		BaseURL:         baseURL + "/v1",
		APIKey:          "local",
		ModelID:         "test-model",
		TimeoutSec:      5,
		ReasoningEffort: "low",
	}
}

// newTestClient — клиент тестового слота с ускоренным бэкoффом: тесты не
// должны ждать реальных экспоненциальных пауз ретраев.
func newTestClient(t *testing.T, provider config.Provider) *Client {
	t.Helper()
	client, err := NewClient("test-slot", provider)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.backoff = func(int) time.Duration { return time.Millisecond }
	return client
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("сборка тестового JSON: %v", err)
	}
	return data
}

// completionBody — тело успешного ответа OpenAI-совместимого /v1/chat/completions
// с фиксированным счётчиком токенов 10/5/15.
func completionBody(t *testing.T, content, finishReason string) []byte {
	t.Helper()
	return mustMarshal(t, map[string]any{
		"id":      "chatcmpl-test",
		"object":  "chat.completion",
		"created": 1700000000,
		"model":   "test-model",
		"choices": []any{map[string]any{
			"index":         0,
			"finish_reason": finishReason,
			"message":       map[string]any{"role": "assistant", "content": content},
		}},
		"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	})
}

// errorBody — тело ошибочного ответа по схеме {"error": {...}}.
func errorBody(t *testing.T, message string) []byte {
	t.Helper()
	return mustMarshal(t, map[string]any{
		"error": map[string]any{"message": message, "type": "server_error"},
	})
}

// sseChunk — чанк стрима chat.completion.chunk; usage передаётся отдельным
// последним чанком с пустым choices (схема include_usage).
func sseChunk(t *testing.T, content, finishReason string, usage map[string]any) []byte {
	t.Helper()
	chunk := map[string]any{
		"id":      "chatcmpl-stream",
		"object":  "chat.completion.chunk",
		"created": 1700000000,
		"model":   "test-model",
		"choices": []any{},
	}
	if content != "" || finishReason != "" {
		delta := map[string]any{}
		if content != "" {
			delta["content"] = content
		}
		choice := map[string]any{"index": 0, "delta": delta}
		if finishReason != "" {
			choice["finish_reason"] = finishReason
		}
		chunk["choices"] = append(chunk["choices"].([]any), choice)
	}
	if usage != nil {
		chunk["usage"] = usage
	}
	return mustMarshal(t, chunk)
}

// writeSSE — рассылка чанков стрима и завершающего события [DONE].
func writeSSE(t *testing.T, w http.ResponseWriter, chunks ...[]byte) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher, ok := w.(http.Flusher)
	if !ok {
		t.Fatalf("httptest: ResponseWriter не поддерживает Flush")
	}
	for _, data := range chunks {
		fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}

// dropConnection — обрыв TCP-соединения без ответа (сетевой сбой, ретрай).
func dropConnection(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		t.Errorf("httptest: ResponseWriter не поддерживает Hijack")
		return
	}
	conn, _, err := hijacker.Hijack()
	if err != nil {
		t.Errorf("httptest: Hijack: %v", err)
		return
	}
	if err := conn.Close(); err != nil {
		t.Errorf("httptest: закрытие соединения: %v", err)
	}
}

func testRequest() Request {
	return Request{Messages: []Message{
		{Role: RoleSystem, Content: "ты безопасный патчер"},
		{Role: RoleUser, Content: "верни строгий JSON"},
	}}
}

// TestCompleteJSONHappyPath — успешный структурированный запрос: строгий
// декодинг, подсчёт токенов, состав запроса (метод, путь, Bearer-токен,
// модель, reasoning_effort слота, порядок сообщений, max_tokens).
func TestCompleteJSONHappyPath(t *testing.T) {
	var (
		requests   int32
		gotMethod  string
		gotPath    string
		gotAuth    string
		gotModel   string
		gotEffort  string
		gotMaxTok  float64
		gotStream  bool
		gotMessage []map[string]string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		var body struct {
			Model           string              `json:"model"`
			Messages        []map[string]string `json:"messages"`
			ReasoningEffort string              `json:"reasoning_effort"`
			MaxTokens       float64             `json:"max_tokens"`
			Stream          bool                `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("разбор тела запроса: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		gotModel, gotEffort = body.Model, body.ReasoningEffort
		gotMaxTok, gotStream, gotMessage = body.MaxTokens, body.Stream, body.Messages
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(completionBody(t, testJSONResponse, "stop")); err != nil {
			t.Errorf("запись ответа тестового сервера: %v", err)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, testProvider(srv.URL))
	var out patchResult
	res, err := client.CompleteJSON(context.Background(), Request{
		Messages:  testRequest().Messages,
		MaxTokens: 512,
	}, &out)
	if err != nil {
		t.Fatalf("CompleteJSON: %v", err)
	}

	if out.Name != "Школа №1" || out.Phone != "+7 000 000-00-00" {
		t.Errorf("декодированный ответ = %+v, ожидалось name=%q phone=%q", out, "Школа №1", "+7 000 000-00-00")
	}
	if res.Content != testJSONResponse {
		t.Errorf("Result.Content = %q, ожидалось %q", res.Content, testJSONResponse)
	}
	if res.Usage != (Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}) {
		t.Errorf("Result.Usage = %+v, ожидалось 10/5/15", res.Usage)
	}
	if res.Attempts != 1 {
		t.Errorf("Result.Attempts = %d, ожидалось 1", res.Attempts)
	}
	if got := atomic.LoadInt32(&requests); got != 1 {
		t.Errorf("запросов к серверу = %d, ожидалось 1", got)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/chat/completions" {
		t.Errorf("запрос %s %s, ожидалось POST /v1/chat/completions", gotMethod, gotPath)
	}
	if gotAuth != "Bearer local" {
		t.Errorf("Authorization = %q, ожидалось %q", gotAuth, "Bearer local")
	}
	if gotModel != "test-model" {
		t.Errorf("model = %q, ожидалось %q", gotModel, "test-model")
	}
	if gotEffort != "low" {
		t.Errorf("reasoning_effort = %q, ожидалось %q (из конфигурации слота)", gotEffort, "low")
	}
	if gotMaxTok != 512 {
		t.Errorf("max_tokens = %v, ожидалось 512", gotMaxTok)
	}
	if gotStream {
		t.Errorf("CompleteJSON не должен устанавливать stream=true")
	}
	if len(gotMessage) != 2 || gotMessage[0]["role"] != RoleSystem || gotMessage[1]["role"] != RoleUser {
		t.Errorf("сообщения запроса = %v, ожидалось [system, user]", gotMessage)
	}
}

// TestCompleteJSONRejectsTruncatedResponse — finish_reason "length": ответ
// отбрасывается целиком без автопочинки, ретраю не подлежит (1 попытка).
func TestCompleteJSONRejectsTruncatedResponse(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(completionBody(t, `{"name":"оборванный`, "length")); err != nil {
			t.Errorf("запись ответа тестового сервера: %v", err)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, testProvider(srv.URL))
	var out patchResult
	res, err := client.CompleteJSON(context.Background(), testRequest(), &out)
	if err == nil {
		t.Fatalf("ожидалась ошибка отклонения обрезанного ответа, получен успех: %+v", res)
	}
	if !errors.Is(err, ErrResponseTruncated) {
		t.Errorf("ошибка = %v, должна оборачивать ErrResponseTruncated", err)
	}
	if res != nil {
		t.Errorf("обрезанный ответ должен отбрасываться целиком, получен %+v", res)
	}
	if got := atomic.LoadInt32(&requests); got != 1 {
		t.Errorf("запросов к серверу = %d, ожидалось 1 (ретраи только при сетевых сбоях)", got)
	}
}

// TestCompleteJSONRejectsBadFinishReason — finish_reason, отличный от "stop"
// (content_filter, tool_calls, пустой), отклоняется с ErrBadFinishReason.
func TestCompleteJSONRejectsBadFinishReason(t *testing.T) {
	for _, reason := range []string{"content_filter", "tool_calls", ""} {
		t.Run("finish_reason="+reason, func(t *testing.T) {
			var requests int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&requests, 1)
				w.Header().Set("Content-Type", "application/json")
				if _, err := w.Write(completionBody(t, testJSONResponse, reason)); err != nil {
					t.Errorf("запись ответа тестового сервера: %v", err)
				}
			}))
			defer srv.Close()

			client := newTestClient(t, testProvider(srv.URL))
			var out patchResult
			res, err := client.CompleteJSON(context.Background(), testRequest(), &out)
			if err == nil {
				t.Fatalf("ожидалась ошибка, получен успех: %+v", res)
			}
			if !errors.Is(err, ErrBadFinishReason) {
				t.Errorf("ошибка = %v, должна оборачивать ErrBadFinishReason", err)
			}
			if got := atomic.LoadInt32(&requests); got != 1 {
				t.Errorf("запросов к серверу = %d, ожидалось 1", got)
			}
		})
	}
}

// TestCompleteJSONRejectsUnknownFields — лишние поля JSON отклоняются
// декодером с DisallowUnknownFields().
func TestCompleteJSONRejectsUnknownFields(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(completionBody(t, `{"name":"Школа","surprise":42}`, "stop")); err != nil {
			t.Errorf("запись ответа тестового сервера: %v", err)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, testProvider(srv.URL))
	var out patchResult
	res, err := client.CompleteJSON(context.Background(), testRequest(), &out)
	if err == nil {
		t.Fatalf("ожидалась ошибка лишних полей, получен успех: %+v", res)
	}
	if !errors.Is(err, ErrStrictJSON) {
		t.Errorf("ошибка = %v, должна оборачивать ErrStrictJSON", err)
	}
	if res != nil {
		t.Errorf("при ошибке валидации результат должен быть nil, получен %+v", res)
	}
}

// TestCompleteJSONRejectsMalformedContent — невалидный JSON, пустой ответ,
// мусор после JSON-значения и несовпадение типов отклоняются строго.
func TestCompleteJSONRejectsMalformedContent(t *testing.T) {
	cases := map[string]string{
		"не JSON":               "совсем не JSON",
		"пустой ответ":          "",
		"лишнее значение":       `{"name":"a"} {"phone":"b"}`,
		"мусор после JSON":      `{"name":"a"} мусор`,
		"несовпадение типа":     `{"name":42}`,
		"массив вместо объекта": `[{"name":"a"}]`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if _, err := w.Write(completionBody(t, content, "stop")); err != nil {
					t.Errorf("запись ответа тестового сервера: %v", err)
				}
			}))
			defer srv.Close()

			client := newTestClient(t, testProvider(srv.URL))
			var out patchResult
			res, err := client.CompleteJSON(context.Background(), testRequest(), &out)
			if err == nil {
				t.Fatalf("ожидалась ошибка строгого JSON, получен успех: %+v", res)
			}
			if !errors.Is(err, ErrStrictJSON) {
				t.Errorf("ошибка = %v, должна оборачивать ErrStrictJSON", err)
			}
			if res != nil {
				t.Errorf("при ошибке валидации результат должен быть nil, получен %+v", res)
			}
		})
	}
}

// TestCompleteJSONRetriesNetworkFailure — обрыв соединения без ответа на
// первой попытке: ретрай с экспоненциальной паузой, вторая попытка успешна.
func TestCompleteJSONRetriesNetworkFailure(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&requests, 1) == 1 {
			dropConnection(t, w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(completionBody(t, testJSONResponse, "stop")); err != nil {
			t.Errorf("запись ответа тестового сервера: %v", err)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, testProvider(srv.URL))
	var out patchResult
	res, err := client.CompleteJSON(context.Background(), testRequest(), &out)
	if err != nil {
		t.Fatalf("CompleteJSON после ретрая: %v", err)
	}
	if res.Attempts != 2 {
		t.Errorf("Result.Attempts = %d, ожидалось 2", res.Attempts)
	}
	if out.Name != "Школа №1" {
		t.Errorf("декодированный ответ = %+v, ожидалось name=%q", out, "Школа №1")
	}
	if got := atomic.LoadInt32(&requests); got != 2 {
		t.Errorf("запросов к серверу = %d, ожидалось 2", got)
	}
}

// TestEndpointUnavailableAfterMaxAttempts — эндпоинт стабильно обрывает
// соединение: после исчерпания попыток (до 2) возвращается понятная ошибка
// недоступности с именем слота и адресом.
func TestEndpointUnavailableAfterMaxAttempts(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		dropConnection(t, w)
	}))
	defer srv.Close()

	client := newTestClient(t, testProvider(srv.URL))
	var out patchResult
	res, err := client.CompleteJSON(context.Background(), testRequest(), &out)
	if err == nil {
		t.Fatalf("ожидалась ошибка недоступности, получен успех: %+v", res)
	}
	if !errors.Is(err, ErrEndpointUnavailable) {
		t.Errorf("ошибка = %v, должна оборачивать ErrEndpointUnavailable", err)
	}
	if !strings.Contains(err.Error(), "test-slot") || !strings.Contains(err.Error(), srv.URL) {
		t.Errorf("ошибка должна содержать слот и адрес эндпоинта, получено: %v", err)
	}
	if res != nil {
		t.Errorf("при ошибке результат должен быть nil, получен %+v", res)
	}
	if got := atomic.LoadInt32(&requests); got != int32(DefaultMaxAttempts) {
		t.Errorf("запросов к серверу = %d, ожидалось %d (до 2 попыток)", got, DefaultMaxAttempts)
	}
}

// TestRetriesOnServerError — ответы 5xx и 429 считаются сетевым сбоем
// сервера и подлежат ретраю; вторая попытка успешна.
func TestRetriesOnServerError(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusTooManyRequests} {
		t.Run(fmt.Sprintf("HTTP %d", status), func(t *testing.T) {
			var requests int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if atomic.AddInt32(&requests, 1) == 1 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					if _, err := w.Write(errorBody(t, "временный сбой")); err != nil {
						t.Errorf("запись ответа тестового сервера: %v", err)
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if _, err := w.Write(completionBody(t, testJSONResponse, "stop")); err != nil {
					t.Errorf("запись ответа тестового сервера: %v", err)
				}
			}))
			defer srv.Close()

			client := newTestClient(t, testProvider(srv.URL))
			var out patchResult
			res, err := client.CompleteJSON(context.Background(), testRequest(), &out)
			if err != nil {
				t.Fatalf("CompleteJSON после ретрая на HTTP %d: %v", status, err)
			}
			if res.Attempts != 2 {
				t.Errorf("Result.Attempts = %d, ожидалось 2", res.Attempts)
			}
			if got := atomic.LoadInt32(&requests); got != 2 {
				t.Errorf("запросов к серверу = %d, ожидалось 2", got)
			}
		})
	}
}

// TestNoRetryOnClientError — клиентские ошибки 4xx (400/401/404) ретраю не
// подлежат: одна попытка и понятная ошибка со статусом.
func TestNoRetryOnClientError(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound} {
		t.Run(fmt.Sprintf("HTTP %d", status), func(t *testing.T) {
			var requests int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&requests, 1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				if _, err := w.Write(errorBody(t, "ошибка запроса")); err != nil {
					t.Errorf("запись ответа тестового сервера: %v", err)
				}
			}))
			defer srv.Close()

			client := newTestClient(t, testProvider(srv.URL))
			var out patchResult
			res, err := client.CompleteJSON(context.Background(), testRequest(), &out)
			if err == nil {
				t.Fatalf("ожидалась ошибка HTTP %d, получен успех: %+v", status, res)
			}
			if errors.Is(err, ErrEndpointUnavailable) {
				t.Errorf("клиентская ошибка HTTP %d не должна классифицироваться как недоступность эндпоинта: %v", status, err)
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("%d", status)) {
				t.Errorf("ошибка должна содержать статус %d, получено: %v", status, err)
			}
			if got := atomic.LoadInt32(&requests); got != 1 {
				t.Errorf("запросов к серверу = %d, ожидалось 1 (без ретрая)", got)
			}
		})
	}
}

// TestContextTimeoutFromProvider — таймаут попытки берётся из timeout_sec
// слота: зависший сервер отклоняется по дедлайну контекста, без ретрая.
func TestContextTimeoutFromProvider(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		// Тело запроса должно быть прочитано: иначе net/http не запускает
		// фоновое чтение соединения и обрыв клиента по дедлайну не
		// отрабатывается через r.Context() (замедляет закрытие теста).
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Errorf("чтение тела запроса: %v", err)
		}
		select {
		case <-time.After(3 * time.Second):
		case <-r.Context().Done():
			// Клиент отменил запрос по дедлайну — хэндлер завершается.
		}
	}))
	defer srv.Close()

	provider := testProvider(srv.URL)
	provider.TimeoutSec = 1
	client := newTestClient(t, provider)

	var out patchResult
	res, err := client.CompleteJSON(context.Background(), testRequest(), &out)
	if err == nil {
		t.Fatalf("ожидалась ошибка таймаута, получен успех: %+v", res)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("ошибка = %v, должна оборачивать context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "test-slot") {
		t.Errorf("ошибка должна содержать имя слота, получено: %v", err)
	}
	if got := atomic.LoadInt32(&requests); got != 1 {
		t.Errorf("запросов к серверу = %d, ожидалось 1 (таймаут не ретраится)", got)
	}
}

// TestCanceledContextNotRetried — отменённый вызывающим контекст запрос
// не ретраится и не доходит до сервера.
func TestCanceledContextNotRetried(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(completionBody(t, testJSONResponse, "stop")); err != nil {
			t.Errorf("запись ответа тестового сервера: %v", err)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, testProvider(srv.URL))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var out patchResult
	res, err := client.CompleteJSON(ctx, testRequest(), &out)
	if err == nil {
		t.Fatalf("ожидалась ошибка отменённого контекста, получен успех: %+v", res)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("ошибка = %v, должна оборачивать context.Canceled", err)
	}
	if got := atomic.LoadInt32(&requests); got != 0 {
		t.Errorf("запросов к серверу = %d, ожидалось 0 (отмена не ретраится)", got)
	}
}

// TestCompleteTextStreamAggregatesAndCountsTokens — SSE-стриминг: чанки
// прогресса уходят в onDelta, текст склеивается, токены берутся из финального
// usage-чанка, запрос содержит stream=true и stream_options.include_usage.
func TestCompleteTextStreamAggregatesAndCountsTokens(t *testing.T) {
	var (
		requests  int32
		gotStream bool
		gotOpts   map[string]bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		var body struct {
			Stream        bool `json:"stream"`
			StreamOptions *struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("разбор тела запроса: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		gotStream, gotOpts = body.Stream, nil
		if body.StreamOptions != nil {
			gotOpts = map[string]bool{"include_usage": body.StreamOptions.IncludeUsage}
		}
		writeSSE(t, w,
			sseChunk(t, "Привет, ", "", nil),
			sseChunk(t, "это стрим", "", nil),
			sseChunk(t, "", "stop", nil),
			sseChunk(t, "", "", map[string]any{"prompt_tokens": 7, "completion_tokens": 3, "total_tokens": 10}),
		)
	}))
	defer srv.Close()

	client := newTestClient(t, testProvider(srv.URL))
	var deltas []string
	res, err := client.CompleteText(context.Background(), testRequest(), func(chunk string) {
		deltas = append(deltas, chunk)
	})
	if err != nil {
		t.Fatalf("CompleteText: %v", err)
	}
	if res.Content != "Привет, это стрим" {
		t.Errorf("Result.Content = %q, ожидалось %q", res.Content, "Привет, это стрим")
	}
	if res.Usage != (Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10}) {
		t.Errorf("Result.Usage = %+v, ожидалось 7/3/10", res.Usage)
	}
	if res.Attempts != 1 {
		t.Errorf("Result.Attempts = %d, ожидалось 1", res.Attempts)
	}
	if len(deltas) != 2 || deltas[0] != "Привет, " || deltas[1] != "это стрим" {
		t.Errorf("onDelta получил %v, ожидалось [\"Привет, \" \"это стрим\"]", deltas)
	}
	if !gotStream {
		t.Errorf("запрос должен содержать stream=true")
	}
	if !gotOpts["include_usage"] {
		t.Errorf("запрос должен содержать stream_options.include_usage=true, получено %v", gotOpts)
	}
	if got := atomic.LoadInt32(&requests); got != 1 {
		t.Errorf("запросов к серверу = %d, ожидалось 1", got)
	}
}

// TestCompleteTextRejectsTruncatedStream — стрим с finish_reason "length"
// отклоняется целиком (ErrResponseTruncated), результат не возвращается.
func TestCompleteTextRejectsTruncatedStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSE(t, w,
			sseChunk(t, `{"name":"оборванный`, "", nil),
			sseChunk(t, "", "length", nil),
		)
	}))
	defer srv.Close()

	client := newTestClient(t, testProvider(srv.URL))
	res, err := client.CompleteText(context.Background(), testRequest(), nil)
	if err == nil {
		t.Fatalf("ожидалось отклонение обрезанного стрима, получен успех: %+v", res)
	}
	if !errors.Is(err, ErrResponseTruncated) {
		t.Errorf("ошибка = %v, должна оборачивать ErrResponseTruncated", err)
	}
	if res != nil {
		t.Errorf("обрезанный стрим должен отбрасываться целиком, получен %+v", res)
	}
}

// TestCompleteTextRejectsStreamWithoutFinishReason — стрим завершился без
// finish_reason (обрыв после контента): строгий отказ ErrBadFinishReason.
func TestCompleteTextRejectsStreamWithoutFinishReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSE(t, w,
			sseChunk(t, "текст без финала", "", nil),
			sseChunk(t, "и продолжение", "", nil),
		)
	}))
	defer srv.Close()

	client := newTestClient(t, testProvider(srv.URL))
	res, err := client.CompleteText(context.Background(), testRequest(), nil)
	if err == nil {
		t.Fatalf("ожидалась ошибка, получен успех: %+v", res)
	}
	if !errors.Is(err, ErrBadFinishReason) {
		t.Errorf("ошибка = %v, должна оборачивать ErrBadFinishReason", err)
	}
	if !strings.Contains(err.Error(), "finish_reason") {
		t.Errorf("ошибка должна упоминать finish_reason, получено: %v", err)
	}
	if res != nil {
		t.Errorf("при ошибке результат должен быть nil, получен %+v", res)
	}
}

// TestCompleteTextRetriesDroppedStream — обрыв стрима посередине (RST)
// классифицируется как сетевой сбой: ретрай, вторая попытка успешна.
func TestCompleteTextRetriesDroppedStream(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&requests, 1) == 1 {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("httptest: ResponseWriter не поддерживает Hijack")
				return
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				t.Errorf("httptest: Hijack: %v", err)
				return
			}
			tcpConn, ok := conn.(*net.TCPConn)
			if !ok {
				t.Errorf("httptest: соединение не является TCP")
				conn.Close()
				return
			}
			head := "HTTP/1.1 200 OK\r\n" +
				"Content-Type: text/event-stream\r\n" +
				"Cache-Control: no-cache\r\n\r\n" +
				`data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"test-model","choices":[{"index":0,"delta":{"content":"частично"}}]}` + "\r\n\r\n"
			if _, err := conn.Write([]byte(head)); err != nil {
				t.Errorf("httptest: запись обрываемого стрима: %v", err)
			}
			// SetLinger(0) — закрыть соединение с RST, а не честным FIN:
			// клиент обязан получить сетевую ошибку, а не io.EOF.
			if err := tcpConn.SetLinger(0); err != nil {
				t.Errorf("httptest: SetLinger: %v", err)
			}
			conn.Close()
			return
		}
		writeSSE(t, w,
			sseChunk(t, "полный ", "", nil),
			sseChunk(t, "ответ", "", nil),
			sseChunk(t, "", "stop", nil),
			sseChunk(t, "", "", map[string]any{"prompt_tokens": 4, "completion_tokens": 2, "total_tokens": 6}),
		)
	}))
	defer srv.Close()

	client := newTestClient(t, testProvider(srv.URL))
	res, err := client.CompleteText(context.Background(), testRequest(), nil)
	if err != nil {
		t.Fatalf("CompleteText после ретрая обрываемого стрима: %v", err)
	}
	if res.Content != "полный ответ" {
		t.Errorf("Result.Content = %q, ожидалось %q", res.Content, "полный ответ")
	}
	if res.Attempts != 2 {
		t.Errorf("Result.Attempts = %d, ожидалось 2", res.Attempts)
	}
	if res.Usage != (Usage{PromptTokens: 4, CompletionTokens: 2, TotalTokens: 6}) {
		t.Errorf("Result.Usage = %+v, ожидалось 4/2/6", res.Usage)
	}
	if got := atomic.LoadInt32(&requests); got != 2 {
		t.Errorf("запросов к серверу = %d, ожидалось 2", got)
	}
}

// TestPoolRoutesSlotsByRole — пул маршрутизирует запросы по настроенным
// слотам: Worker()/Architect() обращаются к своим эндпоинтам, произвольный
// слот доступен по имени, неизвестный слот даёт ErrSlotNotConfigured.
func TestPoolRoutesSlotsByRole(t *testing.T) {
	newSlotServer := func(slotName string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(completionBody(t, fmt.Sprintf(`{"slot":%q}`, slotName), "stop")); err != nil {
				t.Errorf("запись ответа тестового сервера: %v", err)
			}
		}))
	}
	workerSrv := newSlotServer("worker")
	defer workerSrv.Close()
	architectSrv := newSlotServer("architect")
	defer architectSrv.Close()

	cfg := config.Default()
	slot := cfg.Providers[config.DefaultWorkerSlot]
	slot.BaseURL = workerSrv.URL + "/v1"
	slot.ModelID = "worker-model"
	slot.TimeoutSec = 5
	cfg.Providers[config.DefaultWorkerSlot] = slot
	slot = cfg.Providers[config.DefaultArchitectSlot]
	slot.BaseURL = architectSrv.URL + "/v1"
	slot.APIKey = "cloud-key"
	slot.ModelID = "architect-model"
	slot.TimeoutSec = 5
	cfg.Providers[config.DefaultArchitectSlot] = slot

	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}

	worker, err := pool.Worker()
	if err != nil {
		t.Fatalf("pool.Worker(): %v", err)
	}
	var workerOut struct {
		Slot string `json:"slot"`
	}
	if _, err := worker.CompleteJSON(context.Background(), testRequest(), &workerOut); err != nil {
		t.Fatalf("Worker().CompleteJSON: %v", err)
	}
	if workerOut.Slot != "worker" {
		t.Errorf("Worker обратился к %q, ожидалось слот worker", workerOut.Slot)
	}

	architect, err := pool.Architect()
	if err != nil {
		t.Fatalf("pool.Architect(): %v", err)
	}
	var architectOut struct {
		Slot string `json:"slot"`
	}
	if _, err := architect.CompleteJSON(context.Background(), testRequest(), &architectOut); err != nil {
		t.Fatalf("Architect().CompleteJSON: %v", err)
	}
	if architectOut.Slot != "architect" {
		t.Errorf("Architect обратился к %q, ожидалось слот architect", architectOut.Slot)
	}

	byName, err := pool.Client(config.DefaultWorkerSlot)
	if err != nil {
		t.Fatalf("pool.Client(%q): %v", config.DefaultWorkerSlot, err)
	}
	var byNameOut struct {
		Slot string `json:"slot"`
	}
	if _, err := byName.CompleteJSON(context.Background(), testRequest(), &byNameOut); err != nil {
		t.Fatalf("Client(%q).CompleteJSON: %v", config.DefaultWorkerSlot, err)
	}
	if byNameOut.Slot != "worker" {
		t.Errorf("слот по имени обратился к %q, ожидалось worker", byNameOut.Slot)
	}

	if _, err := pool.Client("qa"); !errors.Is(err, ErrSlotNotConfigured) {
		t.Errorf("pool.Client(\"qa\") = %v, ожидался ErrSlotNotConfigured", err)
	}
}

// TestPoolSkipsUnconfiguredSlot — слот с пустым base_url (облачный до
// заполнения в UI) в пул не попадает: роль architect отчитывается
// ErrSlotNotConfigured, worker продолжает работать.
func TestPoolSkipsUnconfiguredSlot(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(completionBody(t, testJSONResponse, "stop")); err != nil {
			t.Errorf("запись ответа тестового сервера: %v", err)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	slot := cfg.Providers[config.DefaultWorkerSlot]
	slot.BaseURL = srv.URL + "/v1"
	slot.ModelID = "worker-model"
	slot.TimeoutSec = 5
	cfg.Providers[config.DefaultWorkerSlot] = slot
	// cloud_architect остаётся с пустым base_url — слот не настроен.

	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	if _, err := pool.Architect(); !errors.Is(err, ErrSlotNotConfigured) {
		t.Errorf("pool.Architect() = %v, ожидался ErrSlotNotConfigured", err)
	}
	worker, err := pool.Worker()
	if err != nil {
		t.Fatalf("pool.Worker(): %v", err)
	}
	var out patchResult
	if _, err := worker.CompleteJSON(context.Background(), testRequest(), &out); err != nil {
		t.Fatalf("Worker().CompleteJSON: %v", err)
	}
}

// TestPoolRequiresModelID — слот с base_url, но без model_id не создаётся:
// NewPool отчитывается понятной ошибкой (требуется автодетект).
func TestPoolRequiresModelID(t *testing.T) {
	cfg := config.Default()
	slot := cfg.Providers[config.DefaultWorkerSlot]
	slot.ModelID = "" // автодетект не выполнялся
	cfg.Providers[config.DefaultWorkerSlot] = slot

	if _, err := NewPool(cfg); err == nil {
		t.Fatalf("ожидалась ошибка отсутствующего model_id, получен успех")
	} else if !strings.Contains(err.Error(), "model_id") {
		t.Errorf("ошибка должна упоминать model_id, получено: %v", err)
	}
}

// TestNewClientValidation — конструктор клиента отклоняет некорректные
// описания слотов с понятными сообщениями.
func TestNewClientValidation(t *testing.T) {
	cases := map[string]struct {
		slot     string
		provider config.Provider
		contains string
	}{
		"пустое имя слота":      {"", config.Provider{BaseURL: "http://127.0.0.1:9/v1", ModelID: "m"}, "имя слота"},
		"пустой base_url":       {"s", config.Provider{ModelID: "m"}, "base_url"},
		"некорректный base_url": {"s", config.Provider{BaseURL: "не url", ModelID: "m"}, "base_url"},
		"пустой model_id":       {"s", config.Provider{BaseURL: "http://127.0.0.1:9/v1"}, "model_id"},
		"чужой тип провайдера":  {"s", config.Provider{Type: "anthropic", BaseURL: "http://127.0.0.1:9/v1", ModelID: "m"}, "тип"},
		"отрицательный таймаут": {"s", config.Provider{BaseURL: "http://127.0.0.1:9/v1", ModelID: "m", TimeoutSec: -1}, "timeout_sec"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := NewClient(tc.slot, tc.provider); err == nil {
				t.Fatalf("ожидалась ошибка, получен успех")
			} else if !strings.Contains(err.Error(), tc.contains) {
				t.Errorf("ошибка должна содержать %q, получено: %v", tc.contains, err)
			}
		})
	}
}

// TestReasoningEffortOverride — reasoning_effort по умолчанию берётся из
// слота, а Request.ReasoningEffort переопределяет его для коротких правок.
func TestReasoningEffortOverride(t *testing.T) {
	cases := map[string]struct {
		requestEffort string
		expected      string
	}{
		"из слота по умолчанию":    {"", "low"},
		"переопределение запросом": {"medium", "medium"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var gotEffort string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					ReasoningEffort string `json:"reasoning_effort"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("разбор тела запроса: %v", err)
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				gotEffort = body.ReasoningEffort
				w.Header().Set("Content-Type", "application/json")
				if _, err := w.Write(completionBody(t, testJSONResponse, "stop")); err != nil {
					t.Errorf("запись ответа тестового сервера: %v", err)
				}
			}))
			defer srv.Close()

			client := newTestClient(t, testProvider(srv.URL))
			var out patchResult
			if _, err := client.CompleteJSON(context.Background(), Request{
				Messages:        testRequest().Messages,
				ReasoningEffort: tc.requestEffort,
			}, &out); err != nil {
				t.Fatalf("CompleteJSON: %v", err)
			}
			if gotEffort != tc.expected {
				t.Errorf("reasoning_effort = %q, ожидалось %q", gotEffort, tc.expected)
			}
		})
	}
}

// TestCompleteJSONRejectsEmptyMessages — пустой список сообщений и сообщение
// без роли отклоняются до отправки запроса на сервер.
func TestCompleteJSONRejectsEmptyMessages(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
	}))
	defer srv.Close()

	client := newTestClient(t, testProvider(srv.URL))
	var out patchResult

	if _, err := client.CompleteJSON(context.Background(), Request{}, &out); err == nil {
		t.Errorf("ожидалась ошибка пустого списка сообщений, получен успех")
	}
	if _, err := client.CompleteJSON(context.Background(), Request{
		Messages: []Message{{Role: "", Content: "привет"}},
	}, &out); err == nil {
		t.Errorf("ожидалась ошибка сообщения без роли, получен успех")
	}
	if _, err := client.CompleteJSON(context.Background(), testRequest(), nil); err == nil {
		t.Errorf("ожидалась ошибка nil-результата (out == nil), получен успех")
	}
	if got := atomic.LoadInt32(&requests); got != 0 {
		t.Errorf("запросов к серверу = %d, ожидалось 0 (валидация до отправки)", got)
	}
}
