// Package e2e — сквозные автотесты SiteForge Go (Шаг 12, Ворота Вехи №1).
//
// Пайплайн One-Page First одной страницы:
// Capture (donor/) → локализация ассетов (Localizer → working/assets/* +
// assets.json) → санитизация + sf-runtime.js рядом с working/index.html →
// индексация (классы sf-blk-XXX + dom_map.json) → аудит фактов (facts.json).
// dom_map.json и facts.json записываются атомарно через storage.Mutate
// (закрытие хвоста Шагов 10–11: единственная точка записи — Mutate).
//
// Приёмка Вехи №1 (steps/12_milestone1_e2e_test.md): артефакты пайплайна,
// реестры хранилища и отдача working/ через PreviewServer в headless-браузере:
// 0 внешних сетевых запросов, 0 ответов 404, computed-стиль правки
// custom_overrides.css для блока sf-blk-001.
//
// Zero-Mock: настоящие storage.Manager, серверы фикстур и go-rod.
package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"

	"siteforge"
	"siteforge/internal/fixtures"
	"siteforge/internal/indexer"
	"siteforge/internal/launcher"
	"siteforge/internal/scraper"
	"siteforge/internal/server"
	"siteforge/internal/storage"
)

// overrideValue — значение letter-spacing тестовой стилизации Шага 12;
// computed-стиль блока sf-blk-001 обязан принять его после правки.
const overrideValue = "3px"

// overrideLinkTag — подключение custom_overrides.css в working/index.html.
const overrideLinkTag = `<link rel="stylesheet" href="assets/css/custom_overrides.css">`

// overrideCSS — тестовая стилизация блока sf-blk-001 (требование 3 Шага 12).
const overrideCSS = `/* Шаг 12 (Ворота Вехи №1): тестовая стилизация блока sf-blk-001. */
.sf-blk-001 {
  letter-spacing: ` + overrideValue + `;
}
`

var (
	reBlockID     = regexp.MustCompile(`^sf-blk-\d{3}$`)
	reFactID      = regexp.MustCompile(`^sf-fact-\d{3}$`)
	reHTMLComment = regexp.MustCompile(`(?s)<!--.*?-->`)
)

// requireBrowser возвращает путь к браузеру (config → $SITEFORGE_BROWSER →
// кандидаты PATH); при отсутствии браузерный прогон пропускается (Шаг 07).
func requireBrowser(t *testing.T) string {
	t.Helper()
	path, err := launcher.FindBrowser("")
	if err != nil {
		t.Skipf("браузерный прогон пропущен: %v; установите $%s или один из кандидатов: %s",
			err, launcher.EnvBrowser, strings.Join(launcher.BrowserCandidates, ", "))
	}
	return path
}

// pipeline — артефакты сквозного пайплайна One-Page First одного проекта.
type pipeline struct {
	fixture    string
	srv        *fixtures.Server
	mgr        *storage.Manager
	projectID  string
	capture    *scraper.CaptureResult
	localize   *scraper.LocalizeResult
	domMap     *indexer.DOMMap
	facts      *storage.FactRegistry
	projDir    string
	previewURL string
}

