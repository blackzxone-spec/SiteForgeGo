// Многостраничный краулер проекта (Шаг 17, steps/17_multipage_crawler.md):
// обход внутренних страниц донора строго в пределах исходного origin
// (same-origin) с лимитами по количеству страниц и глубине, нормализацией
// и дедупликацией URL (редиректы учитываются по финальному адресу),
// защитой от зацикливания и посещённых-меток, отсечением чужих доменов.
//
// Каждая обойдённая страница проходит существующий контур обработки:
// локализация ресурсов (Localizer, SSRF-клиент) → санитизация (SanitizeHTML)
// → индексация (indexer.Index, классы sf-blk-XXX) → переписывание внутренних
// ссылок <a href> на локальные файлы working/ (автономная работа без донора)
// → запись ВСЕХ страниц и снимка donor/ (исходный HTML каждой страницы —
// эталон visual-diff/Split-View для краулер-проектов, P1-2), sf-runtime.js,
// dom_map.json, facts.json и urlmap.json ОДНОЙ атомарной мутацией
// storage.Mutate «build_crawl».
//
// Сложные разделы с клиентским роутингом/динамическими фильтрами
// (регламент REVERSE_ENGINEERING.md) краулер не исполняет: для них
// DTO-структуры восстанавливаются внешним контуром reverse-api-engineer
// в /tmp/siteforge-rev/ (Шаг 04 регламента), в репозиторий переносится
// только чистый Go-код.
package scraper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"

	"siteforge"
	"siteforge/internal/httpretry"
	"siteforge/internal/indexer"
	"siteforge/internal/storage"
)

const (
	// DefaultCrawlMaxPages — лимит обхода по количеству страниц (Шаг 17).
	DefaultCrawlMaxPages = 15

	// DefaultCrawlMaxDepth — лимит обхода по глубине (старница = 0).
	DefaultCrawlMaxDepth = 3

	// maxPageSize — потолок тела одной HTML-страницы (защита от выкачки
	// бесконечного потока; по аналогии с лимитом ресурсов 15 МБ Шага 08).
	maxPageSize = 10 << 20
)

// CrawlerOptions — параметры обхода.
type CrawlerOptions struct {
	// StartURL — стартовая страница донора (http/https с хостом).
	StartURL string

	// MaxPages — максимум обойдённых страниц; 0 → DefaultCrawlMaxPages.
	// Страницы вне лимита получают статус skipped_limit в urlmap.json.
	MaxPages int

	// MaxDepth — максимум глубины обхода (старница = 0); 0 → DefaultCrawlMaxDepth.
	// Внутренние ссылки глубже лимита получают статус skipped_limit.
	MaxDepth int
}

// CrawledPage — обойдённая и обработанная страница проекта.
type CrawledPage struct {
	// OriginalURL — нормализованный URL донора после редиректов
	// (UTM-метки отброшены, якорь удалён).
	OriginalURL string

	// LocalFile — путь проекта рабочей копии: «working/<slug>.html».
	LocalFile string

	// SEOSlug — слаг страницы (карта маршрутов, Шаг 24).
	SEOSlug string

	// Title — <title> страницы донора.
	Title string

	// Depth — глубина обхода (старница = 0).
	Depth int

	// HTML — итоговый HTML рабочей копии: локализованные ресурсы,
	// санитизация, классы sf-blk-XXX и переписанные внутренние ссылки.
	HTML []byte

	// OriginalHTML — исходный HTML донора до локализации/санитизации
	// (снимок donor/: эталон visual-diff/Split-View, P1-2).
	OriginalHTML []byte
}

