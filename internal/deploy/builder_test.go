package deploy

// builder_test.go — Zero-Mock unit-тесты сборщика и экспортера (Шаг 27):
// реальные файлы реального хранилища, без заглушек (паритет gate_test.go).

import (
	"archive/zip"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func buildClean(t *testing.T, domain string, allowDraft bool) BuildResult {
	t.Helper()
	res, err := BuildProduction(writeProject(t, cleanFiles()), BuildOptions{Domain: domain, AllowDraft: allowDraft})
	if err != nil {
		t.Fatalf("ошибка сборки: %v", err)
	}
	return res
}

// (a) продакшн-сборка при блокерах Gate без AllowDraft блокируется;
// с флагом черновика проходит и помечается DRAFT_DO_NOT_PUBLISH.
func TestBuildProduction_DraftFlag(t *testing.T) {
	files := cleanFiles()
	files["working/index.html"] = strings.Replace(cleanIndexHTML, "</main>",
		`<a href="https://vk.com/romashka">ВК</a></main>`, 1)
	proj := writeProject(t, files)

	_, err := BuildProduction(proj, BuildOptions{Domain: "school.example.ru"})
	if err == nil || !strings.Contains(err.Error(), "Gate заблокирован") {
		t.Fatalf("ожидали ошибку «Gate заблокирован», получили: %v", err)
	}
	// 32b: структурированный отчёт вместо склеенной строки всех причин.
	var blocked *GateBlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("ошибка не GateBlockedError: %T", err)
	}
	if len(blocked.Report.Blockers) == 0 {
		t.Errorf("отчёт без блокеров: %+v", blocked.Report)
	}
	if len(blocked.Error()) > 100 {
		t.Errorf("длина ошибки %d > 100 (склеенная строка?): %q", len(blocked.Error()), blocked.Error())
	}

	res, err := BuildProduction(proj, BuildOptions{Domain: "school.example.ru", AllowDraft: true})
	if err != nil {
		t.Fatalf("черновик: ошибка: %v", err)
	}
	if !res.Draft {
		t.Fatal("черновик: Draft=false")
	}
	if _, err := os.Stat(filepath.Join(res.OutDir, DraftMarker)); err != nil {
		t.Fatalf("нет пометки %s: %v", DraftMarker, err)
	}
	idx, err := os.ReadFile(filepath.Join(res.OutDir, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(idx), "<!-- "+DraftMarker+" -->") {
		t.Error("в HTML нет комментария-пометки черновика")
	}
	robots, err := os.ReadFile(filepath.Join(res.OutDir, "robots.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(robots), "Disallow: /") {
		t.Error("черновик: robots.txt не запрещает индексацию")
	}
	// 32b: ZIP-экспорт подключён к сборке (Шаг 27): архив существует и содержит сборку.
	if res.ZipPath == "" {
		t.Fatal("ZipPath пуст")
	}
	zr, zErr := zip.OpenReader(res.ZipPath)
	if zErr != nil {
		t.Fatalf("zip.OpenReader(%s): %v", res.ZipPath, zErr)
	}
	defer zr.Close()
	found := false
	for _, f := range zr.File {
		if f.Name == "index.html" {
			found = true
		}
	}
	if !found {
		t.Error("в ZIP-архиве нет index.html")
	}
}

// (b) продакшн-сборка чистого проекта: оверрайды и sf-blk целы, форм-контракт цел.
func TestBuildProduction_PreservesOverridesAndBlocks(t *testing.T) {
	files := cleanFiles()
	files["working/css/custom_overrides.css"] = ".sf-blk-001{color:#080}\n"
	files["working/index.html"] = strings.Replace(cleanIndexHTML, "</head>",
		`<link rel="stylesheet" href="css/custom_overrides.css"></head>`, 1)
	res, err := BuildProduction(writeProject(t, files), BuildOptions{Domain: "school.example.ru"})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	if res.Draft {
		t.Fatal("чистый проект: Draft=true")
	}
	if _, err := os.Stat(filepath.Join(res.OutDir, "css", "custom_overrides.css")); err != nil {
		t.Fatalf("custom_overrides.css не сохранён: %v", err)
	}
	idx, err := os.ReadFile(filepath.Join(res.OutDir, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(idx)
	if !strings.Contains(s, "sf-blk-001") {
		t.Error("класс sf-blk-001 потерялся")
	}
	if !strings.Contains(s, `action="/api/forms/submit"`) {
		t.Error("form action /api/forms/submit изменён")
	}
	if !strings.Contains(s, "custom_overrides.css") {
		t.Error("ссылка на custom_overrides.css потеряна")
	}
}

// (c) инспекторские атрибуты и скрипты удалены, легитимные скрипты целы.
func TestBuildProduction_RemovesInspector(t *testing.T) {
	files := cleanFiles()
	// Gate проверяет существование ссылок — создаём реальные файлы (Zero-Mock).
	files["working/js/app.js"] = "// app"
	files["working/js/debug-panel.js"] = "// debug"
	files["working/__sf-injector.js"] = "// injector"
	files["working/index.html"] = strings.Replace(cleanIndexHTML, "</main>",
		`<div data-sf-nonce="abc123" data-sf-parent-origin="http://x"></div>
		 <script src="/__sf-injector.js" data-sf-nonce="abc123"></script>
		 <script src="js/debug-panel.js"></script>
		 <script>debugger; console.log("test");</script>
		 <script src="js/app.js"></script></main>`, 1)
	res, err := BuildProduction(writeProject(t, files), BuildOptions{Domain: "school.example.ru"})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	idx, err := os.ReadFile(filepath.Join(res.OutDir, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(idx)
	for _, want := range []string{"__sf-injector", "debug-panel", "debugger", `data-sf-nonce`, "data-sf-parent-origin"} {
		if strings.Contains(s, want) {
			t.Errorf("инспекторщина не удалена: %q", want)
		}
	}
	if !strings.Contains(s, `src="js/app.js"`) {
		t.Error("легитимный js/app.js удалён")
	}
}

// (d) sitemap.xml валиден, robots.txt с доменом; недопустимый домен — ошибка.
func TestBuildProduction_SitemapRobots(t *testing.T) {
	files := cleanFiles()
	files["working/about.html"] = strings.Replace(cleanAboutHTML, "</main>", `<p>о</p></main>`, 1)
	res, err := BuildProduction(writeProject(t, files), BuildOptions{Domain: "https://School.Example.ru/"})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	sm, err := os.ReadFile(filepath.Join(res.OutDir, "sitemap.xml"))
	if err != nil {
		t.Fatal(err)
	}
	var us struct {
		XMLName xml.Name `xml:"urlset"`
		URLs    []struct {
			Loc string `xml:"loc"`
		} `xml:"url"`
	}
	if err := xml.Unmarshal(sm, &us); err != nil {
		t.Fatalf("sitemap.xml невалиден: %v", err)
	}
	if len(us.URLs) < 2 {
		t.Fatalf("ожидали ≥2 URL, получено %d", len(us.URLs))
	}
	for _, u := range us.URLs {
		if !strings.HasPrefix(u.Loc, "https://school.example.ru/") {
			t.Errorf("loc не канонический: %q", u.Loc)
		}
	}
	rb, err := os.ReadFile(filepath.Join(res.OutDir, "robots.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rb), "Sitemap: https://school.example.ru/sitemap.xml") || !strings.Contains(string(rb), "Allow: /") {
		t.Errorf("robots.txt некорректен: %s", rb)
	}
	if _, err := BuildProduction(writeProject(t, cleanFiles()), BuildOptions{Domain: "evil.com</loc><x>"}); err == nil {
		t.Error("ожидали ошибку на недопустимом домене (XML-инъекция)")
	}
}

// (e) состав ZIP: сайт + formd + пометка черновика; симлинки и ..-имена исключены.
func TestExportZIP_Contents(t *testing.T) {
	tmp := t.TempDir()
	files := cleanFiles()
	files["working/css/custom_overrides.css"] = ".sf-blk-001{color:#080}\n"
	res, err := BuildProduction(writeProject(t, files), BuildOptions{Domain: "school.example.ru"})
	if err != nil {
		t.Fatalf("ошибка сборки: %v", err)
	}
	fakeBin := filepath.Join(tmp, "siteforge-formd")
	fakeCfg := filepath.Join(tmp, "formd.json")
	os.WriteFile(fakeBin, []byte("bin"), 0o755)
	os.WriteFile(fakeCfg, []byte("{}"), 0o644)
	zipPath := filepath.Join(tmp, "out.zip")
	if err := ExportZIP(res.OutDir, zipPath, ExportOptions{FormdBinary: fakeBin, FormdConfig: fakeCfg}); err != nil {
		t.Fatalf("ошибка экспорта: %v", err)
	}
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
		if strings.Contains(f.Name, "..") {
			t.Errorf("небезопасное имя в архиве: %q", f.Name)
		}
	}
	for _, want := range []string{"index.html", "css/custom_overrides.css", "sitemap.xml", "robots.txt", "formd/siteforge-formd", "formd/formd.json"} {
		if !names[want] {
			t.Errorf("в архиве нет %q (есть: %v)", want, names)
		}
	}
	if names[DraftMarker] {
		t.Error("продакшн-архив содержит пометку черновика")
	}
	// черновик: пометка гарантированно присутствует
	draftRes := buildDraftZipSource(t, tmp)
	dzip := filepath.Join(tmp, "draft.zip")
	if err := ExportZIP(draftRes.OutDir, dzip, ExportOptions{Draft: true}); err != nil {
		t.Fatal(err)
	}
	zr2, err := zip.OpenReader(dzip)
	if err != nil {
		t.Fatal(err)
	}
	defer zr2.Close()
	found := false
	for _, f := range zr2.File {
		if f.Name == DraftMarker {
			found = true
		}
		if f.Name == "evil-link" {
			t.Error("симлинк попал в архив")
		}
	}
	if !found {
		t.Error("черновик-архив без пометки DRAFT_DO_NOT_PUBLISH")
	}
}

func buildDraftZipSource(t *testing.T, tmp string) BuildResult {
	t.Helper()
	files := cleanFiles()
	files["working/index.html"] = strings.Replace(cleanIndexHTML, "</main>",
		`<a href="https://vk.com/x">ВК</a></main>`, 1)
	res, err := BuildProduction(writeProject(t, files), BuildOptions{Domain: "school.example.ru", AllowDraft: true})
	if err != nil {
		t.Fatal(err)
	}
	// симлинк наружу в сборку не попадает (пропуск при копировании)
	os.Symlink("/etc/passwd", filepath.Join(res.OutDir, "evil-link"))
	return res
}
