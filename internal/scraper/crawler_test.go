// Тесты Шага 17: нормализация URL, same-origin, SEO-сЛАГИ и полный обход
// многостраничного локального стенда (Zero-Mock: настоящие storage.Manager,
// SSRF-клиент тестового контура и httptest-сервер; браузерный прогон —
// через requireBrowser / $SITEFORGE_BROWSER с t.Skip при отсутствии браузера).
package scraper

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/go-rod/rod/lib/proto"

	"siteforge/internal/fixtures"
	"siteforge/internal/server"
	"siteforge/internal/storage"
)

// crawlSite — локальный многостраничный стенд Шага 17: редиректы (301),
// якоря, UTM-метки, циклические внутренние ссылки (ping↔pong), редирект-
// петля (loop-a↔loop-b), внешние ссылки, ресурсы для локализации.
type crawlSite struct {
	srv     *httptest.Server
	mu      sync.Mutex
	request map[string]int // счётчик запросов по пути (проверка дедупликации)
}

// startCrawlSite поднимает стенд и возвращает SSRF-клиент тестового контура.
func startCrawlSite(t *testing.T) (*crawlSite, *http.Client) {
	t.Helper()
	site := &crawlSite{request: map[string]int{}}

	serveHTML := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// Ошибку записи в ResponseWriter не контролируем: при обрыве соединения
		// клиент уже недоступен (стандартная конвенция net/http, см. fixtures).
		_, _ = w.Write([]byte(body))
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		site.mu.Lock()
		site.request[r.URL.Path]++
		site.mu.Unlock()

		switch r.URL.Path {
		// Ресурсы локализации (SSRF-клиент выкачает их через тот же стенд).
		case "/style.css":
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			_, _ = w.Write([]byte("body { margin: 0; }\n"))
			return
		case "/img/pic.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(append(append([]byte{}, pngSignature...), make([]byte, 128)...))
			return
		}

		// Редиректы (301): «/about» и «/about/» (нормализация завершающего «/»)
		// → «/about.html»; «/old-index» → «/» (сходимость редиректов);
		// редирект-петля loop-a↔loop-b (клиент остановит цикл ошибкой).
		switch r.URL.Path {
		case "/about", "/about/":
			http.Redirect(w, r, "/about.html", http.StatusMovedPermanently)
			return
		case "/old-index", "/old-index/":
			http.Redirect(w, r, "/", http.StatusMovedPermanently)
			return
		case "/loop-a":
			http.Redirect(w, r, "/loop-b", http.StatusMovedPermanently)
			return
		case "/loop-b":
			http.Redirect(w, r, "/loop-a", http.StatusMovedPermanently)
			return
		}

		switch r.URL.Path {
		case "/":
			serveHTML(w, `<html><head><title>Школа Точка</title><link rel="stylesheet" href="/style.css"></head>
<body><h1>Школа Точка</h1>
<a href="/about/">О нас</a>
<a href="/courses">Курсы</a>
<a href="/contact.html#form">Контакты</a>
<a href="/secret/deep">Скрытый раздел</a>
<a href="/ping">Пинг</a>
<a href="/old-index/">Корень (редирект)</a>
<a href="/loop-a">Петля</a>
<a href="https://external.example/promo">Внешняя ссылка</a>
<a href="mailto:info@school.ru">Почта</a>
<a href="#top">Якорь</a>
<img src="/img/pic.png" alt="логотип">
</body></html>`)
		case "/about.html":
			serveHTML(w, `<html><head><title>О школе</title></head>
<body><h1>О школе</h1>
<a href="/">На главную</a>
<a href="/courses">Курсы</a>
<a href="/secret/deep#sub">Вглубь</a>
</body></html>`)
		case "/courses":
			serveHTML(w, `<html><head><title>Курсы</title></head>
<body><h1>Курсы</h1>
<a href="/about/?utm_source=ya&amp;utm_medium=cpc">О нас (UTM)</a>
<a href="/secret/deep">Скрытый</a>
<a href="/ping">Пинг</a>
</body></html>`)
		case "/contact.html":
			serveHTML(w, `<html><head><title>Контакты</title></head>
<body><h1>Контакты</h1><section id="form">Форма записи</section>
<a href="/">На главную</a>
</body></html>`)
		case "/secret/deep":
			serveHTML(w, `<html><head><title>Скрытый раздел</title></head>
<body><h1 id="sub">Скрытый раздел</h1>
<a href="/secret/deeper">Ещё глубже</a>
</body></html>`)
		case "/secret/deeper":
			serveHTML(w, `<html><head><title>Глубина</title></head><body><h1>Глубина</h1></body></html>`)
		case "/ping":
			serveHTML(w, `<html><head><title>Пинг</title></head><body><a href="/pong">Понг</a></body></html>`)
		case "/pong":
			serveHTML(w, `<html><head><title>Понг</title></head><body><a href="/ping">Пинг</a></body></html>`)
		default:
			http.NotFound(w, r)
			return
		}
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	site.srv = srv

	client, err := fixtures.NewTestClient(10 * time.Second)
	if err != nil {
		t.Fatalf("SSRF-клиент тестового контура: %v", err)
	}
	return site, client
}