// CrawlResult — результат полного цикла обхода и сборки working/.
type CrawlResult struct {
	// Pages — обойдённые страницы в порядке обхода (первая — стартовая).
	Pages []CrawledPage

	// External — нормализованные ссылки на сторонние origin (не клонируются;
	// в urlmap.json получают статус external).
	External []string

	// SkippedLimit — внутренние ссылки вне лимита обхода (страницы/глубина);
	// в urlmap.json — статус skipped_limit (проверка Deploy Gate, Шаг 26).
	SkippedLimit []string

	// URLMap — карта маршрутов (записана в urlmap.json той же мутацией).
	URLMap storage.URLMap

	// DOMMap / Facts — карта блоков и реестр фактов стартовой страницы
	// (dom_map.json и facts.json проекта: контракт Шагов 10–12 привязан
	// к главной странице обхода).
	DOMMap *indexer.DOMMap
	Facts  *storage.FactRegistry

	// Warnings — некритичные сбои (недоступные страницы, нелокализованные
	// ресурсы, битые ссылки): обход продолжается, но вызывающий код обязан
	// показать предупреждения (Zero-Mock: без молчаливых отбросов).
	Warnings []string
}

// Crawler — краулер многостраничного сайта. Все сетевые запросы выполняются
// ТОЛЬКО переданным SSRF-защищённым клиентом (internal/server.SSRFChecker с
// явными разрешениями) — как и локализация Шага 08.
type Crawler struct {
	client    *http.Client
	mgr       *storage.Manager
	projectID string
	opts      CrawlerOptions
}

// NewCrawler создаёт краулер и валидирует вход ДО любых сетевых обращений:
// клиент обязателен (SSRF-защита), менеджер проектов и ID валидны, стартовый
// URL — http/https с хостом, лимиты неотрицательны.
func NewCrawler(client *http.Client, mgr *storage.Manager, projectID string, opts CrawlerOptions) (*Crawler, error) {
	if client == nil {
		return nil, errors.New("scraper: не передан SSRF-защищённый HTTP-клиент краулера")
	}
	if mgr == nil {
		return nil, errors.New("scraper: не передан storage.Manager краулера")
	}
	if err := storage.ValidateProjectID(projectID); err != nil {
		return nil, fmt.Errorf("scraper: %w", err)
	}
	startNorm, err := NormalizeURL(opts.StartURL, "")
	if err != nil {
		return nil, err
	}
	if opts.MaxPages < 0 {
		return nil, fmt.Errorf("scraper: лимит страниц не может быть отрицательным: %d", opts.MaxPages)
	}
	if opts.MaxDepth < 0 {
		return nil, fmt.Errorf("scraper: глубина обхода не может быть отрицательной: %d", opts.MaxDepth)
	}
	if opts.MaxPages == 0 {
		opts.MaxPages = DefaultCrawlMaxPages
	}
	if opts.MaxDepth == 0 {
		opts.MaxDepth = DefaultCrawlMaxDepth
	}
	opts.StartURL = startNorm
	return &Crawler{client: client, mgr: mgr, projectID: projectID, opts: opts}, nil
}

// crawlEntry — элемент очереди обхода.
type crawlEntry struct {
	url   string // нормализованный URL без якоря (ключ дедупликации)
	depth int
}

// crawlPage — успешно захваченная (fetch) страница до обработки контуром.
type crawlPage struct {
	url   string // нормализованный финальный URL (после редиректов)
	body  []byte
	title string
	depth int
	doc   *goquery.Document
}

// discoverPhase — промежуточные данные фазы обхода.
type discoverPhase struct {
	captured map[string]*crawlPage
	order    []string // порядок захвата (ключи без якоря)
	visited  map[string]bool
	// redirects — таблица «адрес запроса → финальный URL» (учёт редиректов
	// при переписывании ссылок: «/about» → «/about.html» → about.html).
	redirects map[string]string
	external  []string
	extSeen   map[string]bool
	skipped   []string
	skipSeen  map[string]bool
	warnings  []string
	badLinks  int
}

// Crawl выполняет полный цикл: обход (BFS, same-origin, лимиты страниц и
// глубины, дедупликация по нормализованному финальному URL) → обработка
// каждой страницы контуром локализации/санитизации/индексации → переписывание
// внутренних ссылок → атомарная запись working/ и urlmap.json одной мутацией.
func (c *Crawler) Crawl(ctx context.Context) (*CrawlResult, error) {
	phase, err := c.discover(ctx)
	if err != nil {
		return nil, err
	}
	return c.build(ctx, phase)
}

