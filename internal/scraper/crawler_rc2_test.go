// Сценарии деградации скрейвера (429/500/503, обрыв соединения, редиректы,
// битый CSS/JS, таймауты, медленный прокси) — перенос overlay-набора A12
// (/tmp/siteforge-full-audit/zz_a12_degradation_test.go) в репозиторий
// (контракт RC-2 аудита A17, задача A18). Инвариант «краулер-проект не
// получает снимок donor/» (overlay-тест 5) инвертирован в позитивный
// TestCrawlerWritesDonorSnapshot после фикса P1-2 (donor/ пишется краулером).
package scraper

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"siteforge/internal/fixtures"
	"siteforge/internal/httpretry"
	"siteforge/internal/storage"
)

// a12Project — временный проект для тестов A12.
func a12Project(t *testing.T, id string) (*storage.Manager, string) {
	t.Helper()
	mgr := storage.NewManagerAt(t.TempDir())
	if _, err := mgr.Init(id, "A12 QA", "http://donor.example/"); err != nil {
		t.Fatalf("Init проекта: %v", err)
	}
	return mgr, id
}

// a12Client — SSRF-клиент тестового контура.
func a12Client(t *testing.T) *http.Client {
	t.Helper()
	client, err := fixtures.NewTestClient(10 * time.Second)
	if err != nil {
		t.Fatalf("SSRF-клиент: %v", err)
	}
	return client
}

// a12Ctx — контекст с запасом для нефинальных тестов.
func a12Ctx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

var a12PNG = append(append([]byte{}, pngSignature...), make([]byte, 64)...)

// Тест 1. Деградация по кодам ответа: 429/500/503 пропускаются с
// предупреждением, обход продолжается; повторы ограничены internal/httpretry
// (P3-6: DefaultAttempts запросов на URL, затем деградация); 302-редирект
// захватывается по финальному URL и учитывается в перелинковке.
func TestA12StatusDegradation(t *testing.T) {
	var mu sync.Mutex
	counts := map[string]int{}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		counts[r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><title>A12</title></head><body>
<a href="/p429">429</a><a href="/p500">500</a><a href="/p503">503</a>
<a href="/p302">302</a><a href="/nothtml">plain</a>
<img src="/a.png" alt="x"></body></html>`))
		case "/p429":
			w.Header().Set("Retry-After", "1")
			http.Error(w, "busy", http.StatusTooManyRequests)
		case "/p500":
			http.Error(w, "boom", http.StatusInternalServerError)
		case "/p503":
			http.Error(w, "unavail", http.StatusServiceUnavailable)
		case "/p302":
			http.Redirect(w, r, "/p302-target", http.StatusFound)
		case "/p302-target":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><title>Цель</title></head><body>цель</body></html>`))
		case "/nothtml":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("plain text"))
		case "/a.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(a12PNG)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mgr, projectID := a12Project(t, "a12-status")
	crawler, err := NewCrawler(a12Client(t), mgr, projectID,
		CrawlerOptions{StartURL: srv.URL + "/"})
	if err != nil {
		t.Fatalf("NewCrawler: %v", err)
	}
	result, err := crawler.Crawl(a12Ctx(t))
	if err != nil {
		t.Fatalf("Crawl при деградации статусов не обязан падать: %v", err)
	}

	// Захвачены только «/» и цель 302-редиректа.
	urls := capturedURLs(result)
	if len(result.Pages) != 2 || !urls[srv.URL+"/"] || !urls[srv.URL+"/p302-target"] {
		t.Fatalf("ожидались / и /p302-target, получено %d страниц: %v", len(result.Pages), urls)
	}

	// Предупждения по каждому деградированному ответу.
	joined := strings.Join(result.Warnings, "\n")
	for _, want := range []string{"статус 429", "статус 500", "статус 503", "не HTML"} {
		if !strings.Contains(joined, want) {
			t.Errorf("в предупреждениях нет %q: %v", want, result.Warnings)
		}
	}

	// Повторы ограничены (P3-6): каждый деградированный URL (429/500/503)
	// запрошен DefaultAttempts раз; «не HTML» — один (ретрай не положен).
	for _, p := range []string{"/p429", "/p500", "/p503"} {
		if counts[p] != httpretry.DefaultAttempts {
			t.Errorf("запросов к %s = %d, ожидалось %d (ограниченный backoff P3-6)", p, counts[p], httpretry.DefaultAttempts)
		}
	}
	if counts["/nothtml"] != 1 {
		t.Errorf("запросов к /nothtml = %d, ожидался 1 (не-HTML не ретраится)", counts["/nothtml"])
	}

	// Перелинковка через 302: ссылка «/p302» → локальный файл цели.
	data, err := os.ReadFile(filepath.Join(mgr.ProjectDir(projectID), storage.DirWorking, "index.html"))
	if err != nil {
		t.Fatalf("чтение index.html: %v", err)
	}
	if !strings.Contains(string(data), `href="p302-target.html"`) {
		t.Errorf("ссылка на /p302 не переписана в p302-target.html: %s", data)
	}
}

