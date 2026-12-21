package deploy

// builder.go — сборщик чистого продакшн-билда из working/ под домен
// пользователя (Шаг 27). Чистый Go (CGO_ENABLED=0), без внешних зависимостей
// сверх уже используемых x/net/html и stdlib.

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"siteforge/internal/storage"
)

// DraftMarker — явная пометка черновика (файл в корне сборки + комментарий в HTML).
const DraftMarker = "DRAFT_DO_NOT_PUBLISH"

// inspectorScriptSegments — сегменты src (по / . _ -), равные которым помечают
// инспекторский/тестовый/отладочный скрипт (паритет internal/server:
// /__sf-injector.js). Сегментный разбор, а не подстрока: «latest.js» НЕ
// отладочный (содержит «test»), ложных удалений нет.
var inspectorScriptSegments = map[string]bool{
	"sf-injector": true, "inspector": true, "debug": true,
}

func inspectorScriptSrc(src string) bool {
	low := strings.ToLower(src)
	if strings.Contains(low, "/__sf-injector.js") {
		return true
	}
	for _, seg := range strings.FieldsFunc(low, func(r rune) bool {
		return r == '/' || r == '.' || r == '_' || r == '-'
	}) {
		if inspectorScriptSegments[seg] {
			return true
		}
	}
	return false
}

// BuildOptions — параметры продакшн-сборки.
type BuildOptions struct {
	// Domain — канонический домен пользователя (sitemap.xml/robots.txt).
	// Схема и завершающий слэш отсекаются; допустимы [a-z0-9.-].
	Domain string
	// AllowDraft — флаг «Экспорт черновика»: разрешает сборку при блокерах
	// Gate; результат помечается DRAFT_DO_NOT_PUBLISH. Продакшн-билд требует
	// зелёного Gate.
	AllowDraft bool
	// Gate — passthrough-параметры RunDeployGate.
	Gate GateOptions
	// OutDir — каталог сборки; пусто → <projectDir>/exports/site.
	// Каталог пересоздаётся полностью (артефакты предыдущей сборки удаляются).
	OutDir string
}

// BuildResult — результат сборки.
type BuildResult struct {
	OutDir  string
	Draft   bool
	Report  GateReport
	ZipPath string // ZIP-архив сборки рядом с каталогом (Шаг 27, wiring 32b)
}

// normalizeDomain — канонический домен: срез схемы/пути, нижний регистр,
// отказ на недопустимых символах (защита от XML-инъекции в sitemap/robots).
func normalizeDomain(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", fmt.Errorf("deploy: домен не задан")
	}
	if u, err := url.Parse(v); err == nil && u.Host != "" {
		v = u.Host
	}
	v = strings.ToLower(strings.TrimSuffix(v, "/"))
	if v == "" || strings.ContainsAny(v, " \t\n/?#\\") {
		return "", fmt.Errorf("deploy: недопустимый домен %q", raw)
	}
	for _, c := range v {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return "", fmt.Errorf("deploy: недопустимый домен %q", raw)
		}
	}
	return v, nil
}