// discover — фаза обхода: BFS от стартовой страницы. Возвращает страницы
// в порядке захвата, внешние и отсечённые лимитом ссылки, предупреждения.
func (c *Crawler) discover(ctx context.Context) (*discoverPhase, error) {
	phase := &discoverPhase{
		captured:  map[string]*crawlPage{},
		order:     []string{},
		visited:   map[string]bool{},
		redirects: map[string]string{},
		external:  []string{},
		skipped:   []string{},
		extSeen:   map[string]bool{},
		skipSeen:  map[string]bool{},
		warnings:  []string{},
		badLinks:  0,
	}

	startKey := StripURLFragment(c.opts.StartURL)
	phase.visited[startKey] = true
	queue := []crawlEntry{{url: startKey, depth: 0}}

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("scraper: обход прерван: %w", err)
		}
		entry := queue[0]
		queue = queue[1:]

		page, err := c.fetchPage(ctx, entry.url)
		if err != nil {
			phase.warnings = append(phase.warnings, err.Error())
			continue
		}
		page.depth = entry.depth

		// Редиректы: страница опознаётся по финальному URL. Сходимость
		// редиректов («/about/» → «/about.html» и прямая ссылка на
		// «/about.html») даёт одну страницу карты — повторный захват
		// исключён (защита от зацикливания на уровне дедупликации).
		finalKey := StripURLFragment(page.url)
		// Таблица редиректов: ссылка «/about/» (нормализована в «/about») ведёт
		// на «/about.html» — переписывание ссылок обязано найти цель через неё.
		// Фиксируется и для сходимости редиректов («/old-index» → «/»).
		if finalKey != entry.url {
			phase.redirects[entry.url] = finalKey
		}
		if existing, dup := phase.captured[finalKey]; dup {
			phase.warnings = append(phase.warnings, fmt.Sprintf(
				"редирект %s → %s: цель уже захвачена, дубликат отброшен", entry.url, existing.url))
			continue
		}
		phase.visited[finalKey] = true
		phase.captured[finalKey] = page
		phase.order = append(phase.order, finalKey)

		// Сбор ссылок страницы: same-origin → в очередь (с лимитами),
		// чужие origin → внешний список, якоря/mailto/tel/javascript — пропуск.
		page.doc.Find("a[href]").Each(func(_ int, s *goquery.Selection) {
			raw := strings.TrimSpace(s.AttrOr("href", ""))
			if raw == "" || isNonPageScheme(raw) {
				return
			}
			cand, err := NormalizeURL(raw, page.url)
			if err != nil {
				phase.badLinks++
				return
			}
			key := StripURLFragment(cand)
			if phase.visited[key] || phase.captured[key] != nil {
				return // дедупликация: уже в очереди, захвачена или достижима
			}
			sameOrigin, err := IsSameOrigin(page.url, cand)
			if err != nil {
				phase.badLinks++
				return
			}
			if !sameOrigin {
				if !phase.extSeen[key] {
					phase.extSeen[key] = true
					phase.external = append(phase.external, cand)
				}
				return
			}
			// Внутренняя ссылка: лимиты обхода. Счётчик «захваченные + очередь»
			// — гарантированный потолок числа страниц за один прогон.
			if len(phase.captured)+len(queue) >= c.opts.MaxPages {
				phase.markSkipped(key, cand)
				return
			}
			if entry.depth+1 > c.opts.MaxDepth {
				phase.markSkipped(key, cand)
				return
			}
			phase.visited[key] = true
			queue = append(queue, crawlEntry{url: key, depth: entry.depth + 1})
		})
	}

	// Финальная проверка отмены (P3-5/F1): если очередь опустошилась отвалом
	// единственной (стартовой) страницы по дедлайну/отмене ctx, деградация не
	// должна маскироваться под успех (nil err + пустой проект): ошибка
	// пробрасывается честно, с сохранением errors.Is(err, ctx.Err()).
	if err := ctx.Err(); err != nil && len(phase.order) == 0 {
		return nil, fmt.Errorf("scraper: обход прерван: %w", err)
	}

	if phase.badLinks > 0 {
		phase.warnings = append(phase.warnings,
			fmt.Sprintf("пропущено некорректных ссылок донора: %d", phase.badLinks))
	}
	return phase, nil
}

