package scraper

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"siteforge/internal/fixtures"
	"siteforge/internal/launcher"
)

// pngSignature — сигнатура PNG для синтетических данных unit-тестов.
var pngSignature = []byte("\x89PNG\r\n\x1a\n")

// TestScrollScriptGuards проверяет, что JS-скрипт скролла содержит
// прокрутку, задержки и ограничитель итераций (защита от растущей страницы).
func TestScrollScriptGuards(t *testing.T) {
	for _, marker := range []string{"scrollTo", "sleep", "scrollHeight", "i < 60"} {
		if !strings.Contains(scrollScript, marker) {
			t.Errorf("scrollScript: отсутствует маркер %q", marker)
		}
	}
}

// TestApiCaptureScriptPatchesFetchAndXHR проверяет, что инъекция перехвата
// патчит оба канала (fetch и XHR), пишет в window.__siteforgeApiCapture и
// что подстановка лимита не оставляет некорректных форматных спецификаторов.
func TestApiCaptureScriptPatchesFetchAndXHR(t *testing.T) {
	for _, marker := range []string{"__siteforgeApiCapture", "window.fetch", "XMLHttpRequest", "clone", "responseText"} {
		if !strings.Contains(apiCaptureScript, marker) {
			t.Errorf("apiCaptureScript: отсутствует маркер %q", marker)
		}
	}
	limited := apiCaptureScriptWithLimit()
	if !strings.Contains(limited, "const LIMIT = 2097152;") {
		t.Errorf("apiCaptureScriptWithLimit: лимит не подставлен: %s", firstLine(limited))
	}
	if strings.Contains(limited, "%!") {
		t.Errorf("apiCaptureScriptWithLimit: некорректная форматная спецификация в скрипте")
	}
}

// TestCssomScriptCoversBothSources проверяет, что JS-скрипт CSSOM читает оба
// источника таблиц (document.styleSheets и adoptedStyleSheets) и cssText правил.
func TestCssomScriptCoversBothSources(t *testing.T) {
	for _, marker := range []string{"document.styleSheets", "adoptedStyleSheets", "cssRules", "cssText", "JSON.stringify"} {
		if !strings.Contains(cssomScript, marker) {
			t.Errorf("cssomScript: отсутствует маркер %q", marker)
		}
	}
}

// TestBuildCSSOMFile проверяет сборку синтетического cssom_extracted.css:
// заголовок, источники, href inline/внешний, правила и комментарии об ошибках доступа.
func TestBuildCSSOMFile(t *testing.T) {
	sheets := []SheetDump{
		{Source: "document", Href: "", Rules: []string{"body { margin: 0; }", ".hero h1 { letter-spacing: .5px; }"}},
		{Source: "document", Href: "https://donor.example/style.css", Rules: []string{"@media (max-width: 768px) { .grid { display: block; } }"}},
		{Source: "adopted", Href: "", Rules: []string{".course-card--hit { border-color: #f97316; }"}},
		{Source: "document", Href: "https://donor.example/cross.css", Error: "Failed to read the 'cssRules' property"},
	}
	out := BuildCSSOMFile(sheets)

	for _, marker := range []string{
		"SiteForge Go — выгрузка CSSOM",
		"Таблица: document, href: (inline), правил: 2",
		"body { margin: 0; }",
		".hero h1 { letter-spacing: .5px; }",
		"Таблица: document, href: https://donor.example/style.css, правил: 1",
		"@media (max-width: 768px) { .grid { display: block; } }",
		"Таблица: adopted, href: (inline), правил: 1",
		".course-card--hit { border-color: #f97316; }",
		"Ошибка доступа: Failed to read the 'cssRules' property",
	} {
		if !strings.Contains(out, marker) {
			t.Errorf("cssom_extracted.css: отсутствует фрагмент %q", marker)
		}
	}
}

