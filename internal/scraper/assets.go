package scraper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"

	"siteforge/internal/httpretry"
	"siteforge/internal/storage"
)

// Лимиты и параметры worker pool локализации (Шаг 08, SPEC_v3.md §4.2).
const (
	// MaxAssetSize — лимит размера одного файла: 15 МБ. Тяжёлые видео (и любой
	// ресурс сверх лимита) не скачиваются и заменяются локальной заглушкой
	// (origin: safe_placeholder).
	MaxAssetSize = 15 << 20

	// assetWorkerCount — число воркеров параллельной выкачки.
	assetWorkerCount = 4

	// MaxCSSDepth — глубина рекурсии вложенных CSS (@import-цепочки).
	MaxCSSDepth = 8

	// assetRequestTimeout — предел одного HTTP-запроса локализации.
	assetRequestTimeout = 60 * time.Second

	// assetQueueCapacity — ёмкость очереди заданий воркеров.
	assetQueueCapacity = 256
)

// stubContent — содержимое локальной заглушки для ресурсов сверх лимита.
const stubContent = "SITEFORGE-STUB: ресурс превышает лимит 15 МБ и не скачивался " +
	"(origin: safe_placeholder, Шаг 08).\n"

// assetKind — внутренний классификатор ресурса (в реестр не попадает:
// там фиксируется MIMEType из ответа сервера).
type assetKind int

const (
	kindOther assetKind = iota
	kindCSS
	kindFont
	kindImage
	kindSVG
	kindVideo
)

// classifyAsset определяет класс ресурса по расширению URL, при совпадении
// или отсутствии явного расширения — по Content-Type ответа.
func classifyAsset(rawURL, contentType string) assetKind {
	ext := ""
	if u, err := url.Parse(rawURL); err == nil {
		ext = strings.ToLower(path.Ext(u.Path))
	}
	switch ext {
	case ".css":
		return kindCSS
	case ".woff2", ".woff", ".ttf", ".eot", ".otf":
		return kindFont
	case ".svg":
		return kindSVG
	case ".mp4", ".webm", ".mov", ".avi", ".mkv", ".m4v":
		return kindVideo
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".ico", ".bmp":
		return kindImage
	}
	ct := strings.ToLower(contentType)
	switch {
	case strings.Contains(ct, "text/css"):
		return kindCSS
	case strings.Contains(ct, "font/"):
		return kindFont
	case strings.Contains(ct, "image/svg"):
		return kindSVG
	case strings.Contains(ct, "image/"):
		return kindImage
	case strings.Contains(ct, "video/"):
		return kindVideo
	}
	return kindOther
}

// AssetFailure — ресурс, не попавший в реестр (ошибка скачивания).
type AssetFailure struct {
	URL   string
	Error string
}

// LocalizeOptions — вход локализации ресурсов страницы.
type LocalizeOptions struct {
	// HTML — отрендеренный DOM донора (например, donor/page.html Шага 07).
	HTML []byte

	// PageURL — абсолютный URL страницы: база разрешения всех относительных
	// ссылок (с учётом тега <base>, который затем удаляется).
	PageURL string
}

// LocalizeResult — результат локализации ресурсов.
type LocalizeResult struct {
	// HTML — sanitized (SRI/CSP/<base> удалены) и переписанный на локальные
	// пути HTML-документ; сохраняется вызывающим кодом (Шаг 09 продолжает обработку).
	HTML []byte

	// Registry — реестр локализованных ресурсов (записан в assets.json проекта).
	Registry storage.AssetRegistry

	// Failures — ресурсы, не попавшие в реестр (ошибки скачивания).
	Failures []AssetFailure

	// Stubs — URL ресурсов, заменённых локальной заглушкой (сверх лимита 15 МБ).
	Stubs []string
}

// Localizer — локализатор медиа-ассетов: параллельная выкачка CSS/шрифтов/
// изображений/SVG через SSRF-защищённый клиент, CSS-токенайзер с резолвом
// url(...)/@import относительно URL самого CSS-файла и реестр assets.json
// (атомарная запись через storage.Manager).
type Localizer struct {
	client    *http.Client
	mgr       *storage.Manager
	projectID string
}