// markSkipped фиксирует внутреннюю ссылку вне лимита обхода (дедупликация).
func (p *discoverPhase) markSkipped(key, cand string) {
	if p.skipSeen[key] {
		return
	}
	p.skipSeen[key] = true
	p.skipped = append(p.skipped, cand)
}

// fetchPage выкачивает страницу SSRF-клиентом (редиректы обслуживает сам
// клиент; финальный адрес берётся из resp.Request.URL) и разбирает DOM.
// Временные сбои 429/500/503 повторяются с ограниченным backoff
// (internal/httpretry, P3-6). Некритичные случаи (нет доступа, не-HTML)
// возвращают ошибку-предупреждение: обход продолжается со следующей очередью.
func (c *Crawler) fetchPage(ctx context.Context, rawURL string) (*crawlPage, error) {
	resp, err := httpretry.Do(ctx, httpretry.Options{}, func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, fmt.Errorf("scraper: запрос %s: %w", rawURL, err)
		}
		resp, err := c.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("scraper: недоступна страница %s: %w", rawURL, err)
		}
		return resp, nil
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("scraper: страница %s: статус %d, захват пропущен", rawURL, resp.StatusCode)
	}
	if contentType := resp.Header.Get("Content-Type"); !strings.Contains(contentType, "text/html") {
		return nil, fmt.Errorf("scraper: %s: не HTML (%q), обход пропущен", rawURL, contentType)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPageSize))
	if err != nil {
		return nil, fmt.Errorf("scraper: чтение %s: %w", rawURL, err)
	}

	finalURL, err := NormalizeURL(resp.Request.URL.String(), "")
	if err != nil {
		return nil, fmt.Errorf("scraper: некорректный финальный URL %s: %w", rawURL, err)
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("scraper: разбор HTML %s: %w", rawURL, err)
	}
	return &crawlPage{
		url:   finalURL,
		body:  body,
		title: strings.TrimSpace(doc.Find("title").First().Text()),
		doc:   doc,
	}, nil
}

// isNonPageScheme — ссылки, не являющиеся страницами (якоря страницы,
// почта/телефон/скрипты/данные): в обход и карту маршрутов не попадают.
func isNonPageScheme(raw string) bool {
	lower := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(lower, "#"),
		strings.HasPrefix(lower, "javascript:"),
		strings.HasPrefix(lower, "mailto:"),
		strings.HasPrefix(lower, "tel:"),
		strings.HasPrefix(lower, "data:"):
		return true
	}
	return false
}