// TestParseSheets проверяет разбор выгрузки CSSOM: валидный массив, пустая
// строка и некорректный JSON.
func TestParseSheets(t *testing.T) {
	var sheets []SheetDump
	if err := parseSheets(`[{"href":"","source":"document","rules":["a{}"],"error":""}]`, &sheets); err != nil {
		t.Fatalf("parseSheets: %v", err)
	}
	if len(sheets) != 1 || sheets[0].Source != "document" || len(sheets[0].Rules) != 1 {
		t.Errorf("parseSheets: неожиданный результат: %+v", sheets)
	}
	sheets = nil
	if err := parseSheets("  ", &sheets); err == nil {
		t.Error("parseSheets: пустая выгрузка должна давать ошибку")
	}
	if err := parseSheets("not-json", &sheets); err == nil {
		t.Error("parseSheets: некорректный JSON должен давать ошибку")
	}
}

// TestParseCapturedResponses проверяет разбор перехваченных API-ответов.
func TestParseCapturedResponses(t *testing.T) {
	raw := `[{"url":"/api/courses","status":200,"contentType":"application/json","via":"fetch","body":"{}"}]`
	got, err := parseCapturedResponses(raw)
	if err != nil {
		t.Fatalf("parseCapturedResponses: %v", err)
	}
	if len(got) != 1 || got[0].URL != "/api/courses" || got[0].Status != 200 || got[0].Via != "fetch" {
		t.Errorf("parseCapturedResponses: неожиданный результат: %+v", got)
	}
	empty, err := parseCapturedResponses("")
	if err != nil || empty != nil {
		t.Errorf("parseCapturedResponses(\"\"): %v, %v", empty, err)
	}
	if _, err := parseCapturedResponses("{bad"); err == nil {
		t.Error("parseCapturedResponses: некорректный JSON должен давать ошибку")
	}
}

// TestSafeAPIFileName проверяет безопасное имя файла API-ответа: charset,
// защита от path traversal, отбрасывание query, ограничение длины, пустой вход.
func TestSafeAPIFileName(t *testing.T) {
	cases := []struct{ in, wantExact string }{
		{"http://127.0.0.1:9000/api/courses", "api_courses"},
		{"http://127.0.0.1:9000/api/courses?page=2&lang=ru", "api_courses"},
		{"", "response"},
		{"http://127.0.0.1:9000/", "response"},
	}
	for _, tc := range cases {
		if got := safeAPIFileName(tc.in); got != tc.wantExact {
			t.Errorf("safeAPIFileName(%q) = %q, ожидалось %q", tc.in, got, tc.wantExact)
		}
	}

	traversal := safeAPIFileName("http://x/../../../etc/passwd")
	if strings.Contains(traversal, "..") || strings.Contains(traversal, "/") {
		t.Errorf("safeAPIFileName: path traversal не устранён: %q", traversal)
	}
	allowed := func(s string) bool {
		for _, r := range s {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			default:
				return false
			}
		}
		return true
	}
	long := safeAPIFileName("http://x/" + strings.Repeat("a", 200) + ".json")
	if len(long) > 80 {
		t.Errorf("safeAPIFileName: длина %d > 80: %q", len(long), long)
	}
	for _, s := range []string{traversal, long, safeAPIFileName("http://x/а/б/в.json"), safeAPIFileName("ftp://host/f?x=1")} {
		if !allowed(s) || s == "" {
			t.Errorf("safeAPIFileName: недопустимое имя %q", s)
		}
	}
}

