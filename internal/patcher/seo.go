// SEO-патчер (Шаг 24a, steps/24_seo_url_ai_settings.md): переименование
// человекопонятных slug страниц urlmap.json с атомарным обновлением карты и
// переписыванием внутренних ссылок (href, data-href, канонические и
// навигационные) на ВСЕХ HTML-страницах working/, обновление/создание
// <title>, meta[name="description"], og:title, og:description, og:image и
// link[rel="canonical"] с безопасной валидацией URL (без javascript:/data:
// инъекций), детектор остатков домена донора в мета-тегах и ссылках.
//
// Все изменения выполняются одной атомарной транзакцией storage.Mutate: при
// ошибке urlmap.json, HTML-страницы и ревизия проекта остаются нетронутыми
// (снимок — основа Undo). Slug нормализуется (trim, нижний регистр) и
// валидируется: запрещены path traversal, пустые значения и коллизии со
// слагами других страниц.
package patcher

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"siteforge/internal/scraper"
	"siteforge/internal/storage"
)

// Сентинел-ошибки SEO-патчера (маппинг в HTTP-статусы делает
// internal/server/seo_ai_api.go; конфликт ревизий — существующий
// ErrRevisionConflict).
var (
	// ErrSEOSlugInvalid — slug не прошёл нормализацию/валидацию.
	ErrSEOSlugInvalid = errors.New("патчер: невалидный slug")
	// ErrSEOSlugCollision — slug уже занят другой страницей urlmap/working.
	ErrSEOSlugCollision = errors.New("патчер: коллизия slug")
	// ErrSEOPageNotFound — страница не найдена в urlmap.json по original_url.
	ErrSEOPageNotFound = errors.New("патчер: страница не найдена в urlmap")
)

const (
	// seoSlugMaxLen — потолок длины слага (паритет scraper.maxSEOSlugLen).
	seoSlugMaxLen = 60
	// seoTextFieldMaxRunes — лимит текстовых полей (title, description, og:*).
	seoTextFieldMaxRunes = 2000
	// seoURLFieldMaxRunes — лимит URL-полей (og:image, canonical).
	seoURLFieldMaxRunes = 2048
)

// Типы остатков домена донора (DonorLeak.Kind).
const (
	LeakKindMeta = "meta" // мета-тег (content)
	LeakKindLink = "link" // ссылка (href / data-href)
)

// seoSlugRe — алфавит валидного слага: строчные латиница/цифры и дефис
// между символами ("about-us-2"). Слэши, точки, пробелы и заглавные буквы
// отклоняются (защита от path traversal и инъекций в имя файла).
var seoSlugRe = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// DonorLeak — остаток домена донора в мета-теге или ссылке HTML-страницы.
type DonorLeak struct {
	File  string `json:"file"`  // относительный путь проекта (working/…)
	Kind  string `json:"kind"`  // meta | link
	Value string `json:"value"` // значение атрибута, содержащее домен
}

// PageSEO — SEO-состояние одной страницы urlmap.json: запись карты + фактические
// мета-теги HTML рабочей копии (пустые — страница не захвачена или файл отсутствует).
type PageSEO struct {
	OriginalURL   string `json:"original_url"`
	LocalFile     string `json:"local_file,omitempty"`
	Slug          string `json:"slug"`
	Status        string `json:"status"`
	Title         string `json:"title,omitempty"`
	Description   string `json:"description,omitempty"`
	OGTitle       string `json:"og_title,omitempty"`
	OGDescription string `json:"og_description,omitempty"`
	OGImage       string `json:"og_image,omitempty"`
	Canonical     string `json:"canonical,omitempty"`
}

// SEOPageEdit — правка одной страницы пользователя (идентификация —
// original_url). Пустые строковые поля означают «оставить без изменений»;
// Slug, пустой или равный текущему, переименования не требует.
type SEOPageEdit struct {
	OriginalURL   string
	Slug          string
	Title         string
	Description   string
	OGTitle       string
	OGDescription string
	OGImage       string
	Canonical     string
}

// SEOReport — результат ApplySEO: состояние страниц после правок и
// остаточные утечки домена донора (детектор прогоняется по итоговому
// состоянию на диске).
type SEOReport struct {
	Pages      []PageSEO   `json:"pages"`
	DonorLeaks []DonorLeak `json:"donor_leaks"`
}