// runOnePage выполняет полный пайплайн одной страницы для фикстуры:
// захват донора → локализация → санитизация → индексация → аудит фактов →
// сборка working/ (index.html + sf-runtime.js + custom_overrides.css +
// dom_map.json + facts.json одной мутацией storage.Mutate) → PreviewServer.
func runOnePage(t *testing.T, fixtureName, browserPath string) *pipeline {
	t.Helper()
	srv := fixtures.Start(t, fixtureName)
	projectID := "e2e-" + fixtureName
	mgr := storage.NewManagerAt(t.TempDir())
	if _, err := mgr.Init(projectID, "E2E "+fixtureName, srv.URL()+"/"); err != nil {
		t.Fatalf("Init проекта %q: %v", projectID, err)
	}
	projDir := mgr.ProjectDir(projectID)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	// 1. Захват донора (Шаг 07): browser → donor/page.html + cssom_extracted.css.
	capture, err := scraper.Capture(ctx, scraper.CaptureOptions{
		URL:     srv.URL() + "/",
		OutDir:  projDir,
		Browser: scraper.BrowserOptions{BrowserPath: browserPath, Headless: true},
		Timeout: 2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Capture(%s): %v", fixtureName, err)
	}
	for _, w := range capture.Warnings {
		t.Logf("предупреждение захвата %s: %s", fixtureName, w)
	}

	pageHTML, err := os.ReadFile(filepath.Join(projDir, storage.DirDonor, "page.html"))
	if err != nil {
		t.Fatalf("чтение donor/page.html: %v", err)
	}

	// 2. Локализация ассетов (Шаг 08): working/assets/* + assets.json (Mutate).
	localizer, err := scraper.NewLocalizer(srv.Client(), mgr, projectID)
	if err != nil {
		t.Fatalf("NewLocalizer: %v", err)
	}
	loc, err := localizer.Localize(ctx, scraper.LocalizeOptions{HTML: pageHTML, PageURL: srv.URL() + "/"})
	if err != nil {
		t.Fatalf("Localize(%s): %v", fixtureName, err)
	}

	// 3. Санитизация (Шаг 09): удаление JS донора + тег sf-runtime.js.
	sanitized, err := scraper.SanitizeHTML(loc.HTML)
	if err != nil {
		t.Fatalf("SanitizeHTML(%s): %v", fixtureName, err)
	}

	// 4. Индексация (Шаг 10): классы sf-blk-XXX + карта блоков.
	indexed, domMap, err := indexer.Index(sanitized)
	if err != nil {
		t.Fatalf("Index(%s): %v", fixtureName, err)
	}

	// 5. Аудит фактов (Шаг 11): реестр facts.json.
	facts, err := indexer.Audit(indexed)
	if err != nil {
		t.Fatalf("Audit(%s): %v", fixtureName, err)
	}

	// Тестовая стилизация sf-blk-001 (требование 3): связь
	// custom_overrides.css вставляется в <head> рабочей копии.
	finalHTML := strings.Replace(string(indexed), "</head>", overrideLinkTag+"\n</head>", 1)
	if !strings.Contains(finalHTML, overrideLinkTag) {
		t.Fatalf("%s: в HTML нет </head> для подключения custom_overrides.css", fixtureName)
	}

	// sf-runtime.js из встроенного фронтенда — рядом с working/index.html.
	runtimeJS, err := fs.ReadFile(siteforge.WebFS, "web/assets/"+scraper.SFRuntimeSrc)
	if err != nil {
		t.Fatalf("чтение sf-runtime.js из WebFS: %v", err)
	}

	// 6. Сборка working/ ОДНОЙ атомарной мутацией (хвост Шагов 10–11:
	// dom_map.json и facts.json — через storage.Mutate, WAL + снимки).
	if err := mgr.Mutate(projectID, "build_working", func(tx *storage.Tx) error {
		if err := tx.WriteFile(filepath.Join(storage.DirWorking, "index.html"), []byte(finalHTML), 0o644); err != nil {
			return err
		}
		if err := tx.WriteFile(filepath.Join(storage.DirWorking, scraper.SFRuntimeSrc), runtimeJS, 0o644); err != nil {
			return err
		}
		if err := tx.WriteFile(filepath.Join(storage.DirWorking, "assets", "css", "custom_overrides.css"), []byte(overrideCSS), 0o644); err != nil {
			return err
		}
		if err := tx.WriteJSON("dom_map.json", domMap); err != nil {
			return err
		}
		return tx.WriteJSON(storage.FileFactRegistry, facts)
	}); err != nil {
		t.Fatalf("Mutate(build_working, %s): %v", fixtureName, err)
	}

	// 7. PreviewServer: отдача working/ (CSP frame-ancestors).
	preview, err := server.NewPreviewServer("127.0.0.1:0", filepath.Join(projDir, storage.DirWorking), "http://127.0.0.1:8787")
	if err != nil {
		t.Fatalf("NewPreviewServer(%s): %v", fixtureName, err)
	}
	if err := preview.Start(); err != nil {
		t.Fatalf("Start preview(%s): %v", fixtureName, err)
	}
	t.Cleanup(func() {
		ctxShutdown, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelShutdown()
		if err := preview.Shutdown(ctxShutdown); err != nil {
			t.Errorf("Shutdown preview(%s): %v", fixtureName, err)
		}
	})

	return &pipeline{
		fixture:    fixtureName,
		srv:        srv,
		mgr:        mgr,
		projectID:  projectID,
		capture:    capture,
		localize:   loc,
		domMap:     domMap,
		facts:      facts,
		projDir:    projDir,
		previewURL: "http://" + preview.Addr() + "/",
	}
}

// TestMilestone1OnePageFirst — Ворота Вехи №1: сквозной пайплайн одной
// страницы на фикстурах static_school и lazy_media с проверкой всех
// артефактов и браузерной приёмки (0 внешних запросов, 0 ответов 404,
// computed-стиль custom_overrides.css).
func TestMilestone1OnePageFirst(t *testing.T) {
	bin := requireBrowser(t)
	for _, fixtureName := range []string{"static_school", "lazy_media"} {
		t.Run(fixtureName, func(t *testing.T) {
			p := runOnePage(t, fixtureName, bin)
			t.Run("capture_artifacts", func(t *testing.T) { checkCaptureArtifacts(t, p) })
			t.Run("working_artifacts", func(t *testing.T) { checkWorkingArtifacts(t, p) })
			t.Run("asset_registry", func(t *testing.T) { checkAssetRegistry(t, p) })
			t.Run("dom_map", func(t *testing.T) { checkDOMMap(t, p) })
			t.Run("facts_registry", func(t *testing.T) { checkFactsRegistry(t, p) })
			t.Run("storage_wal", func(t *testing.T) { checkStorageWAL(t, p) })
			t.Run("preview_http", func(t *testing.T) { checkPreviewHTTP(t, p) })
			t.Run("browser_no_external_requests", func(t *testing.T) { checkPreviewInBrowser(t, p, bin) })
		})
	}
}

// checkCaptureArtifacts — донор-артефакты захвата (Шаг 07) на диске проекта.
func checkCaptureArtifacts(t *testing.T, p *pipeline) {
	t.Helper()
	donor := filepath.Join(p.projDir, storage.DirDonor)
	for _, name := range []string{"page.html", "cssom_extracted.css", "screenshot_desktop.png", "screenshot_mobile.png"} {
		info, err := os.Stat(filepath.Join(donor, name))
		if err != nil || info.Size() == 0 {
			t.Errorf("donor/%s: отсутствует или пуст (%v)", name, err)
		}
	}
	if !slices.Contains(p.capture.WrittenPaths, filepath.Join("donor", "page.html")) {
		t.Errorf("donor/page.html не в WrittenPaths захвата: %v", p.capture.WrittenPaths)
	}
	cssom, err := os.ReadFile(filepath.Join(donor, "cssom_extracted.css"))
	if err == nil && !strings.Contains(string(cssom), "Таблица:") {
		t.Errorf("cssom_extracted.css: нет выгрузки таблиц стилей")
	}
}

// checkWorkingArtifacts — рабочая копия: index.html с классами sf-blk,
// рантайм и тестовая стилизация; отсутствие внешнего контента в разметке.
func checkWorkingArtifacts(t *testing.T, p *pipeline) {
	t.Helper()
	working := filepath.Join(p.projDir, storage.DirWorking)

	indexHTML, err := os.ReadFile(filepath.Join(working, "index.html"))
	if err != nil {
		t.Fatalf("working/index.html: %v", err)
	}
	page := string(indexHTML)
	for _, marker := range []string{"sf-blk-001", `src="` + scraper.SFRuntimeSrc + `"`, overrideLinkTag} {
		if !strings.Contains(page, marker) {
			t.Errorf("working/index.html: не найден %q", marker)
		}
	}
	// Единственный скрипт — локальный sf-runtime.js; CSP-meta и <base> донора
	// удалены локализатором (Шаг 08); внешних src нет. Проверка ведётся по
	// разметке без HTML-комментариев: фикстуры содержат комментарий, упоминающий
	// <base>/CSP-meta, и он не является security-артефактом.
	pageCode := reHTMLComment.ReplaceAllString(page, "")
	if n := strings.Count(pageCode, "<script"); n != 1 {
		t.Errorf("working/index.html: тегов <script %d, ожидался 1 (sf-runtime.js)", n)
	}
	for _, banned := range []string{"<base", "http-equiv", `src="http`, `srcset="http`} {
		if idx := strings.Index(pageCode, banned); idx >= 0 {
			lo := idx - 80
			if lo < 0 {
				lo = 0
			}
			hi := idx + len(banned) + 80
			if hi > len(pageCode) {
				hi = len(pageCode)
			}
			t.Errorf("working/index.html: содержит запрещённый фрагмент %q; контекст: %q", banned, pageCode[lo:hi])
		}
	}

	runtimeOnDisk, err := os.ReadFile(filepath.Join(working, scraper.SFRuntimeSrc))
	if err != nil {
		t.Fatalf("working/%s: %v", scraper.SFRuntimeSrc, err)
	}
	runtimeEmbedded, err := fs.ReadFile(siteforge.WebFS, "web/assets/"+scraper.SFRuntimeSrc)
	if err != nil {
		t.Fatalf("WebFS sf-runtime.js: %v", err)
	}
	if string(runtimeOnDisk) != string(runtimeEmbedded) {
		t.Errorf("working/%s: копия не совпадает с web/assets/%s", scraper.SFRuntimeSrc, scraper.SFRuntimeSrc)
	}

	overrides, err := os.ReadFile(filepath.Join(working, "assets", "css", "custom_overrides.css"))
	if err != nil {
		t.Fatalf("working/assets/css/custom_overrides.css: %v", err)
	}
	if !strings.Contains(string(overrides), ".sf-blk-001") || !strings.Contains(string(overrides), overrideValue) {
		t.Errorf("custom_overrides.css: нет правила .sf-blk-001 с letter-spacing %s", overrideValue)
	}

	// Локализация без сбоев и заглушек (иначе в превью будут 404/внешние запросы).
	if len(p.localize.Failures) != 0 {
		t.Errorf("ошибки локализации: %+v", p.localize.Failures)
	}
	if len(p.localize.Stubs) != 0 {
		t.Errorf("неожиданные заглушки ресурсов: %v", p.localize.Stubs)
	}
}

// wantAssets — ожидаемые локализованные ресурсы фикстур (пути в проекте).
var wantAssets = map[string]struct {
	exact    bool
	paths    []string
	minCount int
}{
	"static_school": {exact: true, paths: []string{
		"working/assets/style.css",
		"working/assets/logo.svg",
		"working/assets/images/hero-bg.svg",
		"working/assets/images/math-320.svg",
		"working/assets/images/math-640.svg",
		"working/assets/images/code-320.svg",
		"working/assets/images/english-320.svg",
	}},
	"lazy_media": {paths: []string{
		"working/assets/styles/main.css",
		"working/assets/styles/extra.css",
		"working/assets/fonts/font.woff2",
		"working/assets/sprite.svg",
		"working/assets/logo.svg",
		"working/assets/images/hero.webp",
		"working/assets/images/pattern.svg",
	}, minCount: 12},
}

// checkAssetRegistry — assets.json: состав, происхождение, файлы на диске.
func checkAssetRegistry(t *testing.T, p *pipeline) {
	t.Helper()
	reg := readJSON[storage.AssetRegistry](t, filepath.Join(p.projDir, storage.FileAssetRegistry))
	want := wantAssets[p.fixture]

	byPath := make(map[string]storage.Asset, len(reg.Assets))
	for _, a := range reg.Assets {
		byPath[a.Path] = a
	}

	got := make([]string, 0, len(reg.Assets))
	for path := range byPath {
		got = append(got, path)
	}
	slices.Sort(got)

	if want.exact {
		expected := slices.Clone(want.paths)
		slices.Sort(expected)
		if !slices.Equal(got, expected) {
			t.Errorf("assets.json: набор ресурсов %v, ожидалось %v", got, expected)
		}
	} else {
		if len(reg.Assets) < want.minCount {
			t.Errorf("assets.json: ресурсов %d, ожидалось не менее %d", len(reg.Assets), want.minCount)
		}
		for _, path := range want.paths {
			if _, ok := byPath[path]; !ok {
				t.Errorf("assets.json: отсутствует ожидаемый ресурс %s", path)
			}
		}
	}

	for _, a := range reg.Assets {
		if a.Origin != storage.OriginDonorUnverified {
			t.Errorf("ресурс %s: origin %q, ожидался %q", a.Path, a.Origin, storage.OriginDonorUnverified)
		}
		if a.SHA256 == "" {
			t.Errorf("ресурс %s: пуст SHA256", a.Path)
		}
		info, err := os.Stat(filepath.Join(p.projDir, a.Path))
		if err != nil || info.Size() == 0 {
			t.Errorf("ресурс %s: файл отсутствует или пуст (%v)", a.Path, err)
		}
	}
}

// checkDOMMap — dom_map.json: карта блоков sf-blk-XXX (хвост Шага 10).
func checkDOMMap(t *testing.T, p *pipeline) {
	t.Helper()
	domMap := readJSON[indexer.DOMMap](t, filepath.Join(p.projDir, "dom_map.json"))

	if len(domMap.Blocks) == 0 {
		t.Fatal("dom_map.json: пуста карта блоков")
	}
	if domMap.Blocks[0].ID != "sf-blk-001" {
		t.Errorf("первый блок %q, ожидался sf-blk-001", domMap.Blocks[0].ID)
	}

	seen := map[string]bool{}
	for _, b := range domMap.Blocks {
		if !reBlockID.MatchString(b.ID) {
			t.Errorf("блок %q: некорректный ID", b.ID)
		}
		if seen[b.ID] {
			t.Errorf("блок %q: дубликат ID", b.ID)
		}
		seen[b.ID] = true
		if b.Path == "" || b.Tag == "" {
			t.Errorf("блок %s: пустые Path/Tag", b.ID)
		}
	}

	// Детерминизм первого блока: static_school — <header> (section),
	// lazy_media — inline-спрайт <svg> (image): первый элементный узел <body>.
	wantFirst := map[string][2]string{
		"static_school": {"header", string(indexer.TypeSection)},
		"lazy_media":    {"svg", string(indexer.TypeImage)},
	}[p.fixture]
	if domMap.Blocks[0].Tag != wantFirst[0] || string(domMap.Blocks[0].Type) != wantFirst[1] {
		t.Errorf("первый блок: тег %q тип %q, ожидалось %q/%q",
			domMap.Blocks[0].Tag, domMap.Blocks[0].Type, wantFirst[0], wantFirst[1])
	}
}

// checkFactsRegistry — facts.json: реестр фактов (хвост Шага 11).
func checkFactsRegistry(t *testing.T, p *pipeline) {
	t.Helper()
	reg := readJSON[storage.FactRegistry](t, filepath.Join(p.projDir, storage.FileFactRegistry))

	// static_school: точное число фактов зафиксировано приёмкой Шага 11.
	const staticSchoolFacts = 14
	minFacts := 6
	if p.fixture == "static_school" {
		minFacts = staticSchoolFacts
	}
	if len(reg.Facts) < minFacts {
		t.Errorf("facts.json: фактов %d, ожидалось не менее %d", len(reg.Facts), minFacts)
	}

	blockIDs := map[string]bool{}
	for _, b := range p.domMap.Blocks {
		blockIDs[b.ID] = true
	}
	seen := map[string]bool{}
	kinds := map[string]bool{}
	for _, f := range reg.Facts {
		if !reFactID.MatchString(f.ID) {
			t.Errorf("факт %q: некорректный ID", f.ID)
		}
		if seen[f.ID] {
			t.Errorf("факт %q: дубликат ID", f.ID)
		}
		seen[f.ID] = true
		if f.Verified {
			t.Errorf("факт %s: verified=true, все записи должны быть unverified", f.ID)
		}
		if !blockIDs[f.BlockID] {
			t.Errorf("факт %s: блок %q отсутствует в dom_map.json", f.ID, f.BlockID)
		}
		kinds[f.Kind] = true
	}

	// Обязательные категории для обеих фикстур (лицензия/ИНН/ОГРН/форма/ссылки).
	for _, kind := range []string{storage.FactKindLicense, storage.FactKindINN, storage.FactKindOGRN, storage.FactKindForm, storage.FactKindLink} {
		if !kinds[kind] {
			t.Errorf("facts.json: нет фактов категории %q", kind)
		}
	}
	if p.fixture == "static_school" && len(reg.Facts) != staticSchoolFacts {
		t.Errorf("facts.json: фактов %d, ожидалось %d (приёмка Шага 11)", len(reg.Facts), staticSchoolFacts)
	}
}

// checkStorageWAL — dom_map.json/facts.json записаны через storage.Mutate:
// журнал операций, ревизии и снимки до мутаций на месте.
func checkStorageWAL(t *testing.T, p *pipeline) {
	t.Helper()
	meta, err := p.mgr.ReadMeta(p.projectID)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	// rev 1 — Init, rev 2 — localize_assets, rev 3 — build_working.
	if meta.Rev != 3 {
		t.Errorf("ревизия проекта %d, ожидалось 3 (Init + localize_assets + build_working)", meta.Rev)
	}

	wal, err := p.mgr.ReadWAL(p.projectID)
	if err != nil {
		t.Fatalf("ReadWAL: %v", err)
	}
	if len(wal) < 2 {
		t.Fatalf("wal.jsonl: записей %d, ожидалось не менее 2 (локализация + сборка working/)", len(wal))
	}
	for _, e := range wal {
		if e.Op != storage.WALopMutate {
			t.Errorf("запись WAL: op %q, ожидался %q", e.Op, storage.WALopMutate)
		}
	}
	if wal[len(wal)-1].Rev != meta.Rev {
		t.Errorf("последняя ревизия WAL %d не совпадает с project.json (%d)", wal[len(wal)-1].Rev, meta.Rev)
	}
	// Снимки состояний до каждой мутации (основа Undo/Redo).
	for _, rev := range []int{1, 2} {
		dir := filepath.Join(p.projDir, storage.DirSnapshots, fmt.Sprintf("rev_%d", rev))
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Errorf("снимок rev_%d отсутствует (%v)", rev, err)
		}
	}
}