// TestWriteArtifacts проверяет сохранение артефактов в <dir>/donor/: имена,
// содержимое, DTO API-ответов и отсутствие запрещённых/reglaments файлов
// (*.har, *.py) и временных файлов WriteAtomic.
func TestWriteArtifacts(t *testing.T) {
	dir := t.TempDir()
	result := &CaptureResult{
		FinalHTML:         "<html><body>donor</body></html>",
		CSSOM:             "/* выгрузка */\nbody{}\n",
		ScreenshotDesktop: append(append([]byte{}, pngSignature...), bytes.Repeat([]byte{0}, 64)...),
		ScreenshotMobile:  append(append([]byte{}, pngSignature...), bytes.Repeat([]byte{1}, 64)...),
		APIResponses: []CapturedResponse{
			{URL: "http://127.0.0.1:9000/api/courses", Status: 200, ContentType: "application/json", Via: "fetch", Body: `{"courses":[]}`},
			{URL: "http://127.0.0.1:9000/../../etc/secret", Status: 401, Via: "xhr", Body: "denied"},
		},
	}

	written, err := WriteArtifacts(dir, result)
	if err != nil {
		t.Fatalf("WriteArtifacts: %v", err)
	}
	if len(written) != 6 {
		t.Errorf("ожидалось 6 записанных путей, получено %d: %v", len(written), written)
	}

	html, err := os.ReadFile(filepath.Join(dir, "donor", "page.html"))
	if err != nil || string(html) != result.FinalHTML {
		t.Errorf("page.html: %v, %q", err, string(html))
	}
	css, err := os.ReadFile(filepath.Join(dir, "donor", "cssom_extracted.css"))
	if err != nil || string(css) != result.CSSOM {
		t.Errorf("cssom_extracted.css: %v, %q", err, string(css))
	}
	for _, shot := range []string{"screenshot_desktop.png", "screenshot_mobile.png"} {
		data, err := os.ReadFile(filepath.Join(dir, "donor", shot))
		if err != nil || !bytes.HasPrefix(data, pngSignature) {
			t.Errorf("%s: %v", shot, err)
		}
	}

	apiPath := filepath.Join(dir, "donor", "api", "01_api_courses.json")
	data, err := os.ReadFile(apiPath)
	if err != nil {
		t.Fatalf("API-ответ не записан: %v", err)
	}
	var decoded CapturedResponse
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("API-ответ: некорректный JSON: %v", err)
	}
	if decoded.Status != 200 || decoded.Body != `{"courses":[]}` || decoded.Via != "fetch" {
		t.Errorf("API-ответ: %+v", decoded)
	}
	// Второй ответ с path-traversal URL записан под безопасным именем в той же папке.
	entries, err := os.ReadDir(filepath.Join(dir, "donor", "api"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("каталог api: %v, записей %d", err, len(entries))
	}
	if entries[1].Name() != "02_etc_secret.json" {
		t.Errorf("имя второго API-файла: %q, ожидалось 02_etc_secret.json", entries[1].Name())
	}

	assertNoForbiddenArtifacts(t, dir)

	// Валидация входа: пустой каталог, nil-результат, пустые скриншоты.
	if _, err := WriteArtifacts("", result); err == nil {
		t.Error("WriteArtifacts(\"\"): ожидалась ошибка")
	}
	if _, err := WriteArtifacts(dir, nil); err == nil {
		t.Error("WriteArtifacts(nil): ожидалась ошибка")
	}
	broken := *result
	broken.ScreenshotMobile = nil
	if _, err := WriteArtifacts(dir, &broken); err == nil {
		t.Error("WriteArtifacts без mobile-скриншота: ожидалась ошибка")
	}
}

// TestValidateCaptureOptions проверяет входные данные Capture до запуска браузера.
func TestValidateCaptureOptions(t *testing.T) {
	cases := []struct {
		name string
		opts CaptureOptions
	}{
		{"пустой URL", CaptureOptions{OutDir: "/tmp/x"}},
		{"ftp-схема", CaptureOptions{URL: "ftp://donor.example", OutDir: "/tmp/x"}},
		{"без хоста", CaptureOptions{URL: "http://", OutDir: "/tmp/x"}},
		{"пустой OutDir", CaptureOptions{URL: "http://donor.example", OutDir: "  "}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateCaptureOptions(tc.opts); err == nil {
				t.Error("ожидалась ошибка валидации")
			}
		})
	}
	if err := validateCaptureOptions(CaptureOptions{URL: "https://donor.example/page", OutDir: "/tmp/x"}); err != nil {
		t.Errorf("валидный вход отклонён: %v", err)
	}
}