// NormalizeSEOSlug нормализует и валидирует slug: trim, нижний регистр,
// затем проверки алфавита, длины и traversal. Возвращает готовый к
// использованию слаг или ErrSEOSlugInvalid.
func NormalizeSEOSlug(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", fmt.Errorf("%w: slug пуст", ErrSEOSlugInvalid)
	}
	if strings.ContainsAny(s, `/\`) || strings.Contains(s, "..") {
		return "", fmt.Errorf("%w: slug %q содержит запрещённые символы пути", ErrSEOSlugInvalid, raw)
	}
	if utf8.RuneCountInString(s) > seoSlugMaxLen {
		return "", fmt.Errorf("%w: slug %q превышает лимит %d символов", ErrSEOSlugInvalid, raw, seoSlugMaxLen)
	}
	if !seoSlugRe.MatchString(s) {
		return "", fmt.Errorf("%w: slug %q: разрешены только строчные буквы, цифры и дефис", ErrSEOSlugInvalid, raw)
	}
	return s, nil
}

// --- Чтение SEO-состояния --------------------------------------------------------

// readURLMap читает urlmap.json проекта с диска.
func readURLMap(mgr *storage.Manager, projectID string) (storage.URLMap, error) {
	var umap storage.URLMap
	p := filepath.Join(mgr.ProjectDir(projectID), storage.FileURLMap)
	if err := storage.ReadJSONFile(p, &umap); err != nil {
		return umap, fmt.Errorf("патчер: чтение %s: %w", storage.FileURLMap, err)
	}
	return umap, nil
}

// ReadSEO возвращает SEO-состояние всех страниц urlmap.json: запись карты +
// мета-теги, прочитанные из HTML рабочей копии. Отсутствующий или битый файл
// страницы не ломает чтение (мета-поля остаются пустыми): GET-эндпоинт
// должен показывать состояние карты даже до захвата страниц.
func ReadSEO(mgr *storage.Manager, projectID string) ([]PageSEO, error) {
	umap, err := readURLMap(mgr, projectID)
	if err != nil {
		return nil, err
	}
	pages := make([]PageSEO, 0, len(umap.Pages))
	for _, p := range umap.Pages {
		view := PageSEO{OriginalURL: p.OriginalURL, LocalFile: p.LocalFile, Slug: p.SEOSlug, Status: p.Status}
		if p.Status == storage.URLStatusCaptured && p.LocalFile != "" {
			if m, mErr := readPageMeta(filepath.Join(mgr.ProjectDir(projectID), p.LocalFile)); mErr == nil {
				view.Title, view.Description = m.Title, m.Description
				view.OGTitle, view.OGDescription, view.OGImage = m.OGTitle, m.OGDescription, m.OGImage
				view.Canonical = m.Canonical
			}
		}
		pages = append(pages, view)
	}
	return pages, nil
}

// pageMeta — мета-теги одной HTML-страницы (read-only снимок для чтения).
type pageMeta struct {
	Title         string
	Description   string
	OGTitle       string
	OGDescription string
	OGImage       string
	Canonical     string
}

// readPageMeta парсит HTML-страницу и извлекает текущие мета-теги.
func readPageMeta(file string) (pageMeta, error) {
	src, err := os.ReadFile(file)
	if err != nil {
		return pageMeta{}, err
	}
	root, err := html.Parse(bytes.NewReader(src))
	if err != nil {
		return pageMeta{}, fmt.Errorf("патчер: разбор %s: %w", file, err)
	}
	var m pageMeta
	walkElements(root, func(n *html.Node) {
		switch n.DataAtom {
		case atom.Title:
			if m.Title == "" {
				m.Title = strings.TrimSpace(nodeText(n))
			}
		case atom.Meta:
			content := attrOf(n, "content")
			switch strings.ToLower(attrOf(n, "name")) {
			case "description":
				if m.Description == "" {
					m.Description = content
				}
			}
			switch strings.ToLower(attrOf(n, "property")) {
			case "og:title":
				if m.OGTitle == "" {
					m.OGTitle = content
				}
			case "og:description":
				if m.OGDescription == "" {
					m.OGDescription = content
				}
			case "og:image":
				if m.OGImage == "" {
					m.OGImage = content
				}
			}
		case atom.Link:
			if m.Canonical == "" && strings.EqualFold(attrOf(n, "rel"), "canonical") {
				m.Canonical = attrOf(n, "href")
			}
		}
	})
	return m, nil
}

// --- Работа с DOM: хелперы -------------------------------------------------------

// walkElements обходит все элемент-узлы дерева (препорядок DFS).
func walkElements(n *html.Node, fn func(*html.Node)) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode {
			fn(c)
		}
		walkElements(c, fn)
	}
}

// attrOf возвращает значение атрибута элемента ("" — атрибут отсутствует).
func attrOf(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// nodeText склеивает весь текст потомков элемента.
func nodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(x *html.Node) {
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.TextNode {
				b.WriteString(c.Data)
			}
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

func findHead(root *html.Node) *html.Node {
	var found *html.Node
	walkElements(root, func(n *html.Node) {
		if found == nil && n.DataAtom == atom.Head {
			found = n
		}
	})
	return found
}

// findChildHead находит первый дочерний элемент head с данным тегом.
func findChildHead(head *html.Node, tag string, dataAtom atom.Atom) *html.Node {
	if head == nil {
		return nil
	}
	for c := head.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && c.DataAtom == dataAtom {
			return c
		}
	}
	return nil
}

// findMetaIn находит в head мета-тег с атрибутом key=val (регистронезависимо).
func findMetaIn(head *html.Node, key, val string) *html.Node {
	if head == nil {
		return nil
	}
	for c := head.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && c.DataAtom == atom.Meta && strings.EqualFold(attrOf(c, key), val) {
			return c
		}
	}
	return nil
}

// findCanonicalLink находит в head link[rel=canonical].
func findCanonicalLink(head *html.Node) *html.Node {
	if head == nil {
		return nil
	}
	for c := head.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && c.DataAtom == atom.Link && strings.EqualFold(attrOf(c, "rel"), "canonical") {
			return c
		}
	}
	return nil
}

// setElemText заменяет содержимое элемента единственным текстовым узлом
// (html.Render экранирует текст при сериализации — инъекция разметки невозможна).
func setElemText(n *html.Node, text string) {
	for c := n.FirstChild; c != nil; c = n.FirstChild {
		n.RemoveChild(c)
	}
	n.AppendChild(&html.Node{Type: html.TextNode, Data: text})
}

// --- Обновление мета-тегов -------------------------------------------------------

// applyMetaEdits обновляет/создаёт мета-теги документа по правке (пустые поля
// правки оставляются без изменений). Значения пишутся как атрибуты/текстовые
// узлы x/net/html: рендерер экранирует их при сериализации (атрибут-инъекции
// и разрыв title/meta исключены); URL-поля предварительно валидируются
// validateSEOURLField.
func applyMetaEdits(root *html.Node, e SEOPageEdit) error {
	head := findHead(root)
	if head == nil {
		return errors.New("патчер: в документе нет <head> для мета-тегов")
	}
	if v := strings.TrimSpace(e.Title); v != "" {
		if t := findChildHead(head, "title", atom.Title); t != nil {
			setElemText(t, v)
		} else {
			t := &html.Node{Type: html.ElementNode, Data: "title", DataAtom: atom.Title}
			t.AppendChild(&html.Node{Type: html.TextNode, Data: v})
			head.AppendChild(t)
		}
	}
	setMetaContent(head, "name", "description", e.Description)
	setMetaContent(head, "property", "og:title", e.OGTitle)
	setMetaContent(head, "property", "og:description", e.OGDescription)
	setMetaContent(head, "property", "og:image", e.OGImage)
	if v := strings.TrimSpace(e.Canonical); v != "" {
		if l := findCanonicalLink(head); l != nil {
			setAttrVal(l, "href", v)
		} else {
			l := &html.Node{Type: html.ElementNode, Data: "link", DataAtom: atom.Link}
			setAttrVal(l, "rel", "canonical")
			setAttrVal(l, "href", v)
			head.AppendChild(l)
		}
	}
	return nil
}

// setMetaContent обновляет content существующего мета-тега или создаёт новый.
func setMetaContent(head *html.Node, key, val, content string) {
	content = strings.TrimSpace(content)
	if content == "" {
		return
	}
	if m := findMetaIn(head, key, val); m != nil {
		setAttrVal(m, "content", content)
		return
	}
	m := &html.Node{Type: html.ElementNode, Data: "meta", DataAtom: atom.Meta}
	setAttrVal(m, key, val)
	setAttrVal(m, "content", content)
	head.AppendChild(m)
}

// validateSEOEdit проверяет текстовые поля правки (лимиты) и URL-поля
// (og:image, canonical) до каких-либо записей.
func validateSEOEdit(e SEOPageEdit) error {
	for _, f := range []struct{ name, val string }{
		{"title", e.Title}, {"description", e.Description},
		{"og:title", e.OGTitle}, {"og:description", e.OGDescription},
	} {
		if utf8.RuneCountInString(f.val) > seoTextFieldMaxRunes {
			return fmt.Errorf("патчер: поле %q превышает лимит %d символов", f.name, seoTextFieldMaxRunes)
		}
	}
	if err := validateSEOURLField("og:image", e.OGImage); err != nil {
		return err
	}
	return validateSEOURLField("canonical", e.Canonical)
}

// validateSEOURLField валидирует URL-поле (og:image / link canonical):
// допустим абсолютный http/https URL или относительный путь проекта;
// javascript:, data:, протокольно-относительные («//host») и traversal
// отклоняются (защита от XSS-инъекций в атрибуты).
func validateSEOURLField(field, v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	if strings.ContainsAny(v, "\n\r\t") {
		return fmt.Errorf("патчер: поле %q: управляющие символы запрещены", field)
	}
	if utf8.RuneCountInString(v) > seoURLFieldMaxRunes {
		return fmt.Errorf("патчер: поле %q превышает лимит %d символов", field, seoURLFieldMaxRunes)
	}
	if strings.HasPrefix(v, "//") {
		return fmt.Errorf("патчер: поле %q: протокольно-относительный URL запрещён", field)
	}
	u, err := url.Parse(v)
	if err != nil {
		return fmt.Errorf("патчер: поле %q: некорректный URL: %w", field, err)
	}
	if u.Scheme != "" {
		if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("патчер: поле %q: разрешены только абсолютные URL http/https", field)
		}
		return nil
	}
	if strings.Contains(v, "..") {
		return fmt.Errorf("патчер: поле %q: путь содержит traversal", field)
	}
	if u.Path == "" && u.Fragment == "" && u.RawQuery == "" {
		return fmt.Errorf("патчер: поле %q: пустой путь", field)
	}
	return nil
}

// --- Переписывание внутренних ссылок ---------------------------------------------

// rewriteDocLinks переписывает внутренние ссылки документа, ведущие на
// переименованный файл: атрибуты href и data-href (якоря навигации,
// data-href-компоненты, канонические/альтернативные ссылки). Сопоставление —
// по пути ссылки, разрешённому ОТНОСИТЕЛЬНО каталога файла-источника
// (srcRelDir, через «/»): ссылка «about.html» из подкаталога — другой файл
// и НЕ переписывается. Абсолютные URL донора и не-страничные схемы
// (mailto:, tel:, javascript:, якоря) не затрагиваются; query и якоря
// сохраняются. Возвращает число изменённых атрибутов.
func rewriteDocLinks(root *html.Node, srcRelDir string, renames map[string]string) int {
	changed := 0
	walkElements(root, func(n *html.Node) {
		for _, key := range []string{"href", "data-href"} {
			v := attrOf(n, key)
			if v == "" {
				continue
			}
			if nv, ok := renameLinkValue(v, srcRelDir, renames); ok {
				setAttrVal(n, key, nv)
				changed++
			}
		}
	})
	return changed
}

// renameLinkValue переписывает ссылку на переименованную страницу: путь
// ссылки разрешается относительно srcRelDir (каталог файла-источника,
// проект-относительный, через «/») либо от корня сайта (working/) для
// корневых ссылок «/x.html»; query и якорь сохраняются. Для абсолютных URL,
// протокольно-относительных ссылок и ссылок на другие файлы возвращает
// ok=false (значение не меняется). Ключи renames — проектно-относительные
// пути (например, «working/about.html»).
func renameLinkValue(v, srcRelDir string, renames map[string]string) (string, bool) {
	tail := ""
	if i := strings.IndexByte(v, '#'); i >= 0 {
		tail, v = v[i:], v[:i]
	}
	query := ""
	if i := strings.IndexByte(v, '?'); i >= 0 {
		query, v = v[i:], v[:i]
	}
	if v == "" || strings.HasPrefix(v, "//") {
		return v + query + tail, false
	}
	if u, err := url.Parse(v); err == nil && (u.Scheme != "" || u.Host != "") {
		return v + query + tail, false // абсолютный URL донора — не локальный файл
	}
	target := path.Clean(v)
	if strings.HasPrefix(v, "/") {
		target = path.Clean(storage.DirWorking + v) // корень сайта = working/
	} else {
		target = path.Clean(path.Join(srcRelDir, v))
	}
	newRel, ok := renames[target]
	if !ok {
		return v + query + tail, false
	}
	newLink := newRel
	if strings.HasPrefix(v, "/") {
		newLink = "/" + path.Base(newRel) // корневая ссылка: страницы плоские в working/
	} else if relPath, rErr := filepath.Rel(srcRelDir, newRel); rErr == nil {
		newLink = filepath.ToSlash(relPath)
	}
	return newLink + query + tail, true
}

// workingHTMLFiles возвращает отсортированный список относительных путей
// проекта всех HTML-файлов working/ (обход всего проекта, не только текущей
// страницы). Отсутствие каталога working/ не является ошибкой.
func workingHTMLFiles(projDir string) ([]string, error) {
	var files []string
	root := filepath.Join(projDir, storage.DirWorking)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		switch strings.ToLower(filepath.Ext(p)) {
		case ".html", ".htm":
			rel, rerr := filepath.Rel(projDir, p)
			if rerr != nil {
				return rerr
			}
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("патчер: обход %s/: %w", storage.DirWorking, err)
	}
	return files, nil
}

// --- Детектор остатков домена донора ------------------------------------------------

// DetectDonorLeaks сканирует все HTML-страницы working/ и возвращает
// совпадения домена донора (hostname source_url проекта) в мета-тегах
// (content) и ссылках (href, data-href). Пустой source_url — утечек нет.
func DetectDonorLeaks(mgr *storage.Manager, projectID string) ([]DonorLeak, error) {
	meta, err := mgr.ReadMeta(projectID)
	if err != nil {
		return nil, err
	}
	donorHost := ""
	if u, pErr := url.Parse(meta.SourceURL); pErr == nil {
		donorHost = strings.ToLower(u.Hostname())
	}
	leaks := []DonorLeak{}
	if donorHost == "" {
		return leaks, nil
	}
	projDir := mgr.ProjectDir(projectID)
	files, err := workingHTMLFiles(projDir)
	if err != nil {
		return nil, err
	}
	for _, rel := range files {
		src, rErr := os.ReadFile(filepath.Join(projDir, rel))
		if rErr != nil {
			return nil, fmt.Errorf("патчер: чтение %s: %w", rel, rErr)
		}
		root, pErr := html.Parse(bytes.NewReader(src))
		if pErr != nil {
			return nil, fmt.Errorf("патчер: разбор %s: %w", rel, pErr)
		}
		walkElements(root, func(n *html.Node) {
			add := func(kind, value string) {
				if value != "" && strings.Contains(strings.ToLower(value), donorHost) {
					leaks = append(leaks, DonorLeak{File: rel, Kind: kind, Value: value})
				}
			}
			switch n.DataAtom {
			case atom.Meta:
				add(LeakKindMeta, attrOf(n, "content"))
			case atom.A, atom.Link:
				add(LeakKindLink, attrOf(n, "href"))
			}
			add(LeakKindLink, attrOf(n, "data-href"))
		})
	}
	return leaks, nil
}

// --- ApplySEO: атомарное применение ------------------------------------------------

// seoPlan — пре-вычисленный план правки одной страницы: валидация и проверка
// коллизий выполняются до транзакции, применение — внутри неё.
type seoPlan struct {
	pageIdx int
	edit    SEOPageEdit
	rename  bool
	newSlug string
	oldRel  string
	newRel  string
}

// ApplySEO применяет SEO-правки к проекту одной атомарной транзакцией
// storage.Mutate под контролем base_rev (конфликт — ErrRevisionConflict):
//   - переименование slug атомарно обновляет urlmap.json (seo_slug +
//     local_file) и переписывает внутренние ссылки на переименованный файл
//     на ВСЕХ HTML-страницах working/ (обход всего каталога, не только
//     текущей страницы);
//   - мета-теги (<title>, description, og:*, canonical) обновляются/создаются
//     только на редактируемых страницах;
//   - при любой ошибке ревизия и карта не меняются, снимок — основа Undo.
//
// Возврат — SEOReport: состояние страниц после правок и остаточные утечки
// домена донора (детектор прогоняется по итоговому состоянию на диске).
func ApplySEO(mgr *storage.Manager, projectID string, baseRev int, edits []SEOPageEdit) (*SEOReport, error) {
	if mgr == nil {
		return nil, errors.New("патчер: не задан менеджер хранилища")
	}
	if len(edits) == 0 {
		return nil, errors.New("патчер: не передано ни одной страницы для SEO-правки")
	}
	meta, err := mgr.ReadMeta(projectID)
	if err != nil {
		return nil, err
	}
	if baseRev != meta.Rev {
		return nil, fmt.Errorf("%w: SEO base_rev=%d, текущая ревизия=%d", ErrRevisionConflict, baseRev, meta.Rev)
	}

	projDir := mgr.ProjectDir(projectID)
	umap, err := readURLMap(mgr, projectID)
	if err != nil {
		return nil, err
	}
	byURL := make(map[string]int, len(umap.Pages))
	for i, p := range umap.Pages {
		byURL[p.OriginalURL] = i
	}

	// Пре-валидация всех правок до транзакции (всё или ничего).
	plans := make([]seoPlan, 0, len(edits))
	renames := make(map[string]string) // старое базовое имя → новое
	seenURL := make(map[string]bool, len(edits))
	seenSlug := make(map[string]bool, len(edits))
	for _, e := range edits {
		if seenURL[e.OriginalURL] {
			return nil, fmt.Errorf("патчер: дубликат страницы %s в запросе", e.OriginalURL)
		}
		seenURL[e.OriginalURL] = true
		idx, ok := byURL[e.OriginalURL]
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrSEOPageNotFound, e.OriginalURL)
		}
		page := umap.Pages[idx]
		if page.Status != storage.URLStatusCaptured || page.LocalFile == "" {
			return nil, fmt.Errorf("%w: страница %s не захвачена (status=%s)", ErrSEOPageNotFound, e.OriginalURL, page.Status)
		}
		if _, fErr := os.Stat(filepath.Join(projDir, page.LocalFile)); fErr != nil {
			return nil, fmt.Errorf("%w: файл страницы %s отсутствует", ErrSEOPageNotFound, page.LocalFile)
		}
		if err := validateSEOEdit(e); err != nil {
			return nil, err
		}
		plan := seoPlan{pageIdx: idx, edit: e, oldRel: page.LocalFile}
		if s := strings.TrimSpace(e.Slug); s != "" && s != page.SEOSlug {
			newSlug, nErr := NormalizeSEOSlug(s)
			if nErr != nil {
				return nil, nErr
			}
			if newSlug != page.SEOSlug {
				// Коллизия: слаг другой страницы urlmap или существующий файл.
				for j, other := range umap.Pages {
					if j != idx && other.SEOSlug == newSlug {
						return nil, fmt.Errorf("%w: slug %q занят страницей %s", ErrSEOSlugCollision, newSlug, other.OriginalURL)
					}
				}
				if seenSlug[newSlug] {
					return nil, fmt.Errorf("%w: slug %q назначен нескольким страницам запроса", ErrSEOSlugCollision, newSlug)
				}
				targetRel := scraper.LocalFileFor(newSlug)
				if _, fErr := os.Stat(filepath.Join(projDir, targetRel)); fErr == nil {
					return nil, fmt.Errorf("%w: файл %s уже существует", ErrSEOSlugCollision, targetRel)
				}
				seenSlug[newSlug] = true
				plan.rename, plan.newSlug, plan.newRel = true, newSlug, targetRel
				renames[filepath.ToSlash(page.LocalFile)] = filepath.ToSlash(targetRel)
			}
		}
		plans = append(plans, plan)
	}

	err = mgr.Mutate(projectID, "apply_seo", func(tx *storage.Tx) error {
		// Повторная проверка ревизии внутри транзакции (окно гонки с другой
		// мутацией того же проекта; полный контроль — контракт storage).
		var cur storage.ProjectMeta
		if err := tx.ReadJSON(storage.FileProjectMeta, &cur); err != nil {
			return err
		}
		if cur.Rev != baseRev {
			return fmt.Errorf("%w: SEO base_rev=%d, текущая ревизия=%d", ErrRevisionConflict, baseRev, cur.Rev)
		}

		// Множество файлов для обработки: редактируемые страницы + все HTML
		// working/ при наличии переименования (ссылки переписываются везде).
		edited := make(map[string]*seoPlan, len(plans))
		for i := range plans {
			edited[plans[i].oldRel] = &plans[i]
		}
		files := make([]string, 0, len(edited))
		seen := make(map[string]bool, len(edited))
		for rel := range edited {
			if !seen[rel] {
				seen[rel] = true
				files = append(files, rel)
			}
		}
		if len(renames) > 0 {
			all, wErr := workingHTMLFiles(projDir)
			if wErr != nil {
				return wErr
			}
			for _, rel := range all {
				if !seen[rel] {
					seen[rel] = true
					files = append(files, rel)
				}
			}
		}
		sort.Strings(files) // детерминированный порядок записи

		removed := make([]string, 0, len(plans))
		for _, rel := range files {
			src, rErr := os.ReadFile(filepath.Join(projDir, rel))
			if rErr != nil {
				return fmt.Errorf("патчер: чтение %s: %w", rel, rErr)
			}
			root, pErr := html.Parse(bytes.NewReader(src))
			if pErr != nil {
				return fmt.Errorf("патчер: разбор %s: %w", rel, pErr)
			}
			changed := false
			if len(renames) > 0 && rewriteDocLinks(root, path.Dir(filepath.ToSlash(rel)), renames) > 0 {
				changed = true
			}
			plan := edited[rel]
			target := rel
			if plan != nil && plan.rename {
				// Переименование всегда требует записи под новым именем,
				// даже если ссылок и мета-правок в файле нет.
				target, changed = plan.newRel, true
			}
			if plan != nil {
				hasEdit := strings.TrimSpace(plan.edit.Title) != "" || strings.TrimSpace(plan.edit.Description) != "" ||
					strings.TrimSpace(plan.edit.OGTitle) != "" || strings.TrimSpace(plan.edit.OGDescription) != "" ||
					strings.TrimSpace(plan.edit.OGImage) != "" || strings.TrimSpace(plan.edit.Canonical) != ""
				if hasEdit {
					if aErr := applyMetaEdits(root, plan.edit); aErr != nil {
						return fmt.Errorf("патчер: %s: %w", rel, aErr)
					}
					changed = true
				}
			}
			if !changed {
				continue
			}
			var buf bytes.Buffer
			if err := html.Render(&buf, root); err != nil {
				return fmt.Errorf("патчер: сериализация %s: %w", rel, err)
			}
			if err := tx.WriteFile(target, buf.Bytes(), 0o644); err != nil {
				return err
			}
			if plan != nil && plan.rename {
				removed = append(removed, rel) // старое имя удаляем после всех записей
			}
		}

		// Атомарное обновление карты: слаг и путь переименованных страниц.
		mapChanged := false
		for _, plan := range plans {
			if plan.rename {
				umap.Pages[plan.pageIdx].SEOSlug = plan.newSlug
				umap.Pages[plan.pageIdx].LocalFile = plan.newRel
				mapChanged = true
			}
		}
		if mapChanged {
			if err := tx.WriteJSON(storage.FileURLMap, &umap); err != nil {
				return err
			}
		}
		for _, rel := range removed {
			if err := os.Remove(filepath.Join(projDir, rel)); err != nil {
				return fmt.Errorf("патчер: удаление %s: %w", rel, err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	pages, err := ReadSEO(mgr, projectID)
	if err != nil {
		return nil, err
	}
	leaks, err := DetectDonorLeaks(mgr, projectID)
	if err != nil {
		return nil, err
	}
	return &SEOReport{Pages: pages, DonorLeaks: leaks}, nil
}