// BuildProduction выполняет полный цикл: Gate → копирование working/ →
// санитизация HTML → sitemap/robots → пометка черновика. При блокерах Gate
// без AllowDraft возвращает ошибку (fail-closed).
func BuildProduction(projectDir string, opts BuildOptions) (BuildResult, error) {
	domain, err := normalizeDomain(opts.Domain)
	if err != nil {
		return BuildResult{}, err
	}
	rep, err := RunDeployGate(projectDir, opts.Gate)
	if err != nil {
		return BuildResult{}, err
	}
	draft := rep.Blocked
	if draft && !opts.AllowDraft {
		return BuildResult{}, &GateBlockedError{Report: rep}
	}

	outDir := opts.OutDir
	if outDir == "" {
		outDir = filepath.Join(projectDir, storage.DirExports, "site")
	}
	if err := validateOutDir(projectDir, outDir); err != nil {
		return BuildResult{}, err
	}
	if err := os.RemoveAll(outDir); err != nil {
		return BuildResult{}, fmt.Errorf("deploy: очистка %s: %w", outDir, err)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return BuildResult{}, fmt.Errorf("deploy: создание %s: %w", outDir, err)
	}

	workRoot := filepath.Join(projectDir, storage.DirWorking)
	files, err := workingFilesWithExt(projectDir, ".html", ".htm")
	if err != nil {
		return BuildResult{}, err
	}
	// Копирование всего working/ (css/js/картинки/оверрайды); симлинки
	// пропускаются (shortcut: os.Stat следует симлинкам — переход наружу
	// working/ не копируется; апгрейд на Lstat/EvalSymlinks при необходимости).
	err = filepath.WalkDir(workRoot, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, rErr := filepath.Rel(workRoot, p)
		if rErr != nil {
			return rErr
		}
		if inspectorScriptSrc(rel) {
			return nil // инспекторские файлы не уезжают в продакшн-сборку
		}
		dst := filepath.Join(outDir, rel)
		// Защита от path traversal: резолв внутри outDir.
		if !withinDir(outDir, dst) {
			return fmt.Errorf("deploy: выход за пределы сборки: %s", rel)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		data, rErr := os.ReadFile(p)
		if rErr != nil {
			return rErr
		}
		return os.WriteFile(dst, data, 0o644)
	})
	if err != nil {
		return BuildResult{}, fmt.Errorf("deploy: копирование working/: %w", err)
	}

	// Санитизация HTML: инспекторские атрибуты/скрипты, sf-blk и оверрайды целы.
	for _, rel := range files {
		src, rErr := os.ReadFile(filepath.Join(projectDir, rel))
		if rErr != nil {
			return BuildResult{}, rErr
		}
		root, pErr := html.Parse(bytes.NewReader(src))
		if pErr != nil {
			return BuildResult{}, fmt.Errorf("deploy: разбор %s: %w", rel, pErr)
		}
		sanitizeForBuild(root)
		var buf bytes.Buffer
		if rErr := html.Render(&buf, root); rErr != nil {
			return BuildResult{}, rErr
		}
		out := buf.Bytes()
		if draft {
			out = append([]byte("<!-- "+DraftMarker+" -->\n"), out...)
		}
		dstRel := strings.TrimPrefix(filepath.ToSlash(rel), storage.DirWorking+"/")
		dst := filepath.Join(outDir, dstRel)
		if !withinDir(outDir, dst) {
			return BuildResult{}, fmt.Errorf("deploy: выход за пределы сборки: %s", rel)
		}
		if err := os.WriteFile(dst, out, 0o644); err != nil {
			return BuildResult{}, err
		}
	}

	if draft {
		if err := os.WriteFile(filepath.Join(outDir, DraftMarker), []byte("черновик: не публиковать\n"), 0o644); err != nil {
			return BuildResult{}, err
		}
	}
	if err := writeSitemapRobots(outDir, domain, draft); err != nil {
		return BuildResult{}, err
	}
	// ZIP-экспорт (Шаг 27; wiring 32b): архив рядом с каталогом сборки.
	zipPath := filepath.Join(projectDir, storage.DirExports, "site.zip")
	if err := ExportZIP(outDir, zipPath, ExportOptions{Draft: draft}); err != nil {
		return BuildResult{}, fmt.Errorf("deploy: ZIP-экспорт: %w", err)
	}
	return BuildResult{OutDir: outDir, Draft: draft, Report: rep, ZipPath: zipPath}, nil
}

// trimIndex — index.html/htm в корень каталога → «» (только точное совпадение
// или слэш-граница: «myindex.html» — отдельный файл, не резать).
func trimIndex(slash string) string {
	if slash == "index.html" || slash == "index.htm" {
		return ""
	}
	for _, idx := range []string{"/index.html", "/index.htm"} {
		if strings.HasSuffix(slash, idx) {
			return strings.TrimSuffix(slash, idx)
		}
	}
	return slash
}

// escapePath — percent-encoding сегментов пути (пробелы/кириллица в именах
// файлов → валидный URL в sitemap.xml).
func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/")
}