// Тест 2. Деградация стартовой страницы: 503 на «/» не роняет Crawl,
// но проект получается пустым (0 страниц) — фиксация сценария.
func TestA12StartPageFailure(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavail", http.StatusServiceUnavailable)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mgr, projectID := a12Project(t, "a12-startfail")
	crawler, err := NewCrawler(a12Client(t), mgr, projectID,
		CrawlerOptions{StartURL: srv.URL + "/"})
	if err != nil {
		t.Fatalf("NewCrawler: %v", err)
	}
	result, err := crawler.Crawl(a12Ctx(t))
	if err != nil {
		t.Fatalf("Crawl: %v", err)
	}
	if len(result.Pages) != 0 {
		t.Errorf("ожидалось 0 страниц, получено %d", len(result.Pages))
	}
	if !strings.Contains(strings.Join(result.Warnings, "\n"), "статус 503") {
		t.Errorf("нет предупреждения о 503: %v", result.Warnings)
	}
	entries, err := os.ReadDir(filepath.Join(mgr.ProjectDir(projectID), storage.DirWorking))
	if err != nil {
		t.Fatalf("чтение working/: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != SFRuntimeSrc {
		t.Errorf("в working/ ожидался только %s, получено: %v", SFRuntimeSrc, entries)
	}
}

// Тест 3. Обрыв соединения: усечённый ответ (Content-Length больше тела).
func TestA12ConnectionDrop(t *testing.T) {
	truncate := func(w http.ResponseWriter, ct string) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatalf("сервер не поддерживает Hijack")
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Fatalf("Hijack: %v", err)
		}
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: " + ct +
			"\r\nContent-Length: 5000\r\n\r\n<truncated-body"))
		_ = conn.Close()
	}

	// 3a. Обрыв на странице: предупреждение, обход продолжился (страниц 0).
	muxA := http.NewServeMux()
	muxA.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { truncate(w, "text/html") })
	srvA := httptest.NewServer(muxA)
	t.Cleanup(srvA.Close)

	mgrA, projectA := a12Project(t, "a12-drop-page")
	crawlerA, err := NewCrawler(a12Client(t), mgrA, projectA,
		CrawlerOptions{StartURL: srvA.URL + "/"})
	if err != nil {
		t.Fatalf("NewCrawler: %v", err)
	}
	resA, err := crawlerA.Crawl(a12Ctx(t))
	if err != nil {
		t.Fatalf("Crawl: %v", err)
	}
	if len(resA.Pages) != 0 {
		t.Errorf("ожидалось 0 страниц при обрыве, получено %d", len(resA.Pages))
	}
	if !strings.Contains(strings.Join(resA.Warnings, "\n"), "чтение") {
		t.Errorf("нет предупреждения об обрыве чтения: %v", resA.Warnings)
	}

	// 3b. Обрыв на ресурсе: страница захвачена, ресурс — в Failures/предупреждения.
	muxB := http.NewServeMux()
	muxB.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/drop.png" {
			truncate(w, "image/png")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>D</title></head><body>