// NewLocalizer создаёт локализатор. client обязан быть SSRF-защищённым
// (internal/server.SSRFChecker.Client с явным разрешением донора) — через
// этот клиент выполняются ВСЕ запросы локализации.
func NewLocalizer(client *http.Client, mgr *storage.Manager, projectID string) (*Localizer, error) {
	if client == nil {
		return nil, errors.New("scraper: не передан SSRF-защищённый HTTP-клиент")
	}
	if mgr == nil {
		return nil, errors.New("scraper: не передан storage.Manager")
	}
	if err := storage.ValidateProjectID(projectID); err != nil {
		return nil, fmt.Errorf("scraper: %w", err)
	}
	return &Localizer{client: client, mgr: mgr, projectID: projectID}, nil
}

// fetchedAsset — результат одной выкачки (внутреннее состояние конвейера).
// Тело в памяти удерживается только для CSS (нужны извлечение ссылок,
// переписывание и рекурсия); прочие классы streams-копируются в временный
// файл на диске (P3-7): размер и sha256 вычисляются при копировании.
type fetchedAsset struct {
	url         string
	kind        assetKind
	body        []byte // тело в памяти: только CSS
	streamPath  string // временный файл с телом (не-CSS); пусто для CSS/заглушек/ошибок
	size        int64  // размер потокового тела
	sum         string // sha256 потокового тела (hex)
	contentType string
	err         string // ошибка скачивания (пустая — успех)
	tooLarge    bool   // ресурс сверх лимита 15 МБ — заглушка
}

// downloadState — общее состояние воркеров: реестр выкачанного и защита
// от повторной выкачки одного URL (claimed — захвачен воркером в обработку).
type downloadState struct {
	mu      sync.Mutex
	results map[string]*fetchedAsset
	claimed map[string]bool
}

func newDownloadState() *downloadState {
	return &downloadState{results: map[string]*fetchedAsset{}, claimed: map[string]bool{}}
}

func (d *downloadState) claim(rawURL string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.claimed[rawURL] {
		return false
	}
	d.claimed[rawURL] = true
	return true
}

func (d *downloadState) put(fa *fetchedAsset) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.results[fa.url] = fa
}

func (d *downloadState) snapshot() map[string]*fetchedAsset {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]*fetchedAsset, len(d.results))
	for k, v := range d.results {
		out[k] = v
	}
	return out
}

