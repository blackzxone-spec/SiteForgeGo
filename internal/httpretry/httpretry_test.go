package httpretry

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// zeroJitter — детерминированный джиттер для тестов: пауза без случайности.
func zeroJitter(time.Duration) time.Duration { return 0 }

// fixedJitter — джиттер-identity: пауза сохраняется как вычислена
// (для тестов отмены и экспоненциального роста).
func fixedJitter(d time.Duration) time.Duration { return d }

// tinyOpts — ускоренные опции с детерминированной паузой.
func tinyOpts(attempts int) Options {
	return Options{Attempts: attempts, Base: time.Millisecond, Max: 2 * time.Millisecond, Jitter: zeroJitter}
}

// statusServer — сервер, отвечающий statuses[i] на i-й запрос (последний
// статус повторяется); возвращает сервер и счётчик запросов.
func statusServer(t *testing.T, statuses ...int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(hits.Add(1))
		if n > len(statuses) {
			n = len(statuses)
		}
		w.WriteHeader(statuses[n-1])
		w.Write([]byte("body"))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func get(t *testing.T, srv *httptest.Server) func() (*http.Response, error) {
	t.Helper()
	return func() (*http.Response, error) {
		return http.Get(srv.URL + "/resource")
	}
}

// TestDoRetriesTransientStatuses — 429/500/503 на первом запросе ретраятся:
// вторая попытка успешна, ответ 200 с телом возвращается вызывающему.
func TestDoRetriesTransientStatuses(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv, hits := statusServer(t, status, http.StatusOK)
			resp, err := Do(context.Background(), tinyOpts(3), get(t, srv))
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("статус = %d, ожидался 200", resp.StatusCode)
			}
			if got := hits.Load(); got != 2 {
				t.Errorf("запросов = %d, ожидалось 2", got)
			}
		})
	}
}

// TestDoNoRetryOnOtherStatuses — прочие статусы (успех и клиентские 4xx,
// а также 502 вне списка 429/500/503) ретраю не подлежат: ровно один запрос.
func TestDoNoRetryOnOtherStatuses(t *testing.T) {
	for _, status := range []int{
		http.StatusOK, http.StatusBadRequest, http.StatusUnauthorized,
		http.StatusForbidden, http.StatusNotFound, http.StatusTeapot,
		http.StatusBadGateway, http.StatusGatewayTimeout,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv, hits := statusServer(t, status)
			resp, err := Do(context.Background(), tinyOpts(3), get(t, srv))
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != status {
				t.Errorf("статус = %d, ожидался %d", resp.StatusCode, status)
			}
			if got := hits.Load(); got != 1 {
				t.Errorf("запросов = %d, ожидался 1 (ретрай не положен)", got)
			}
		})
	}
}

// TestDoExhaustsAttempts — устойчивый 503: ровно Attempts запросов,
// возвращается последний ответ (статус и тело читаемы вызывающим кодом).
func TestDoExhaustsAttempts(t *testing.T) {
	const attempts = 4
	srv, hits := statusServer(t, http.StatusServiceUnavailable)
	resp, err := Do(context.Background(), tinyOpts(attempts), get(t, srv))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("статус = %d, ожидался 503", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || len(body) == 0 {
		t.Errorf("тело последнего ответа должно быть читамы: %q, %v", body, err)
	}
	if got := hits.Load(); got != int32(attempts) {
		t.Errorf("запросов = %d, ожидалось %d (потолок попыток)", got, attempts)
	}
}

// TestDoCancelDuringBackoff — отмена контекста во время паузы backoff
// прерывает ожидание promptly: возвращается ctx.Err(), повторного запроса нет.
func TestDoCancelDuringBackoff(t *testing.T) {
	srv, hits := statusServer(t, http.StatusInternalServerError)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	defer cancel()

	opts := Options{Attempts: 3, Base: 30 * time.Second, Max: time.Minute, Jitter: fixedJitter}
	start := time.Now()
	resp, err := Do(ctx, opts, get(t, srv))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, ожидался context.Canceled", err)
	}
	if resp != nil {
		resp.Body.Close()
		t.Fatal("при отмене ответ должен быть nil")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("ожидание не прервано: %v", elapsed)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("запросов = %d, ожидался 1 (пауза прервана отменой)", got)
	}
}

// TestDoDeadlineDuringBackoff — дедлайн контекста во время паузы даёт
// context.DeadlineExceeded (контракт отмены сохранён для обоих исходов).
func TestDoDeadlineDuringBackoff(t *testing.T) {
	srv, hits := statusServer(t, http.StatusServiceUnavailable)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	opts := Options{Attempts: 3, Base: 30 * time.Second, Max: time.Minute, Jitter: fixedJitter}
	resp, err := Do(ctx, opts, get(t, srv))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, ожидался context.DeadlineExceeded", err)
	}
	if resp != nil {
		resp.Body.Close()
		t.Fatal("при дедлайне ответ должен быть nil")
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("запросов = %d, ожидался 1", got)
	}
}

