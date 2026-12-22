package e2e

// Шаг 22c — приёмка Шага 22 в настоящем браузере (Zero-Mock): мастер профиля
// школы и панель аудита с живым индикатором Deploy Gate в headless Brave
// (go-rod + $SITEFORGE_BROWSER):
//  1. загрузка .md-профиля (#wiz-md-input) → поля формы заполнены;
//  2. «Очистить от донора и заполнить сайтом» (#wiz-anon-btn) → фоновая задача
//     jobs.Runner, завершение по SSE → #wiz-status ok, превью перезагружено
//     (?sf_rev), новый текст виден в DOM iframe, facts обезличенного блока
//     подтверждены (блокеры Gate уменьшились);
//  3. стартовый #deploy-gate: badge err «не готов», ненулевые блокеры
//     #audit-gate (факты/ассеты/ссылки);
//  4. мутации панели аудита: замена факта («Заменить текстом школы» +
//     инлайн-поле строки, F5/UX-08 — window.prompt упразднён), удаление
//     другого факта («Удалить факт»), фильтр #audit-assets-filter (donor_unverified),
//     1-клик замена фото валидным PNG (#audit-assets-list + multipart),
//     обработка внешней ссылки («Заменить» + инлайн-поле с http/https URL);
//  5. живой пересчёт #deploy-gate в badge ok «готов» (0 блокеров);
//  6. 0 ошибок консоли/исключений и 0 ответов >= 400 (/favicon.ico —
//     инфраструктурный, исключён).
//
// Стенд: реальный storage.Manager в t.TempDir() с фикстурой (чужие факты в
// facts.json, donor_unverified в assets.json, внешняя ссылка kind=link),
// реальные APIServer + JobsAPI + WizardAPI + InspectorAPI + PreviewServer +
// jobs.Runner; LLM — локальный httptest-сервер OpenAI-совместимого контракта
// (никаких внешних запросов). Контрольные скриншоты
// (1440x900) — в /tmp/siteforge-step22-shots/ (вне git).
//
// Занятой порт 8788 (хардкод-начальный src iframe в web/index.html) —
// браузерный прогон пропускается (политика Шагов 19–21).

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

// step22ShotsDir — каталог контрольных скриншотов Шага 22 (вне репозитория).
const step22ShotsDir = "/tmp/siteforge-step22-shots"

// step22HTML — рабочая копия фикстуры Шага 22: sf-blk-001 (секция-контейнер),
// sf-blk-002 (абзац без inline-тегов — единственная цель обезличивания),
// sf-blk-003 (изображение без текста — в чанк не попадает, его факты
// остаются неподтверждёнными блокерами Gate). PNG донора сеется рядом
// (без 404 в превью).
const step22HTML = `<!doctype html>
<html lang="ru">
<head><meta charset="utf-8"><title>Фикстура Шага 22</title></head>
<body style="font-family:sans-serif;margin:0;padding:16px">
<h1>Превью сайта</h1>
<section class="sf-blk-001" style="margin:16px;padding:24px;background:#e8eef7">
<p class="sf-blk-002" style="margin:8px">Донорский телефон +7 111 111-11-11</p>
<img class="sf-blk-003" src="assets/img/donor.png" alt="Фото донора" width="40" height="40">
</section>
</body>
</html>
`

// step22MD — .md-профиль школы для загрузки через #wiz-md-input.
const step22MD = "# Школа «Точка Роста»\nСлоган: учим уверенно\n## Курсы\n- Математика\n## Педагоги\n- Анна Петровна\n## Контакты\n- +7 555 000-00-00\n"

// step22DonorHTML — донорская фикстура (read-only корень /__sf-donor/,
// Шаг 23a): минимальная страница без ссылок на ассеты — донорский кадр
// вкладки Split-View загружается без 404 (приёмка «0 ответов >= 400»);
// подключается через preview.SetDonorDir в стенде Шага 22c.
const step22DonorHTML = `<!doctype html>
<html lang="ru">
<head><meta charset="utf-8"><title>Донор</title></head>
<body style="font-family:sans-serif;margin:0;padding:16px">Донор</body>
</html>
`

// encodeStep22PNG кодирует валидный PNG заданного размера (фикстура и
// 1-клик замена фото).
func encodeStep22PNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("кодирование PNG: %v", err)
	}
	return buf.Bytes()
}

