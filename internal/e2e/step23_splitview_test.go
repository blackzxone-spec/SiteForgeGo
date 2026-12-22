package e2e

// Шаг 23c — приёмка Шага 23b в настоящем браузере (Zero-Mock): вкладка
// Split-View «ДО / ПОСЛЕ» в headless Brave (go-rod + $SITEFORGE_BROWSER):
//  1. таб button.tab[data-tab="splitview"] → #splitview-donor-frame
//     (sandbox="allow-same-origin", БЕЗ allow-scripts) и
//     #splitview-working-frame (sandbox="allow-scripts allow-same-origin")
//     на точном previewOrigin (донор /__sf-donor/, рабочая копия /);
//  2. на каждой из трёх ширин 1440/768/390 — button[data-split-width="W"]
//     синхронно задаёт ширину обоих кадров; затем прогон всех состояний
//     sf-runtime (burger, tabs, modal, reset): SF_TEST_STATE уходит в
//     working-iframe с точным targetOrigin=previewOrigin и nonce, ответ
//     SF_STATE_RESULT проверяется через #splitview-state-result (только
//     textContent) и живой DOM внутри working-iframe (классы sf-open/
//     sf-active, которые выставляет sf-runtime после клика инжектора);
//  3. «Сравнить версии» (#splitview-diff-btn) → POST
//     /api/projects/{p}/visual-diff: проценты по 1440/768/390 и секции
//     в #splitview-diff-results + бейдж #splitview-diff-badge (OK —
//     фикстура даёт намеренное расхождение 40×20 px, < 1% площади);
//  4. 0 ошибок консоли/исключений и 0 ответов >= 400 (/favicon.ico —
//     инфраструктурный, исключён).
//
// Стенд: реальный storage.Manager в t.TempDir() с фикстурой donor/ и
// working/ (подключён sf-runtime.js из embed.FS; бургер
// [data-sf-burger]/[data-sf-menu], табы [data-sf-tab]/[data-sf-tabpanel],
// модалка [data-sf-modal]/[data-sf-modal-open]), реальные APIServer +
// SplitViewAPI + PreviewServer с SetDonorDir (донор-маршрут без инжекции).
// Контрольные скриншоты (1440x900) — в /tmp/siteforge-step23-shots/ (вне git).
//
// Занятой порт 8788 (хардкод-начальный src iframe в web/index.html) —
// браузерный прогон пропускается (политика Шагов 19–22).

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"

	"siteforge"
	"siteforge/internal/ai"
	"siteforge/internal/config"
	"siteforge/internal/jobs"
	"siteforge/internal/scraper"
	"siteforge/internal/server"
	"siteforge/internal/storage"
)

// step23ShotsDir — каталог контрольных скриншотов Шага 23 (вне репозитория).
const step23ShotsDir = "/tmp/siteforge-step23-shots"

// step23FixtureHTML — общая структура фикстуры donor/ и working/: бургер-
// меню, табы и модалка (селекторы sf-runtime.js, контракт Шага 09).
// withMarker добавляет рабочей копии красный маркер 40×20 px — намеренное
// визуальное расхождение для visual-diff (< 1% площади объединения,
// заведомо проходит порог 15%).
func step23FixtureHTML(withMarker bool) string {
	marker := ""
	if withMarker {
		marker = `<div style="width:40px;height:20px;background:#ff0000"></div>` + "\n"
	}
	return `<!doctype html>
<html lang="ru">
<head><meta charset="utf-8"><title>Фикстура Шага 23</title></head>
<body style="font-family:sans-serif;margin:0;padding:16px">
<h1>Превью сайта</h1>
` + marker + `
<button type="button" data-sf-burger aria-controls="sf-menu" aria-expanded="false">Меню</button>
<nav id="sf-menu" data-sf-menu><a href="#t1">Раздел 1</a></nav>
<div>
<button type="button" data-sf-tab="t1" aria-selected="false">Вкладка 1</button>
<button type="button" data-sf-tab="t2" aria-selected="false">Вкладка 2</button>
<div data-sf-tabpanel="t1">Панель 1</div>
<div data-sf-tabpanel="t2">Панель 2</div>
</div>
<button type="button" data-sf-modal-open="sf-modal-1">Открыть модалку</button>
<div id="sf-modal-1" data-sf-modal aria-hidden="true"><p>Содержимое модалки</p></div>
<script src="sf-runtime.js" defer></script>
</body>
</html>
`
}

