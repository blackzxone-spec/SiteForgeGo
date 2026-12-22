// Package httpretry — ограниченные повторы HTTP-запросов при временных
// сбоях сервера (429, 500, 503): экспоненциальный backoff с джиттером,
// учёт отмены/дедлайна контекста и подсказки сервера Retry-After (с потолком).
// Прочие 4xx (клиентские ошибки) и транспортные ошибки do не ретраятся —
// повтор был бы заведомо бесполезен. Пакет не знает о контрактах ошибок
// вызывающего кода: он возвращает последний ответ или ctx.Err().
package httpretry

import (
	"context"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultAttempts — суммарное число попыток (первичная + повторы).
	DefaultAttempts = 3
	// DefaultBaseDelay — базовая пауза: попытка n ждёт около Base * 2^(n-1)
	// (с джиттером и потолком Max).
	DefaultBaseDelay = 150 * time.Millisecond
	// DefaultMaxDelay — потолок паузы backoff (без учёта Retry-After).
	DefaultMaxDelay = 2 * time.Second
	// MaxRetryAfter — потолок подсказки Retry-After от сервера: чужой
	// сервер не может заставить нас ждать дольше (защита от вредного/сбитого
	// заголовка и от намеренных длинных пауз).
	MaxRetryAfter = 5 * time.Second
)

// Options — параметры Do; нулевые значения означают дефолты.
type Options struct {
	// Attempts — суммарное число попыток (<=0 → DefaultAttempts).
	Attempts int
	// Base — базовая пауза backoff (<=0 → DefaultBaseDelay).
	Base time.Duration
	// Max — потолок паузы backoff (<=0 → DefaultMaxDelay).
	Max time.Duration
	// Jitter заменяет случайный джиттер (детерминированные тесты): получает
	// паузу до джиттера и возвращает фактическую. nil → равный джиттер
	// (пауза Uniform[д/2, д]).
	Jitter func(d time.Duration) time.Duration
}

func (o Options) withDefaults() Options {
	if o.Attempts <= 0 {
		o.Attempts = DefaultAttempts
	}
	if o.Base <= 0 {
		o.Base = DefaultBaseDelay
	}
	if o.Max <= 0 {
		o.Max = DefaultMaxDelay
	}
	return o
}

// Do вызывает do до первого неподлежащего ретраю ответа, исчерпания попыток
// либо отмены контекста. Возвращает:
//   - (resp, nil) — ответ, тело которого обязан закрыть вызывающий код
//     (статус не ретраится либо исчерпаны попытки: последний ответ);
//   - (nil, err) — ошибку do (транспортная — без повторов) либо ctx.Err()
//     при отмене/дедлайне во время паузы (тело последнего ответа закрыто).
//
// Повторяются только статусы 429/500/503; промежуточные тела ответов закрываются.
func Do(ctx context.Context, opts Options, do func() (*http.Response, error)) (*http.Response, error) {
	opts = opts.withDefaults()
	for attempt := 1; ; attempt++ {
		resp, err := do()
		if err != nil {
			return nil, err
		}
		if !retriable(resp.StatusCode) || attempt >= opts.Attempts {
			return resp, nil
		}
		timer := time.NewTimer(opts.pause(attempt, resp))
		select {
		case <-ctx.Done():
			timer.Stop()
			resp.Body.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
		resp.Body.Close()
	}
}

// retriable — ретраю подлежат 429 (исчерпание лимита) и 500/503 (сбой
// сервера). Прочие 4xx — клиентские ошибки: повтор бессмысленен.
func retriable(status int) bool {
	return status == http.StatusTooManyRequests ||
		status == http.StatusInternalServerError ||
		status == http.StatusServiceUnavailable
}

// pause — пауза перед попыткой attempt+1: Base*2^(attempt-1) с потолком Max
// и равным джиттером; Retry-After ответа учитывается, если он больше
// (с потолком MaxRetryAfter).
func (o Options) pause(attempt int, resp *http.Response) time.Duration {
	d := o.Base
	if d > o.Max {
		d = o.Max
	}
	for i := 1; i < attempt; i++ {
		if d >= o.Max {
			break
		}
		d *= 2
	}
	if d > o.Max {
		d = o.Max
	}
	if o.Jitter != nil {
		d = o.Jitter(d)
	} else {
		half := d / 2
		d = half + time.Duration(rand.Int64N(int64(half)+1))
	}
	if ra, ok := retryAfter(resp.Header); ok && ra > d {
		if ra > MaxRetryAfter {
			ra = MaxRetryAfter
		}
		d = ra
	}
	return d
}

// retryAfter разбирает заголовок Retry-After (целые секунды либо HTTP-дата).
// Второй результат — false, если заголовок отсутствует или некорректен.
func retryAfter(h http.Header) (time.Duration, bool) {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d, true
		}
		return 0, true
	}
	return 0, false
}
