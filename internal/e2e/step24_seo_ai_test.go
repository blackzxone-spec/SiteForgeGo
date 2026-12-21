package e2e

// Шаг 24c — приёмка Шага 24b в настоящем браузере (Zero-Mock): вкладка
// «SEO и URL» в headless Brave (go-rod + $SITEFORGE_BROWSER):
//  1. клик button.tab[data-tab="seo"] → автозагрузка GET /api/projects/{p}/seo:
//     #seo-status «SEO: загружено», #seo-rev «rev: 2», #seo-donor-leaks виден
//     с остатками домена донора (meta + link в index.html);
//  2. правка slug страницы «about» → «o-nas» и мета-полей (title, description,
//     og_title, og_description, og_image, canonical) → #seo-save-btn → PUT
//     под контролем base_rev: #seo-rev «rev: 3», reloadPreview → iframe.src
//     previewOrigin/?sf_rev=3; на диске: working/o-nas.html с новыми мета-тегами,
//     working/about.html удалён, working/index.html переписан (href на
//     o-nas.html), urlmap.json обновлён; превью по HTTP отдаёт переписанные
//     ссылки (0 внешних запросов);
//  3. явный клик #ai-load-btn → GET /api/ai/settings: слоты #ai-slot-
//     local_default и #ai-slot-cloud_architect; #ai-<slot>-models-btn →
//     POST /api/ai/models (mock-провайдер: локальный httptest-сервер
//     /v1/models + /v1/chat/completions SSE) → #ai-<slot>-models с опциями;
//     выбор модели → #ai-<slot>-test-btn → POST /api/ai/test: счётчик
//     токенов в #ai-<slot>-status; ввод ключа в password-поле +
//     #ai-save-btn → PUT /api/ai/settings: поле очищено, сырой ключ и маска
//     не просачиваются в DOM (маска •••• — только подпись);
//  4. 0 ошибок консоли/исключений и 0 ответов >= 400 (/favicon.ico —
//     инфраструктурный, исключён).
//
// Стенд: реальный storage.Manager в t.TempDir() с многостраничным проектом
// (index.html + about.html, urlmap.json, межстраничные ссылки, остаток домена
// донора в мета-теге и ссылке), реальные APIServer + SEOAIAPI (SEOAPI +
// AISettingsAPI) + WizardAPI + JobsAPI + SplitViewAPI + PreviewServer +
// локальный httptest-сервер в роли OpenAI-совместимого провайдера.
// Контрольные скриншоты (1440x900) — в /tmp/siteforge-step24-shots/ (вне git).
//
// Занятой порт 8788 (хардкод-начальный src iframe в web/index.html) —
// браузерный прогон пропускается (политика Шагов 19–23).

import (
	"context"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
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

// step24ShotsDir — каталог контрольных скриншотов Шага 24 (вне репозитория).
const step24ShotsDir = "/tmp/siteforge-step24-shots"

// step24TestKey — фиктивный ключ для проверки DOM-гигиены (не секрет).
const step24TestKey = "sk-e2e-tmp-key-9999"

// step24FixtureHTML — HTML рабочей страницы фикстуры Шага 24: мета-тег с
// остатком домена донора, внутренняя межстраничная ссылка и прямая ссылка
// донора (не переписывается патчером).
func step24FixtureHTML(pageTitle, bodyLink string) string {
	return `<!doctype html>
<html lang="ru">
<head><meta charset="utf-8"><title>` + pageTitle + `</title>
<meta name="description" content="Школа на https://donor.invalid/shop">
</head>
<body style="font-family:sans-serif;margin:0;padding:16px">
<h1>` + pageTitle + `</h1>
` + bodyLink + `
</body>
</html>
`
}

// seedStep24Project создаёт многостраничный проект: index.html (с утечкой
// донора в мета-теге и ссылкой) + about.html (ссылка обратно), urlmap.json
// с двумя captured-страницами (слаги index/about).
func seedStep24Project(t *testing.T, m *storage.Manager, projectID string) {
	t.Helper()
	if _, err := m.Init(projectID, "Фикстура Шага 24", "https://donor.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	umap := storage.URLMap{Pages: []storage.URLPage{
		{OriginalURL: "https://donor.invalid/", LocalFile: "working/index.html", SEOSlug: "index", Status: storage.URLStatusCaptured, Title: "Главная"},
		{OriginalURL: "https://donor.invalid/about.html", LocalFile: "working/about.html", SEOSlug: "about", Status: storage.URLStatusCaptured, Title: "О нас"},
	}}
	err := m.Mutate(projectID, "build_working", func(tx *storage.Tx) error {
		files := map[string][]byte{
			filepath.Join(storage.DirWorking, "index.html"): []byte(step24FixtureHTML(
				"Главная", `<a href="about.html">О нас</a> <a href="https://donor.invalid/courses">Курсы донора</a>`,
			)),
			filepath.Join(storage.DirWorking, "about.html"): []byte(step24FixtureHTML(
				"О нас", `<a href="index.html">Домой</a>`,
			)),
		}
		for rel, data := range files {
			if err := tx.WriteFile(rel, data, 0o644); err != nil {
				return err
			}
		}
		return tx.WriteJSON(storage.FileURLMap, &umap)
	})
	if err != nil {
		t.Fatalf("Mutate(build_working): %v", err)
	}
}