// count возвращает число запросов к пути стенда.
func (s *crawlSite) count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.request[path]
}

// newCrawlProject создаёт менеджера и проект обхода.
func newCrawlProject(t *testing.T) (*storage.Manager, string) {
	t.Helper()
	mgr := storage.NewManagerAt(t.TempDir())
	if _, err := mgr.Init("crawl-17", "Тест Шага 17", "http://donor.example/"); err != nil {
		t.Fatalf("Init проекта: %v", err)
	}
	return mgr, "crawl-17"
}

// crawlCtx — контекст тестового обхода с разумным пределом.
func crawlCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// runCrawl — полный обход стенда заданными лимитами.
func runCrawl(t *testing.T, client *http.Client, mgr *storage.Manager, projectID, startURL string, maxPages, maxDepth int) *CrawlResult {
	t.Helper()
	crawler, err := NewCrawler(client, mgr, projectID, CrawlerOptions{
		StartURL: startURL,
		MaxPages: maxPages,
		MaxDepth: maxDepth,
	})
	if err != nil {
		t.Fatalf("NewCrawler: %v", err)
	}
	result, err := crawler.Crawl(crawlCtx(t))
	if err != nil {
		t.Fatalf("Crawl: %v", err)
	}
	return result
}

// capturedURLs — множества нормализованных URL захваченных страниц.
func capturedURLs(result *CrawlResult) map[string]bool {
	out := map[string]bool{}
	for _, p := range result.Pages {
		out[p.OriginalURL] = true
	}
	return out
}