<img src="/drop.png" alt="x"></body></html>`))
	})
	srvB := httptest.NewServer(muxB)
	t.Cleanup(srvB.Close)

	mgrB, projectB := a12Project(t, "a12-drop-asset")
	crawlerB, err := NewCrawler(a12Client(t), mgrB, projectB,
		CrawlerOptions{StartURL: srvB.URL + "/"})
	if err != nil {
		t.Fatalf("NewCrawler: %v", err)
	}
	resB, err := crawlerB.Crawl(a12Ctx(t))
	if err != nil {
		t.Fatalf("Crawl: %v", err)
	}
	if len(resB.Pages) != 1 {
		t.Fatalf("страница при обрыве ресурса обязана захватиться, получено %d", len(resB.Pages))
	}
	if !strings.Contains(strings.Join(resB.Warnings, "\n"), "ресурс не локализован") {
		t.Errorf("нет предупреждения нелокализованный ресурс: %v", resB.Warnings)
	}
}

// Тест 4. Битый CSS/JS: токеенайзер не падает, скрипты удаляются,
// обход завершается штатно.
func TestA12BrokenCSSJS(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/broken.css":
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			_, _ = w.Write([]byte("/* незакрытый комментарий\nbody { color: red\n.x{background:url(/img/a.png\n@import\n"))
		case "/img/a.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(a12PNG)
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><title>B</title>
<link rel="stylesheet" href="/broken.css">
<script>var x = ; (() => { brokensyntax ((( </script>
</head><body style="background-image: url(/img/a.png"><img src="/img/a.png" alt="x">
</body></html>`))
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mgr, projectID := a12Project(t, "a12-broken")
	crawler, err := NewCrawler(a12Client(t), mgr, projectID,
		CrawlerOptions{StartURL: srv.URL + "/"})
	if err != nil {
		t.Fatalf("NewCrawler: %v", err)
	}
	result, err := crawler.Crawl(a12Ctx(t))
	if err != nil {
		t.Fatalf("битый CSS/JS не должен ронять обход: %v", err)
	}
	if len(result.Pages) != 1 {
		t.Fatalf("ожидалась 1 страница, получено %d", len(result.Pages))
	}
	data, err := os.ReadFile(filepath.Join(mgr.ProjectDir(projectID), storage.DirWorking, "index.html"))
	if err != nil {
		t.Fatalf("чтение index.html: %v", err)
	}
	if strings.Contains(string(data), "brokensyntax") {
		t.Errorf("inline-скрипт донора не удалён санитайзером: %s", data)
	}
	// sf-runtime.js присутствует by design (Шаг 09): проверяем, что единствено он.
	if n := strings.Count(string(data), "<script"); n != 1 || !strings.Contains(string(data), "sf-runtime.js") {
		t.Errorf("ожидался только sf-runtime.js, найдено <script ×%d: %s", n, data)
	}
}

// Тест 5 (RC-2, P1-2). Краулер-проект получает снимок donor/: по файлу на
// каждую обойдённую страницу (исходный HTML донора до локализации, имена
// зеркалят working/); рабочая копия не содержит сырых ссылок донора.
func TestCrawlerWritesDonorSnapshot(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>D</title></head><body><a href="/about.html">О нас</a><img src="/a.png"></body></html>`))
	})
	mux.HandleFunc("/about.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>About</title></head><body>о нас</body></html>`))
	})
	mux.HandleFunc("/a.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(a12PNG)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mgr, projectID := a12Project(t, "a12-donor")
	crawler, err := NewCrawler(a12Client(t), mgr, projectID,
		CrawlerOptions{StartURL: srv.URL + "/"})
	if err != nil {
		t.Fatalf("NewCrawler: %v", err)
	}
	result, err := crawler.Crawl(a12Ctx(t))
	if err != nil {
		t.Fatalf("Crawl: %v", err)
	}
	if len(result.Pages) != 2 {
		t.Fatalf("ожидались 2 страницы, получено %d", len(result.Pages))
	}

	donorEntries, err := os.ReadDir(filepath.Join(mgr.ProjectDir(projectID), storage.DirDonor))
	if err != nil {
		t.Fatalf("чтение donor/: %v", err)
	}
	if len(donorEntries) != 2 {
		t.Errorf("donor/: ожидалось 2 файла (по одному на страницу), получено %d: %v",
			len(donorEntries), donorEntries)
	}
	// Исходный HTML донора до локализации: сыбая ссылка и исходный ресурс.
	home, err := os.ReadFile(filepath.Join(mgr.ProjectDir(projectID), storage.DirDonor, "index.html"))
	if err != nil {
		t.Fatalf("чтение donor/index.html: %v", err)
	}
	if !strings.Contains(string(home), `href="/about.html"`) || !strings.Contains(string(home), `src="/a.png"`) {
		t.Errorf("donor/index.html не содержит исходный HTML донора: %s", home)
	}
	if _, err := os.Stat(filepath.Join(mgr.ProjectDir(projectID), storage.DirDonor, "about.html")); err != nil {
		t.Errorf("donor/about.html отсутствует: %v", err)
	}

	// Рабочая копия: ссылка перелинкована, сырой ссылки донора нет.
	work, err := os.ReadFile(filepath.Join(mgr.ProjectDir(projectID), storage.DirWorking, "index.html"))
	if err != nil {
		t.Fatalf("чтение working/index.html: %v", err)
	}
	if strings.Contains(string(work), `href="/about.html"`) {
		t.Errorf("working/index.html содержит сырую ссылку донора: %s", work)
	}
	if !strings.Contains(string(work), `href="about.html"`) {
		t.Errorf("ссылка на /about.html не переписана в about.html: %s", work)
	}
}

