package scraper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"siteforge/internal/fixtures"
	"siteforge/internal/server"
	"siteforge/internal/storage"
)

// ---------------------------------------------------------------------------
// Unit: CSS-токенайзер и переписывание
// ---------------------------------------------------------------------------

// TestTokenizeCSSBasics проверяет ручной сканер: url() с кавычками и без,
// регистронезависимость, комментарии и «чужие» функции не путаются с url(.
func TestTokenizeCSSBasics(t *testing.T) {
	src := ".a { background: url(images/x.png); } /* url(comment.png) */ " +
		".b { background: url(\"y.png\"); } @IMPORT 'z.css'; .c { myurl(not.png); }"
	tokens := TokenizeCSS(src)

	urlFuncs, atImports, strings_, comments := 0, 0, 0, 0
	for _, tok := range tokens {
		switch tok.Kind {
		case cssTokenURLFunc:
			urlFuncs++
		case cssTokenAtImport:
			atImports++
		case cssTokenString:
			strings_++
		case cssTokenComment:
			comments++
		}
	}
	if urlFuncs != 2 {
		t.Errorf("url() лексем: получено %d, ожидалось 2 (myurl( и url внутри комментария не считаются)", urlFuncs)
	}
	if atImports != 1 {
		t.Errorf("@import лексем: получено %d, ожидалось 1 (регистронезависимость)", atImports)
	}
	if strings_ != 1 {
		t.Errorf("строковых лексем: получено %d, ожидалось 1 ('z.css')", strings_)
	}
	if comments != 1 {
		t.Errorf("комментариев: получено %d, ожидалось 1", comments)
	}
}

// TestCSSRefsImportAndURLs проверяет извлечение ссылок: обе формы @import,
// url() с кавычками и без; data:-ссылки отбрасываются.
func TestCSSRefsImportAndURLs(t *testing.T) {
	src := `@import url("extra.css"); @import "second.css" screen;
	        .a { background: url(../images/x.svg); }
	        .b { background: url('fonts/f.woff2'); }
	        .c { background: url(data:image/png;base64,AAAA); }`
	refs := CSSRefs(src)
	want := []string{"extra.css", "second.css", "../images/x.svg", "fonts/f.woff2"}
	if len(refs) != len(want) {
		t.Fatalf("ссылок: получено %d %v, ожидалось %d %v", len(refs), refs, len(want), want)
	}
	for i := range want {
		if refs[i] != want[i] {
			t.Errorf("ссылка[%d]: получена %q, ожидалась %q", i, refs[i], want[i])
		}
	}
}