// checkPreviewHTTP — отдача working/ через PreviewServer: статика, CSP.
func checkPreviewHTTP(t *testing.T, p *pipeline) {
	t.Helper()
	client := p.srv.Client()
	for _, rel := range []string{"", scraper.SFRuntimeSrc, "assets/css/custom_overrides.css"} {
		resp, err := client.Get(p.previewURL + rel)
		if err != nil {
			t.Errorf("GET %s: %v", p.previewURL+rel, err)
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("GET %s: код %d, ожидался 200", p.previewURL+rel, resp.StatusCode)
		}
		if rel == "" {
			if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors") {
				t.Errorf("превью: CSP без frame-ancestors: %q", csp)
			}
		}
	}
}

// checkPreviewInBrowser — требование 4 Шага 12: headless-браузер открывает
// копию из working/; сетевые события перехватываются через CDP:
// 0 внешних запросов (все ресурсы — превью-сервер), 0 ответов 404,
// computed-стиль sf-blk-001 принимает правку custom_overrides.css.
func checkPreviewInBrowser(t *testing.T, p *pipeline, browserPath string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	session, err := scraper.NewSession(ctx, scraper.BrowserOptions{BrowserPath: browserPath, Headless: true})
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
	var reqURLs []string
	var statuses []int
	// EachEvent возвращает блокирующую wait-функцию: события доставляются
	// колбэкам только пока она выполняется. Запускаем диспетчер в горутине до
	// навигации; он завершится отменой ctx (defer cancel) в конце проверки.
	stop := page.EachEvent(
		func(e *proto.NetworkRequestWillBeSent) {
			mu.Lock()
			reqURLs = append(reqURLs, e.Request.URL)
			mu.Unlock()
		},
		func(e *proto.NetworkResponseReceived) {
			mu.Lock()
			statuses = append(statuses, e.Response.Status)
			mu.Unlock()
		},
	)
	go stop()

	if err := page.Navigate(p.previewURL); err != nil {
		t.Fatalf("навигация на %s: %v", p.previewURL, err)
	}
	if err := page.WaitLoad(); err != nil {
		t.Fatalf("ожидание загрузки страницы: %v", err)
	}

	// Ожидание тишины сети: каждый новый запрос сбрасывает таймер простоя;
	// общий предел защищает от висящих запросов (внешний хост без маршрута).
	// Опрос ведётся по счётчику перехваченных запросов, а не через rod
	// WaitRequestIdle: его wait-функция блокирует вызывающий горутину до отмены.
	const quietFor = 1500 * time.Millisecond
	deadline := time.Now().Add(30 * time.Second)
	lastCount, lastChange := -1, time.Now()
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(reqURLs)
		mu.Unlock()
		if n != lastCount {
			lastCount, lastChange = n, time.Now()
		} else if time.Since(lastChange) >= quietFor {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Пауза на поздние ответы (deferred-скрипты, lazy-изображения).
	time.Sleep(300 * time.Millisecond)

	previewHost := ""
	if u, err := url.Parse(p.previewURL); err == nil {
		previewHost = u.Host
	}

	mu.Lock()
	requests := len(reqURLs)
	for _, raw := range reqURLs {
		u, err := url.Parse(raw)
		if err != nil || u.Host != previewHost {
			t.Errorf("внешний сетевой запрос: %s", raw)
		}
	}
	notFound := 0
	for _, status := range statuses {
		switch {
		case status == 404:
			notFound++
			t.Errorf("ответ 404 при загрузке %s", p.previewURL)
		case status >= 400:
			t.Errorf("ответ с ошибкой: статус %d", status)
		}
	}
	mu.Unlock()

	if requests < 2 {
		t.Errorf("сетевых запросов %d, ожидалось не менее 2 (документ + ресурсы)", requests)
	}
	if notFound > 0 {
		t.Errorf("ответов 404: %d, ожидался 0", notFound)
	}

	// Computed-стиль блока sf-blk-001: правка custom_overrides.css применена.
	// Eval выполняется в горутине с собственным таймаутом: если рендерер не
	// отвечает, тест не зависает насмерть (диагностика вместо зависания на ctx).
	type evalResult struct {
		val string
		err error
	}
	resCh := make(chan evalResult, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				resCh <- evalResult{err: fmt.Errorf("eval panic: %v", r)}
			}
		}()
		obj, err := page.Eval(`() => {
			const el = document.querySelector('.sf-blk-001');
			return el ? getComputedStyle(el).letterSpacing : 'NO_BLOCK';
		}`)
		if err != nil {
			resCh <- evalResult{err: err}
			return
		}
		resCh <- evalResult{val: obj.Value.Str()}
	}()
	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("вычисление computed-стиля: %v", res.err)
		}
		if res.val != overrideValue {
			t.Errorf("computed letter-spacing блока .sf-blk-001: %q, ожидалось %q", res.val, overrideValue)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("computed-стиль: рендерер не ответил за 20с (страница зависла?)")
	}
}

// readJSON читает и разбирает JSON-файл с диска (тестовая ошибка — фатальная).
func readJSON[T any](t *testing.T, path string) T {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("чтение %s: %v", path, err)
	}
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatalf("разбор %s: %v", path, err)
	}
	return v
}