// seedStep22Project создаёт проект с фикстурой Шага 22: рабочая копия
// (index.html, dom_map.json, PNG донора), facts.json с чужими фактами
// (sf-fact-001/002 на img-блоке — блокеры Gate; sf-fact-003 kind=link —
// блокер ссылок; sf-fact-004 на обезличиваемом блоке — подтверждается
// задачей) и assets.json с донорским ассетом donor_unverified.
func seedStep22Project(t *testing.T, m *storage.Manager, projectID string) {
	t.Helper()
	if _, err := m.Init(projectID, "Фикстура Шага 22", "https://donor.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	domMap := indexer.DOMMap{Blocks: []indexer.Block{
		{ID: "sf-blk-001", Type: indexer.TypeSection, Tag: "section", Path: "html[1]/body[1]/section[1]"},
		{ID: "sf-blk-002", Type: indexer.TypeText, Tag: "p", Path: "html[1]/body[1]/section[1]/p[1]", Text: "Донорский телефон +7 111 111-11-11"},
		{ID: "sf-blk-003", Type: indexer.TypeImage, Tag: "img", Path: "html[1]/body[1]/section[1]/img[1]"},
	}}
	facts := storage.FactRegistry{Facts: []storage.Fact{
		{ID: "sf-fact-001", BlockID: "sf-blk-003", Kind: storage.FactKindLicense, Text: "Лицензия донора Л035-001", Verified: false},
		{ID: "sf-fact-002", BlockID: "sf-blk-003", Kind: storage.FactKindPhone, Text: "+7 111 111-11-11", Verified: false},
		{ID: "sf-fact-003", BlockID: "sf-blk-003", Kind: storage.FactKindLink, Text: "https://donor.invalid/page", Verified: false},
		{ID: "sf-fact-004", BlockID: "sf-blk-002", Kind: storage.FactKindEmail, Text: "info@donor-school.ru", Verified: false},
	}}
	assets := storage.AssetRegistry{Assets: []storage.Asset{
		{Path: "working/assets/img/donor.png", Origin: storage.OriginDonorUnverified, MIMEType: "image/png"},
	}}
	err := m.Mutate(projectID, "build_working", func(tx *storage.Tx) error {
		files := map[string][]byte{
			filepath.Join(storage.DirWorking, "index.html"):           []byte(step22HTML),
			filepath.Join(storage.DirWorking, "assets/img/donor.png"): encodeStep22PNG(t, 2, 2),
			filepath.Join(storage.DirDonor, "index.html"):             []byte(step22DonorHTML),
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

func TestStep22WizardAudit(t *testing.T) {
	browserPath := requireBrowser(t)

	// --- Стенд: хранилище с фикстурой проекта Шага 22.
	m := storage.NewManagerAt(t.TempDir())
	const projectID = "e2e-step22"
	seedStep22Project(t, m, projectID)

	// --- LLM-провайдер: локальный httptest-сервер OpenAI-совместимого
	// контракта (никаких внешних запросов). Возвращает строгий JSON-ответ
	// обезличивания для единственного текстового блока фикстуры; слот
	// architect намеренно не настроен (эскалация исключена — 0 внешних).
	var llmCalls atomic.Int64
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		// Реалистичная задержка слота: фоновая задача обяз успеть отправиться
		// (POST 202 → activeJobId в JS) раньше job.succeeded по SSE. У instant
		// mock-LLM succeeded приходил бы раньше установки activeJobId — гонка
		// теста, а не продукта (в проде слот отвечает секунды).
		time.Sleep(500 * time.Millisecond)
		llmCalls.Add(1)
		body, err := json.Marshal(map[string]any{
			"id": "chatcmpl-test", "object": "chat.completion", "created": 1700000000, "model": "test-model",
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant",
					"content": `{"items":[{"id":"sf-blk-002","text":"Позвоните нам: +7 555 000-00-00"}]}`},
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
	slot = cfg.Providers[config.DefaultArchitectSlot]
	slot.BaseURL = "" // слот architect не настроен
	cfg.Providers[config.DefaultArchitectSlot] = slot
	pool, err := ai.NewPool(cfg)
	if err != nil {
		t.Fatalf("ai.NewPool: %v", err)
	}
	editor, err := ai.NewEditor(pool, m)
	if err != nil {
		t.Fatalf("ai.NewEditor: %v", err)
	}

	// --- Стенд: UI из embed.FS + heartbeat + JobsAPI (SSE /api/events) +
	// InspectorAPI + WizardAPI (профиль/аудит/мутации Шага 22).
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
		fmt.Fprintf(w, `{"projects":[{"id":%q,"name":%q}]}`+"\n", projectID, "Фикстура Шага 22")
	})
	server.NewInspectorAPI(m, editor).Register(mux)
	server.NewWizardAPI(m, runner, pool).Register(mux)
	// Шаг 23c: стенд передаёт project в preview-config, web/app.js инициализирует
	// Split-View (GET /splitview) — SplitViewAPI обязателен, иначе приёмка
	// «0 ответов >= 400» упала бы на 404.
	server.NewSplitViewAPI(m).Register(mux)
	server.NewSEOAPI(m).Register(mux)

	// GET /api/preview-config — зеркало cmd/siteforge.registerPreviewConfig +
	// поле "project" (мастер и панель аудита получают проект из него).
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

	preview, err := server.NewPreviewServer("127.0.0.1:0", filepath.Join(m.ProjectDir(projectID), storage.DirWorking), baseURL)
	if err != nil {
		t.Fatalf("NewPreviewServer: %v", err)
	}
	// Шаг 23c: донорский корень /__sf-donor/ (донорский кадр вкладки Split-View);
	// фикстура донора сеется в seedStep22Project.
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
	// F5/UX-08: window.prompt упразднён — замена фактов/ссылок выполняется через
	// инлайн-поле строки: клик по кнопке-триггеру открывает поле, значение
	// пишется в input.inline-replace-input, отправка — кнопка [data-inline-confirm].
	inlineReplace := func(listID, actionID, triggerLabel, text string) {
		t.Helper()
		obj, err := page.Eval(fmt.Sprintf(`() => {
			const b = [...document.querySelectorAll("#%s button")].find(x => x.dataset.actionId === %q && x.textContent === %q);
			if (!b) return "missing";
			b.click();
			const li = b.closest("li");
			const input = li.querySelector("input.inline-replace-input");
			if (!input) return "no-input";
			input.value = %q;
			li.querySelector("[data-inline-confirm]").click();
			return "submitted";
		}`, listID, actionID, triggerLabel, text))
		if err != nil {
			t.Fatalf("инлайн-замена %s [%s «%s»]: %v", listID, actionID, triggerLabel, err)
		}
		if obj == nil || obj.Value.Str() != "submitted" {
			t.Fatalf("инлайн-замена %s [%s «%s»]: поле не найдено", listID, actionID, triggerLabel)
		}
	}
	// clickAudit — клик по кнопке мутации панели аудита: список + data-action-id
	// + точный текст кнопки (одинаковые id у «Заменить»/«Удалить»).
	clickAudit := func(listID, actionID, label string) {
		t.Helper()
		obj, err := page.Eval(fmt.Sprintf(`() => {
			const b = [...document.querySelectorAll("#%s button")].find(x => x.dataset.actionId === %q && x.textContent === %q);
			if (!b) return "missing";
			b.click();
			return "clicked";
		}`, listID, actionID, label))
		if err != nil {
			t.Fatalf("клик по #%s [%s «%s»]: %v", listID, actionID, label, err)
		}
		if obj == nil || obj.Value.Str() != "clicked" {
			t.Fatalf("клик по #%s [%s «%s»]: кнопка не найдена", listID, actionID, label)
		}
	}
	// doMutation — мутация с контролем busy панели аудита (#audit-reload-btn
	// disabled == busy): клик только в простой, затем ожидание эффекта.
	doMutation := func(desc string, cond func() bool, click func()) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		clicked := false
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			if !clicked && domText(`document.getElementById("audit-reload-btn").disabled`) != "true" {
				click()
				clicked = true
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatalf("таймаут мутации: %s", desc)
	}
	shot := func(name string) {
		t.Helper()
		if err := os.MkdirAll(step22ShotsDir, 0o755); err != nil {
			t.Fatalf("каталог скриншотов %s: %v", step22ShotsDir, err)
		}
		data, err := page.Screenshot(false, nil)
		if err != nil {
			t.Fatalf("скриншот %s: %v", name, err)
		}
		p := filepath.Join(step22ShotsDir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatalf("запись скриншота %s: %v", name, err)
		}
		if fi, err := os.Stat(p); err == nil {
			t.Logf("скриншот 1440x900: %s (%d байт)", p, fi.Size())
		}
	}

	// 1. Цепочка «токен → ping → SSE» установлена; iframe подключён к точному
	// previewOrigin и загрузил фикстуру; мост готов.
	waitFor(30*time.Second, "бейдж API: подключено", func() bool {
		return strings.Contains(domText(`document.getElementById("api-status").textContent`), "API: подключено")
	})
	waitFor(30*time.Second, "iframe.src == точный previewOrigin", func() bool {
		return domText(`document.getElementById("preview").getAttribute("src")`) == previewOrigin+"/"
	})
	waitFor(30*time.Second, "iframe загрузил фикстуру Шага 22", func() bool {
		return frameTextEval(10*time.Second, `document.title`) == "Фикстура Шага 22"
	})
	waitFor(30*time.Second, "мост готов (SF_VIEWPORT_READY)", func() bool {
		return domText(`document.getElementById("bridge-state").textContent`) == "готов"
	})

	// 1b. Панель мастера и аудита живёт во вкладке «Факты и Ассеты»
	// (#panel-facts, hidden по умолчанию) — переключаем вкладку, иначе
	// контролы нулевого размера (display:none) и клик зависает.
	factsTab, err := page.Element(`.tab[data-tab="facts"]`)
	if err != nil {
		t.Fatalf("поиск таба «Факты и Ассеты»: %v", err)
	}
	if err := factsTab.Click(proto.InputMouseButtonLeft, 1); err != nil {
		t.Fatalf("клик таба «Факты и Ассеты»: %v", err)
	}
	waitFor(15*time.Second, "панель мастера и аудита видима (#panel-facts активна)", func() bool {
		return domText(`document.getElementById("panel-facts").hidden`) == "false"
	})

	// 2. Стартовый Deploy Gate: badge err «не готов», блокеры ненулевые
	// (факты 3: sf-fact-001/002/004; ассеты 1; ссылки 1).
	waitFor(30*time.Second, "стартовый #audit-gate: блокеры 3/1/1", func() bool {
		g := domText(`document.getElementById("audit-gate").textContent`)
		return strings.Contains(g, "факты 3") && strings.Contains(g, "ассеты 1") && strings.Contains(g, "ссылки 1")
	})
	if got := domText(`document.getElementById("deploy-gate").textContent`); got != "не готов" {
		t.Errorf("#deploy-gate текст = %q, хочу «не готов»", got)
	}
	if got := domText(`document.getElementById("deploy-gate").className`); !strings.Contains(got, "err") {
		t.Errorf("#deploy-gate класс = %q, хочу содержит err", got)
	}

	// 3. Загрузка .md-профиля: поля формы заполнены из разобранного профиля.
	mdPath := filepath.Join(t.TempDir(), "profile.md")
	if err := os.WriteFile(mdPath, []byte(step22MD), 0o644); err != nil {
		t.Fatalf("запись .md-профиля: %v", err)
	}
	mdEl, err := page.Element("#wiz-md-input")
	if err != nil {
		t.Fatalf("поиск #wiz-md-input: %v", err)
	}
	if err := mdEl.SetFiles([]string{mdPath}); err != nil {
		t.Fatalf("SetFiles .md-профиля: %v", err)
	}
	waitFor(30*time.Second, "статус загрузки .md-профиля", func() bool {
		s := domText(`document.getElementById("wiz-status").textContent`)
		return s == ".md-профиль загружен, поля формы заполнены."
	})
	if got := domText(`document.getElementById("wiz-name").value`); got != "Школа «Точка Роста»" {
		t.Errorf("#wiz-name = %q, хочу «Школа «Точка Роста»»", got)
	}

	// 4. «Обезличить и заполнить сайт»: задача запущена, завершена по SSE,
	// превью перезагружено, новый текст в DOM iframe, facts блока подтверждены.
	anonBtn, err := page.Element("#wiz-anon-btn")
	if err != nil {
		t.Fatalf("поиск #wiz-anon-btn: %v", err)
	}
	if err := anonBtn.Click(proto.InputMouseButtonLeft, 1); err != nil {
		t.Fatalf("клик #wiz-anon-btn: %v", err)
	}
	waitFor(60*time.Second, "задача запущена", func() bool {
		return strings.Contains(domText(`document.getElementById("wiz-status").textContent`), "Задача запущена")
	})
	waitFor(60*time.Second, "задача обезличивания завершена (SSE job.succeeded)", func() bool {
		s := domText(`document.getElementById("wiz-status").textContent`)
		return s == "Обезличивание завершено: превью и сводка аудита обновлены."
	})
	if n := llmCalls.Load(); n == 0 {
		t.Error("mock-LLM не вызван: обезличивание не прошло через LLM-контур")
	}
	waitFor(30*time.Second, "превью перезагружено с ?sf_rev", func() bool {
		return strings.Contains(domText(`document.getElementById("preview").getAttribute("src")`), "sf_rev=")
	})
	waitFor(30*time.Second, "новый текст блока в DOM iframe", func() bool {
		return strings.TrimSpace(frameTextEval(10*time.Second, `document.querySelector(".sf-blk-002").textContent`)) == "Позвоните нам: +7 555 000-00-00"
	})
	waitFor(30*time.Second, "Gate пересчитан после обезличивания (факты 2: sf-fact-001/002)", func() bool {
		g := domText(`document.getElementById("audit-gate").textContent`)
		return strings.Contains(g, "факты 2") && strings.Contains(g, "ассеты 1") && strings.Contains(g, "ссылки 1")
	})

	// 5. Скриншот мастера после завершения задачи.
	if _, err := page.Eval(`() => document.getElementById("wizard-root").scrollIntoView({ block: "center" })`); err != nil {
		t.Fatalf("прокрутка к мастеру: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	shot("step22-wizard-1440x900.png")

	// 6. Замена факта: «Заменить текстом школы» + инлайн-поле (F5/UX-08).
	doMutation("замена факта sf-fact-001", func() bool {
		return strings.Contains(domText(`document.getElementById("audit-facts-list").textContent`), "Наша лицензия Л035-002")
	}, func() {
		inlineReplace("audit-facts-list", "sf-fact-001", "Заменить текстом школы", "Наша лицензия Л035-002")
	})

	// 7. Удаление другого факта: «Удалить факт» (sf-fact-002).
	doMutation("удаление факта sf-fact-002", func() bool {
		return !strings.Contains(domText(`document.getElementById("audit-facts-list").textContent`), "sf-fact-002")
	}, func() { clickAudit("audit-facts-list", "sf-fact-002", "Удалить факт") })

	// 8. Фильтр donor_unverified активен по умолчанию; галерея донорских
	// ассетов отображает путь ассета.
	if got := domText(`document.getElementById("audit-assets-filter").checked`); got != "true" {
		t.Errorf("#audit-assets-filter checked = %q, хочу true", got)
	}
	if got := domText(`document.getElementById("audit-assets-list").textContent`); !strings.Contains(got, "working/assets/img/donor.png") {
		t.Errorf("галерея ассетов без донорского пути: %q", got)
	}

	// 9. 1-клик замена фото: валидный PNG в file input строки ассета →
	// «Заменить фото» (multipart) → реестр user_uploaded, галерея пуста.
	ourPNG := filepath.Join(t.TempDir(), "our-photo.png")
	if err := os.WriteFile(ourPNG, encodeStep22PNG(t, 4, 4), 0o644); err != nil {
		t.Fatalf("запись PNG замены: %v", err)
	}
	fileEl, err := page.Element(`#audit-assets-list input[type=file]`)
	if err != nil {
		t.Fatalf("поиск file input ассета: %v", err)
	}
	if err := fileEl.SetFiles([]string{ourPNG}); err != nil {
		t.Fatalf("SetFiles PNG: %v", err)
	}
	doMutation("замена донорского фото", func() bool {
		return strings.Contains(domText(`document.getElementById("audit-assets-list").textContent`), "Донорских изображений нет.")
	}, func() { clickAudit("audit-assets-list", "working/assets/img/donor.png", "Заменить фото") })

	// 10. Внешняя ссылка: «Заменить» + инлайн-поле с абсолютным http URL
	// (F5/UX-08). Замена НЕ удаляет ссылку из списка (меняет URL и подтверждает
	// факт), поэтому условие — новый URL в таблице; нулевые блокеры links
	// проверяет живой пересчёт Gate ниже.
	doMutation("замена внешней ссылки sf-fact-003", func() bool {
		return strings.Contains(domText(`document.getElementById("audit-links-list").textContent`), "https://school.example/page")
	}, func() {
		inlineReplace("audit-links-list", "sf-fact-003", "Заменить", "https://school.example/page")
	})

	// 10b. F5/UX-08: поведение инлайн-поля — невалидный URL не отправляется
	// (Enter → warn «Требуется абсолютный URL», поле остаётся открытым, предзаполнено
	// текущим URL), «Отмена» закрывает поле, валидный URL уходит по клавише Enter.
	linkEval := func(js string) string {
		t.Helper()
		obj, err := page.Eval(fmt.Sprintf(`() => { %s }`, js))
		if err != nil {
			t.Fatalf("инлайн-поле ссылки (UX-08): %v", err)
		}
		if obj == nil {
			t.Fatalf("инлайн-поле ссылки (UX-08): пустой результат")
		}
		return obj.Value.Str()
	}
	openLinkEditor := `const b = [...document.querySelectorAll("#audit-links-list button")].find(x => x.dataset.actionId === "sf-fact-003" && x.textContent === "Заменить"); if (!b) return "missing"; b.click();`
	got := linkEval(openLinkEditor + `
	const li = b.closest("li");
	const input = li.querySelector("input.inline-replace-input");
	if (!input) return "no-input";
	const prefill = input.value;
	input.value = "school.example/page";
	input.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
	return JSON.stringify({ prefill, open: li.querySelector("input.inline-replace-input") !== null, status: document.getElementById("audit-status").textContent, cls: document.getElementById("audit-status").className });`)
	if want := `{"prefill":"https://school.example/page","open":true,"status":"Требуется абсолютный URL http:// или https://.","cls":"insp-status insp-status-warn"}`; got != want {
		t.Errorf("инлайн-поле (UX-08, невалидный URL + Enter): %s, хочу %s", got, want)
	}
	got = linkEval(`const box = document.querySelector("#audit-links-list .inline-replace"); if (!box) return "no-editor";
	[...box.querySelectorAll("button")].find(x => x.textContent === "Отмена").click();
	return JSON.stringify({ open: document.querySelector("#audit-links-list .inline-replace") !== null });`)
	if got != `{"open":false}` {
		t.Errorf("инлайн-поле (UX-08, «Отмена»): %s, хочу `{\"open\":false}`", got)
	}
	doMutation("замена ссылки клавишей Enter (F5/UX-08)", func() bool {
		return strings.Contains(domText(`document.getElementById("audit-links-list").textContent`), "https://school.example/second")
	}, func() {
		linkEval(openLinkEditor + `
	const input = b.closest("li").querySelector("input.inline-replace-input");
	if (!input) return "no-input";
	input.value = "https://school.example/second";
	input.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
	return "submitted";`)
	})

	// 11. Живой пересчёт Deploy Gate: badge ok «готов», 0 блокеров.
	waitFor(30*time.Second, "#deploy-gate готов (badge ok)", func() bool {
		return domText(`document.getElementById("deploy-gate").textContent`) == "готов" &&
			domText(`document.getElementById("deploy-gate").className`) == "badge ok"
	})
	if got := domText(`document.getElementById("audit-gate").textContent`); got != "Deploy Gate: готов — проверены факты/ассеты/ссылки аудита; формы и бренд-скан проверяет сборка." {
		t.Errorf("#audit-gate = %q, хочу «Deploy Gate: готов — проверены факты/ассеты/ссылки аудита; формы и бренд-скан проверяет сборка.»", got)
	}

	// 12. Скриншот панели аудита в готовом состоянии.
	if _, err := page.Eval(`() => document.getElementById("audit-root").scrollIntoView({ block: "center" })`); err != nil {
		t.Fatalf("прокрутка к панели аудита: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	shot("step22-audit-1440x900.png")

	// 12b. (F5/UX-08: восстановление window.prompt больше не требуется —
	// инлайн-замена не использует диалоги браузера.)

	// 13. Приёмка «0 ошибок»: консоль чиста, неожиданных ответов >= 400 нет.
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