// TestNormalizeURL — нормализация URL Шага 17: UTM-метки, завершающий «/»,
// дефолтный порт, якоря, query-параметры, относительные ссылки от базы.
func TestNormalizeURL(t *testing.T) {
	cases := []struct{ raw, base, want string }{
		{"https://Donor.Example:443/About/?utm_source=ya&utm_campaign=x#sec", "", "https://donor.example/About#sec"},
		{"http://donor.example:80/a/b/?UTM_Medium=cpc&lang=ru", "", "http://donor.example/a/b?lang=ru"},
		{"http://donor.example:8080/a/", "", "http://donor.example:8080/a"},
		{"http://donor.example/", "", "http://donor.example/"},
		{"about.html", "http://donor.example/page/index.html", "http://donor.example/page/about.html"},
		{"/courses/", "http://donor.example/", "http://donor.example/courses"},
		{"../deep?x=1#y", "http://donor.example/a/b/", "http://donor.example/a/deep?x=1#y"},
		{"?utm_source=ya", "http://donor.example/p", "http://donor.example/p"},
	}
	for _, tc := range cases {
		got, err := NormalizeURL(tc.raw, tc.base)
		if err != nil {
			t.Errorf("NormalizeURL(%q, %q): %v", tc.raw, tc.base, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeURL(%q, %q) = %q, ожидалось %q", tc.raw, tc.base, got, tc.want)
		}
	}
	for _, bad := range []string{"", "ftp://donor.example", "/relative-without-base", "javascript:alert(1)"} {
		if _, err := NormalizeURL(bad, ""); err == nil {
			t.Errorf("NormalizeURL(%q): ожидалась ошибка", bad)
		}
	}
}

// TestIsSameOrigin — проверка принадлежности origin: схема, хост, порт
// (дефолтные порты эквивалентны), ошибки на битом входе.
func TestIsSameOrigin(t *testing.T) {
	cases := []struct {
		base, cand string
		want       bool
		wantErr    bool
	}{
		{"http://donor.example/a", "http://donor.example/b", true, false},
		{"http://donor.example:80/a", "http://donor.example/b", true, false},
		{"https://donor.example/a", "http://donor.example/b", false, false},
		{"http://donor.example/a", "https://donor.example/b", false, false},
		{"http://donor.example/a", "http://other.example/b", false, false},
		{"http://donor.example:8080/a", "http://donor.example/b", false, false},
		{"http://donor.example/a", "ftp://donor.example/b", false, true},
	}
	for _, tc := range cases {
		got, err := IsSameOrigin(tc.base, tc.cand)
		if tc.wantErr {
			if err == nil {
				t.Errorf("IsSameOrigin(%q, %q): ожидалась ошибка", tc.base, tc.cand)
			}
			continue
		}
		if err != nil {
			t.Errorf("IsSameOrigin(%q, %q): %v", tc.base, tc.cand, err)
			continue
		}
		if got != tc.want {
			t.Errorf("IsSameOrigin(%q, %q) = %v, ожидалось %v", tc.base, tc.cand, got, tc.want)
		}
	}
}

// TestSEOSlugFromPath — сЛАГИ: транслитерация, разделители, расширение,
// корень, пустой и значимый путь, потолок длины.
func TestSEOSlugFromPath(t *testing.T) {
	cases := []struct{ path, want string }{
		{"/about", "about"},
		{"/about.html", "about"},
		{"/obrazovanie/shkoly-old", "obrazovanie-shkoly-old"},
		{"/о-обучении", "o-obuchenii"},
		{"/", "index"},
		{"", "index"},
		{"!!!???", "index"},
		{"/index.html", "index"},
	}
	for _, tc := range cases {
		if got := SEOSlugFromPath(tc.path); got != tc.want {
			t.Errorf("SEOSlugFromPath(%q) = %q, ожидалось %q", tc.path, got, tc.want)
		}
	}
	long := SEOSlugFromPath("/" + strings.Repeat("a", 100))
	if len(long) > maxSEOSlugLen {
		t.Errorf("длина слага %d > %d", len(long), maxSEOSlugLen)
	}
}

// TestUniqueSlugAndLocalFile — коллизии сЛАГОВ и имена файлов рабочей копии.
func TestUniqueSlugAndLocalFile(t *testing.T) {
	used := map[string]bool{}
	if got := UniqueSlug("about", used); got != "about" || !used["about"] {
		t.Errorf("первый слаг: %q", got)
	}
	if got := UniqueSlug("about", used); got != "about-2" {
		t.Errorf("вторая коллизия: %q, ожидалось about-2", got)
	}
	if got := UniqueSlug("about", used); got != "about-3" {
		t.Errorf("третья коллизия: %q, ожидалось about-3", got)
	}
	if got := storage.LocalFileFor("index"); got != "working/index.html" {
		t.Errorf("LocalFileFor(index) = %q", got)
	}
	if got := storage.LocalFileFor("about-2"); got != "working/about-2.html" {
		t.Errorf("LocalFileFor(about-2) = %q", got)
	}
}

// TestStripURLFragment — отбрасывание якоря (ключ дедупликации обхода).
func TestStripURLFragment(t *testing.T) {
	if got := StripURLFragment("http://d/a#x"); got != "http://d/a" {
		t.Errorf("StripURLFragment: %q", got)
	}
	if got := StripURLFragment("http://d/a"); got != "http://d/a" {
		t.Errorf("StripURLFragment без якоря: %q", got)
	}
}

// TestNewCrawlerValidation — валидация входа ДО сетевых обращений.
func TestNewCrawlerValidation(t *testing.T) {
	mgr, projectID := newCrawlProject(t)
	client, err := fixtures.NewTestClient(5 * time.Second)
	if err != nil {
		t.Fatalf("SSRF-клиент: %v", err)
	}
	valid := CrawlerOptions{StartURL: "http://donor.example/"}
	if _, err := NewCrawler(nil, mgr, projectID, valid); err == nil {
		t.Error("nil-клиент: ожидалась ошибка (SSRF-защита обязательна)")
	}
	if _, err := NewCrawler(client, nil, projectID, valid); err == nil {
		t.Error("nil-менеджер: ожидалась ошибка")
	}
	if _, err := NewCrawler(client, mgr, "bad/id", valid); err == nil {
		t.Error("идентификатор проекта с запрещённым символом: ожидалась ошибка")
	}
	if _, err := NewCrawler(client, mgr, projectID, CrawlerOptions{StartURL: "ftp://donor.example"}); err == nil {
		t.Error("ftp-схема: ожидалась ошибка")
	}
	if _, err := NewCrawler(client, mgr, projectID, CrawlerOptions{StartURL: "http://donor.example", MaxPages: -1}); err == nil {
		t.Error("отрицательный лимит страниц: ожидалась ошибка")
	}
	if _, err := NewCrawler(client, mgr, projectID, CrawlerOptions{StartURL: "http://donor.example", MaxDepth: -1}); err == nil {
		t.Error("отрицательная глубина: ожидалась ошибка")
	}
	crawler, err := NewCrawler(client, mgr, projectID, valid)
	if err != nil {
		t.Fatalf("валидный вход отклонён: %v", err)
	}
	if crawler.opts.MaxPages != DefaultCrawlMaxPages || crawler.opts.MaxDepth != DefaultCrawlMaxDepth {
		t.Errorf("дефолтные лимиты: %d/%d, ожидалось %d/%d",
			crawler.opts.MaxPages, crawler.opts.MaxDepth, DefaultCrawlMaxPages, DefaultCrawlMaxDepth)
	}
}

// TestCrawlMultipage — основной приёмочный тест Шага 17: обход локального
// стенда с редиректами, якорями, UTM и циклами; карта urlmap.json; связность
// ВСЕХ внутренних ссылок рабочей копии; автономность working/.
func TestCrawlMultipage(t *testing.T) {
	site, client := startCrawlSite(t)
	mgr, projectID := newCrawlProject(t)
	startURL := site.srv.URL + "/"

	result := runCrawl(t, client, mgr, projectID, startURL, 0, 0)

	// 1. Захвачены все достижимые внутренние страницы (редирект-петля loop-a
	// остановлена клиентом и дала предупреждение — обход продолжился).
	urls := capturedURLs(result)
	want := []string{"/", "/about.html", "/courses", "/contact.html",
		"/secret/deep", "/secret/deeper", "/ping", "/pong"}
	if len(result.Pages) != len(want) {
		t.Errorf("захвачено страниц %d, ожидалось %d: %v", len(result.Pages), len(want), urls)
	}
	for _, p := range want {
		if !urls[site.srv.URL+p] {
			t.Errorf("страница %q не захвачена: %v", p, urls)
		}
	}

	// 2. Учёт редиректов и дедупликация: «/about/» (нормализация завершающего
	// «/» → «/about») через 301 даёт одну страницу по финальному «/about.html»;
	// UTM-ссылка со страницы /courses не создаёт повторного обхода.
	aboutPages := 0
	for _, p := range result.Pages {
		if strings.HasSuffix(p.OriginalURL, "/about.html") {
			aboutPages++
			if strings.Contains(p.OriginalURL, "utm_") {
				t.Errorf("UTM-метка не отброшена: %s", p.OriginalURL)
			}
		}
	}
	if aboutPages != 1 {
		t.Errorf("страниц «about» в карте %d, ожидалась 1 (дедупликация редиректов)", aboutPages)
	}
	if got := site.count("/about"); got != 1 {
		t.Errorf("запросов к /about (нормализация «/about/») = %d, ожидался 1", got)
	}
	if got := site.count("/about.html"); got != 1 {
		t.Errorf("запросов к /about.html (цель редиректа) = %d, ожидался 1", got)
	}
	if got := site.count("/about/"); got != 0 {
		t.Errorf("запросов к /about/ = %d, ожидался 0 (нормализация завершающего «/»)", got)
	}

	// 3. Сходимость редиректов: «/old-index» → «/» — цель уже захвачена,
	// дубликат отброшен с предупреждением (защита от зацикливания).
	convergence := false
	for _, w := range result.Warnings {
		if strings.Contains(w, "уже захвачена") && strings.Contains(w, "/old-index") {
			convergence = true
		}
	}
	if !convergence {
		t.Errorf("сходимость редиректа /old-index → / должна дать предупреждение: %v", result.Warnings)
	}

	// 4. Защита от зацикливания: циклическая пара ping↔pong захвачена по разу.
	if got := site.count("/ping"); got != 1 {
		t.Errorf("запросов к /ping = %d, ожидался 1 (зацикливание)", got)
	}
	if got := site.count("/pong"); got != 1 {
		t.Errorf("запросов к /pong = %d, ожидался 1 (зацикливание)", got)
	}
	hasLoopWarning := false
	for _, w := range result.Warnings {
		if strings.Contains(w, "loop-a") || strings.Contains(w, "loop-b") {
			hasLoopWarning = true
		}
	}
	if !hasLoopWarning {
		t.Errorf("редирект-петля loop-a↔loop-b должна дать предупреждение: %v", result.Warnings)
	}

	// 5. Внешние ссылки: отсечены, в карту попали со статусом external;
	// запросов к чужому домену не было (стенд их не обслуживает).
	if len(result.External) != 1 || !strings.HasPrefix(result.External[0], "https://external.example/") {
		t.Errorf("внешние ссылки: %v", result.External)
	}
	if len(result.SkippedLimit) != 0 {
		t.Errorf("при дефолтных лимитах отсечений нет, получено: %v", result.SkippedLimit)
	}

	// 6. urlmap.json на диске: captured-записи с local_file/seo_slug/title,
	// external-запись; статусы — только captured/external.
	projDir := mgr.ProjectDir(projectID)
	var urlMap storage.URLMap
	data, err := os.ReadFile(filepath.Join(projDir, storage.FileURLMap))
	if err != nil {
		t.Fatalf("чтение urlmap.json: %v", err)
	}
	if err := json.Unmarshal(data, &urlMap); err != nil {
		t.Fatalf("urlmap.json: некорректный JSON: %v", err)
	}
	capturedCount, externalCount := 0, 0
	for _, page := range urlMap.Pages {
		switch page.Status {
		case storage.URLStatusCaptured:
			capturedCount++
			if !strings.HasPrefix(page.LocalFile, "working/") || !strings.HasSuffix(page.LocalFile, ".html") {
				t.Errorf("captured %s: local_file %q", page.OriginalURL, page.LocalFile)
			}
			if page.SEOSlug == "" {
				t.Errorf("captured %s: пустой seo_slug", page.OriginalURL)
			}
		case storage.URLStatusExternal:
			externalCount++
			if page.LocalFile != "" || page.SEOSlug != "" {
				t.Errorf("external %s: не пустые local_file/seo_slug", page.OriginalURL)
			}
		default:
			t.Errorf("неожиданный статус %q у %s", page.Status, page.OriginalURL)
		}
	}
	if capturedCount != len(want) || externalCount != 1 {
		t.Errorf("urlmap: captured %d (ожидалось %d), external %d (ожидалось 1)",
			capturedCount, len(want), externalCount)
	}
	// Title из <title> донора.
	titles := map[string]string{}
	for _, page := range urlMap.Pages {
		titles[page.OriginalURL] = page.Title
	}
	if titles[site.srv.URL+"/about.html"] != "О школе" {
		t.Errorf("title страницы /about.html: %q", titles[site.srv.URL+"/about.html"])
	}

	// 7. Рабочая копия: все страницы + sf-runtime.js в working/; dom_map.json
	// и facts.json — в корне проекта (контракт storage, как в Шагах 10–12).
	workingDir := filepath.Join(projDir, storage.DirWorking)
	for _, p := range result.Pages {
		pageData, err := os.ReadFile(filepath.Join(projDir, filepath.FromSlash(p.LocalFile)))
		if err != nil || len(pageData) == 0 {
			t.Errorf("страница %s: %v", p.LocalFile, err)
			continue
		}
		htmlText := string(pageData)
		if !strings.Contains(htmlText, "sf-runtime.js") {
			t.Errorf("%s: не подключён sf-runtime.js", p.LocalFile)
		}
		if !strings.Contains(htmlText, "sf-blk-") {
			t.Errorf("%s: нет классов sf-blk-XXX (индексация Шага 10)", p.LocalFile)
		}
	}
	for _, name := range []string{"sf-runtime.js", "index.html", "about.html", "courses.html"} {
		if _, err := os.Stat(filepath.Join(workingDir, name)); err != nil {
			t.Errorf("working/%s: %v", name, err)
		}
	}
	for _, name := range []string{"dom_map.json", "facts.json"} {
		if _, err := os.Stat(filepath.Join(projDir, name)); err != nil {
			t.Errorf("проект/%s: %v", name, err)
		}
	}

	// 8. Связность ВСЕХ внутренних ссылок рабочей копии (приёмка Шага 17):
	// каждая относительная ссылка и каждый ресурс ведут на существующий файл.
	assertWorkingLinksResolve(t, workingDir, result.Pages)

	// 9. Переписывание ссылок между страницами: якоря сохранены, внешние не тронуты.
	indexHTML, err := os.ReadFile(filepath.Join(workingDir, "index.html"))
	if err != nil {
		t.Fatalf("чтение index.html: %v", err)
	}
	indexText := string(indexHTML)
	for _, marker := range []string{
		`href="about.html"`,                     // нормализация «/about/» → локальный файл
		`href="courses.html"`,                   // прямая внутренняя ссылка
		`href="contact.html#form"`,              // якорь сохранён
		`href="ping.html"`,                      // циклическая пара перелинкована
		`href="https://external.example/promo"`, // внешняя — без изменений
		`href="mailto:info@school.ru"`,          // mailto — без изменений
		`href="index.html"`,                     // «/old-index/» (сходимость редиректа) → корень
	} {
		if !strings.Contains(indexText, marker) {
			t.Errorf("index.html: отсутствует %q", marker)
		}
	}
	if strings.Contains(indexText, "utm_") {
		t.Errorf("index.html: осталась UTM-метка в ссылках")
	}
	aboutHTML, err := os.ReadFile(filepath.Join(workingDir, "about.html"))
	if err != nil {
		t.Fatalf("чтение about.html: %v", err)
	}
	if !strings.Contains(string(aboutHTML), `href="secret-deep.html#sub"`) {
		t.Errorf("about.html: якорная ссылка на вложенную страницу переписана неверно: %s", aboutHTML)
	}
}

// assertWorkingLinksResolve проверяет связность рабочей копии: все относительные
// <a href>, <link href> и <img src> разрешаются в существующие файлы working/;
// абсолютные ссылки — внешние или отсечённые лимитом (донор), в связности не участвуют.
func assertWorkingLinksResolve(t *testing.T, workingDir string, pages []CrawledPage) {
	t.Helper()
	for _, p := range pages {
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(string(p.HTML)))
		if err != nil {
			t.Fatalf("%s: разбор рабочей страницы: %v", p.LocalFile, err)
		}
		check := func(attr, value string) {
			value = strings.TrimSpace(value)
			if value == "" || isNonPageScheme(value) {
				return
			}
			if strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") || strings.HasPrefix(value, "//") {
				return // внешняя или отсечённая лимитом ссылка донора — не файл проекта
			}
			name := value
			if i := strings.IndexAny(name, "?#"); i >= 0 {
				name = name[:i]
			}
			if name == "" {
				return // якорь текущей страницы
			}
			candidate := filepath.Join(workingDir, filepath.FromSlash(name))
			if _, err := os.Stat(candidate); err != nil {
				t.Errorf("%s: %s=%q не разрешается в файл рабочей копии: %v", p.LocalFile, attr, value, err)
			}
		}
		doc.Find("a[href]").Each(func(_ int, s *goquery.Selection) { check("href", s.AttrOr("href", "")) })
		doc.Find("link[href]").Each(func(_ int, s *goquery.Selection) { check("link href", s.AttrOr("href", "")) })
		doc.Find("img[src]").Each(func(_ int, s *goquery.Selection) { check("img src", s.AttrOr("src", "")) })
	}
}