// TestResolveRef проверяет резолв ссылок относительно URL самого файла:
// относительные, абсолютные, protocol-relative, фрагмент, data:-схемы.
func TestResolveRef(t *testing.T) {
	base := "http://donor.example:8080/css/main.css"
	cases := []struct{ ref, want string }{
		{"extra.css", "http://donor.example:8080/css/extra.css"},
		{"../img/x.svg", "http://donor.example:8080/img/x.svg"},
		{"/abs/y.css", "http://donor.example:8080/abs/y.css"},
		{"//cdn.example/x.png", "http://cdn.example/x.png"},
		{"https://other.example/z.css", "https://other.example/z.css"},
		{"data:image/png;base64,AA", ""},
		{"", ""},
		{"x.css#frag", "http://donor.example:8080/css/x.css"},
	}
	for _, tc := range cases {
		got, err := ResolveRef(base, tc.ref)
		if err != nil {
			t.Errorf("ResolveRef(%q): %v", tc.ref, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ResolveRef(%q) = %q, ожидалось %q", tc.ref, got, tc.want)
		}
	}
}

// TestRewriteCSSPreservesStructure проверяет переписывание CSS: значения
// url() и @import заменяются, стиль кавычек и структура (комментарии, селекторы)
// сохраняются дословно.
func TestRewriteCSSPreservesStructure(t *testing.T) {
	src := "/* comment */ @import url(\"extra.css\");\n" +
		".a { background: url(images/x.png); background-image: url('y.png'); }"
	local := map[string]string{
		"extra.css":    "assets/styles/extra.css",
		"images/x.png": "assets/images/x.png",
		"y.png":        "assets/images/y.png",
	}
	out := RewriteCSS(src, func(ref string) (string, bool) {
		v, ok := local[ref]
		return v, ok
	})

	for _, marker := range []string{
		"/* comment */", // комментарий сохранён дословно
		`url("assets/styles/extra.css")`,
		"url(assets/images/x.png)",
		`url('assets/images/y.png')`, // стиль кавычек оригинала сохранён
		".a { background:",           // структура правила
	} {
		if !strings.Contains(out, marker) {
			t.Errorf("переписанный CSS не содержит %q; вывод:\n%s", marker, out)
		}
	}
	for _, gone := range []string{"url(images/x.png)", "url('y.png')", `url("extra.css")`} {
		if strings.Contains(out, gone) {
			t.Errorf("донорская ссылка %q не переписана; вывод:\n%s", gone, out)
		}
	}
}

// ---------------------------------------------------------------------------
// Unit: sanitize, обнаружение источников, пути, реестр
// ---------------------------------------------------------------------------

// TestSanitizeSecurityArtifacts проверяет удаление SRI, CSP-meta и <base>
// (SPEC_v3.md §4.2); прочие meta-теги сохраняются.
func TestSanitizeSecurityArtifacts(t *testing.T) {
	src := `<!doctype html><html><head>
<base href="https://donor.example/">
<meta http-equiv="content-security-policy" content="default-src 'self'">
<meta name="verification" content="token-123">
</head><body><img src="a.png" integrity="sha256-xyz" crossorigin="anonymous"></body></html>`
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(src))
	if err != nil {
		t.Fatalf("разбор HTML: %v", err)
	}
	sanitizeSecurityArtifacts(doc)

	if doc.Find("base").Length() != 0 {
		t.Error("тег <base> не удалён")
	}
	if doc.Find("meta[http-equiv]").Length() != 0 {
		t.Error("CSP-meta не удалён (регистронезависимость)")
	}
	if doc.Find("[integrity]").Length() != 0 {
		t.Error("атрибут integrity (SRI) не удалён")
	}
	if doc.Find(`meta[name="verification"]`).Length() != 1 {
		t.Error("посторонний meta-тег удалён — sanitize слишком агрессивен")
	}
}

// TestCollectMediaRefs проверяет полный охват источников медиа Шага 08 на
// синтетическом HTML: все src-атрибуты, srcset, picture, video, use, link, inline style.
func TestCollectMediaRefs(t *testing.T) {
	src := `<!doctype html><html><head>
<link rel="stylesheet" href="styles/main.css">
<link rel="icon" href="logo.svg">
<link rel="alternate" href="feed.xml">
</head><body>
<img src="images/a.png" data-src="images/b.png" data-original="images/c.png"
     srcset="images/d.png 320w, images/e.png 640w" data-srcset="images/f.png 1x">
<picture><source srcset="images/g.webp" type="image/webp"><img src="images/h.png"></picture>
<video poster="images/poster.jpg" src="videos/intro.mp4"></video>
<svg><use href="#internal"></use><use href="sprite.svg#icon-mail"></use></svg>
<div style="background-image:url(images/pattern.svg)"></div>
</body></html>`
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(src))
	if err != nil {
		t.Fatalf("разбор HTML: %v", err)
	}
	got := collectMediaRefs(doc, "http://donor.example/")

	prefix := "http://donor.example/"
	want := []string{
		prefix + "styles/main.css", prefix + "logo.svg",
		prefix + "images/a.png", prefix + "images/b.png", prefix + "images/c.png",
		prefix + "images/d.png", prefix + "images/e.png", prefix + "images/f.png",
		prefix + "images/g.webp", prefix + "images/h.png",
		prefix + "images/poster.jpg", prefix + "videos/intro.mp4",
		prefix + "sprite.svg",
		prefix + "images/pattern.svg",
	}
	gotSet := map[string]bool{}
	for _, u := range got {
		gotSet[u] = true
	}
	if len(got) != len(want) {
		t.Errorf("собрано %d ссылок, ожидалось %d; получено: %v", len(got), len(want), got)
	}
	for _, w := range want {
		if !gotSet[w] {
			t.Errorf("не собрана ссылка %q", w)
		}
	}
	if gotSet[prefix+"feed.xml"] {
		t.Error("link rel=alternate собран — фильтр rel не работает")
	}
}