// build — фаза обработки: слаг и локальный файл каждой странице, контур
// локализация → санитизация → индексация, переписывание внутренних ссылок,
// аудит фактов стартовой страницы и ОДНА атомарная мутация storage «build_crawl»
// (страницы working/ + sf-runtime.js + dom_map.json + facts.json + urlmap.json).
func (c *Crawler) build(ctx context.Context, phase *discoverPhase) (*CrawlResult, error) {
	localizer, err := NewLocalizer(c.client, c.mgr, c.projectID)
	if err != nil {
		return nil, err
	}

	// Карта соответствия «нормализованный URL (без якоря) → локальный файл»:
	// сначала резервируется «index» под home-страницу, затем сЛАГИ выдаются
	// остальным (коллизии устраняются UniqueSlug, порядок детерминирован).
	localFiles := map[string]string{}
	homeKey := ""
	for _, key := range phase.order {
		if u, err := url.Parse(key); err == nil && u.Path == "/" {
			homeKey = key
			break
		}
	}
	usedSlugs := map[string]bool{}
	if homeKey != "" {
		usedSlugs["index"] = true
		localFiles[homeKey] = storage.LocalFileFor("index")
	}
	for _, key := range phase.order {
		if key == homeKey {
			continue
		}
		u, err := url.Parse(key)
		if err != nil {
			return nil, fmt.Errorf("scraper: некорректный захваченный URL %q: %w", key, err)
		}
		slug := UniqueSlug(SEOSlugFromPath(u.Path), usedSlugs)
		localFiles[key] = storage.LocalFileFor(slug)
	}

	result := &CrawlResult{Warnings: phase.warnings}
	for _, key := range phase.order {
		page := phase.captured[key]
		crawled := CrawledPage{
			OriginalURL:  page.url,
			LocalFile:    localFiles[key],
			SEOSlug:      slugOfLocalFile(path.Base(localFiles[key])),
			Title:        page.title,
			Depth:        page.depth,
			OriginalHTML: page.body,
		}

		// Контур обработки страницы (Шаги 08–10): ресурсы → чистка → sf-blk.
		loc, err := localizer.Localize(ctx, LocalizeOptions{HTML: page.body, PageURL: page.url})
		if err != nil {
			return nil, fmt.Errorf("scraper: локализация %s: %w", page.url, err)
		}
		for _, f := range loc.Failures {
			result.Warnings = append(result.Warnings, fmt.Sprintf("ресурс не локализован (%s): %s", f.URL, f.Error))
		}
		for _, stub := range loc.Stubs {
			result.Warnings = append(result.Warnings, fmt.Sprintf("ресурс заменён заглукой (сверх лимита): %s", stub))
		}
		sanitized, err := SanitizeHTML(loc.HTML)
		if err != nil {
			return nil, fmt.Errorf("scraper: санитизация %s: %w", page.url, err)
		}
		indexed, domMap, err := indexer.Index(sanitized)
		if err != nil {
			return nil, fmt.Errorf("scraper: индексация %s: %w", page.url, err)
		}

		// Автономность: внутренние ссылки → локальные файлы working/;
		// внутренние вне лимита → абсолютный URL донора (маркер Deploy Gate).
		rewritten, err := rewriteInternalLinks(indexed, page.url, localFiles, phase.redirects)
		if err != nil {
			return nil, fmt.Errorf("scraper: переписывание ссылок %s: %w", page.url, err)
		}
		crawled.HTML = rewritten
		result.Pages = append(result.Pages, crawled)

		// Карта блоков и факты — контракт стартовой страницы обхода.
		if len(result.Pages) == 1 {
			result.DOMMap = domMap
			facts, err := indexer.Audit(rewritten)
			if err != nil {
				return nil, fmt.Errorf("scraper: аудит фактов %s: %w", page.url, err)
			}
			result.Facts = facts
		}
	}

	result.SkippedLimit = append(result.SkippedLimit, phase.skipped...)
	result.External = append(result.External, phase.external...)
	result.URLMap = BuildURLMap(result.Pages, result.SkippedLimit, result.External)

	if err := c.writeWorking(result); err != nil {
		return nil, err
	}
	return result, nil
}

// slugOfLocalFile восстанавливает слаг из имени файла (обратимость
// LocalFileFor: «index.html» → «index», «about-2.html» → «about-2»).
func slugOfLocalFile(fileName string) string {
	return strings.TrimSuffix(fileName, ".html")
}