// step24MockProvider — mock OpenAI-совместимого провайдера (локальный
// httptest-сервер, 0 внешних запросов): GET /v1/models — JSON со списком
// моделей, POST /v1/chat/completions — SSE-стрим с usage.
func step24MockProvider(t *testing.T) *httptest.Server {
	t.Helper()
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"test-model"},{"id":"other-model"}]}`))
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			chunk := `{"id":"1","object":"chat.completion.chunk","created":1700000000,"model":"test-model","choices":[{"index":0,"delta":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(mock.Close)
	return mock
}

func TestStep24SeoAi(t *testing.T) {
	browserPath := requireBrowser(t)

	// Сентинел на хардкод-порту 8788 (начальный src iframe в web/index.html):
	// занятый порт — браузерный прогон пропускается (политика Шагов 19–23).
	sentinelLn, err := net.Listen("tcp", "127.0.0.1:8788")
	if err != nil {
		t.Skipf("порт 8788 занят, браузерный прогон пропущен: %v", err)
	}
	sentinelSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><html><head><meta charset="utf-8"><title>sentinel-8788</title></head><body>сентинел</body></html>`)
	})}
	go sentinelSrv.Serve(sentinelLn)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		sentinelSrv.Shutdown(ctx)
	})

	// --- Стенд: хранилище с многостраничной фикстурой Шага 24.
	m := storage.NewManagerAt(t.TempDir())
	const projectID = "e2e-step24"
	seedStep24Project(t, m, projectID)

	// --- Стенд: mock-провайдер LLM (локальный httptest) + конфигурация с
	// обоими слотами на mock (loopback — SSRF-клиент AISettingsAPI разрешает).
	mock := step24MockProvider(t)
	mockBase := mock.URL + "/v1"
	cfg := config.Default()
	worker := cfg.Providers[config.DefaultWorkerSlot]
	worker.BaseURL = mockBase
	cfg.Providers[config.DefaultWorkerSlot] = worker
	architect := cfg.Providers[config.DefaultArchitectSlot]
	architect.BaseURL = mockBase
	architect.APIKey = "sk-architect-fixed-key"
	architect.ModelID = "test-model"
	cfg.Providers[config.DefaultArchitectSlot] = architect
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatalf("config.Save: %v", err)
	}
	// Пул для WizardAPI: NewPool требует model_id worker-слота — отдельная
	// копия конфигурации (файл UI остаётся с автодетектом, как в проде).
	poolCfg := config.Default()
	poolWorker := poolCfg.Providers[config.DefaultWorkerSlot]
	poolWorker.BaseURL = mockBase
	poolWorker.ModelID = "test-model"
	poolCfg.Providers[config.DefaultWorkerSlot] = poolWorker
	poolArch := poolCfg.Providers[config.DefaultArchitectSlot]
	poolArch.BaseURL = mockBase
	poolArch.ModelID = "test-model"
	poolCfg.Providers[config.DefaultArchitectSlot] = poolArch
	pool, err := ai.NewPool(poolCfg)
	if err != nil {
		t.Fatalf("ai.NewPool: %v", err)
	}
	runner, err := jobs.NewRunner(filepath.Join(t.TempDir(), "job_state.json"))
	if err != nil {
		t.Fatalf("jobs.NewRunner: %v", err)
	}

	// --- Стенд: UI из embed.FS + все API, которые app.js дёргает при
	// непустом проекте (wizard/audit/splitview/seo — авточтение; /api/ai/... —
	// только по явному клику).
	sub, err := fs.Sub(siteforge.WebFS, "web")
	if err != nil {
		t.Fatalf("web/: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServerFS(sub))
	mux.HandleFunc("GET /heartbeat", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	server.NewJobsAPI(runner).Register(mux)
	server.NewWizardAPI(m, runner, pool).Register(mux)
	server.NewSplitViewAPI(m).Register(mux)
	server.NewSEOAPI(m).Register(mux)
	server.NewAISettingsAPI(cfgPath).Register(mux)

	// GET /api/preview-config — зеркало cmd/siteforge.registerPreviewConfig +
	// поле "project" (SEO-редактор получает проект из previewConfig.project).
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

	// PreviewServer: working/ — корень превью (после переименования slug
	// отдаёт переписанные ссылки).
	preview, err := server.NewPreviewServer("127.0.0.1:0", filepath.Join(m.ProjectDir(projectID), storage.DirWorking), baseURL)
	if err != nil {
		t.Fatalf("NewPreviewServer: %v", err)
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
	shot := func(name string) {
		t.Helper()
		if err := os.MkdirAll(step24ShotsDir, 0o755); err != nil {
			t.Fatalf("каталог скриншотов %s: %v", step24ShotsDir, err)
		}
		data, err := page.Screenshot(false, nil)
		if err != nil {
			t.Fatalf("скриншот %s: %v", name, err)
		}
		p := filepath.Join(step24ShotsDir, name)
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
	setInput := func(selector, value string) {
		t.Helper()
		expr := fmt.Sprintf(`(() => { const n = document.getElementById(%q); n.value = %q; n.dispatchEvent(new Event("input", {bubbles: true})); return n.value; })()`,
			strings.TrimPrefix(selector, "#"), value)
		if got := domText(expr); got != value {
			t.Fatalf("установка значения %s = %q, получено %q", selector, value, got)
		}
	}

	// 1. Цепочка «токен → ping → SSE» установлена; iframe превью подключён.
	waitFor(30*time.Second, "бейдж API: ok", func() bool {
		return strings.Contains(domText(`document.getElementById("api-status").textContent`), "API: ok")
	})
	waitFor(30*time.Second, "iframe.src == точный previewOrigin", func() bool {
		return domText(`document.getElementById("preview").getAttribute("src")`) == previewOrigin+"/"
	})

	// 2. Вкладка «SEO и URL»: автозагрузка SEO-состояния (rev после seeding — 2)
	// и детектор остатков домена донора (мета + ссылка в index.html).
	click(`button.tab[data-tab="seo"]`)
	waitFor(15*time.Second, "панель SEO видима", func() bool {
		return domText(`document.getElementById("panel-seo").hidden`) == "false"
	})
	waitFor(30*time.Second, "статус SEO: загружено", func() bool {
		return domText(`document.getElementById("seo-status").textContent`) == "SEO: загружено"
	})
	if got := domText(`document.getElementById("seo-rev").textContent`); got != "rev: 2" {
		t.Errorf("#seo-rev = %q, хочу «rev: 2» (ревизия после seeding)", got)
	}
	if got := domText(`document.getElementById("seo-donor-leaks").hidden`); got != "false" {
		t.Errorf("#seo-donor-leaks hidden = %q, хочу false (утечки донора есть)", got)
	}
	leaksText := domText(`document.getElementById("seo-donor-leaks").textContent`)
	if !strings.Contains(leaksText, "donor.invalid") {
		t.Errorf("#seo-donor-leaks без домена донора: %q", leaksText)
	}
	if !strings.Contains(leaksText, "index.html") {
		t.Errorf("#seo-donor-leaks без файла index.html: %q", leaksText)
	}
	// Поля страниц отрисованы: slug второй страницы — «about».
	if got := domText(`document.getElementById("seo-1-slug").value`); got != "about" {
		t.Errorf("seo-1-slug = %q, хочу «about»", got)
	}

	// 3. Правка slug и мета-полей второй страницы → сохранение под base_rev.
	setInput("#seo-1-slug", "o-nas")
	setInput("#seo-1-title", "О нас — новая редакция")
	setInput("#seo-1-description", "Новое описание страницы")
	setInput("#seo-1-og_title", "OG заголовок")
	setInput("#seo-1-og_description", "OG описание")
	setInput("#seo-1-og_image", "https://example.org/og.png")
	setInput("#seo-1-canonical", "https://example.org/o-nas.html")
	click("#seo-save-btn")
	waitFor(30*time.Second, "статус SEO сохранено — rev 3", func() bool {
		return domText(`document.getElementById("seo-status").textContent`) == "SEO сохранено — rev 3"
	})
	if got := domText(`document.getElementById("seo-rev").textContent`); got != "rev: 3" {
		t.Errorf("#seo-rev после сохранения = %q, хочу «rev: 3»", got)
	}
	// reloadPreview(rev): iframe превью перезагружен с ?sf_rev=3.
	waitFor(15*time.Second, "iframe.src == previewOrigin/?sf_rev=3", func() bool {
		return domText(`document.getElementById("preview").getAttribute("src")`) == previewOrigin+"/?sf_rev=3"
	})

	// 4. Переписывание на диске: файл переименован, мета-теги обновлены,
	// ссылка в index.html переписана, urlmap.json согласован.
	projDir := m.ProjectDir(projectID)
	newPage, err := os.ReadFile(filepath.Join(projDir, "working", "o-nas.html"))
	if err != nil {
		t.Fatalf("working/o-nas.html не создан: %v", err)
	}
	newHTML := string(newPage)
	for _, want := range []string{"О нас — новая редакция", "Новое описание страницы", "OG заголовок", "OG описание", "https://example.org/og.png", "https://example.org/o-nas.html"} {
		if !strings.Contains(newHTML, want) {
			t.Errorf("working/o-nas.html без %q", want)
		}
	}
	if _, err := os.Stat(filepath.Join(projDir, "working", "about.html")); !os.IsNotExist(err) {
		t.Errorf("working/about.html всё ещё существует (err=%v)", err)
	}
	indexPage, err := os.ReadFile(filepath.Join(projDir, "working", "index.html"))
	if err != nil {
		t.Fatalf("чтение working/index.html: %v", err)
	}
	if !strings.Contains(string(indexPage), "o-nas.html") || strings.Contains(string(indexPage), "about.html") {
		t.Errorf("working/index.html: ссылка не переписана на o-nas.html")
	}
	var umap storage.URLMap
	if err := storage.ReadJSONFile(filepath.Join(projDir, storage.FileURLMap), &umap); err != nil {
		t.Fatalf("чтение urlmap.json: %v", err)
	}
	if len(umap.Pages) != 2 || umap.Pages[1].SEOSlug != "o-nas" || umap.Pages[1].LocalFile != "working/o-nas.html" {
		t.Errorf("urlmap.json после сохранения: %+v", umap.Pages)
	}
	// Превью по HTTP отдаёт переписанную ссылку (реальный ответ сервера).
	previewResp, err := http.Get(previewOrigin + "/")
	if err != nil {
		t.Fatalf("GET превью: %v", err)
	}
	previewBody := make([]byte, 0, 4096)
	buf := make([]byte, 1024)
	for {
		n, rErr := previewResp.Body.Read(buf)
		previewBody = append(previewBody, buf[:n]...)
		if rErr != nil {
			break
		}
	}
	previewResp.Body.Close()
	if previewResp.StatusCode != http.StatusOK {
		t.Errorf("превью: статус %d, хочу 200", previewResp.StatusCode)
	}
	if !strings.Contains(string(previewBody), "o-nas.html") || strings.Contains(string(previewBody), "about.html") {
		t.Errorf("превью: переписанные ссылки не в ответе (%d байт)", len(previewBody))
	}
	// Скриншот вкладки SEO (после сохранения и перечитки).
	if _, err := page.Eval(`() => document.getElementById("seo-root").scrollIntoView({ block: "start" })`); err != nil {
		t.Fatalf("прокрутка к SEO: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	shot("step24-seo-1440x900.png")

	// 5. Панель ИИ: загрузка только по явному клику #ai-load-btn; слоты
	// local_default и cloud_architect с ролями из конфигурации.
	click("#ai-load-btn")
	waitFor(15*time.Second, "статус ИИ: загружены", func() bool {
		return domText(`document.getElementById("ai-status").textContent`) == "загружены"
	})
	if got := domText(`document.getElementById("ai-roles").textContent`); got != "Роли: worker — local_default, architect — cloud_architect" {
		t.Errorf("#ai-roles = %q", got)
	}
	for _, slot := range []string{"local_default", "cloud_architect"} {
		if domText(`String(!!document.getElementById("ai-slot-`+slot+`"))`) != "true" {
			t.Errorf("слот #ai-slot-%s не отрисован", slot)
		}
	}

	// 6. Загрузка моделей: #ai-<slot>-models-btn → опции в #ai-<slot>-models.
	for _, slot := range []string{"local_default", "cloud_architect"} {
		click("#ai-" + slot + "-models-btn")
		waitFor(15*time.Second, "модели слота "+slot, func() bool {
			return domText(`document.getElementById("ai-`+slot+`-status").textContent`) == "Моделей получено: 2"
		})
		if got := domText(`document.getElementById("ai-` + slot + `-models").options.length`); got != "3" {
			t.Errorf("#ai-%s-models: опций %s, хочу 3 (placeholder + 2 модели)", slot, got)
		}
	}
	// Выбор модели в выпадающем списке подставляет model_id (listener change).
	if _, err := page.Eval(`() => { const s = document.getElementById("ai-local_default-models"); s.value = "test-model"; s.dispatchEvent(new Event("change")); return s.value; }`); err != nil {
		t.Fatalf("выбор модели local_default: %v", err)
	}
	waitFor(5*time.Second, "model_id local_default = test-model", func() bool {
		return domText(`document.getElementById("ai-local_default-model-id").value`) == "test-model"
	})

	// 7. Проверка соединения обоих слотов: счётчик токенов из usage mock-сервера.
	for _, slot := range []string{"local_default", "cloud_architect"} {
		click("#ai-" + slot + "-test-btn")
		waitFor(30*time.Second, "статус соединения "+slot, func() bool {
			return strings.Contains(domText(`document.getElementById("ai-`+slot+`-status").textContent`), "Соединение OK")
		})
		want := "Соединение OK — моделей: 2, токены: 10/5/15 (prompt/completion/total)"
		if got := domText(`document.getElementById("ai-` + slot + `-status").textContent`); got != want {
			t.Errorf("#ai-%s-status = %q, хочу %q", slot, got, want)
		}
	}

	// 8. Ввод нового ключа (password-поле, реальные клавиши) → #ai-save-btn:
	// PUT с api_key; поле очищено, сырой ключ и маска не просачиваются в DOM.
	keyEl, err := page.Element("#ai-local_default-key")
	if err != nil {
		t.Fatalf("поиск #ai-local_default-key: %v", err)
	}
	if err := keyEl.Input(step24TestKey); err != nil {
		t.Fatalf("ввод ключа: %v", err)
	}
	click("#ai-save-btn")
	waitFor(15*time.Second, "статус ИИ: сохранены", func() bool {
		return domText(`document.getElementById("ai-status").textContent`) == "сохранены"
	})
	if got := domText(`document.getElementById("ai-local_default-key").value`); got != "" {
		t.Errorf("password-поле ключа не очищено после сохранения: длина %d", len(got))
	}
	if got := domText(`document.documentElement.outerHTML.includes(` + fmt.Sprintf("%q", step24TestKey) + `)`); got != "false" {
		t.Errorf("сырой api_key просочился в DOM (%s)", got)
	}
	// Маска — только текстовая подпись (•••• + последние 4 символа ключа).
	if got := domText(`document.getElementById("ai-local_default-mask").textContent`); got != "Текущий ключ: ••••9999" {
		t.Errorf("#ai-local_default-mask = %q, хочу «Текущий ключ: ••••9999»", got)
	}
	// Скриншот панели ИИ.
	if _, err := page.Eval(`() => document.getElementById("ai-slots").scrollIntoView({ block: "start" })`); err != nil {
		t.Fatalf("прокрутка к панели ИИ: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	shot("step24-ai-1440x900.png")

	// 9. Приёмка «0 ошибок»: консоль чиста, неожиданных ответов >= 400 нет.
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
}