// TestSplitSrcset проверяет разбор srcset на кандидатов с дескрипторами.
func TestSplitSrcset(t *testing.T) {
	cases := []struct {
		in   string
		want []srcsetCandidate
	}{
		{"a.png 320w, b.png 640w 2x", []srcsetCandidate{{"a.png", "320w"}, {"b.png", "640w 2x"}}},
		{"c.png", []srcsetCandidate{{"c.png", ""}}},
		{"", nil},
		{"  ", nil},
	}
	for _, tc := range cases {
		got := splitSrcset(tc.in)
		if len(got) != len(tc.want) {
			t.Errorf("splitSrcset(%q): %d кандидатов, ожидалось %d", tc.in, len(got), len(tc.want))
			continue
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Errorf("splitSrcset(%q)[%d] = %+v, ожидалось %+v", tc.in, i, got[i], tc.want[i])
			}
		}
	}
}

// TestLocalAssetPath проверяет детерминированный проект-путь ресурса:
// нормализация, защита от traversal, пустые пути, кириллица, query.
func TestLocalAssetPath(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://x/images/a.png", "working/assets/images/a.png"},
		{"http://x/../../etc/passwd", "working/assets/etc/passwd"},
		{"http://x/", "working/assets/asset"},
		{"http://x/имя.png", "working/assets/___.png"},
		{"http://x/a.png?v=2", "working/assets/a.png"},
	}
	for _, tc := range cases {
		got := localAssetPath(tc.in)
		if got != tc.want {
			t.Errorf("localAssetPath(%q) = %q, ожидалось %q", tc.in, got, tc.want)
		}
		if strings.Contains(got, "..") {
			t.Errorf("localAssetPath(%q) содержит traversal: %q", tc.in, got)
		}
	}
}

// TestAssignLocalPathsDedupe проверяет устранение коллизий путей суффиксом -2.
func TestAssignLocalPathsDedupe(t *testing.T) {
	// Два URL с одинаковым путём (различаются query) → один локальный путь.
	u1, u2 := "http://x/a.png", "http://x/a.png?v=2"
	results := map[string]*fetchedAsset{
		u1: {url: u1, kind: kindImage, body: []byte("a")},
		u2: {url: u2, kind: kindImage, body: []byte("b")},
	}
	urls := []string{u1, u2} // сортировка уже выполнена вызывающим кодом
	paths := assignLocalPaths(urls, results)
	p1, p2 := paths[u1], paths[u2]
	if p1 != "working/assets/a.png" {
		t.Errorf("путь первого URL: %q", p1)
	}
	if p2 != "working/assets/a-2.png" {
		t.Errorf("путь второго URL (коллизия): %q, ожидалось working/assets/a-2.png", p2)
	}
	// Ошибочные ресурсы путь не получают.
	results["http://x/err.png"] = &fetchedAsset{url: "http://x/err.png", err: "HTTP 404"}
	paths = assignLocalPaths(append(urls, "http://x/err.png"), results)
	if _, ok := paths["http://x/err.png"]; ok {
		t.Error("ошибочному ресурсу назначен путь — он не должен попадать в реестр")
	}
}

// TestClassifyAsset проверяет классификацию по расширению и Content-Type.
func TestClassifyAsset(t *testing.T) {
	cases := []struct {
		rawURL, contentType string
		want                assetKind
	}{
		{"http://x/a.css", "", kindCSS},
		{"http://x/f.woff2", "", kindFont},
		{"http://x/f.ttf", "font/ttf", kindFont},
		{"http://x/s.svg", "", kindSVG},
		{"http://x/v.mp4", "", kindVideo},
		{"http://x/i.png", "", kindImage},
		{"http://x/style", "text/css; charset=utf-8", kindCSS},
		{"http://x/data", "application/octet-stream", kindOther},
	}
	for _, tc := range cases {
		if got := classifyAsset(tc.rawURL, tc.contentType); got != tc.want {
			t.Errorf("classifyAsset(%q, %q) = %d, ожидалось %d", tc.rawURL, tc.contentType, got, tc.want)
		}
	}
}