// Localize выполняет полный цикл локализации ресурсов страницы (Шаг 08):
// разбор DOM → удаление SRI/CSP/<base> → обнаружение всех источников медиа →
// параллельная выкачка (worker pool, SSRF-клиент, лимит 15 МБ) с рекурсией
// вложенных CSS → переписывание url(...)/@import и HTML-атрибутов на локальные
// пути → атомарная запись файлов и assets.json через storage.Mutate.
func (l *Localizer) Localize(ctx context.Context, opts LocalizeOptions) (*LocalizeResult, error) {
	if opts.HTML == nil {
		return nil, errors.New("scraper: не передан HTML донора")
	}
	pageBase, err := validatePageURL(opts.PageURL)
	if err != nil {
		return nil, err
	}

	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(opts.HTML))
	if err != nil {
		return nil, fmt.Errorf("scraper: разбор HTML донора: %w", err)
	}

	// <base href> — база разрешения ссылок до удаления тега (SPEC_v3.md §4.2).
	if baseTag := doc.Find("base[href]").First(); baseTag.Length() > 0 {
		if href := strings.TrimSpace(baseTag.AttrOr("href", "")); href != "" {
			if resolved, err := ResolveRef(pageBase, href); err == nil && resolved != "" {
				pageBase = resolved
			}
		}
	}

	// Удаление SRI (integrity), CSP-meta и тега <base>.
	sanitizeSecurityArtifacts(doc)

	// Обнаружение всех источников медиа (Шаг 08: img/src, data-src,
	// data-original, srcset, data-srcset, picture>source, video[poster/src],
	// svg>use[href], inline style background-image, link stylesheet/icon).
	collected := collectMediaRefs(doc, pageBase)

	// Параллельная выкачка (worker pool; вложенные CSS — рекурсией воркера).
	state := newDownloadState()
	// P3-7: очистка временных файлов стриминга на ЛЮБОМ пути возврата
	// (включая ошибки и отмену ctx); выполняется после завершения воркеров.
	defer func() {
		for _, fa := range state.snapshot() {
			if fa.streamPath != "" {
				os.Remove(fa.streamPath)
			}
		}
	}()
	jobs := make(chan string, assetQueueCapacity)
	var wg sync.WaitGroup
	for w := 0; w < assetWorkerCount; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for rawURL := range jobs {
				l.fetchTree(ctx, rawURL, 0, state)
			}
		}()
	}
	for _, rawURL := range collected {
		select {
		case jobs <- rawURL:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return nil, fmt.Errorf("scraper: локализация прервана: %w", ctx.Err())
		}
	}
	close(jobs)
	wg.Wait()

	results := state.snapshot()

	// Локальные пути (детерминированный порядок: сортировка URL).
	urls := make([]string, 0, len(results))
	for u := range results {
		urls = append(urls, u)
	}
	sort.Strings(urls)
	localPaths := assignLocalPaths(urls, results)

	// Переписывание CSS-бод (url(...) и @import → локальные пути).
	rewrittenCSS := l.rewriteCSSBodies(urls, results, localPaths)

	// Переписывание HTML-атрибутов на локальные пути.
	rewriteHTMLAttrs(doc, pageBase, localPaths)

	// Реестр assets.json: ok → donor_unverified; сверх лимита → safe_placeholder;
	// ошибки → Failures (в реестр не попадают).
	registry, failures, stubs := buildRegistry(urls, results, localPaths, rewrittenCSS)

	// Атомарная запись файлов и реестра через storage.Mutate (WAL + снимки).
	if err := l.persistAssets(localPaths, results, rewrittenCSS, registry); err != nil {
		return nil, err
	}

	// Сериализация sanitized+rewritten документа (doctype сохраняется).
	var buf bytes.Buffer
	if err := html.Render(&buf, doc.Get(0)); err != nil {
		return nil, fmt.Errorf("scraper: сериализация HTML: %w", err)
	}

	return &LocalizeResult{
		HTML:     buf.Bytes(),
		Registry: registry,
		Failures: failures,
		Stubs:    stubs,
	}, nil
}

// validatePageURL проверяет базовый URL страницы (http/https с хостом).
func validatePageURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("scraper: не задан URL страницы донора")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("scraper: некорректный URL страницы %q: %w", raw, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("scraper: URL страницы обязан быть http/https с хостом, получен %q", raw)
	}
	return u.String(), nil
}

// sanitizeSecurityArtifacts удаляет из DOM SRI-атрибуты integrity,
// meta-теги Content-Security-Policy и тег <base> (SPEC_v3.md §4.2).
func sanitizeSecurityArtifacts(doc *goquery.Document) {
	doc.Find("[integrity]").RemoveAttr("integrity")
	doc.Find("meta").Each(func(_ int, s *goquery.Selection) {
		if hv, ok := s.Attr("http-equiv"); ok && strings.EqualFold(strings.TrimSpace(hv), "Content-Security-Policy") {
			s.Remove()
		}
	})
	doc.Find("base").Remove()
}

// refCollector — сбор обнаруженных URL с дедупликацией и разрешением от базы.
type refCollector struct {
	base string
	seen map[string]bool
	urls []string
}

func (r *refCollector) add(raw string) {
	abs, err := ResolveRef(r.base, raw)
	if err != nil || abs == "" || r.seen[abs] {
		return
	}
	r.seen[abs] = true
	r.urls = append(r.urls, abs)
}