// TestCrawlPageLimit — лимит по количеству страниц: сверх лимита внутренние
// ссылки получают статус skipped_limit и абсолютный URL донора в рабочей копии.
func TestCrawlPageLimit(t *testing.T) {
	site, client := startCrawlSite(t)
	mgr, projectID := newCrawlProject(t)
	result := runCrawl(t, client, mgr, projectID, site.srv.URL+"/", 3, 0)

	if len(result.Pages) != 3 {
		t.Errorf("захвачено страниц %d, ожидалось 3 (лимит): %v", len(result.Pages), capturedURLs(result))
	}
	if len(result.SkippedLimit) == 0 {
		t.Fatal("отсечённых лимитом ссылок нет")
	}
	for _, u := range result.SkippedLimit {
		if !strings.HasPrefix(u, site.srv.URL+"/") {
			t.Errorf("отсечённая ссылка вне origin: %s", u)
		}
	}
	// Отсечённые страницы в карту попали со статусом skipped_limit.
	skippedInMap := 0
	for _, page := range result.URLMap.Pages {
		if page.Status == storage.URLStatusSkippedLimit {
			skippedInMap++
		}
	}
	if skippedInMap != len(result.SkippedLimit) {
		t.Errorf("urlmap: skipped_limit %d, в результате %d", skippedInMap, len(result.SkippedLimit))
	}
	// Маркировка для Deploy Gate: отсечённая ссылка в рабочей копии — абсолютный URL донора.
	indexHTML, err := os.ReadFile(filepath.Join(mgr.ProjectDir(projectID), storage.DirWorking, "index.html"))
	if err != nil {
		t.Fatalf("чтение index.html: %v", err)
	}
	if !strings.Contains(string(indexHTML), site.srv.URL+"/contact.html") {
		t.Errorf("index.html: отсечённая внутренняя ссылка не маркирована абсолютным URL донора")
	}
}