// TestBuildRegistry проверяет построение реестра: donor_unverified для
// скачанных (CSS — с переписанным телом и его хэшем), safe_placeholder для
// заглушек, Failures для ошибок.
func TestBuildRegistry(t *testing.T) {
	urls := []string{
		"http://x/style.css", "http://x/img.png", "http://x/big.png", "http://x/gone.png",
	}
	results := map[string]*fetchedAsset{
		urls[0]: {url: urls[0], kind: kindCSS, body: []byte("original"), contentType: "text/css"},
		urls[1]: {url: urls[1], kind: kindImage, body: []byte("pngdata"), contentType: "image/png"},
		urls[2]: {url: urls[2], kind: kindVideo, contentType: "video/mp4", tooLarge: true},
		urls[3]: {url: urls[3], err: "HTTP 404"},
	}
	localPaths := map[string]string{
		urls[0]: "working/assets/style.css",
		urls[1]: "working/assets/img.png",
		urls[2]: "working/assets/big.png",
	}
	rewritten := map[string]string{urls[0]: "rewritten-css-body"}

	registry, failures, stubs := buildRegistry(urls, results, localPaths, rewritten)

	if len(failures) != 1 || failures[0].URL != urls[3] || !strings.Contains(failures[0].Error, "404") {
		t.Errorf("failures: %+v", failures)
	}
	if len(stubs) != 1 || stubs[0] != urls[2] {
		t.Errorf("stubs: %v", stubs)
	}
	if len(registry.Assets) != 3 {
		t.Fatalf("записей реестра: %d, ожидалось 3", len(registry.Assets))
	}
	byURL := map[string]storage.Asset{}
	for _, a := range registry.Assets {
		byURL[a.URL] = a
	}
	css := byURL[urls[0]]
	if css.Origin != storage.OriginDonorUnverified {
		t.Errorf("CSS origin: %q", css.Origin)
	}
	// Хэш и размер CSS — от ПЕРЕПИСАННОГО тела.
	wantSum := sha256.Sum256([]byte("rewritten-css-body"))
	if css.SHA256 != hex.EncodeToString(wantSum[:]) || css.Size != int64(len("rewritten-css-body")) {
		t.Errorf("CSS хэш/размер: %s/%d — не от переписанного тела", css.SHA256, css.Size)
	}
	stub := byURL[urls[2]]
	if stub.Origin != storage.OriginSafePlaceholder {
		t.Errorf("заглушка origin: %q, ожидалось %q", stub.Origin, storage.OriginSafePlaceholder)
	}
	stubSum := sha256.Sum256([]byte(stubContent))
	if stub.SHA256 != hex.EncodeToString(stubSum[:]) || stub.Size != int64(len(stubContent)) {
		t.Errorf("заглушка хэш/размер: %s/%d", stub.SHA256, stub.Size)
	}
	if _, ok := byURL[urls[3]]; ok {
		t.Error("ошибочный ресурс попал в реестр")
	}
}

// TestNewLocalizerValidation проверяет входные данные конструктора.
func TestNewLocalizerValidation(t *testing.T) {
	mgr := storage.NewManagerAt(t.TempDir())
	if _, err := NewLocalizer(nil, mgr, "proj"); err == nil {
		t.Error("nil-клиент: ожидалась ошибка")
	}
	if _, err := NewLocalizer(http.DefaultClient, nil, "proj"); err == nil {
		t.Error("nil-менеджер: ожидалась ошибка")
	}
	if _, err := NewLocalizer(http.DefaultClient, mgr, "../escape"); err == nil {
		t.Error("некорректный projectID: ожидалась ошибка")
	}
	if _, err := NewLocalizer(http.DefaultClient, mgr, "assets-test"); err != nil {
		t.Errorf("валидный конструктор отклонён: %v", err)
	}
}

// TestRewriteUseHrefPreservesFragment проверяет сохранение фрагмента
// (#symbol) при переписывании внешнего use[href].
func TestRewriteUseHrefPreservesFragment(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(
		`<html><body><svg><use href="sprite.svg#icon-mail"></use><use href="#internal"></use></svg></body></html>`))
	if err != nil {
		t.Fatalf("разбор HTML: %v", err)
	}
	// База страницы «http://x/page/» — значит sprite.svg резолвится в /page/sprite.svg.
	localPaths := map[string]string{"http://x/page/sprite.svg": "working/assets/sprite.svg"}
	rewriteHTMLAttrs(doc, "http://x/page/", localPaths)

	hrefs := []string{}
	doc.Find("use").Each(func(_ int, s *goquery.Selection) {
		hrefs = append(hrefs, s.AttrOr("href", ""))
	})
	if len(hrefs) != 2 {
		t.Fatalf("use-элементов: %d", len(hrefs))
	}
	if hrefs[0] != "assets/sprite.svg#icon-mail" {
		t.Errorf("внешний use href: %q, ожидалось assets/sprite.svg#icon-mail", hrefs[0])
	}
	if hrefs[1] != "#internal" {
		t.Errorf("внутренний use href изменён: %q", hrefs[1])
	}
}