// rewriteInternalLinks переписывает <a href> рабочей страницы:
//   - ссылка на захваченную страницу → локальный файл (все страницы лежат
//     в одном каталоге working/, поэтому имя относительное) с сохранением
//     якоря («contact.html#form»); редиректы учитываются таблицей обхода
//     («/about» → «/about.html» → about.html, «/old-index» → «/» → index.html);
//   - внутренняя ссылка вне лимита обхода → абсолютный нормализованный URL
//     донора (страницы нет в working/; факт фиксирует urlmap.json со
//     статусом skipped_limit — проверка Deploy Gate, Шаг 26);
//   - внешние, mailto/tel/javascript/data и якоря — без изменений.
func rewriteInternalLinks(src []byte, pageURL string, localFiles, redirects map[string]string) ([]byte, error) {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(src))
	if err != nil {
		return nil, err
	}

	doc.Find("a[href]").Each(func(_ int, s *goquery.Selection) {
		raw := strings.TrimSpace(s.AttrOr("href", ""))
		if raw == "" || isNonPageScheme(raw) {
			return
		}
		cand, err := NormalizeURL(raw, pageURL)
		if err != nil {
			return // битую ссылку донора оставляем как есть (предупреждения — фаза обхода)
		}
		fragment := ""
		if i := strings.IndexByte(cand, '#'); i >= 0 {
			fragment, cand = cand[i:], cand[:i]
		}
		key := StripURLFragment(cand)
		target := localFiles[key]
		if target == "" {
			// Цель за редиректом: «/about» → «/about.html» (таблица обхода).
			if finalKey, ok := redirects[key]; ok {
				target = localFiles[finalKey]
			}
		}
		if target != "" {
			s.SetAttr("href", path.Base(target)+fragment)
			return
		}
		// Внутренняя, но незахваченная (лимит обхода): абсолютный URL донора.
		if sameOrigin, err := IsSameOrigin(pageURL, cand+fragment); err == nil && sameOrigin {
			s.SetAttr("href", cand+fragment)
		}
	})

	var buf bytes.Buffer
	if err := html.Render(&buf, doc.Get(0)); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeWorking записывает рабочую копию проекта ОДНОЙ атомарной мутацией
// «build_crawl» (WAL + снимок ревизии): все страницы working/, снимок
// donor/ (исходный HTML каждой страницы — эталон visual-diff/Split-View,
// P1-2), sf-runtime.js (встроенный фронтенд), dom_map.json и facts.json
// стартовой страницы, urlmap.json карты маршрутов.
func (c *Crawler) writeWorking(result *CrawlResult) error {
	runtimeJS, err := fs.ReadFile(siteforge.WebFS, "web/assets/"+SFRuntimeSrc)
	if err != nil {
		return fmt.Errorf("scraper: чтение sf-runtime.js из WebFS: %w", err)
	}
	return c.mgr.Mutate(c.projectID, "build_crawl", func(tx *storage.Tx) error {
		for _, page := range result.Pages {
			if err := tx.WriteFile(page.LocalFile, page.HTML, 0o644); err != nil {
				return fmt.Errorf("scraper: запись страницы %s: %w", page.LocalFile, err)
			}
		}
		// Снимок donor/ (P1-2): исходный HTML до локализации — имена зеркалят
		// working/, чтобы visual-diff/Split-View находил эталон каждой страницы
		// (donor/index.html — цель проверки splitview API).
		for _, page := range result.Pages {
			donorFile := path.Join(storage.DirDonor, path.Base(page.LocalFile))
			if err := tx.WriteFile(donorFile, page.OriginalHTML, 0o644); err != nil {
				return fmt.Errorf("scraper: запись %s: %w", donorFile, err)
			}
		}
		if err := tx.WriteFile(strings.Join([]string{storage.DirWorking, SFRuntimeSrc}, "/"), runtimeJS, 0o644); err != nil {
			return fmt.Errorf("scraper: запись sf-runtime.js: %w", err)
		}
		if result.DOMMap != nil {
			if err := tx.WriteJSON("dom_map.json", result.DOMMap); err != nil {
				return fmt.Errorf("scraper: запись dom_map.json: %w", err)
			}
		}
		if result.Facts != nil {
			if err := tx.WriteJSON(storage.FileFactRegistry, result.Facts); err != nil {
				return fmt.Errorf("scraper: запись facts.json: %w", err)
			}
		}
		if err := tx.WriteJSON(storage.FileURLMap, result.URLMap); err != nil {
			return fmt.Errorf("scraper: запись urlmap.json: %w", err)
		}
		return nil
	})
}