// TestCrawlDepthLimit — лимит по глубине: страницы глубже MaxDepth не
// обходятся и получают skipped_limit.
func TestCrawlDepthLimit(t *testing.T) {
	site, client := startCrawlSite(t)
	mgr, projectID := newCrawlProject(t)
	result := runCrawl(t, client, mgr, projectID, site.srv.URL+"/", 0, 1)

	urls := capturedURLs(result)
	// Глубина 1: старница + её прямые ссылки.
	for _, p := range []string{"/", "/about.html", "/courses", "/contact.html", "/secret/deep", "/ping"} {
		if !urls[site.srv.URL+p] {
			t.Errorf("глубина 1: страница %q не захвачена", p)
		}
	}
	// Глубина 2 (дети глубины 1) — вне лимита.
	for _, p := range []string{"/secret/deeper", "/pong"} {
		if urls[site.srv.URL+p] {
			t.Errorf("глубина 1: страница %q не должна быть захвачена", p)
		}
		found := false
		for _, u := range result.SkippedLimit {
			if strings.HasSuffix(u, p) {
				found = true
			}
		}
		if !found {
			t.Errorf("глубина 1: %q должна быть помечена skipped_limit: %v", p, result.SkippedLimit)
		}
	}
	if len(result.Pages) != 6 {
		t.Errorf("захвачено страниц %d, ожидалось 6: %v", len(result.Pages), urls)
	}
}