// TestCaptureRejectsBeforeBrowser проверяет, что Capture валидирует вход ДО
// запуска браузера: на некорректных опциях ошибка возвращается без обращения к launcher.
func TestCaptureRejectsBeforeBrowser(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := Capture(ctx, CaptureOptions{URL: "ftp://donor.example", OutDir: t.TempDir(), Browser: BrowserOptions{BrowserPath: "/nonexistent/browser"}}); err == nil {
		t.Fatal("Capture с ftp-схемой: ожидалась ошибка валидации")
	} else if strings.Contains(err.Error(), "браузер") {
		t.Errorf("Capture должен отклонить опции до запуска браузера, получена ошибка браузера: %v", err)
	}
}

// TestResolveBrowserPathInvalid проверяет диагностику явного несуществующего пути.
func TestResolveBrowserPathInvalid(t *testing.T) {
	if _, err := ResolveBrowserPath("/nonexistent/siteforge-browser"); err == nil {
		t.Fatal("ожидалась ошибка для несуществующего пути")
	} else if !strings.Contains(err.Error(), "/nonexistent/siteforge-browser") {
		t.Errorf("ошибка не содержит путь: %v", err)
	}
}

// requireBrowser возвращает путь к браузеру для интеграционных прогонов:
// цепочка internal/launcher (config → $SITEFORGE_BROWSER → кандидаты PATH).
// Если браузер недоступен, браузерный прогон пропускается с явным сообщением (Шаг 07).
func requireBrowser(t *testing.T) string {
	t.Helper()
	path, err := launcher.FindBrowser("")
	if err != nil {
		t.Skipf("браузерный прогон пропущен: %v; установите $%s или один из кандидатов: %s",
			err, launcher.EnvBrowser, strings.Join(launcher.BrowserCandidates, ", "))
	}
	return path
}

// checkPNG проверяет файл как PNG (сигнатура + IHDR) и ширину в пикселях.
func checkPNG(t *testing.T, path string, wantWidth int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if len(data) < 24 || !bytes.Equal(data[:8], pngSignature) {
		t.Fatalf("%s: файл не является PNG (длина %d)", path, len(data))
	}
	if len(data) < 1024 {
		t.Errorf("%s: подозрительно малый скриншот: %d байт", path, len(data))
	}
	width := int(binary.BigEndian.Uint32(data[16:20]))
	if width != wantWidth {
		t.Errorf("%s: ширина %d px, ожидалось %d px", path, width, wantWidth)
	}
}

// assertNoForbiddenArtifacts проверяет регламент REVERSE_ENGINEERING.md:
// в каталоге артефактов нет *.har, *.py и временных файлов WriteAtomic.
func assertNoForbiddenArtifacts(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".har") || strings.HasSuffix(name, ".py") {
			t.Errorf("запрещённый артефакт (REVERSE_ENGINEERING.md): %s", path)
		}
		if strings.Contains(name, ".tmp-") {
			t.Errorf("незакрытый временный файл WriteAtomic: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("обход каталога артефактов: %v", err)
	}
}