// TestRewriteLazyDataSrcAnyElement — регрессия 32b (прогон 32a): lazy-load
// атрибуты data-src/data-srcset на элементах вне img/source (div/video/iframe)
// обязаны переписываться в локализованные пути; повторная обработка img
// идемпотентна.
func TestRewriteLazyDataSrcAnyElement(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(
		`<html><body>
<div class="video-box" data-src="http://x/page/media/a.mp4"></div>
<video data-src="http://x/page/media/b.mp4" src="http://x/page/media/b.mp4"></video>
<div data-srcset="http://x/page/img/c.svg 1x, http://x/page/img/d.svg 2x"></div>
<img data-src="http://x/page/img/e.png">
</body></html>`))
	if err != nil {
		t.Fatalf("разбор HTML: %v", err)
	}
	localPaths := map[string]string{
		"http://x/page/media/a.mp4": "working/assets/media/a.mp4",
		"http://x/page/media/b.mp4": "working/assets/media/b.mp4",
		"http://x/page/img/c.svg":   "working/assets/img/c.svg",
		"http://x/page/img/d.svg":   "working/assets/img/d.svg",
		"http://x/page/img/e.png":   "working/assets/img/e.png",
	}
	rewriteHTMLAttrs(doc, "http://x/page/", localPaths)

	got := map[string]string{}
	doc.Find("[data-src]").Each(func(_ int, s *goquery.Selection) {
		key := s.Get(0).Data
		got[key+"#data-src"] = s.AttrOr("data-src", "")
	})
	doc.Find("[data-srcset]").Each(func(_ int, s *goquery.Selection) {
		got[s.Get(0).Data+"#data-srcset"] = s.AttrOr("data-srcset", "")
	})
	want := map[string]string{
		"div#data-src":    "assets/media/a.mp4",
		"video#data-src":  "assets/media/b.mp4",
		"div#data-srcset": "assets/img/c.svg 1x, assets/img/d.svg 2x",
		"img#data-src":    "assets/img/e.png",
		"video#src":       "assets/media/b.mp4", // штатный src-проход видео не сломан
	}
	// video#src проверяется отдельно (не data-*).
	doc.Find("video").Each(func(_ int, s *goquery.Selection) {
		got["video#src"] = s.AttrOr("src", "")
	})
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s: получено %q, ожидалось %q", k, got[k], w)
		}
	}
}

// ---------------------------------------------------------------------------
// Интеграционные: фикстура lazy_media, лимит 15 МБ, SSRF, идемпотентность
// ---------------------------------------------------------------------------

// newTestManager создаёт storage.Manager во временном каталоге с инициализированным проектом.
func newTestManager(t *testing.T, id, sourceURL string) *storage.Manager {
	t.Helper()
	mgr := storage.NewManagerAt(t.TempDir())
	if _, err := mgr.Init(id, "Тест локализации", sourceURL); err != nil {
		t.Fatalf("Init проекта: %v", err)
	}
	return mgr
}

// readRegistryOnDisk читает assets.json проекта с диска.
func readRegistryOnDisk(t *testing.T, mgr *storage.Manager, id string) storage.AssetRegistry {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(mgr.ProjectDir(id), storage.FileAssetRegistry))
	if err != nil {
		t.Fatalf("чтение assets.json с диска: %v", err)
	}
	var reg storage.AssetRegistry
	if err := json.Unmarshal(data, &reg); err != nil {
		t.Fatalf("assets.json: некорректный JSON: %v", err)
	}
	return reg
}