// TestDoTransportErrorNotRetried — транспортная ошибка do возвращается
// как есть, без повторов (контракт: ретраятся только статусы 429/500/503).
func TestDoTransportErrorNotRetried(t *testing.T) {
	var calls int32
	_, err := Do(context.Background(), tinyOpts(3), func() (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		return nil, errors.New("транспортный сбой")
	})
	if err == nil || err.Error() != "транспортный сбой" {
		t.Fatalf("err = %v, ожидалась исходная ошибка do", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("вызовов do = %d, ожидался 1", got)
	}
}

// TestRetryAfterParsing — разбор заголовка Retry-After: секунды, HTTP-дата,
// некорректные и отрицательные значения.
func TestRetryAfterParsing(t *testing.T) {
	if d, ok := retryAfter(http.Header{}); ok || d != 0 {
		t.Errorf("пустой заголовок: (%v, %v), ожидалось (0, false)", d, ok)
	}
	if d, ok := retryAfter(http.Header{"Retry-After": []string{"7"}}); !ok || d != 7*time.Second {
		t.Errorf("«7»: (%v, %v), ожидалось (7s, true)", d, ok)
	}
	if d, ok := retryAfter(http.Header{"Retry-After": []string{"0"}}); !ok || d != 0 {
		t.Errorf("«0»: (%v, %v), ожидалось (0, true)", d, ok)
	}
	if _, ok := retryAfter(http.Header{"Retry-After": []string{"-3"}}); ok {
		t.Error("отрицательные секунды — некорректный заголовок")
	}
	if _, ok := retryAfter(http.Header{"Retry-After": []string{"скоро"}}); ok {
		t.Error("мусор — некорректный заголовок")
	}
	future := time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)
	if d, ok := retryAfter(http.Header{"Retry-After": []string{future}}); !ok || d <= 0 || d > 30*time.Second {
		t.Errorf("HTTP-дата в будущем: (%v, %v)", d, ok)
	}
	past := time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)
	if d, ok := retryAfter(http.Header{"Retry-After": []string{past}}); !ok || d != 0 {
		t.Errorf("HTTP-дата в прошлом: (%v, %v), ожидалось (0, true)", d, ok)
	}
}

// TestRetryAfterRespectedAndCapped — пауза учитывает Retry-After ответа
// (здесь «1» — ожидание ≥1с) и не превышает потолок MaxRetryAfter.
func TestRetryAfterRespectedAndCapped(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	start := time.Now()
	resp, err := Do(context.Background(), tinyOpts(2), get(t, srv))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	resp.Body.Close()
	if got := hits.Load(); got != 2 {
		t.Errorf("запросов = %d, ожидалось 2", got)
	}
	if elapsed < time.Second {
		t.Errorf("пауза = %v, Retry-After: 1 обязан выдерживаться (≥1с)", elapsed)
	}

	// Потолок: заголовок на час сжимается до MaxRetryAfter (проверяется
	// на функции паузы, без реального ожидания).
	h := http.Header{"Retry-After": []string{"3600"}}
	opts := Options{Base: time.Millisecond, Max: 2 * time.Millisecond, Jitter: zeroJitter}
	if d := opts.pause(1, &http.Response{Header: h}); d != MaxRetryAfter {
		t.Errorf("пауза = %v, ожидался потолок MaxRetryAfter = %v", d, MaxRetryAfter)
	}
}

// TestPauseExponentialWithCap — экспоненциальный рост паузы с потолком Max.
func TestPauseExponentialWithCap(t *testing.T) {
	resp := &http.Response{Header: http.Header{}}
	opts := Options{Base: 100 * time.Millisecond, Max: 250 * time.Millisecond, Jitter: fixedJitter}
	for attempt, want := range map[int]time.Duration{1: 100 * time.Millisecond, 2: 200 * time.Millisecond, 3: 250 * time.Millisecond, 10: 250 * time.Millisecond} {
		if got := opts.pause(attempt, resp); got != want {
			t.Errorf("pause(%d) = %v, ожидалось %v", attempt, got, want)
		}
	}
}

// TestDefaultJitterBounds — джиттер по умолчанию в границах [d/2, d].
func TestDefaultJitterBounds(t *testing.T) {
	resp := &http.Response{Header: http.Header{}}
	opts := Options{Base: time.Second, Max: 10 * time.Second}
	for i := 0; i < 50; i++ {
		d := opts.pause(1, resp)
		if d < 500*time.Millisecond || d > time.Second {
			t.Fatalf("pause(1) = %v вне границ [500ms, 1s]", d)
		}
	}
}

// closeCountBody — тело ответа со счётчиком закрытий.
type closeCountBody struct{ n *atomic.Int32 }

func (b closeCountBody) Read([]byte) (int, error) { return 0, io.EOF }
func (b closeCountBody) Close() error             { b.n.Add(1); return nil }

// TestDoClosesIntermediateBodies — тела промежуточных (ретраих) ответов
// закрываются Do, а последний ответ остаётся открыт для вызывающего кода.
func TestDoClosesIntermediateBodies(t *testing.T) {
	var closed atomic.Int32
	statuses := []int{http.StatusServiceUnavailable, http.StatusServiceUnavailable, http.StatusOK}
	call := 0
	resp, err := Do(context.Background(), tinyOpts(3), func() (*http.Response, error) {
		status := statuses[call]
		call++
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{},
			Body:       closeCountBody{n: &closed},
		}, nil
	})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("статус = %d, ожидался 200", resp.StatusCode)
	}
	if got := closed.Load(); got != 2 {
		t.Errorf("закрыто промежуточных тел = %d, ожидалось 2", got)
	}
	resp.Body.Close() // последнее тело закрывает вызывающий код
	if got := closed.Load(); got != 3 {
		t.Errorf("всего закрытий = %d, ожидалось 3", got)
	}
}