// collectMediaRefs обходит DOM и собирает все источники медиа (Шаг 08):
// img[src|data-src|data-original|srcset|data-srcset], source[srcset|data-srcset],
// video[poster|src], use[href] (внешние; якорные #... пропускаются),
// link[rel=stylesheet|icon|image][href], inline style с url(...).
func collectMediaRefs(doc *goquery.Document, pageBase string) []string {
	rc := &refCollector{base: pageBase, seen: map[string]bool{}}

	addSrcset := func(value string) {
		for _, cand := range splitSrcset(value) {
			rc.add(cand.URL)
		}
	}

	doc.Find("img").Each(func(_ int, s *goquery.Selection) {
		for _, attr := range []string{"src", "data-src", "data-original"} {
			rc.add(s.AttrOr(attr, ""))
		}
		addSrcset(s.AttrOr("srcset", ""))
		addSrcset(s.AttrOr("data-srcset", ""))
	})
	doc.Find("source").Each(func(_ int, s *goquery.Selection) {
		addSrcset(s.AttrOr("srcset", ""))
		addSrcset(s.AttrOr("data-srcset", ""))
	})
	doc.Find("video").Each(func(_ int, s *goquery.Selection) {
		rc.add(s.AttrOr("poster", ""))
		rc.add(s.AttrOr("src", ""))
	})
	doc.Find("use").Each(func(_ int, s *goquery.Selection) {
		href := strings.TrimSpace(s.AttrOr("href", ""))
		if href == "" || strings.HasPrefix(href, "#") {
			return // якорная ссылка — инлайновый спрайт, скачиванию не подлежит
		}
		rc.add(href)
	})
	doc.Find("link").Each(func(_ int, s *goquery.Selection) {
		rel := strings.ToLower(s.AttrOr("rel", ""))
		if strings.Contains(rel, "stylesheet") || strings.Contains(rel, "icon") || strings.Contains(rel, "image") {
			rc.add(s.AttrOr("href", ""))
		}
	})
	doc.Find("[style]").Each(func(_ int, s *goquery.Selection) {
		for _, ref := range CSSRefs(s.AttrOr("style", "")) {
			rc.add(ref)
		}
	})
	return rc.urls
}

// srcsetCandidate — один кандидат srcset: URL + дескрипторы (320w, 2x и т.п.).
type srcsetCandidate struct {
	URL        string
	Descriptor string
}

// splitSrcset разбирает srcset на кандидатов. Разделение по запятым совпадает
// с поведением браузеров (URL с запятыми внутри в srcset недопустимы и
// должны быть percent-кодированы).
func splitSrcset(value string) []srcsetCandidate {
	var out []srcsetCandidate
	for _, part := range strings.Split(value, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		cand := srcsetCandidate{URL: fields[0]}
		if len(fields) > 1 {
			cand.Descriptor = strings.Join(fields[1:], " ")
		}
		out = append(out, cand)
	}
	return out
}

// fetchTree выкачивает ресурс и, для CSS, рекурсивно обрабатывает вложенные
// ссылки (@import, url(...)) с ограничением глубины MaxCSSDepth. Дедупликация:
// каждый URL выкачивается ровно одним воркером.
func (l *Localizer) fetchTree(ctx context.Context, rawURL string, depth int, state *downloadState) {
	if !state.claim(rawURL) {
		return
	}
	fa := l.fetch(ctx, rawURL)
	state.put(fa)
	if fa.err != "" || fa.kind != kindCSS || depth >= MaxCSSDepth {
		return
	}
	for _, ref := range CSSRefs(string(fa.body)) {
		child, err := ResolveRef(rawURL, ref)
		if err != nil || child == "" {
			continue
		}
		l.fetchTree(ctx, child, depth+1, state)
	}
}