// TestLocalizeLazyMedia — приёмка Шага 08 на фикстуре lazy_media: вложенный
// @import, url(../fonts/font.woff2), srcset, все источники медиа, переписанный
// HTML (без SRI/CSP/<base>), корректность assets.json (origin, хэши, размеры,
// файлы на диске).
func TestLocalizeLazyMedia(t *testing.T) {
	srv := fixtures.Start(t, "lazy_media")
	mgr := newTestManager(t, "assets-test", srv.URL()+"/")
	client, err := fixtures.NewTestClient(30 * time.Second)
	if err != nil {
		t.Fatalf("SSRF-клиент тестового контура: %v", err)
	}

	pageResp, err := client.Get(srv.URL() + "/")
	if err != nil {
		t.Fatalf("GET страницы фикстуры: %v", err)
	}
	defer pageResp.Body.Close()
	pageHTML, err := io.ReadAll(pageResp.Body)
	if err != nil {
		t.Fatalf("чтение HTML фикстуры: %v", err)
	}

	localizer, err := NewLocalizer(client, mgr, "assets-test")
	if err != nil {
		t.Fatalf("NewLocalizer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	result, err := localizer.Localize(ctx, LocalizeOptions{HTML: pageHTML, PageURL: srv.URL() + "/"})
	if err != nil {
		t.Fatalf("Localize: %v", err)
	}
	if len(result.Failures) != 0 {
		t.Errorf("ошибки локализации: %+v", result.Failures)
	}
	if len(result.Stubs) != 0 {
		t.Errorf("неожиданные заглушки: %v", result.Stubs)
	}

	projDir := mgr.ProjectDir("assets-test")

	// Ожидаемый набор локализованных ресурсов (все — donor_unverified).
	wantAssets := []string{
		"working/assets/styles/main.css",
		"working/assets/styles/extra.css", // вложенный @import
		"working/assets/fonts/font.woff2", // url(../fonts/font.woff2)
		"working/assets/images/pattern.svg",
		"working/assets/images/dots.svg",
		"working/assets/images/hero-bg.svg",
		"working/assets/images/student-320.svg",
		"working/assets/images/student-640.svg",
		"working/assets/images/course-320.svg",
		"working/assets/images/course-640.svg",
		"working/assets/images/hero.svg",
		"working/assets/images/hero-mobile.svg",
		"working/assets/images/hero.webp",
		"working/assets/logo.svg",
		"working/assets/sprite.svg", // внешний use[href]
	}
	byPath := map[string]storage.Asset{}
	for _, a := range result.Registry.Assets {
		byPath[a.Path] = a
	}
	for _, p := range wantAssets {
		a, ok := byPath[p]
		if !ok {
			t.Errorf("ресурс не локализован: %s", p)
			continue
		}
		if a.Origin != storage.OriginDonorUnverified {
			t.Errorf("%s: origin %q, ожидалось donor_unverified", p, a.Origin)
		}
		if a.URL == "" || a.MIMEType == "" {
			t.Errorf("%s: пустые URL/MIMEType: %+v", p, a)
		}
		// Файл на диске: размер и sha256 сверяются с реестром.
		data, err := os.ReadFile(filepath.Join(projDir, filepath.FromSlash(p)))
		if err != nil {
			t.Errorf("%s: файл не записан: %v", p, err)
			continue
		}
		if int64(len(data)) != a.Size {
			t.Errorf("%s: размер %d, в реестре %d", p, len(data), a.Size)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != a.SHA256 {
			t.Errorf("%s: sha256 файла не совпадает с реестром", p)
		}
	}

	// Реестр на диске совпадает с возвращённым и не содержит дублей.
	onDisk := readRegistryOnDisk(t, mgr, "assets-test")
	if len(onDisk.Assets) != len(result.Registry.Assets) {
		t.Errorf("assets.json на диске: %d записей, в результате %d", len(onDisk.Assets), len(result.Registry.Assets))
	}
	seen := map[string]bool{}
	for _, a := range onDisk.Assets {
		if seen[a.URL] {
			t.Errorf("дубль URL в assets.json: %s", a.URL)
		}
		seen[a.URL] = true
	}

	// Переписанные CSS: все ссылки — локальные (без http/data) и разрешаются
	// в реально существующие файлы проекта.
	for _, cssPath := range []string{"working/assets/styles/main.css", "working/assets/styles/extra.css"} {
		data, err := os.ReadFile(filepath.Join(projDir, filepath.FromSlash(cssPath)))
		if err != nil {
			t.Fatalf("чтение %s: %v", cssPath, err)
		}
		refs := CSSRefs(string(data))
		if len(refs) == 0 {
			t.Errorf("%s: в переписанном CSS нет ссылок", cssPath)
		}
		for _, ref := range refs {
			lower := strings.ToLower(ref)
			if strings.HasPrefix(lower, "http") || strings.HasPrefix(lower, "data") {
				t.Errorf("%s: донорская ссылка не локализована: %s", cssPath, ref)
				continue
			}
			resolved := path.Clean(path.Join(path.Dir(cssPath), ref))
			if _, err := os.Stat(filepath.Join(projDir, filepath.FromSlash(resolved))); err != nil {
				t.Errorf("%s: ссылка %s → %s не существует на диске", cssPath, ref, resolved)
			}
		}
	}

	// Переписанный HTML: SRI/CSP/<base> удалены, атрибуты — локальные пути.
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(string(result.HTML)))
	if err != nil {
		t.Fatalf("разбор результата: %v", err)
	}
	if doc.Find("base").Length() != 0 {
		t.Error("результат: тег <base> не удалён")
	}
	if doc.Find("meta[http-equiv]").Length() != 0 {
		t.Error("результат: CSP-meta не удалён")
	}
	if doc.Find("[integrity]").Length() != 0 {
		t.Error("результат: атрибут integrity не удалён")
	}
	checks := map[string]string{
		`img[src]`:          `img[src="assets/logo.svg"]`,
		`link stylesheet`:   `link[rel="stylesheet"][href="assets/styles/main.css"]`,
		`srcset`:            `img[srcset*="assets/images/course-320.svg 320w"]`,
		`data-src`:          `img[data-src="assets/images/student-320.svg"]`,
		`data-original`:     `img[data-original="assets/images/student-640.svg"]`,
		`source srcset`:     `source[srcset="assets/images/hero.webp"]`,
		`use href`:          `use[href="assets/sprite.svg#icon-mail"]`,
		`inline background`: `div[style*="assets/images/pattern.svg"]`,
		`video не задан`:    `video`, // в фикстуре video нет — селектор пуст
	}
	for name, sel := range checks {
		found := doc.Find(sel).Length()
		if name == "video не задан" {
			if found != 0 {
				t.Errorf("результат: неожиданный video-элемент")
			}
			continue
		}
		if found == 0 {
			t.Errorf("результат: селектор %s не найден (%s)", sel, name)
		}
	}

	// Регламент REVERSE_ENGINEERING.md: в каталоге проекта нет *.har/*.py.
	filepath.WalkDir(projDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && (strings.HasSuffix(p, ".har") || strings.HasSuffix(p, ".py")) {
			t.Errorf("запрещённый артефакт: %s", p)
		}
		return nil
	})
}

// zeroReader — источник нулевых байтов для стриминга тяжёлых ответов.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

// TestLocalizeSizeLimitStub проверяет лимит 15 МБ: потоковое переполнение
// (chunked) и предпроверка Content-Length дают заглушку safe_placeholder;
// обычный ресурс скачивается штатно.
func TestLocalizeSizeLimitStub(t *testing.T) {
	limit := int64(MaxAssetSize)
	mux := http.NewServeMux()
	mux.HandleFunc("/big.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		// Chunked-стрим без Content-Length: переполнение детектируется LimitReader.
		io.Copy(w, io.LimitReader(zeroReader{}, limit+64))
	})
	mux.HandleFunc("/claimbig.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Content-Length", strconv.FormatInt(limit+1, 10))
		w.Write([]byte("tiny"))
	})
	mux.HandleFunc("/ok.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("small-png"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mgr := newTestManager(t, "limit-test", srv.URL+"/")
	client, err := fixtures.NewTestClient(60 * time.Second)
	if err != nil {
		t.Fatalf("SSRF-клиент: %v", err)
	}
	localizer, err := NewLocalizer(client, mgr, "limit-test")
	if err != nil {
		t.Fatalf("NewLocalizer: %v", err)
	}

	html := fmt.Sprintf(`<html><body><img src="/big.png"><img src="/claimbig.png"><img src="/ok.png"></body></html>`)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	result, err := localizer.Localize(ctx, LocalizeOptions{HTML: []byte(html), PageURL: srv.URL + "/"})
	if err != nil {
		t.Fatalf("Localize: %v", err)
	}

	if len(result.Stubs) != 2 {
		t.Errorf("заглушек: %d, ожидалось 2 (%v)", len(result.Stubs), result.Stubs)
	}
	if len(result.Failures) != 0 {
		t.Errorf("ошибок: %+v", result.Failures)
	}
	stubSet := map[string]bool{}
	for _, u := range result.Stubs {
		stubSet[u] = true
	}
	if !stubSet[srv.URL+"/big.png"] || !stubSet[srv.URL+"/claimbig.png"] {
		t.Errorf("неожиданный набор заглушек: %v", result.Stubs)
	}

	// Заглушки на диске — маленькие (не 15 МБ), origin safe_placeholder.
	projDir := mgr.ProjectDir("limit-test")
	for _, u := range result.Stubs {
		var stubPath string
		for _, a := range result.Registry.Assets {
			if a.URL == u {
				stubPath = a.Path
				if a.Origin != storage.OriginSafePlaceholder {
					t.Errorf("%s: origin %q, ожидалось safe_placeholder", u, a.Origin)
				}
			}
		}
		if stubPath == "" {
			t.Errorf("%s: заглушка отсутствует в реестре", u)
			continue
		}
		info, err := os.Stat(filepath.Join(projDir, filepath.FromSlash(stubPath)))
		if err != nil {
			t.Errorf("%s: файл заглушки не записан: %v", u, err)
			continue
		}
		if info.Size() > 1024 {
			t.Errorf("%s: заглушка %d байт — не заглушка", u, info.Size())
		}
	}

	// Обычный ресурс — штатно.
	var okFound bool
	for _, a := range result.Registry.Assets {
		if a.URL == srv.URL+"/ok.png" && a.Origin == storage.OriginDonorUnverified && a.Size == int64(len("small-png")) {
			okFound = true
		}
	}
	if !okFound {
		t.Errorf("обычный ресурс не локализован штатно: %+v", result.Registry.Assets)
	}
}

