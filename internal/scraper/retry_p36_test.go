package scraper

// P3-6: интеграционные проверки ограниченных повторов (internal/httpretry)
// в точках сетевых запросов локализации и обхода: временные сбои 429/500/503
// повторяются, прочие статусы — нет; контракты ошибок вызывающего кода
// (строка fa.err, ошибка-предупреждение обхода) сохранены.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"siteforge/internal/fixtures"
)

// transientServer — сервер, отвечающий first на первый запрос и last далее.
func transientServer(t *testing.T, first, last int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(first)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte("<html><head><title>Страница</title></head><body>ok</body></html>"))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func testClient(t *testing.T) *http.Client {
	t.Helper()
	client, err := fixtures.NewTestClient(30 * time.Second)
	if err != nil {
		t.Fatalf("SSRF-клиент тестового контура: %v", err)
	}
	return client
}

// TestFetchPageRetriesTransient — 503 на странице обхода повторяется:
// вторая попытка успешна, страница захвачена.
func TestFetchPageRetriesTransient(t *testing.T) {
	srv, hits := transientServer(t, http.StatusServiceUnavailable, http.StatusOK)
	mgr := newTestManager(t, "retry-crawl", srv.URL+"/")
	crawler, err := NewCrawler(testClient(t), mgr, "retry-crawl", CrawlerOptions{StartURL: srv.URL + "/"})
	if err != nil {
		t.Fatalf("NewCrawler: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	page, err := crawler.fetchPage(ctx, srv.URL+"/page")
	if err != nil {
		t.Fatalf("fetchPage после ретрая 503: %v", err)
	}
	if page.title != "Страница" {
		t.Errorf("title = %q, ожидалось «Страница»", page.title)
	}
	if got := hits.Load(); got != 2 {
		t.Errorf("запросов = %d, ожидалось 2", got)
	}
}

// TestFetchPageNoRetryOn404 — 404 на странице обхода не ретраится:
// ошибка-предупреждение с исходным контрактом текста, один запрос.
func TestFetchPageNoRetryOn404(t *testing.T) {
	srv, hits := transientServer(t, http.StatusNotFound, http.StatusOK)
	mgr := newTestManager(t, "retry-crawl-404", srv.URL+"/")
	crawler, err := NewCrawler(testClient(t), mgr, "retry-crawl-404", CrawlerOptions{StartURL: srv.URL + "/"})
	if err != nil {
		t.Fatalf("NewCrawler: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err = crawler.fetchPage(ctx, srv.URL+"/missing")
	if err == nil {
		t.Fatal("404 обязан давать ошибку-предупреждение")
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("запросов = %d, ожидался 1 (404 не ретраится)", got)
	}
}

// TestLocalizerFetchRetriesTransient — 429 на ресурсе локализации повторяется:
// вторая попытка успешна, тело ресурса скачано.
func TestLocalizerFetchRetriesTransient(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Write([]byte("body{}"))
	}))
	defer srv.Close()

	mgr := newTestManager(t, "retry-assets", srv.URL+"/")
	localizer, err := NewLocalizer(testClient(t), mgr, "retry-assets")
	if err != nil {
		t.Fatalf("NewLocalizer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	fa := localizer.fetch(ctx, srv.URL+"/style.css")
	if fa.err != "" {
		t.Fatalf("fetch после ретрая 429: %s", fa.err)
	}
	if string(fa.body) != "body{}" {
		t.Errorf("тело = %q, ожидалось «body{}»", fa.body)
	}
	if got := hits.Load(); got != 2 {
		t.Errorf("запросов = %d, ожидалось 2", got)
	}
}

// TestLocalizerFetchExhaustsAttempts — устойчивый 500: строковый контракт
// ошибки ресурса «HTTP 500» сохранён, запросов ровно DefaultAttempts.
func TestLocalizerFetchExhaustsAttempts(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	mgr := newTestManager(t, "retry-assets-500", srv.URL+"/")
	localizer, err := NewLocalizer(testClient(t), mgr, "retry-assets-500")
	if err != nil {
		t.Fatalf("NewLocalizer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	fa := localizer.fetch(ctx, srv.URL+"/style.css")
	if fa.err != "HTTP 500" {
		t.Errorf("fa.err = %q, ожидалось «HTTP 500» (контракт сохранён)", fa.err)
	}
	if got := hits.Load(); got != 3 {
		t.Errorf("запросов = %d, ожидалось 3 (DefaultAttempts)", got)
	}
}