// TestCrawlBrowser — браузерная приёмка Шага 17: рабочая копия многостраничного
// обхода отдаётся PreviewServer; headless-браузер открывает КАЖДУЮ страницу без
// внешних запросов и без ответов 404/≥400 (автономность working/).
// Прогон через FindBrowser / $SITEFORGE_BROWSER; при отсутствии браузера — skip.
func TestCrawlBrowser(t *testing.T) {
	bin := requireBrowser(t)
	site, client := startCrawlSite(t)
	mgr, projectID := newCrawlProject(t)
	result := runCrawl(t, client, mgr, projectID, site.srv.URL+"/", 0, 0)

	workingDir := filepath.Join(mgr.ProjectDir(projectID), storage.DirWorking)
	preview, err := server.NewPreviewServer("127.0.0.1:0", workingDir, "http://127.0.0.1:8787")
	if err != nil {
		t.Fatalf("NewPreviewServer: %v", err)
	}
	if err := preview.Start(); err != nil {
		t.Fatalf("Start preview: %v", err)
	}
	t.Cleanup(func() {
		ctxShutdown, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelShutdown()
		if err := preview.Shutdown(ctxShutdown); err != nil {
			t.Errorf("Shutdown preview: %v", err)
		}
	})
	previewURL := "http://" + preview.Addr() + "/"

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	session, err := NewSession(ctx, BrowserOptions{BrowserPath: bin, Headless: true})
	if err != nil {
		t.Fatalf("браузер превью: %v", err)
	}
	defer func() {
		if closeErr := session.Close(); closeErr != nil {
			t.Errorf("закрытие браузера превью: %v", closeErr)
		}
	}()
	page := session.Page().Context(ctx)

	var mu sync.Mutex
	var reqHosts []string
	// Ответы хранятся парами «URL → статус»: favicon.ico запрашивает сам
	// браузер (инфраструктурный запрос, не ресурс сайта) — в приёмке автономности
	// он не участвует; все прочие ответы обязаны быть 2xx-3xx.
	var responses []struct {
		url    string
		status int
	}
	stop := page.EachEvent(
		func(e *proto.NetworkRequestWillBeSent) {
			if u, err := url.Parse(e.Request.URL); err == nil {
				mu.Lock()
				reqHosts = append(reqHosts, u.Host)
				mu.Unlock()
			}
		},
		func(e *proto.NetworkResponseReceived) {
			mu.Lock()
			responses = append(responses, struct {
				url    string
				status int
			}{e.Response.URL, e.Response.Status})
			mu.Unlock()
		},
	)
	go stop()

	previewHost := ""
	if u, err := url.Parse(previewURL); err == nil {
		previewHost = u.Host
	}
	for _, p := range result.Pages {
		mu.Lock()
		reqHosts, responses = nil, nil
		mu.Unlock()

		target := previewURL + filepath.Base(p.LocalFile)
		if err := page.Navigate(target); err != nil {
			t.Fatalf("навигация на %s: %v", target, err)
		}
		if err := page.WaitLoad(); err != nil {
			t.Fatalf("ожидание загрузки %s: %v", target, err)
		}
		// Пауза на поздние ответы (deferred-скрипты, ресурсы).
		time.Sleep(500 * time.Millisecond)

		mu.Lock()
		requests := len(reqHosts)
		for _, h := range reqHosts {
			if h != previewHost {
				t.Errorf("%s: внешний запрос на хост %s", p.LocalFile, h)
			}
		}
		for _, resp := range responses {
			if resp.status == 404 && strings.HasSuffix(resp.url, "/favicon.ico") {
				continue // инфраструктурный запрос браузера, не ресурс рабочей копии
			}
			if resp.status == 404 || resp.status >= 400 {
				t.Errorf("%s: ответ %d на %s при загрузке %s (ожидался 2xx-3xx)", p.LocalFile, resp.status, resp.url, target)
			}
		}
		mu.Unlock()
		if requests == 0 {
			t.Errorf("%s: сетевых запросов нет — страница не загрузилась", p.LocalFile)
		}
	}
}