// seedStep23Project создаёт проект с фикстурой Шага 23: donor/ (оригинал без
// маркера) и working/ (рабочая копия с маркером), обе страницы подключают
// sf-runtime.js из embed.FS (реальный рантайм состояний в working-iframe).
func seedStep23Project(t *testing.T, m *storage.Manager, projectID string) {
	t.Helper()
	if _, err := m.Init(projectID, "Фикстура Шага 23", "https://donor.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	sub, err := fs.Sub(siteforge.WebFS, "web")
	if err != nil {
		t.Fatalf("web/: %v", err)
	}
	runtime, err := fs.ReadFile(sub, "assets/sf-runtime.js")
	if err != nil {
		t.Fatalf("чтение sf-runtime.js из embed.FS: %v", err)
	}
	err = m.Mutate(projectID, "build_working", func(tx *storage.Tx) error {
		files := map[string][]byte{
			filepath.Join(storage.DirDonor, "index.html"):      []byte(step23FixtureHTML(false)),
			filepath.Join(storage.DirDonor, "sf-runtime.js"):   runtime,
			filepath.Join(storage.DirWorking, "index.html"):    []byte(step23FixtureHTML(true)),
			filepath.Join(storage.DirWorking, "sf-runtime.js"): runtime,
		}
		for rel, data := range files {
			if err := tx.WriteFile(rel, data, 0o644); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Mutate(build_working): %v", err)
	}
}

func TestStep23SplitView(t *testing.T) {
	browserPath := requireBrowser(t)

	// --- Стенд: хранилище с фикстурой donor/ и working/ Шага 23.
	m := storage.NewManagerAt(t.TempDir())
	const projectID = "e2e-step23"
	seedStep23Project(t, m, projectID)
	// F5/UX-14 стенд: проект БЕЗ снапшота донора (существует только working/):
	// visual-diff для него отвечает 409 «Донорская копия сайта недоступна»
	// с причиной и действием (splitview_api.go: os.Stat(donor/index.html)).
	const noDonorProject = "e2e-step23-nodonor"
	if _, err := m.Init(noDonorProject, "Фикстура Шага 23 (без донора)", "https://donor.invalid/"); err != nil {
		t.Fatalf("Init(%s): %v", noDonorProject, err)
	}
	if err := m.Mutate(noDonorProject, "build_working", func(tx *storage.Tx) error {
		return tx.WriteFile(filepath.Join(storage.DirWorking, "index.html"), []byte(step23FixtureHTML(true)), 0o644)
	}); err != nil {
		t.Fatalf("Mutate(%s build_working): %v", noDonorProject, err)
	}

	// --- Стенд: UI из embed.FS + heartbeat + SplitViewAPI (GET /splitview,
	// POST /visual-diff); LLM-контур в этой вкладке не задействован.
	sub, err := fs.Sub(siteforge.WebFS, "web")
	if err != nil {
		t.Fatalf("web/: %v", err)
	}
	// LLM-слоты намеренно не настроены (worker BaseURL пуст): NewPool не создаёт
	// клиентов, внешние запросы исключены. WizardAPI нужен только для чтения
	// GET /profile и GET /audit (app.js инициализирует мастер и панель аудита
	// при непустом project), LLM-контур в этой вкладке не задействован.
	cfg := config.Default()
	slot := cfg.Providers[config.DefaultWorkerSlot]
	slot.BaseURL = ""
	cfg.Providers[config.DefaultWorkerSlot] = slot
	slot = cfg.Providers[config.DefaultArchitectSlot]
	slot.BaseURL = ""
	cfg.Providers[config.DefaultArchitectSlot] = slot
	pool, err := ai.NewPool(cfg)
	if err != nil {
		t.Fatalf("ai.NewPool: %v", err)
	}
	runner, err := jobs.NewRunner(filepath.Join(t.TempDir(), "job_state.json"))
	if err != nil {
		t.Fatalf("jobs.NewRunner: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServerFS(sub))
	mux.HandleFunc("GET /heartbeat", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	server.NewJobsAPI(runner).Register(mux)

	// GET /api/projects (F2/UX-01): каркас приложения запрашивает список
	// проектов для селектора; зеркало стенда отдаёт проект стенда
	// (журнал «0 ответов ≥ 400» не нарушается).
	mux.HandleFunc("GET /api/projects", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"projects":[{"id":%q,"name":%q}]}`+"\n", projectID, "Фикстура Шага 23")
	})
	server.NewWizardAPI(m, runner, pool).Register(mux)
	server.NewSplitViewAPI(m).Register(mux)
	server.NewSEOAPI(m).Register(mux)

	// GET /api/preview-config — зеркало cmd/siteforge.registerPreviewConfig +
	// поле "project" (Split-View получает проект, previewOrigin и nonce из него).
	var (
		previewCfgMu      sync.Mutex
		previewCfgNonce   string
		previewCfgOriginV string
	)
	mux.HandleFunc("GET /api/preview-config", func(w http.ResponseWriter, r *http.Request) {
		previewCfgMu.Lock()
		nonce, origin := previewCfgNonce, previewCfgOriginV
		previewCfgMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, "{\"nonce\":%q,\"origin\":%q,\"project\":%q}\n", nonce, origin, projectID)
	})

	// Журнал ответов >= 400 (приёмка «0 неожиданных ответов»); /favicon.ico —
	// инфраструктурный запрос браузера, не считается.
	var mu sync.Mutex
	var badResponses []string
	journal := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		mux.ServeHTTP(rec, r)
		if rec.status >= 400 && r.URL.Path != "/favicon.ico" {
			mu.Lock()
			badResponses = append(badResponses, fmt.Sprintf("%s %s → %d", r.Method, r.URL.Path, rec.status))
			mu.Unlock()
		}
	})

	apiSrv, err := server.NewAPIServer("127.0.0.1:0")
	if err != nil {
		t.Fatalf("NewAPIServer: %v", err)
	}
	if err := apiSrv.Start(apiSrv.Handler(journal)); err != nil {
		t.Fatalf("APIServer.Start: %v", err)
	}
	baseURL := "http://" + apiSrv.Addr()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		apiSrv.Shutdown(ctx)
	})

	// PreviewServer: working/ — корень превью (рабочая копия с инжектором),
	// donor/ — read-only маршрут /__sf-donor/ без инжекции (SetDonorDir).
	preview, err := server.NewPreviewServer("127.0.0.1:0", filepath.Join(m.ProjectDir(projectID), storage.DirWorking), baseURL)
	if err != nil {
		t.Fatalf("NewPreviewServer: %v", err)
	}
	if err := preview.SetDonorDir(filepath.Join(m.ProjectDir(projectID), storage.DirDonor)); err != nil {
		t.Fatalf("SetDonorDir: %v", err)
	}
	if err := preview.Start(); err != nil {
		t.Fatalf("PreviewServer.Start: %v", err)
	}
	previewOrigin := "http://" + preview.Addr()
	previewCfgMu.Lock()
	previewCfgNonce = preview.SessionNonce()
	previewCfgOriginV = previewOrigin
	previewCfgMu.Unlock()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		preview.Shutdown(ctx)
	})

	// --- Браузер: страница редактора, hooks консоли, desktop-вьюпорт.
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	session, err := scraper.NewSession(ctx, scraper.BrowserOptions{
		BrowserPath: browserPath,
		Headless:    true,
	})
	if err != nil {
		t.Fatalf("браузерная сессия: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	page := session.Page()

	var muLog sync.Mutex
	var consoleErrors []string
	collect := func(text string) {
		muLog.Lock()
		consoleErrors = append(consoleErrors, text)
		muLog.Unlock()
	}
	go page.EachEvent(
		func(e *proto.RuntimeConsoleAPICalled) {
			if e.Type != proto.RuntimeConsoleAPICalledTypeError {
				return
			}
			parts := make([]string, 0, len(e.Args))
			for _, arg := range e.Args {
				if !arg.Value.Nil() {
					parts = append(parts, arg.Value.Str())
				}
			}
			collect("console.error: " + strings.Join(parts, " "))
		},
		func(e *proto.RuntimeExceptionThrown) {
			text := ""
			if e.ExceptionDetails != nil {
				text = e.ExceptionDetails.Text
			}
			collect("исключение: " + text)
		},
	)()

	if err := page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{
		Width: 1440, Height: 900, DeviceScaleFactor: 1, Mobile: false,
	}); err != nil {
		t.Fatalf("вьюпорт 1440x900: %v", err)
	}
	if err := page.Navigate(baseURL + "/"); err != nil {
		t.Fatalf("переход к редактору: %v", err)
	}

	domText := func(expr string) string {
		obj, err := page.Eval(`() => ` + expr)
		if err != nil || obj == nil || obj.Value.Nil() {
			return ""
		}
		return obj.Value.Str()
	}
	waitFor := func(timeout time.Duration, desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("таймаут ожидания: %s", desc)
	}
	// frameEval — выражение в живом DOM working-iframe (sandbox
	// allow-scripts allow-same-origin; CDP-контекст кадра, как в Шагах 20–22).
	frameEval := func(timeout time.Duration, expr string) string {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if fEl, err := page.Element("iframe#splitview-working-frame"); err == nil {
				if fPage, err := fEl.Frame(); err == nil {
					if obj, err := fPage.Eval(`() => ` + expr); err == nil && obj != nil && !obj.Value.Nil() {
						return obj.Value.Str()
					}
				}
			}
			time.Sleep(150 * time.Millisecond)
		}
		t.Fatalf("таймаут ожидания выражения в working-iframe: %s", expr)
		return ""
	}
	shot := func(name string) {
		t.Helper()
		if err := os.MkdirAll(step23ShotsDir, 0o755); err != nil {
			t.Fatalf("каталог скриншотов %s: %v", step23ShotsDir, err)
		}
		data, err := page.Screenshot(false, nil)
		if err != nil {
			t.Fatalf("скриншот %s: %v", name, err)
		}
		p := filepath.Join(step23ShotsDir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatalf("запись скриншота %s: %v", name, err)
		}
		if fi, err := os.Stat(p); err == nil {
			t.Logf("скриншот 1440x900: %s (%d байт)", p, fi.Size())
		}
	}
	click := func(selector string) {
		t.Helper()
		el, err := page.Element(selector)
		if err != nil {
			t.Fatalf("поиск %s: %v", selector, err)
		}
		if err := el.Click(proto.InputMouseButtonLeft, 1); err != nil {
			t.Fatalf("клик %s: %v", selector, err)
		}
	}

	// 1. Цепочка «токен → ping → SSE» установлена; iframe превью подключён к
	// точному previewOrigin; мост готов.
	waitFor(30*time.Second, "бейдж API: подключено", func() bool {
		return strings.Contains(domText(`document.getElementById("api-status").textContent`), "API: подключено")
	})
	waitFor(30*time.Second, "iframe.src == точный previewOrigin", func() bool {
		return domText(`document.getElementById("preview").getAttribute("src")`) == previewOrigin+"/"
	})
	waitFor(30*time.Second, "мост готов (SF_VIEWPORT_READY)", func() bool {
		return domText(`document.getElementById("bridge-state").textContent`) == "готов"
	})

	// 2. Вкладка Split-View: конфигурация загружена, донор доступен.
	waitFor(30*time.Second, "статус сравнения: загружено", func() bool {
		return domText(`document.getElementById("splitview-status").textContent`) == "Сравнение «ДО / ПОСЛЕ»: загружено"
	})
	if got := domText(`document.getElementById("splitview-donor-warning").hidden`); got != "true" {
		t.Errorf("#splitview-donor-warning hidden = %q, хочу true (donor_available=true)", got)
	}
	tab, err := page.Element(`button.tab[data-tab="splitview"]`)
	if err != nil {
		t.Fatalf("поиск таба «ДО / ПОСЛЕ»: %v", err)
	}
	if err := tab.Click(proto.InputMouseButtonLeft, 1); err != nil {
		t.Fatalf("клик таба «ДО / ПОСЛЕ»: %v", err)
	}
	waitFor(15*time.Second, "панель Split-View видима", func() bool {
		return domText(`document.getElementById("panel-splitview").hidden`) == "false"
	})

	// 3. Sandbox-атрибуты кадров: донор — БЕЗ allow-scripts, рабочая копия —
	// с allow-scripts; src на точном previewOrigin.
	if got := domText(`document.getElementById("splitview-donor-frame").getAttribute("sandbox")`); got != "allow-same-origin" {
		t.Errorf("sandbox донор-кадра = %q, хочу «allow-same-origin» (без allow-scripts)", got)
	}
	if got := domText(`document.getElementById("splitview-working-frame").getAttribute("sandbox")`); got != "allow-scripts allow-same-origin" {
		t.Errorf("sandbox working-кадра = %q, хочу «allow-scripts allow-same-origin»", got)
	}
	if got := domText(`document.getElementById("splitview-donor-frame").getAttribute("src")`); got != previewOrigin+"/__sf-donor/" {
		t.Errorf("src донор-кадра = %q, хочу %s/__sf-donor/", got, previewOrigin)
	}
	if got := domText(`document.getElementById("splitview-working-frame").getAttribute("src")`); got != previewOrigin+"/" {
		t.Errorf("src working-кадра = %q, хочу %s/", got, previewOrigin)
	}

	// 4. Три ширины: синхронная ширина обоих кадров + полный прогон состояний
	// sf-runtime (burger, tabs, modal, reset) на каждой ширине.
	// Ожидаемый текст #splitview-state-result — зеркалирует label из
	// STATE_BUTTONS split_view.js и ответ инжектора (found=true всегда:
	// фикстура содержит все три состояния).
	states := []struct{ button, result, liveDOM string }{
		{"burger", "Бургер: найдено, активно",
			`String(document.getElementById("sf-menu").classList.contains("sf-open"))`},
		{"tabs", "Табы: найдено, активно",
			`String(document.querySelector('[data-sf-tabpanel="t1"]').classList.contains("sf-active"))`},
		{"modal", "Модальное окно: найдено, активно",
			`String(document.getElementById("sf-modal-1").classList.contains("sf-open"))`},
		{"reset", "Сброс: найдено, не активно",
			`String(!document.querySelector(".sf-open") && !document.querySelector("[data-sf-tabpanel].sf-active"))`},
	}
	for _, width := range []int{1440, 768, 390} {
		w := fmt.Sprint(width)
		click(`button[data-split-width="` + w + `"]`)
		waitFor(10*time.Second, "ширина обоих кадров "+w+"px", func() bool {
			return domText(`document.getElementById("splitview-donor-frame").style.width`) == w+"px" &&
				domText(`document.getElementById("splitview-working-frame").style.width`) == w+"px"
		})
		for _, other := range []int{1440, 768, 390} {
			want := "false"
			if other == width {
				want = "true"
			}
			if got := domText(`String(document.querySelector('button[data-split-width="` + fmt.Sprint(other) + `"]').classList.contains("active"))`); got != want {
				t.Errorf("ширина %d: active-класс кнопки = %q, хочу %q", other, got, want)
			}
		}
		for _, st := range states {
			click(`button[data-sf-state="` + st.button + `"]`)
			waitFor(15*time.Second, "результат состояния "+st.button+" при "+w+"px", func() bool {
				return domText(`document.getElementById("splitview-state-result").textContent`) == st.result
			})
			if got := frameEval(10*time.Second, st.liveDOM); got != "true" {
				t.Errorf("состояние %s при %spx: живой DOM working-iframe = %q, хочу true", st.button, w, got)
			}
		}
		// Скриншот вкладки на текущей ширине (после полного цикла состояний).
		if _, err := page.Eval(`() => document.getElementById("splitview-root").scrollIntoView({ block: "start" })`); err != nil {
			t.Fatalf("прокрутка к Split-View: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
		shot("step23-split-" + w + ".png")
	}

	// 5. Визуальная регрессия: POST /visual-diff → проценты по трём ширинам
	// и секции в #splitview-diff-results + бейдж OK (расхождение фикстуры —
	// маркер 40×20 px, заведомо < 1% площади объединения).
	click("#splitview-diff-btn")
	waitFor(180*time.Second, "бейдж визуальной проверки", func() bool {
		cls := domText(`document.getElementById("splitview-diff-badge").className`)
		return cls == "badge ok" || cls == "badge err"
	})
	if got := domText(`document.getElementById("splitview-diff-badge").textContent`); got != "OK" {
		t.Errorf("#splitview-diff-badge текст = %q, хочу «OK» (расхождение фикстуры < 1%%)", got)
	}
	if got := domText(`document.getElementById("splitview-diff-badge").className`); got != "badge ok" {
		t.Errorf("#splitview-diff-badge класс = %q, хочу «badge ok»", got)
	}
	results := domText(`document.getElementById("splitview-diff-results").textContent`)
	for _, w := range []string{"1440px:", "768px:", "390px:"} {
		if !strings.Contains(results, w) {
			t.Errorf("#splitview-diff-results без ширины %q: %q", w, results)
		}
	}
	if !strings.Contains(results, "Секция ") {
		t.Errorf("#splitview-diff-results без секций: %q", results)
	}

	// 6. Приёмка «0 ошибок»: консоль чиста, неожиданных ответов >= 400 нет.
	time.Sleep(500 * time.Millisecond) // горутина сбора обязана доставить хвост консоли
	muLog.Lock()
	if len(consoleErrors) > 0 {
		t.Errorf("ошибки консоли (%d): %v", len(consoleErrors), consoleErrors)
	}
	muLog.Unlock()
	mu.Lock()
	if len(badResponses) > 0 {
		t.Errorf("ответы >= 400 (%d): %v", len(badResponses), badResponses)
	}
	mu.Unlock()

	// 7. F5/UX-14: 409 от visual-diff (нет снапшота донора) — нейтральный
	// бейдж «—» (не «Ошибка»: это состояние проекта, а не сбой) и текст сервера
	// с причиной и действием как warn. Проверка «0 ошибок» выше уже выполнена:
	// ожидаемый 409 этой фазы на неё не влияет.
	if err := page.Navigate(baseURL + "/?project=" + noDonorProject); err != nil {
		t.Fatalf("навигация на проект без донора: %v", err)
	}
	waitFor(30*time.Second, "бейдж API: подключено (проект без донора)", func() bool {
		return strings.Contains(domText(`document.getElementById("api-status").textContent`), "API: подключено")
	})
	click(`button.tab[data-tab="splitview"]`)
	waitFor(15*time.Second, "панель Split-View видима (проект без донора)", func() bool {
		return domText(`document.getElementById("panel-splitview").hidden`) == "false"
	})
	click("#splitview-diff-btn")
	waitFor(30*time.Second, "warn с причиной 409 (донор недоступен)", func() bool {
		return strings.Contains(domText(`document.getElementById("splitview-diff-results").textContent`), "Донорская копия сайта недоступна")
	})
	if got := domText(`document.getElementById("splitview-diff-badge").textContent + "|" + document.getElementById("splitview-diff-badge").className`); got != "—|badge" {
		t.Errorf("бейдж после 409 = %q, хочу «—|badge» (нейтральный, не «Ошибка»)", got)
	}
	if got := domText(`String(document.querySelector("#splitview-diff-results .insp-status-warn") !== null)`); got != "true" {
		t.Errorf("текст 409 не в warn-абзаце: .insp-status-warn не найден")
	}
	if warn := domText(`document.getElementById("splitview-diff-results").textContent`); !strings.Contains(warn, "Повторите захват сайта") {
		t.Errorf("в тексте 409 нет действия («Повторите захват сайта»): %q", warn)
	}
}
