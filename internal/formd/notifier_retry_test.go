package formd

// P3-6: внешние каналы уведомлений повторяют временные сбои (429/5xx),
// но не зацикливаются на постоянных клиентских ошибках 4xx (кроме 429).

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// statusCountServer — сервер, отвечающий first на первый запрос и last далее;
// возвращает сервер и счётчик запросов.
func statusCountServer(t *testing.T, first, last int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(first)
			return
		}
		w.WriteHeader(last)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func retryNotifier(url string) *Notifier {
	return NewNotifier(NotifierConfig{
		WebhookURL:    url,
		RetryAttempts: 3,
		RetryBackoff:  time.Millisecond,
	})
}

// TestWebhookRetriesTransient — 5xx и 429 вебхула повторяются:
// 500 трижды — три попытки; 429/503 с успехом второй попыткой — две.
func TestWebhookRetriesTransient(t *testing.T) {
	for _, tc := range []struct {
		name    string
		first   int
		last    int
		wantHit int32
	}{
		{"500 устойчивый", 500, 500, 3},
		{"429 затем успех", 429, 200, 2},
		{"503 затем успех", 503, 200, 2},
		{"500 затем успех", 500, 200, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, hits := statusCountServer(t, tc.first, tc.last)
			n := retryNotifier(srv.URL + "/hook")
			n.Notify(&Submission{ID: 1})
			n.Close() // ждём drain очереди с ретраями
			if got := hits.Load(); got != tc.wantHit {
				t.Errorf("запросов = %d, ожидалось %d", got, tc.wantHit)
			}
		})
	}
}

// TestWebhookNoRetryOn4xx — постоянные 4xx (кроме 429) не ретраятся:
// один запрос, заявка учитывается в счётчике fails.
func TestWebhookNoRetryOn4xx(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv, hits := statusCountServer(t, status, http.StatusOK)
			n := retryNotifier(srv.URL + "/hook")
			n.Notify(&Submission{ID: 1})
			n.Close()
			if got := hits.Load(); got != 1 {
				t.Errorf("запросов = %d, ожидался 1 (4xx не ретраится)", got)
			}
			if _, fails := n.Stats(); fails != 1 {
				t.Errorf("ожидался 1 fail при неуспешной доставке")
			}
		})
	}
}

// TestTelegramNoRetryOn4xx — telegram-канал (403: неверный токен/чат)
// не зацикливается: один запрос.
func TestTelegramNoRetryOn4xx(t *testing.T) {
	srv, hits := statusCountServer(t, http.StatusForbidden, http.StatusOK)
	n := NewNotifier(NotifierConfig{
		Telegram:      TelegramConfig{BotToken: "tok", ChatID: "chat", APIBase: srv.URL},
		RetryAttempts: 3,
		RetryBackoff:  time.Millisecond,
	})
	n.Notify(&Submission{ID: 1})
	n.Close()
	if got := hits.Load(); got != 1 {
		t.Errorf("запросов = %d, ожидался 1 (403 telegram не ретраится)", got)
	}
}

// TestTelegramRetries429 — 429 telegram-канала (лимит API) ретраится:
// вторая попытка успешна.
func TestTelegramRetries429(t *testing.T) {
	srv, hits := statusCountServer(t, http.StatusTooManyRequests, http.StatusOK)
	n := NewNotifier(NotifierConfig{
		Telegram:      TelegramConfig{BotToken: "tok", ChatID: "chat", APIBase: srv.URL},
		RetryAttempts: 3,
		RetryBackoff:  time.Millisecond,
	})
	n.Notify(&Submission{ID: 1})
	n.Close()
	if got := hits.Load(); got != 2 {
		t.Errorf("запросов = %d, ожидалось 2", got)
	}
}