// Тест 6. Таймауты: распространение ctx.DeadlineExceeded (сэмпл 6-мин лимита
// харнесса 32-rerun) и graceful-поведение локализации при отмене.
func TestA12TimeoutPropagation(t *testing.T) {
	// 6a. Краулер: медленная страница + короткий ctx.
	// 6a-1: дедлайн на единственной странице очереди — после фикса P3-5
	// деградация не маскируется: «обход прерван: context deadline exceeded»
	// (errors.Is сохранён), результат nil;
	// 6a-2: в очереди остаётся элемент — «обход прерван: context deadline exceeded».
	muxSlow := http.NewServeMux()
	muxSlow.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><title>S</title></head><body><a href="/slow-a">a</a><a href="/slow-b">b</a></body></html>`))
			return
		}
		time.Sleep(400 * time.Millisecond)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>S</title></head><body>s</body></html>`))
	})
	srvSlow := httptest.NewServer(muxSlow)
	t.Cleanup(srvSlow.Close)

	// 6a-2: две медленные страницы — после отвала первой в очереди ещё есть
	// элемент, проверка ctx.Err() в начале итерации даёт ошибку.
	mgrSlow, projectSlow := a12Project(t, "a12-timeout-crawl")
	crawlerSlow, err := NewCrawler(a12Client(t), mgrSlow, projectSlow,
		CrawlerOptions{StartURL: srvSlow.URL + "/"})
	if err != nil {
		t.Fatalf("NewCrawler: %v", err)
	}
	ctxSlow, cancelSlow := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancelSlow()
	_, err = crawlerSlow.Crawl(ctxSlow)
	if err == nil || !strings.Contains(err.Error(), "обход прерван") ||
		!errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("ожидался «обход прерван: context deadline exceeded», получено: %v", err)
	}

	// 6a-1: стартовая страница медленная, очередь опустошается одним отвалом —
	// после фикса P3-5 (F1/F4) отвал единственной страницы по дедлайну ЧЕСТНО
	// пробрасывается ошибкой, а не маскируется под успех с пустым проектом.
	muxOne := http.NewServeMux()
	muxOne.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>S</title></head><body>s</body></html>`))
	})
	srvOne := httptest.NewServer(muxOne)
	t.Cleanup(srvOne.Close)
	mgrOne, projectOne := a12Project(t, "a12-timeout-crawl-one")
	crawlerOne, err := NewCrawler(a12Client(t), mgrOne, projectOne,
		CrawlerOptions{StartURL: srvOne.URL + "/"})
	if err != nil {
		t.Fatalf("NewCrawler: %v", err)
	}
	ctxOne, cancelOne := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelOne()
	resOne, errOne := crawlerOne.Crawl(ctxOne)
	if errOne == nil || !strings.Contains(errOne.Error(), "обход прерван") ||
		!errors.Is(errOne, context.DeadlineExceeded) {
		t.Errorf("6a-1: ожидался «обход прерван: context deadline exceeded», получено: %v", errOne)
	}
	if resOne != nil {
		t.Errorf("6a-1: при ошибке результат обязан быть nil, получено: %+v", resOne.Pages)
	}

	// 6b. Локализация: предварительно отменённый ctx → graceful: либо ошибка
	// «локализация прервана» (очередь застала ctx.Done()), либо результат с
	// Failures (выкачка воркера оборвана). Строгий выбор одного исхода
	// недетерминирован: select при готовых обоих ветках выбирает случайно.
	mgrLoc, projectLoc := a12Project(t, "a12-timeout-loc")
	loc, err := NewLocalizer(a12Client(t), mgrLoc, projectLoc)
	if err != nil {
		t.Fatalf("NewLocalizer: %v", err)
	}
	htmlDoc := []byte(`<html><head><title>L</title></head><body><img src="/a.png"></body></html>`)
	muxLoc := http.NewServeMux()
	muxLoc.HandleFunc("/a.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(a12PNG)
	})
	srvLoc := httptest.NewServer(muxLoc)
	t.Cleanup(srvLoc.Close)

	ctxCancelled, cancelCancelled := context.WithCancel(context.Background())
	cancelCancelled()
	resLoc, err := loc.Localize(ctxCancelled, LocalizeOptions{HTML: htmlDoc, PageURL: srvLoc.URL + "/"})
	if err != nil {
		if !strings.Contains(err.Error(), "локализация прервана") {
			t.Errorf("ожидалась «локализация прервана», получено: %v", err)
		}
	} else if len(resLoc.Failures) == 0 {
		t.Errorf("при отменённом ctx ожидалась ошибка или Failures, получен пустой успех: %+v", resLoc)
	}

	// 6c. Локализация: дедлайн во время выкачки (сэмпл лимита харнесса) —
	// graceful: либо ошибка с deadline, либо Failures с дедлайном, без паники.
	muxSlowAsset := http.NewServeMux()
	muxSlowAsset.HandleFunc("/slow.png", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(a12PNG)
	})
	srvSlowAsset := httptest.NewServer(muxSlowAsset)
	t.Cleanup(srvSlowAsset.Close)

	mgrLoc2, projectLoc2 := a12Project(t, "a12-timeout-loc2")
	loc2, err := NewLocalizer(a12Client(t), mgrLoc2, projectLoc2)
	if err != nil {
		t.Fatalf("NewLocalizer: %v", err)
	}
	ctxShort, cancelShort := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancelShort()
	htmlSlow := []byte(`<html><head><title>L2</title></head><body><img src="/slow.png"></body></html>`)
	res, err := loc2.Localize(ctxShort, LocalizeOptions{HTML: htmlSlow, PageURL: srvSlowAsset.URL + "/"})
	if err != nil {
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("ошибка должна нести DeadlineExceeded: %v", err)
		}
	} else {
		// Альтернативный graceful-путь: выкачка прервана → Failures.
		if len(res.Failures) == 0 {
			t.Errorf("ожидались Failures при дедлайне выкачки, получено пустой результат: %+v", res)
		}
		for _, f := range res.Failures {
			t.Logf("failure при дедлайне: %s: %s", f.URL, f.Error)
		}
	}
}

// Тест P3-5 (F1/F4, детерминированный): отвал единственной (стартовой)
// страницы по отмене/дедлайну ctx не маскируется под успех. Хендлер блокируется
// до отключения клиента, поэтому исход детерминирован без sleep-гонок:
// Crawl обязан вернуть ошибку «обход прерван» с errors.Is на причину отмены
// (context.Canceled / context.DeadlineExceeded), а не (nil err + пустой проект).
func TestCrawlStartPageAbortNotMasked(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		// Блокируем ответ до отключения клиента: контекст запроса на сервере
		// снимается при обрыве соединения (отмена/дедлайн на стороне клиента).
		select {
		case <-r.Context().Done():
		case <-release:
		case <-time.After(5 * time.Second):
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	defer close(release) // разблокировать хендлер до srv.Close (cleanup выполняется после defer)

	mgr, projectID := a12Project(t, "a12-abort-start")
	crawler, err := NewCrawler(a12Client(t), mgr, projectID,
		CrawlerOptions{StartURL: srv.URL + "/"})
	if err != nil {
		t.Fatalf("NewCrawler: %v", err)
	}

	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-started
			cancel()
		}()
		res, err := crawler.Crawl(ctx)
		if err == nil || !strings.Contains(err.Error(), "обход прерван") ||
			!errors.Is(err, context.Canceled) {
			t.Errorf("ожидался «обход прерван: context canceled», получено: %v", err)
		}
		if res != nil {
			t.Errorf("при отмене результат обязан быть nil, получено: %+v", res.Pages)
		}
	})

	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		res, err := crawler.Crawl(ctx)
		if err == nil || !strings.Contains(err.Error(), "обход прерван") ||
			!errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("ожидался «обход прерван: context deadline exceeded», получено: %v", err)
		}
		if res != nil {
			t.Errorf("при дедлайне результат обязан быть nil, получено: %+v", res.Pages)
		}
	})
}

// Тест 7. Каскад на медленном прокси: 12 ресурсов × 120 мс за 4 воркера —
// wall-time ≈ (12/4)×120 мс; ретраев нет; все ресурсы локализованы.
func TestA12SlowProxyCascade(t *testing.T) {
	const assets = 12
	var mu sync.Mutex
	counts := map[string]int{}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		var b strings.Builder
		b.WriteString(`<html><head><title>P</title></head><body>`)
		for i := 1; i <= assets; i++ {
			b.WriteString(`<img src="/img/` + strings.Repeat("x", i) + `.png" alt="x">`)
		}
		b.WriteString(`</body></html>`)
		_, _ = w.Write([]byte(b.String()))
	})
	mux.HandleFunc("/img/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		counts[r.URL.Path]++
		mu.Unlock()
		time.Sleep(120 * time.Millisecond) // эмуляция медленного прокси
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(a12PNG)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mgr, projectID := a12Project(t, "a12-slow")
	loc, err := NewLocalizer(a12Client(t), mgr, projectID)
	if err != nil {
		t.Fatalf("NewLocalizer: %v", err)
	}
	start := time.Now()
	res, err := loc.Localize(a12Ctx(t), LocalizeOptions{
		HTML:    []byte(buildSlowHTML(assets)),
		PageURL: srv.URL + "/",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Localize: %v", err)
	}
	if len(res.Registry.Assets) != assets {
		t.Errorf("локализовано %d из %d (failures: %v)", len(res.Registry.Assets), assets, res.Failures)
	}
	// 4 воркера × 120 мс: нижняя граница ≈ 3×120=360 мс минус допуск на race.
	if elapsed < 250*time.Millisecond {
		t.Errorf("подозрительно быстро (%v) — параллелизм воркеров не подтвердился", elapsed)
	}
	mu.Lock()
	defer mu.Unlock()
	for p, c := range counts {
		if c != 1 {
			t.Errorf("запросов к %s = %d, ожидался 1 (повторных запросов нет)", p, c)
		}
	}
	t.Logf("wall-time %v на %d ресурсах (4 воркера × 120 мс)", elapsed, assets)
}

// buildSlowHTML — HTML со ссылкой на ресурс-заглушку (реальные URL генерируются
// в хендлере через префикс /img/).
func buildSlowHTML(n int) string {
	var b strings.Builder
	b.WriteString(`<html><head><title>P</title></head><body>`)
	for i := 1; i <= n; i++ {
		b.WriteString(`<img src="/img/` + strings.Repeat("x", i) + `.png" alt="x">`)
	}
	b.WriteString(`</body></html>`)
	return b.String()
}

// Тест 8. data:/blob: схемы не выкачиваются и сохраняются в рабочей копии.
func TestA12DataBlobNotFetched(t *testing.T) {
	var mu sync.Mutex
	fetched := map[string]bool{}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>D</title>
<link rel="stylesheet" href="/s.css"></head><body>
<img src="/real.png" data-original="data:image/png;base64,AAAA" alt="x">
<a href="data:text/html,x">data-ссылка</a><a href="mailto:a@b.c">почта</a>
</body></html>`))
	})
	mux.HandleFunc("/s.css", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		_, _ = w.Write([]byte("body { background: url(data:image/svg+xml;base64,ZZZ); color: url(/real.png); }"))
	})
	mux.HandleFunc("/real.png", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fetched["/real.png"] = true
		mu.Unlock()
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(a12PNG)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mgr, projectID := a12Project(t, "a12-datablob")
	loc, err := NewLocalizer(a12Client(t), mgr, projectID)
	if err != nil {
		t.Fatalf("NewLocalizer: %v", err)
	}
	htmlDoc := []byte(`<html><head><title>D</title>
<link rel="stylesheet" href="/s.css"></head><body>
<img src="/real.png" data-original="data:image/png;base64,AAAA" alt="x">
<a href="data:text/html,x">data-ссылка</a></body></html>`)
	res, err := loc.Localize(a12Ctx(t), LocalizeOptions{HTML: htmlDoc, PageURL: srv.URL + "/"})
	if err != nil {
		t.Fatalf("Localize: %v", err)
	}
	mu.Lock()
	if !fetched["/real.png"] {
		t.Errorf("/real.png не выкачан")
	}
	mu.Unlock()
	// data:/blob: не должны попасть в реестр.
	for _, a := range res.Registry.Assets {
		l := strings.ToLower(a.URL)
		if strings.HasPrefix(l, "data:") || strings.HasPrefix(l, "blob:") {
			t.Errorf("реестр содержит схему данных: %s", a.URL)
		}
	}
	// data:-значение атрибута сохранено (не переписано, не удалено).
	if !strings.Contains(string(res.HTML), "data:image/png;base64,AAAA") {
		t.Errorf("data:-атрибут не сохранён: %s", res.HTML)
	}
	if !strings.Contains(string(res.HTML), `href="data:text/html,x"`) {
		t.Errorf("data:-ссылка изменена: %s", res.HTML)
	}
}