// captureFixture поднимает сервер фикстуры и выполняет полный цикл захвата.
func captureFixture(t *testing.T, fixtureName, browserPath string) (*CaptureResult, string) {
	t.Helper()
	srv := fixtures.Start(t, fixtureName)
	outDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	result, err := Capture(ctx, CaptureOptions{
		URL:     srv.URL() + "/",
		OutDir:  outDir,
		Browser: BrowserOptions{BrowserPath: browserPath, Headless: true},
		Timeout: 2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Capture(%s): %v", fixtureName, err)
	}
	for _, w := range result.Warnings {
		t.Logf("предупреждение захвата %s: %s", fixtureName, w)
	}
	return result, outDir
}

// TestIntegrationSpaCssom — интеграционный прогон Шага 07 на фикстуре spa_cssom:
// JS-рендер DOM, динамические правила CSSOM (adopted + insertRule), скриншоты
// 1440x900 и 390x844, отсутствие запрещённых артефактов.
func TestIntegrationSpaCssom(t *testing.T) {
	bin := requireBrowser(t)
	result, outDir := captureFixture(t, "spa_cssom", bin)

	html, err := os.ReadFile(filepath.Join(outDir, "donor", "page.html"))
	if err != nil {
		t.Fatalf("page.html: %v", err)
	}
	for _, marker := range []string{"course-card--hit", "Хит", "Мария Соколова"} {
		if !strings.Contains(string(html), marker) {
			t.Errorf("page.html: не найден JS-рендер %q", marker)
		}
	}

	css, err := os.ReadFile(filepath.Join(outDir, "donor", "cssom_extracted.css"))
	if err != nil {
		t.Fatalf("cssom_extracted.css: %v", err)
	}
	// Правило из constructable stylesheet (adoptedStyleSheets) и правило
	// insertRule в document.styleSheets[0] — оба отсутствуют в исходном HTML.
	for _, marker := range []string{".course-card--hit", "letter-spacing", "Таблица: adopted"} {
		if !strings.Contains(string(css), marker) {
			t.Errorf("cssom_extracted.css: не найдено динамическое правило/источник %q", marker)
		}
	}
	var adoptedFound bool
	for _, sheet := range result.Sheets {
		if sheet.Source == "adopted" && len(sheet.Rules) > 0 {
			adoptedFound = true
		}
	}
	if !adoptedFound {
		t.Error("результат: не найдена adopted-таблица стилей с правилами")
	}

	checkPNG(t, filepath.Join(outDir, "donor", "screenshot_desktop.png"), 1440)
	checkPNG(t, filepath.Join(outDir, "donor", "screenshot_mobile.png"), 390)
	assertNoForbiddenArtifacts(t, outDir)
}

// TestIntegrationApiHydrated — интеграционный прогон Шага 07 на фикстуре
// api_hydrated: закрытый API /api/courses с кастомным заголовком перехвачен
// и сохранён в donor/api/, гидратированный DOM в page.html, скриншоты сняты.
func TestIntegrationApiHydrated(t *testing.T) {
	bin := requireBrowser(t)
	result, outDir := captureFixture(t, "api_hydrated", bin)

	html, err := os.ReadFile(filepath.Join(outDir, "donor", "page.html"))
	if err != nil {
		t.Fatalf("page.html: %v", err)
	}
	if !strings.Contains(string(html), "Математика: подготовка к ОГЭ") {
		t.Error("page.html: JS-гидратация каркаса из API не отразилась")
	}

	found := false
	for _, resp := range result.APIResponses {
		if strings.Contains(resp.URL, "/api/courses") && resp.Status == 200 {
			found = true
			if !strings.Contains(resp.Body, "Математика: подготовка к ОГЭ") {
				t.Errorf("API-ответ /api/courses: тело без курсов: %.120s", resp.Body)
			}
		}
	}
	if !found {
		t.Errorf("перехваченные API-ответы: %d, /api/courses не найден", len(result.APIResponses))
	}
	// DTO сохранены в donor/api/.
	entries, err := os.ReadDir(filepath.Join(outDir, "donor", "api"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("каталог donor/api: %v, записей %d", err, len(entries))
	}

	checkPNG(t, filepath.Join(outDir, "donor", "screenshot_desktop.png"), 1440)
	checkPNG(t, filepath.Join(outDir, "donor", "screenshot_mobile.png"), 390)
	assertNoForbiddenArtifacts(t, outDir)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