// validateOutDir — каталог сборки не должен совпадать с projectDir, быть его
// предком или лежать внутри working/ (RemoveAll уничтожил бы исходники).
func validateOutDir(projectDir, outDir string) error {
	absProj, err1 := filepath.Abs(projectDir)
	absOut, err2 := filepath.Abs(outDir)
	if err1 != nil || err2 != nil {
		return fmt.Errorf("deploy: невалидные пути сборки")
	}
	absProj, absOut = filepath.Clean(absProj), filepath.Clean(absOut)
	if absOut == absProj {
		return fmt.Errorf("deploy: OutDir совпадает с каталогом проекта")
	}
	if strings.HasPrefix(absProj, absOut+string(filepath.Separator)) {
		return fmt.Errorf("deploy: OutDir — предок каталога проекта")
	}
	if withinDir(filepath.Join(absProj, storage.DirWorking), absOut) {
		return fmt.Errorf("deploy: OutDir внутри working/")
	}
	return nil
}

// withinDir — dst внутри base (защита от path traversal).
func withinDir(base, dst string) bool {
	absBase, err1 := filepath.Abs(base)
	absDst, err2 := filepath.Abs(dst)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absBase, absDst)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// sanitizeForBuild — удаляет инспекторские атрибуты (data-sf-nonce,
// data-sf-parent-origin), инспекторские/тестовые/отладочные <script>
// (src-паттерн или inline-debugger). Классы/атрибуты sf-blk-XXX, ссылки
// custom_overrides.css и action="/api/forms/submit" не трогаются.
func sanitizeForBuild(root *html.Node) {
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; {
			next := c.NextSibling
			if c.Type == html.ElementNode {
				// чистка инспекторских атрибутов
				kept := c.Attr[:0]
				for _, a := range c.Attr {
					if a.Key == "data-sf-nonce" || a.Key == "data-sf-parent-origin" {
						continue
					}
					kept = append(kept, a)
				}
				c.Attr = kept
				if c.DataAtom == atom.Script && scriptIsInspector(c) {
					n.RemoveChild(c)
					c = next
					continue
				}
			}
			walk(c)
			c = next
		}
	}
	walk(root)
}

func scriptIsInspector(n *html.Node) bool {
	for _, a := range n.Attr {
		if a.Key == "src" {
			if inspectorScriptSrc(a.Val) {
				return true
			}
		}
	}
	// inline-отладка: явный debugger-вызов
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.TextNode && strings.Contains(c.Data, "debugger") {
			return true
		}
	}
	return false
}

// writeSitemapRobots — sitemap.xml и robots.txt с каноническим доменом.
func writeSitemapRobots(outDir, domain string, draft bool) error {
	var pages []string
	err := filepath.WalkDir(outDir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() {
			return wErr
		}
		ext := strings.ToLower(filepath.Ext(p))
		if ext != ".html" && ext != ".htm" {
			return nil
		}
		rel, rErr := filepath.Rel(outDir, p)
		if rErr != nil {
			return rErr
		}
		slash := escapePath(trimIndex(filepath.ToSlash(rel)))
		pages = append(pages, "https://"+domain+"/"+slash)
		return nil
	})
	if err != nil {
		return fmt.Errorf("deploy: обход сборки для sitemap: %w", err)
	}
	var sb strings.Builder
	sb.WriteString(xml.Header)
	sb.WriteString("<urlset xmlns=\"http://www.sitemaps.org/schemas/sitemap/0.9\">\n")
	for _, loc := range pages {
		fmt.Fprintf(&sb, "  <url><loc>%s</loc></url>\n", html.EscapeString(loc))
	}
	sb.WriteString("</urlset>\n")
	if err := os.WriteFile(filepath.Join(outDir, "sitemap.xml"), []byte(sb.String()), 0o644); err != nil {
		return err
	}
	robots := "User-agent: *\n"
	if draft {
		robots += "Disallow: /\n" // черновик не индексируется
	} else {
		robots += "Allow: /\n"
	}
	robots += "Sitemap: https://" + domain + "/sitemap.xml\n"
	return os.WriteFile(filepath.Join(outDir, "robots.txt"), []byte(robots), 0o644)
}