// fetch выполняет HTTP-запрос через SSRF-защищённый клиент с лимитом
// MaxAssetSize: предпроверка Content-Length и потоковый LimitReader
// (лимит+1 байт — переполнение детектируется без выкачки всего тела).
// P3-7: тело не-CSS потоково копируется (io.Copy, ограниченный буфер) в
// временный файл на диске, sha256 и размер вычисляются при копировании;
// тело CSS удерживается в памяти (немедленно нужны извлечение ссылок,
// переписывание и рекурсия fetchTree). Временные сбои 429/500/503
// повторяются с ограниченным backoff (internal/httpretry, P3-6); строковый
// контракт ошибки ресурса сохранён.
func (l *Localizer) fetch(ctx context.Context, rawURL string) *fetchedAsset {
	// Один бюджет таймаута на весь ресурс (включая повторы P3-6): контекст
	// живёт до чтения тела, как и до введения ретраев.
	reqCtx, cancel := context.WithTimeout(ctx, assetRequestTimeout)
	defer cancel()

	resp, err := httpretry.Do(reqCtx, httpretry.Options{}, func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, fmt.Errorf("создание запроса: %w", err)
		}
		resp, err := l.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("запрос: %w", err)
		}
		return resp, nil
	})
	if err != nil {
		return &fetchedAsset{url: rawURL, err: err.Error()}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return &fetchedAsset{url: rawURL, err: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	contentType := resp.Header.Get("Content-Type")
	kind := classifyAsset(rawURL, contentType)

	if resp.ContentLength > MaxAssetSize {
		return &fetchedAsset{url: rawURL, kind: kind, contentType: contentType, tooLarge: true}
	}
	if kind == kindCSS {
		// CSS: тело нужно в памяти сразу (рекурсия fetchTree, переписывание);
		// лимит сохранён: лимит+1 байт, переполнение — заглушка.
		body, err := io.ReadAll(io.LimitReader(resp.Body, MaxAssetSize+1))
		if err != nil {
			return &fetchedAsset{url: rawURL, err: fmt.Sprintf("чтение тела: %v", err)}
		}
		if int64(len(body)) > MaxAssetSize {
			return &fetchedAsset{url: rawURL, kind: kind, contentType: contentType, tooLarge: true}
		}
		return &fetchedAsset{url: rawURL, kind: kind, body: body, contentType: contentType}
	}
	// P3-7: не-CSS тело потоково копируется в временный файл (io.Copy,
	// ограниченный буфер): тело не удерживается в памяти целиком; sha256
	// и размер вычисляются при копировании. При ошибке или переполнении
	// лимита временный файл удаляется (очистка при ошибке).
	tmp, err := os.CreateTemp("", "siteforge-asset-*")
	if err != nil {
		return &fetchedAsset{url: rawURL, err: fmt.Sprintf("чтение тела: %v", err)}
	}
	tmpName := tmp.Name()
	hasher := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(resp.Body, MaxAssetSize+1))
	closeErr := tmp.Close()
	if copyErr != nil {
		os.Remove(tmpName)
		return &fetchedAsset{url: rawURL, err: fmt.Sprintf("чтение тела: %v", copyErr)}
	}
	if closeErr != nil {
		os.Remove(tmpName)
		return &fetchedAsset{url: rawURL, err: fmt.Sprintf("чтение тела: %v", closeErr)}
	}
	if n > MaxAssetSize {
		os.Remove(tmpName) // переполнение: временный файл удалён, ресурс — заглушка
		return &fetchedAsset{url: rawURL, kind: kind, contentType: contentType, tooLarge: true}
	}
	sum := hasher.Sum(nil)
	return &fetchedAsset{
		url: rawURL, kind: kind, contentType: contentType,
		streamPath: tmpName, size: n, sum: hex.EncodeToString(sum),
	}
}

// localAssetPath вычисляет детерминированный проект-относительный путь для
// ресурса: working/assets/<путь URL>. Путь нормализуется path.Clean (устраняя
// «..»), каждый сегмент фильтруется по безопасному charset; обход path
// traversal невозможен по построению.
func localAssetPath(rawURL string) string {
	u, err := url.Parse(rawURL)
	urlPath := "/"
	if err == nil {
		urlPath = u.Path
	}
	cleaned := path.Clean("/" + urlPath)
	var segments []string
	for _, seg := range strings.Split(strings.TrimPrefix(cleaned, "/"), "/") {
		seg = sanitizeSegment(seg)
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		segments = append(segments, seg)
	}
	if len(segments) == 0 {
		segments = []string{"asset"}
	}
	return filepath.ToSlash(filepath.Join(storage.DirWorking, "assets", strings.Join(segments, "/")))
}

