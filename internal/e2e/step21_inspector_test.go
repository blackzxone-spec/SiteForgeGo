package e2e

// Шаг 21c — приёмка панели правки блока в настоящем браузере (Zero-Mock,
// steps/21_inspector_diff_preview.md): полный UI-цикл в headless Brave
// (go-rod + $SITEFORGE_BROWSER):
//  1. выбор блока sf-blk-XXX кликом внутри превью-iframe → данные блока
//     загружаются в #inspector-edit (тег/тип/текст, ревизия проекта) и
//     отображаются предупреждения из facts.json (неподтверждённый факт) и
//     assets.json (донорский ассет donor_unverified, на который ссылается
//     блок); активный проект передаётся в UI через поле "project" ответа
//     GET /api/preview-config (web/app.js читает previewConfig.project);
//  2. ввод ИИ-промпта → «Сформировать правку» → окно Diff «Было / Стало»
//     со старым и новым текстом (before/after предпросмотра AI-редактора);
//  3. «Принять» (передача base_rev) → закрытие Diff, мгновенная
//     перезагрузка iframe превью (?sf_rev=<rev>) и новый текст реально виден
//     в DOM внутри iframe, кнопка Undo активна;
//  4. быстрая прямая правка (смена цвета фона через custom_overrides.css) →
//     новый цвет в computed-стиле iframe → Undo → превью откатывается к
//     предыдущему состоянию;
//  5. 0 ошибок console.error/исключений и 0 неожиданных ответов ≥ 400 у
//     редактора (/favicon.ico — инфраструктурный, исключён).
//
// Стенд: реальный storage.Manager в t.TempDir() с фикстурой working/
// (блоки sf-blk-XXX, dom_map.json, facts.json, assets.json), реальные
// APIServer + InspectorAPI + PreviewServer с корнем working/ проекта;
// LLM-провайдер — локальный httptest-сервер OpenAI-совместимого контракта
// (никаких внешних запросов). Контрольные скриншоты (1440x900) сохраняются
// в /tmp/siteforge-step21-shots/ — артефакты визуальной сверки, НЕ в git.
//
// Занятой порт 8788 (хардкод-начальный src iframe в web/index.html) —
// браузерный прогон пропускается (политика Шагов 19–20).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"

	"siteforge"
	"siteforge/internal/ai"
	"siteforge/internal/config"
	"siteforge/internal/indexer"
	"siteforge/internal/jobs"
	"siteforge/internal/scraper"
	"siteforge/internal/server"
	"siteforge/internal/storage"
)

// step21ShotsDir — каталог контрольных скриншотов Шага 21 (вне репозитория).
const step21ShotsDir = "/tmp/siteforge-step21-shots"

// step21HTML — рабочая копия фикстуры Шага 21: три блока sf-blk-XXX.
// sf-blk-001 (секция) — цель предупреждения о неподтверждённом факте;
// sf-blk-002 (контейнер с <img> донора) — цель предупреждения о
// донорском ассете; sf-blk-003 (абзац без inline-тегов и БЕЗ inline-фона —
// цель ИИ-правки set_text и быстрой смены цвета фона: computed-стиль блока
// обязан меняться только правилами custom_overrides.css). Подключение
// custom_overrides.css в <head> обязательно: прямые правки цвета пишет
// patcher именно в этот файл (Шаг 14).
const step21HTML = `<!doctype html>
<html lang="ru">
<head><meta charset="utf-8"><title>Фикстура Шага 21</title>
<link rel="stylesheet" href="assets/css/custom_overrides.css">
</head>
<body style="font-family:sans-serif;margin:0;padding:16px">
<h1>Превью сайта</h1>
<section class="sf-blk-001" style="margin:16px;padding:24px;background:#e8eef7"><h2>Заголовок</h2><p>Текст</p></section>
<div class="sf-blk-002" style="margin:16px;padding:24px;background:#e8f7ea"><img src="assets/img/donor.png" alt="Фото донора" width="40" height="40"></div>
<p class="sf-blk-003" style="margin:16px;padding:24px">Абзац</p>
</body>
</html>
`