// TestLocalizeSSRFBlocked проверяет: клиент без явного разрешения тестового
// контура блокируется SSRF-чекером — реестр пуст, все ресурсы в Failures.
func TestLocalizeSSRFBlocked(t *testing.T) {
	srv := fixtures.Start(t, "static_school")
	mgr := newTestManager(t, "ssrf-test", srv.URL()+"/")

	// Продакшн-дефолт SSRFChecker: loopback заблокирован (разрешений нет).
	blocked := server.NewSSRFChecker().Client(10 * time.Second)
	localizer, err := NewLocalizer(blocked, mgr, "ssrf-test")
	if err != nil {
		t.Fatalf("NewLocalizer: %v", err)
	}

	pageHTML := []byte(`<html><head><link rel="stylesheet" href="style.css"></head><body><img src="logo.svg"></body></html>`)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	result, err := localizer.Localize(ctx, LocalizeOptions{HTML: pageHTML, PageURL: srv.URL() + "/"})
	if err != nil {
		t.Fatalf("Localize: %v", err)
	}
	if len(result.Registry.Assets) != 0 {
		t.Errorf("реестр не пуст: %+v", result.Registry.Assets)
	}
	if len(result.Failures) < 2 {
		t.Fatalf("ожидались ошибки по всем ресурсам, получено: %+v", result.Failures)
	}
	for _, f := range result.Failures {
		if !strings.Contains(f.Error, "ssrf") {
			t.Errorf("ошибка без ssrf-маркера: %+v", f)
		}
	}
}