// sanitizeSegment фильтрует сегмент пути по безопасному charset
// ([A-Za-z0-9._-], прочее — «_») и ограничивает длину.
func sanitizeSegment(seg string) string {
	var b strings.Builder
	b.Grow(len(seg))
	for _, r := range seg {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if len(out) > 200 {
		out = out[:200]
	}
	return out
}

// assignLocalPaths распределяет проект-относительные пути между успешно
// скачанными ресурсами и заглушками; коллизии устраняются суффиксом -2/-3.
func assignLocalPaths(urls []string, results map[string]*fetchedAsset) map[string]string {
	out := map[string]string{}
	used := map[string]string{} // путь → URL-владелец
	for _, u := range urls {    // urls уже отсортированы — детерминизм
		fa := results[u]
		if fa == nil || fa.err != "" {
			continue // ошибки не получают путь (в реестр не попадают)
		}
		p := localAssetPath(u)
		if owner, taken := used[p]; taken && owner != u {
			for i := 2; ; i++ {
				p = dedupePath(localAssetPath(u), i)
				if _, stillTaken := used[p]; !stillTaken {
					break
				}
			}
		}
		used[p] = u
		out[u] = p
	}
	return out
}

// dedupePath вставляет числовой суффикс перед расширением: styles/main.css → styles/main-2.css.
func dedupePath(p string, n int) string {
	ext := path.Ext(p)
	stem := strings.TrimSuffix(p, ext)
	return fmt.Sprintf("%s-%d%s", stem, n, ext)
}

// rewriteCSSBodies переписывает тела скачанных CSS-файлов: url(...) и @import
// заменяются локальными путями относительно расположения самого CSS-файла
// (резолв ссылок — от URL донора, переписывание — от локального пути).
func (l *Localizer) rewriteCSSBodies(urls []string, results map[string]*fetchedAsset, localPaths map[string]string) map[string]string {
	out := map[string]string{}
	for _, u := range urls {
		fa := results[u]
		if fa == nil || fa.err != "" || fa.kind != kindCSS {
			continue
		}
		cssLocalDir := path.Dir(localPaths[u])
		rewritten := RewriteCSS(string(fa.body), func(rawRef string) (string, bool) {
			abs, err := ResolveRef(u, rawRef)
			if err != nil || abs == "" {
				return "", false
			}
			target, ok := localPaths[abs]
			if !ok {
				return "", false // не скачан (ошибка/внешний) — оригинал сохраняется
			}
			rel, err := filepath.Rel(cssLocalDir, target)
			if err != nil {
				return "", false
			}
			return filepath.ToSlash(rel), true
		})
		out[u] = rewritten
	}
	return out
}

// rewriteHTMLAttrs переписывает HTML-атрибуты на локальные пути ресурсов
// (относительно working/index.html): img/source src-атрибуты и srcset,
// video poster/src, use href (внешние), link href, inline style с url(...).
// Не скачанные ресурсы сохраняют донорские URL (best-effort).
func rewriteHTMLAttrs(doc *goquery.Document, pageBase string, localPaths map[string]string) {
	pageDir := storage.DirWorking

	rewriteRef := func(raw string) string {
		abs, err := ResolveRef(pageBase, raw)
		if err != nil || abs == "" {
			return raw
		}
		target, ok := localPaths[abs]
		if !ok {
			return raw
		}
		rel, err := filepath.Rel(pageDir, target)
		if err != nil {
			return raw
		}
		return filepath.ToSlash(rel)
	}

	rewriteSrcset := func(value string) string {
		if strings.TrimSpace(value) == "" {
			return value
		}
		var out []string
		for _, cand := range splitSrcset(value) {
			rewritten := rewriteRef(cand.URL)
			if cand.Descriptor != "" {
				out = append(out, rewritten+" "+cand.Descriptor)
			} else {
				out = append(out, rewritten)
			}
		}
		return strings.Join(out, ", ")
	}

	doc.Find("img").Each(func(_ int, s *goquery.Selection) {
		for _, attr := range []string{"src", "data-src", "data-original"} {
			if v, ok := s.Attr(attr); ok {
				s.SetAttr(attr, rewriteRef(v))
			}
		}
		for _, attr := range []string{"srcset", "data-srcset"} {
			if v, ok := s.Attr(attr); ok {
				s.SetAttr(attr, rewriteSrcset(v))
			}
		}
	})
	doc.Find("source").Each(func(_ int, s *goquery.Selection) {
		for _, attr := range []string{"srcset", "data-srcset"} {
			if v, ok := s.Attr(attr); ok {
				s.SetAttr(attr, rewriteSrcset(v))
			}
		}
	})
	doc.Find("video").Each(func(_ int, s *goquery.Selection) {
		for _, attr := range []string{"poster", "src"} {
			if v, ok := s.Attr(attr); ok {
				s.SetAttr(attr, rewriteRef(v))
			}
		}
	})
	doc.Find("use").Each(func(_ int, s *goquery.Selection) {
		v := strings.TrimSpace(s.AttrOr("href", ""))
		if v == "" || strings.HasPrefix(v, "#") {
			return // якорная ссылка — инлайновый спрайт, переписыванию не подлежит
		}
		// Фрагмент (#symbol) сохраняется: переписывается только базовая часть URL.
		base, frag := v, ""
		if idx := strings.Index(v, "#"); idx >= 0 {
			base, frag = v[:idx], v[idx:]
		}
		if strings.TrimSpace(base) == "" {
			return
		}
		s.SetAttr("href", rewriteRef(base)+frag)
	})
	doc.Find("link").Each(func(_ int, s *goquery.Selection) {
		rel := strings.ToLower(s.AttrOr("rel", ""))
		if strings.Contains(rel, "stylesheet") || strings.Contains(rel, "icon") || strings.Contains(rel, "image") {
			if v, ok := s.Attr("href"); ok {
				s.SetAttr("href", rewriteRef(v))
			}
		}
	})
	doc.Find("[style]").Each(func(_ int, s *goquery.Selection) {
		if v, ok := s.Attr("style"); ok {
			s.SetAttr("style", RewriteCSS(v, func(rawRef string) (string, bool) {
				rewritten := rewriteRef(rawRef)
				if rewritten == rawRef {
					return "", false
				}
				return rewritten, true
			}))
		}
	})
	// Lazy-load атрибуты на ЛЮБЫХ элементах (div/iframe/video/…): без этого
	// прохода внешние URL донора остаются в рабочей копии (32b, прогон 32a).
	// Повторная обработка img/source идемпотентна: уже переписанный относительный
	// путь резолвится в URL, отсутствующий в localPaths, и остаётся без изменений.
	doc.Find("[data-src]").Each(func(_ int, s *goquery.Selection) {
		if v, ok := s.Attr("data-src"); ok {
			s.SetAttr("data-src", rewriteRef(v))
		}
	})
	doc.Find("[data-srcset]").Each(func(_ int, s *goquery.Selection) {
		if v, ok := s.Attr("data-srcset"); ok {
			s.SetAttr("data-srcset", rewriteSrcset(v))
		}
	})
}

// buildRegistry строит реестр assets.json: успешно скачанные → donor_unverified
// (для CSS записывается ПЕРЕПИСАННОЕ тело), сверх лимита → safe_placeholder
// (заглушка), ошибки → Failures. Порядок записей детерминирован (сортировка URL).
func buildRegistry(urls []string, results map[string]*fetchedAsset, localPaths map[string]string, rewrittenCSS map[string]string) (storage.AssetRegistry, []AssetFailure, []string) {
	var registry storage.AssetRegistry
	var failures []AssetFailure
	var stubs []string
	sum := func(data []byte) string {
		h := sha256.Sum256(data)
		return hex.EncodeToString(h[:])
	}
	for _, u := range urls { // urls отсортированы
		fa := results[u]
		if fa == nil {
			continue
		}
		// Ошибки скачивания фиксируются раньше поиска пути: ошибочный ресурс
		// локального пути не получает и в реестр не попадает.
		if fa.err != "" {
			failures = append(failures, AssetFailure{URL: u, Error: fa.err})
			continue
		}
		p, ok := localPaths[u]
		if !ok {
			continue
		}
		switch {
		case fa.tooLarge:
			registry.Assets = append(registry.Assets, storage.Asset{
				Path:     p,
				Origin:   storage.OriginSafePlaceholder,
				URL:      u,
				MIMEType: fa.contentType,
				Size:     int64(len(stubContent)),
				SHA256:   sum([]byte(stubContent)),
			})
			stubs = append(stubs, u)
		default:
			// P3-7: потоковое тело (не-CSS) — хэш и размер вычислены при
			// копировании; тело в памяти (CSS/переписанный) — хэшируются здесь.
			size, sumHex := fa.size, fa.sum
			if fa.streamPath == "" {
				body := fa.body
				if rewritten, ok := rewrittenCSS[u]; ok {
					body = []byte(rewritten)
				}
				size = int64(len(body))
				sumHex = sum(body)
			}
			registry.Assets = append(registry.Assets, storage.Asset{
				Path:     p,
				Origin:   storage.OriginDonorUnverified,
				URL:      u,
				MIMEType: fa.contentType,
				Size:     size,
				SHA256:   sumHex,
			})
		}
	}
	return storage.AssetRegistry{Assets: registry.Assets}, failures, stubs
}

// persistAssets атомарно записывает файлы ресурсов и assets.json одной
// транзакцией storage.Mutate (снимок rev_ + WAL). Существующий реестр
// мержится: новые записи заменяют старые по URL донора.
func (l *Localizer) persistAssets(localPaths map[string]string, results map[string]*fetchedAsset, rewrittenCSS map[string]string, registry storage.AssetRegistry) error {
	// Файлы для записи: URL → тело. P3-7: тела не-CSS не удерживаются в
	// памяти — потоково копируются из временных файлов (src, открываются
	// до транзакции); заглушки и CSS пишутся из памяти как ранее.
	type fileWrite struct {
		path string
		data []byte   // заглушки и CSS
		src  *os.File // временный файл с телом (не-CSS); иначе nil
	}
	var writes []fileWrite
	defer func() {
		for _, w := range writes {
			if w.src != nil {
				w.src.Close()
			}
		}
	}()
	urls := make([]string, 0, len(results))
	for u := range results {
		urls = append(urls, u)
	}
	sort.Strings(urls)
	for _, u := range urls {
		fa := results[u]
		if fa == nil || fa.err != "" {
			continue
		}
		p := localPaths[u]
		switch {
		case fa.tooLarge:
			writes = append(writes, fileWrite{path: p, data: []byte(stubContent)})
		case fa.streamPath != "":
			src, err := os.Open(fa.streamPath)
			if err != nil {
				return fmt.Errorf("scraper: запись ресурса %s: %w", p, err)
			}
			writes = append(writes, fileWrite{path: p, src: src})
		default:
			body := fa.body
			if rewritten, ok := rewrittenCSS[u]; ok {
				body = []byte(rewritten)
			}
			writes = append(writes, fileWrite{path: p, data: body})
		}
	}

	return l.mgr.Mutate(l.projectID, "localize_assets", func(tx *storage.Tx) error {
		var existing storage.AssetRegistry
		if err := tx.ReadJSON(storage.FileAssetRegistry, &existing); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("scraper: чтение существующего assets.json: %w", err)
		}
		merged := map[string]storage.Asset{}
		order := make([]string, 0, len(existing.Assets)+len(registry.Assets))
		for _, a := range existing.Assets {
			if _, dup := merged[a.URL]; !dup {
				order = append(order, a.URL)
			}
			merged[a.URL] = a
		}
		for _, a := range registry.Assets {
			if _, dup := merged[a.URL]; !dup {
				order = append(order, a.URL)
			}
			merged[a.URL] = a
		}
		final := make([]storage.Asset, 0, len(order))
		for _, u := range order {
			if a, ok := merged[u]; ok {
				final = append(final, a)
			}
		}
		sort.Slice(final, func(i, j int) bool { return final[i].Path < final[j].Path })

		for _, w := range writes {
			var err error
			if w.src != nil {
				err = tx.WriteFileStream(w.path, w.src, 0o644)
			} else {
				err = tx.WriteFile(w.path, w.data, 0o644)
			}
			if err != nil {
				return fmt.Errorf("scraper: запись ресурса %s: %w", w.path, err)
			}
		}
		return tx.WriteJSON(storage.FileAssetRegistry, storage.AssetRegistry{Assets: final})
	})
}