// step21DonorHTML — донорская фикстура (read-only корень /__sf-donor/,
// Шаг 23a): минимальная страница без ссылок на ассеты — донорский кадр
// вкладки Split-View загружается без 404 (приёмка «0 ответов >= 400»);
// подключается через preview.SetDonorDir в стенде Шага 21c.
const step21DonorHTML = `<!doctype html>
<html lang="ru">
<head><meta charset="utf-8"><title>Донор</title></head>
<body style="font-family:sans-serif;margin:0;padding:16px">Донор</body>
</html>
`

// seedStep21Project создаёт проект с рабочей фикстурой Шага 21: index.html
// с блоками, dom_map.json, facts.json (неподтверждённый факт sf-blk-001 и
// подтверждённый sf-blk-002 — предупреждением быть не обязан), assets.json
// с донорским ассетом donor_unverified, на который ссылается sf-blk-002,
// пустой custom_overrides.css и валидный PNG донора (без 404 в превью).
func seedStep21Project(t *testing.T, m *storage.Manager, projectID string) {
	t.Helper()
	if _, err := m.Init(projectID, "Фикстура Шага 21", "https://donor.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	domMap := indexer.DOMMap{Blocks: []indexer.Block{
		{ID: "sf-blk-001", Type: indexer.TypeSection, Tag: "section", Path: "html[1]/body[1]/section[1]", Text: "Заголовок Текст"},
		{ID: "sf-blk-002", Type: indexer.TypeImage, Tag: "div", Path: "html[1]/body[1]/div[1]"},
		{ID: "sf-blk-003", Type: indexer.TypeText, Tag: "p", Path: "html[1]/body[1]/p[1]", Text: "Абзац"},
	}}
	facts := storage.FactRegistry{Facts: []storage.Fact{
		{ID: "sf-fact-001", BlockID: "sf-blk-001", Kind: storage.FactKindLicense, Text: "Лицензия №1234", Verified: false},
		{ID: "sf-fact-002", BlockID: "sf-blk-002", Kind: storage.FactKindLicense, Text: "Лицензия 5678", Verified: true},
	}}
	assets := storage.AssetRegistry{Assets: []storage.Asset{
		{Path: "working/assets/img/donor.png", Origin: storage.OriginDonorUnverified, MIMEType: "image/png"},
	}}
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("кодирование PNG донора: %v", err)
	}
	err := m.Mutate(projectID, "build_working", func(tx *storage.Tx) error {
		files := map[string][]byte{
			filepath.Join(storage.DirWorking, "index.html"):                            []byte(step21HTML),
			filepath.Join(storage.DirWorking, "assets", "css", "custom_overrides.css"): []byte("/* правки инспектора */\n"),
			filepath.Join(storage.DirWorking, "assets", "img", "donor.png"):            pngBuf.Bytes(),
			filepath.Join(storage.DirDonor, "index.html"):                              []byte(step21DonorHTML),
		}
		for rel, data := range files {
			if err := tx.WriteFile(rel, data, 0o644); err != nil {
				return err
			}
		}
		if err := tx.WriteJSON("dom_map.json", &domMap); err != nil {
			return err
		}
		if err := tx.WriteJSON(storage.FileFactRegistry, &facts); err != nil {
			return err
		}
		return tx.WriteJSON(storage.FileAssetRegistry, &assets)
	})
	if err != nil {
		t.Fatalf("Mutate(build_working): %v", err)
	}
}