// TestLocalizeIdempotentMerge проверяет повторный запуск локализации: реестр
// мержится по URL (без дублей), ревизия проекта растёт, файлы не дублируются.
func TestLocalizeIdempotentMerge(t *testing.T) {
	srv := fixtures.Start(t, "static_school")
	mgr := newTestManager(t, "merge-test", srv.URL()+"/")
	client, err := fixtures.NewTestClient(30 * time.Second)
	if err != nil {
		t.Fatalf("SSRF-клиент: %v", err)
	}
	localizer, err := NewLocalizer(client, mgr, "merge-test")
	if err != nil {
		t.Fatalf("NewLocalizer: %v", err)
	}
	pageHTML := []byte(`<html><head><link rel="stylesheet" href="style.css"></head><body><img src="logo.svg"><img src="images/hero-bg.svg"></body></html>`)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for range 2 {
		if _, err := localizer.Localize(ctx, LocalizeOptions{HTML: pageHTML, PageURL: srv.URL() + "/"}); err != nil {
			t.Fatalf("Localize: %v", err)
		}
	}

	reg := readRegistryOnDisk(t, mgr, "merge-test")
	seen := map[string]bool{}
	for _, a := range reg.Assets {
		if seen[a.URL] {
			t.Errorf("дубль после повторного запуска: %s", a.URL)
		}
		seen[a.URL] = true
	}
	if len(reg.Assets) != 3 {
		t.Errorf("записей после двух запусков: %d, ожидалось 3", len(reg.Assets))
	}
	// Init (rev=1) + две мутации → rev=3.
	meta, err := mgr.ReadMeta("merge-test")
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	if meta.Rev != 3 {
		t.Errorf("ревизия проекта: %d, ожидалось 3 (init + две мутации)", meta.Rev)
	}
	// Ошибок нет, проект в согласованном состоянии (WAL читается).
	wal, err := mgr.ReadWAL("merge-test")
	if err != nil {
		t.Fatalf("ReadWAL: %v", err)
	}
	if len(wal) < 2 {
		t.Errorf("записей WAL: %d, ожидалось >= 2", len(wal))
	}
}