func TestStep21InspectorDiffPreview(t *testing.T) {
	browserPath := requireBrowser(t)

	// --- Стенд: хранилище с фикстурой проекта (ревизия после seeding — 2).
	m := storage.NewManagerAt(t.TempDir())
	const projectID = "e2e-step21"
	seedStep21Project(t, m, projectID)

	// --- LLM-провайдер: локальный httptest-сервер OpenAI-совместимого
	// контракта (реальные HTTP-запросы клиента, никаких внешних запросов).
	// Возвращает строгий JSON set_text для любого запроса; счётчик обращений
	// подтверждает, что предпросмотр реально прошёл через LLM-контур.
	var llmCalls atomic.Int64
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		llmCalls.Add(1)
		body, err := json.Marshal(map[string]any{
			"id": "chatcmpl-test", "object": "chat.completion", "created": 1700000000, "model": "test-model",
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant",
					"content": `{"ops":[{"op":"set_text","text":"Новый абзац"}]}`},
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
		if err != nil {
			t.Errorf("сборка ответа mock-LLM: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	}))
	t.Cleanup(mockLLM.Close)

	cfg := config.Default()
	slot := cfg.Providers[config.DefaultWorkerSlot]
	slot.BaseURL = mockLLM.URL + "/v1"
	slot.ModelID = "test-model"
	slot.TimeoutSec = 5
	cfg.Providers[config.DefaultWorkerSlot] = slot
	pool, err := ai.NewPool(cfg)
	if err != nil {
		t.Fatalf("ai.NewPool: %v", err)
	}
	editor, err := ai.NewEditor(pool, m)
	if err != nil {
		t.Fatalf("ai.NewEditor: %v", err)
	}

	// --- Стенд редактора: UI из embed.FS + heartbeat + JobsAPI (SSE /api/events
	// обязателен: connectSSE приложения иначе получил бы 404) + InspectorAPI.
	runner, err := jobs.NewRunner(filepath.Join(t.TempDir(), "job_state.json"))
	if err != nil {
		t.Fatalf("jobs.NewRunner: %v", err)
	}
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

	// GET /api/projects (F2/UX-01): каркас приложения запрашивает список
	// проектов для селектора; зеркало стенда отдаёт проект стенда
	// (журнал «0 ответов ≥ 400» не нарушается).
	mux.HandleFunc("GET /api/projects", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"projects":[{"id":%q,"name":%q}]}`+"\n", projectID, "Фикстура Шага 21")
	})
	server.NewInspectorAPI(m, editor).Register(mux)
	// Шаг 22c: стенд Шага 21 передаёт project в preview-config, поэтому
	// web/app.js инициализирует мастер школы и панель аудита (GET /profile
	// и GET /audit) — WizardAPI обязателен, иначе приёмка «0 ответов >= 400»
	// упала бы на 404. Профиль/реестры фикстуры пусты — оба GET отвечают 200.
	server.NewWizardAPI(m, runner, pool).Register(mux)
	// Шаг 23c: стенд передаёт project в preview-config, web/app.js инициализирует
	// Split-View (GET /splitview) — SplitViewAPI обязателен, иначе приёмка
	// «0 ответов >= 400» упала бы на 404.
	server.NewSplitViewAPI(m).Register(mux)
	server.NewSEOAPI(m).Register(mux)

	// GET /api/preview-config — зеркало cmd/siteforge.registerPreviewConfig +
	// поле "project" (Шаг 21b: web/app.js берёт previewConfig.project для
	// панели правки). Значения превью выставляются после PreviewServer.Start
	// и защищены мьютексом (happens-before для HTTP-горутины под -race).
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

	// Журнал ответов ≥ 400 у редактора (приёмка «0 неожиданных ответов»);
	// /favicon.ico — инфраструктурный запрос браузера, не считается.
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

	// PreviewServer с корнем working/ ПРОЕКТА: любые мутации хранилища
	// (патч, цвет, Undo) сразу видимы превью после перезагрузки iframe.
	preview, err := server.NewPreviewServer("127.0.0.1:0", filepath.Join(m.ProjectDir(projectID), storage.DirWorking), baseURL)
	if err != nil {
		t.Fatalf("NewPreviewServer: %v", err)
	}
	// Шаг 23c: донорский корень /__sf-donor/ (донорский кадр вкладки Split-View);
	// фикстура донора сеется в seedStep21Project.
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
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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

	// domText/waitFor/frameTextEval — опрос DOM с дедлайном (политика Шага 20:
	// дескриптор frame устаревает при навигациях iframe, поэтому каждый раз
	// повторный поиск iframe#preview).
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
	frameTextEval := func(timeout time.Duration, expr string) string {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if fEl, err := page.Element("iframe#preview"); err == nil {
				if fPage, err := fEl.Frame(); err == nil {
					if obj, err := fPage.Eval(`() => ` + expr); err == nil && obj != nil && !obj.Value.Nil() {
						return obj.Value.Str()
					}
				}
			}
			time.Sleep(150 * time.Millisecond)
		}
		t.Fatalf("таймаут ожидания выражения в iframe: %s", expr)
		return ""
	}
	// frameClick — клик по селектору внутри превью-iframe (свежий дескриптор).
	frameClick := func(timeout time.Duration, selector string) {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if fEl, err := page.Element("iframe#preview"); err == nil {
				if fPage, err := fEl.Frame(); err == nil {
					if el, err := fPage.Element(selector); err == nil {
						if err := el.Click(proto.InputMouseButtonLeft, 1); err == nil {
							return
						}
					}
				}
			}
			time.Sleep(150 * time.Millisecond)
		}
		t.Fatalf("таймаут клика по %q внутри iframe", selector)
	}
	// blockComputedStyle — computed-стиль свойства блока в превью-iframe.
	blockStyle := func(blockID, prop string) string {
		return frameTextEval(15*time.Second,
			fmt.Sprintf("getComputedStyle(document.querySelector(%q)).%s", "."+blockID, prop))
	}
	// clickEditor — клик по контролу панели редактора с ожиданием готовности.
	clickEditor := func(selector string) {
		t.Helper()
		el, err := page.Element(selector)
		if err != nil {
			t.Fatalf("поиск контрола %s: %v", selector, err)
		}
		if err := el.Click(proto.InputMouseButtonLeft, 1); err != nil {
			t.Fatalf("клик по %s: %v", selector, err)
		}
	}

	// 1. Цепочка «токен → ping → SSE» установлена: бейдж API ok. Панель
	// правки получила проект из preview-config: #insp-project — идентификатор.
	waitFor(30*time.Second, "бейдж API: подключено", func() bool {
		return strings.Contains(domText(`document.getElementById("api-status").textContent`), "API: подключено")
	})
	waitFor(30*time.Second, "проект передан в панель (preview-config.project)", func() bool {
		return domText(`document.getElementById("insp-project").textContent`) == projectID
	})
	// До выбора блока Undo недоступен (ревизия проекта ещё не загружена).
	if got := domText(`document.getElementById("undo-btn").disabled`); got != "true" {
		t.Errorf("Undo до выбора блока disabled = %q, хочу true", got)
	}

	// 2. iframe подключён к точному previewOrigin и загрузил фикстуру; мост готов.
	waitFor(30*time.Second, "iframe.src == точный previewOrigin", func() bool {
		return domText(`document.getElementById("preview").getAttribute("src")`) == previewOrigin+"/"
	})
	waitFor(30*time.Second, "iframe загрузил фикстуру Шага 21", func() bool {
		return frameTextEval(10*time.Second, `document.title`) == "Фикстура Шага 21"
	})
	waitFor(30*time.Second, "мост готов (SF_VIEWPORT_READY)", func() bool {
		return domText(`document.getElementById("bridge-state").textContent`) == "готов"
	})

	// 3. Клик по sf-blk-001: данные блока в #inspector-edit + предупреждение
	// facts.json (неподтверждённый факт; подтверждённый sf-blk-002 сюда не попадает).
	frameClick(30*time.Second, ".sf-blk-001")
	waitFor(30*time.Second, "блок sf-blk-001 выбран и загружен", func() bool {
		return domText(`JSON.stringify({ block: document.getElementById("insp-block").textContent, hidden: document.getElementById("insp-block-info").hidden, rev: document.getElementById("insp-rev").textContent })`) ==
			`{"block":"sf-blk-001","hidden":false,"rev":"2"}`
	})
	waitFor(15*time.Second, "предупреждение facts.json о sf-blk-001", func() bool {
		w := domText(`document.getElementById("insp-warnings").textContent`)
		return strings.Contains(w, "Факт не подтверждён") && strings.Contains(w, "sf-fact-001") && strings.Contains(w, "Лицензия №1234")
	})

	// 4. Клик по sf-blk-002: предупреждение assets.json (донорский ассет,
	// на который ссылается innerHTML блока).
	frameClick(30*time.Second, ".sf-blk-002")
	waitFor(30*time.Second, "блок sf-blk-002 выбран", func() bool {
		return domText(`document.getElementById("insp-block").textContent`) == "sf-blk-002"
	})
	waitFor(15*time.Second, "предупреждение assets.json о донорском ассете", func() bool {
		w := domText(`document.getElementById("insp-warnings").textContent`)
		return strings.Contains(w, "Донорский ассет без подтверждения") && strings.Contains(w, "assets/img/donor.png")
	})

	// 5. Клик по sf-blk-003 (цель ИИ-правки): карточка блока, предупреждений нет.
	frameClick(30*time.Second, ".sf-blk-003")
	waitFor(30*time.Second, "блок sf-blk-003 загружен без предупреждений", func() bool {
		return domText(`JSON.stringify({ block: document.getElementById("insp-block").textContent, tag: document.getElementById("insp-tag").textContent, text: document.getElementById("insp-text").textContent, warnHidden: document.getElementById("insp-warnings").hidden })`) ==
			`{"block":"sf-blk-003","tag":"p","text":"Абзац","warnHidden":true}`
	})

	// 6. ИИ-правка: промпт → «Сформировать правку» → Diff «Было / Стало».
	promptEl, err := page.Element("#insp-prompt")
	if err != nil {
		t.Fatalf("поиск #insp-prompt: %v", err)
	}
	if err := promptEl.Input("Сделай текст абзаца другим"); err != nil {
		t.Fatalf("ввод промпта: %v", err)
	}
	clickEditor("#insp-preview-btn")
	waitFor(30*time.Second, "Diff-окно открыто с границами было/стало", func() bool {
		return domText(`JSON.stringify({ hidden: document.getElementById("insp-diff").hidden, before: document.getElementById("insp-diff-before").textContent, after: document.getElementById("insp-diff-after").textContent, ops: document.getElementById("insp-diff-ops").textContent })`) ==
			`{"hidden":false,"before":"Абзац","after":"Новый абзац","ops":"sf-blk-003: set_text; текст: «Новый абзац»"}`
	})
	if got := domText(`document.getElementById("insp-diff").textContent`); !strings.Contains(got, "Было") || !strings.Contains(got, "Стало") {
		t.Errorf("в Diff-окне нет заголовков «Было»/«Стало»: %q", got)
	}
	if n := llmCalls.Load(); n == 0 {
		t.Error("mock-LLM не вызван: предпросмотр не прошёл через LLM-контур")
	}

	// 7. Скриншот Diff-окна «Было / Стало» (открытое окно в кадре).
	if err := os.MkdirAll(step21ShotsDir, 0o755); err != nil {
		t.Fatalf("каталог скриншотов %s: %v", step21ShotsDir, err)
	}
	if _, err := page.Eval(`() => document.getElementById("insp-diff").scrollIntoView({ block: "center" })`); err != nil {
		t.Fatalf("прокрутка к Diff-окну: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	shot, err := page.Screenshot(false, nil)
	if err != nil {
		t.Fatalf("скриншот Diff: %v", err)
	}
	shotPath := filepath.Join(step21ShotsDir, "step21-diff-1440x900.png")
	if err := os.WriteFile(shotPath, shot, 0o644); err != nil {
		t.Fatalf("запись скриншота Diff: %v", err)
	}
	if fi, err := os.Stat(shotPath); err == nil {
		t.Logf("скриншот Diff 1440x900: %s (%d байт)", shotPath, fi.Size())
	}

	// 8. «Принять»: закрытие Diff, ревизия 3, Undo активен, iframe мгновенно
	// перезагружен (?sf_rev=3) и новый текст реально в DOM внутри iframe.
	// Текст #insp-status не проверяется: loadBlock после мутации сбрасывает
	// статус в пустой — устойчивые признаки именно ревизия и состояние DOM.
	clickEditor("#insp-apply-btn")
	waitFor(30*time.Second, "применение патча (ревизия 3, Diff закрыт, Undo активен)", func() bool {
		return domText(`JSON.stringify({ hidden: document.getElementById("insp-diff").hidden, rev: document.getElementById("insp-rev").textContent, undo: !document.getElementById("undo-btn").disabled })`) ==
			`{"hidden":true,"rev":"3","undo":true}`
	})
	waitFor(30*time.Second, "iframe перезагружен с ?sf_rev=3", func() bool {
		return strings.Contains(domText(`document.getElementById("preview").getAttribute("src")`), "sf_rev=3")
	})
	// F5/IX-16: при перезагрузке кадра выделение сбрасывается в «—» и класс
	// .selected снят — старое «Выбран …» не висит над новым кадром. Контракт
	// Шага 20 не нарушен: свежий выбор придёт новым сообщением SF_SELECT.
	waitFor(10*time.Second, "сброс выделения после перезагрузки кадра (F5/IX-16)", func() bool {
		return domText(`JSON.stringify({ text: document.getElementById("select-block").textContent, selected: document.getElementById("select-block").classList.contains("selected") })`) ==
			`{"text":"—","selected":false}`
	})
	waitFor(30*time.Second, "новый текст блока виден в DOM iframe", func() bool {
		return strings.TrimSpace(frameTextEval(10*time.Second, `document.querySelector(".sf-blk-003").textContent`)) == "Новый абзац"
	})

	// 9. Скриншот состояния после «Принять» (обновлённое превью, Undo активен).
	shot, err = page.Screenshot(false, nil)
	if err != nil {
		t.Fatalf("скриншот применённой правки: %v", err)
	}
	shotPath = filepath.Join(step21ShotsDir, "step21-applied-1440x900.png")
	if err := os.WriteFile(shotPath, shot, 0o644); err != nil {
		t.Fatalf("запись скриншота применённой правки: %v", err)
	}
	if fi, err := os.Stat(shotPath); err == nil {
		t.Logf("скриншот применённой правки 1440x900: %s (%d байт)", shotPath, fi.Size())
	}

	// 10. Быстрая прямая правка: смена цвета фона (#insp-color-* → custom_overrides.css).
	// Computed-стиль блока обязан стать rgb(255, 0, 0) (inline-фона у sf-blk-003 нет).
	if _, err := page.Eval(`() => {
		document.getElementById("insp-color-prop").value = "background-color";
		document.getElementById("insp-color-value").value = "#ff0000";
	}`); err != nil {
		t.Fatalf("установка значения цвета: %v", err)
	}
	clickEditor("#insp-color-btn")
	waitFor(30*time.Second, "цвет применён (ревизия 4)", func() bool {
		return domText(`document.getElementById("insp-rev").textContent`) == "4"
	})
	waitFor(30*time.Second, "новый цвет фона в computed-стиле iframe", func() bool {
		return blockStyle("sf-blk-003", "backgroundColor") == "rgb(255, 0, 0)"
	})

	// 11. Undo: откат к ревизии 3 — превью перезагружено, цвет фона прежний.
	clickEditor("#undo-btn")
	waitFor(30*time.Second, "Undo выполнен (ревизия 3)", func() bool {
		return domText(`document.getElementById("insp-rev").textContent`) == "3"
	})
	waitFor(30*time.Second, "превью откатилось: цвет фона прежний", func() bool {
		return blockStyle("sf-blk-003", "backgroundColor") == "rgba(0, 0, 0, 0)"
	})
	// Текст после отката — по-прежнему принятая ИИ-правка (ревизия 3).
	if got := strings.TrimSpace(frameTextEval(15*time.Second, `document.querySelector(".sf-blk-003").textContent`)); got != "Новый абзац" {
		t.Errorf("текст блока после Undo = %q, хочу «Новый абзац» (откат к ревизии 3)", got)
	}

	// 12. Приёмка «0 ошибок»: консоль чиста, неожиданных ответов ≥ 400 нет.
	time.Sleep(500 * time.Millisecond) // горутина сбора обязана доставить хвост консоли
	muLog.Lock()
	if len(consoleErrors) > 0 {
		t.Errorf("ошибки консоли (%d): %v", len(consoleErrors), consoleErrors)
	}
	muLog.Unlock()
	mu.Lock()
	if len(badResponses) > 0 {
		t.Errorf("ответы ≥ 400 (%d): %v", len(badResponses), badResponses)
	}
	mu.Unlock()
}
