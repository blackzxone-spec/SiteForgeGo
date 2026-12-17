package e2e

// Шаг 20 — приёмка моста инспектора превью в настоящем браузере (Zero-Mock):
// APIServer (X-SF-Token + Host/Origin) с эндпоинтом GET /api/preview-config
// (зеркало cmd/siteforge.registerPreviewConfig) + встроенный UI из
// siteforge.WebFS + PreviewServer на тестовой фикстуре working/ с блоками
// sf-blk-XXX. Доверенный инжектор отдаётся Go/embed по зарезервированному
// пути /__sf-injector.js (файл-приманка в working/ обязан игнорироваться).
//
// Headless-браузер (go-rod + $SITEFORGE_BROWSER) проверяет:
//  1. app.js переустанавливает iframe.src на ТОЧНЫЙ previewOrigin из
//     /api/preview-config (без лишнего «/»; до этого iframe показывает
//     страницу-сентинел, занятую на хардкод-порту 8788 — потеря сброса
//     делает приёмку невозможной);
//  2. sandbox="allow-scripts allow-same-origin" и загрузка
//     /__sf-injector.js из Go/embed с точным nonce и parent-origin;
//  3. SF_VIEWPORT_READY: #preview-status виден, #bridge-state — «готов»;
//  4. реальное наведение и клик по блоку sf-blk-XXX внутри iframe обновляют
//     #hover-block и #select-block (класс selected); переход по ссылке в
//     iframe перехвачен (домен донора не посещается);
//  5. негативные postMessage-кейсы (неверный nonce, чужой origin, лишний
//     ключ, blockId у SF_VIEWPORT_READY, битый/инъекционный blockId, тип вне
//     белого списка, не-объектные payload) молча игнорируются: DOM-статус не
//     меняется, XSS-артефактов нет;
//  6. 0 ошибок console.error/необработанных исключений и 0 ответов ≥ 400 у
//     эндпоинтов редактора (инфраструктурный /favicon.ico браузера
//     исключён из журнала).
//
// Контрольные скриншоты (desktop 1440x900 и mobile 390x844, превью открыто,
// блок выбран) сохраняются в /tmp/siteforge-step20-shots/ — артефакты
// визуальной сверки, НЕ в git.
//
// Порт 8788 на время прогона занимает тестовый сентинел (см. выше): при
// занятости браузерный прогон пропускается (та же политика, что и Шаг 19).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"

	"siteforge"
	"siteforge/internal/jobs"
	"siteforge/internal/scraper"
	"siteforge/internal/server"
)

// step20ShotsDir — каталог контрольных скриншотов Шага 20 (вне репозитория).
const step20ShotsDir = "/tmp/siteforge-step20-shots"

// writeStep20Fixtures создаёт рабочую фикстуру превью Шага 20:
//   - index.html — страница с блоками sf-blk-001/002/003 (внутри sf-blk-002
//     ссылка на недостижимый домен-донора: клик по ней обязан
//     перехватываться инжектором, а не вести на донора);
//   - negtest.html — канал негативных postMessage: nonce и origin редактора
//     берутся из тега инжектора (инжектор внедряется PreviewServer'ом до
//     DOMContentLoaded), после отправки всей очереди заголовок становится
//     «NEG-DONE» (сигнал теста);
//   - __sf-injector.js — ПРИМАНКА на зарезервированный путь: если сервер
//     отдаст её вместо Go/embed-инжектора, исключение упадёт в консоль
//     браузера и завалит приёмку.
func writeStep20Fixtures(t *testing.T) string {
	t.Helper()
	workDir := t.TempDir()
	files := map[string]string{
		"index.html": `<!doctype html>
<html lang="ru">
<head><meta charset="utf-8"><title>Фикстура Шага 20</title></head>
<body style="font-family:sans-serif;margin:0;padding:16px">
<h1>Превью сайта</h1>
<div class="sf-blk-001" style="margin:16px;padding:24px;background:#e8eef7">Блок 001: текст</div>
<section class="sf-blk-002" style="margin:16px;padding:24px;background:#e8f7ea"><a href="https://donor.example.invalid/clone" style="font-size:18px">Блок 002: ссылка донора (клик обязан быть перехвачен)</a></section>
<div class="sf-blk-003" style="margin:16px;padding:24px;background:#f7e8e8">Блок 003: <button type="button">Кнопка</button></div>
</body>
</html>`,
		"negtest.html": `<!doctype html>
<html lang="ru">
<head><meta charset="utf-8"><title>Негативный канал</title></head>
<body>
<h1>Негативный канал postMessage</h1>
<script>
// Очередь НЕВАЛИДНЫХ сообщений (Шаг 20, приёмка 20c): мост bridge.js обязан
// проигнорировать каждую из них без изменения DOM. Нonce и origin редактора
// берутся из тега инжектора (PreviewServer внедряет его до </body>); опрос
// после DOMContentLoaded, потому что тег добавляется позже этого скрипта.
window.addEventListener("DOMContentLoaded", function () {
  var tag = document.querySelector("script[data-sf-nonce]");
  if (!tag) {
    document.title = "NEG-DONE";
    return;
  }
  var nonce = tag.getAttribute("data-sf-nonce");
  var parentOrigin = tag.getAttribute("data-sf-parent-origin");
  var bad = [
    { type: "SF_SELECT", nonce: "WRONG-" + nonce, blockId: "sf-blk-001" },
    { type: "SF_HOVER", nonce: nonce, blockId: "sf-blk-003", extra: "evil" },
    { type: "SF_VIEWPORT_READY", nonce: nonce, blockId: "sf-blk-001" },
    { type: "SF_SELECT", nonce: nonce, blockId: "sf-blk-001<img src=x onerror=alert(1)>" },
    { type: "SF_SELECT", nonce: nonce, blockId: "sf-blk-12" },
    { type: "SF_SELECT", nonce: nonce, blockId: "sf-blk-abc" },
    { type: "SF_DESTROY", nonce: nonce, blockId: "sf-blk-001" },
    "plain-string-payload",
    42,
    null
  ];
  var i = 0;
  (function next() {
    if (i >= bad.length) {
      document.title = "NEG-DONE";
      return;
    }
    try {
      parent.postMessage(bad[i], parentOrigin);
    } catch (e) {
      // Родительское окно недоступно — сообщение не доставлено (тоже отказ).
    }
    i += 1;
    setTimeout(next, 120);
  })();
});
</script>
</body>
</html>`,
		"__sf-injector.js": `/* Приманка Шага 20: зарезервированный путь /__sf-injector.js обязан отдаваться
 * из Go/embed, а не из каталога превью. Если сервер отдаст этот файл,
 * исключение ниже появится в консоли браузера и провалит приёмку. */
throw new Error("decoy-injector-loaded");
`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(workDir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("запись фикстуры %s: %v", name, err)
		}
	}
	return workDir
}

// step20PreviewFrame возвращает свежий Page превью-iframe (rod): после
// переустановки src прежние дескрипторы устаревают, поэтому вызывается на
// каждом обращении к содержимому iframe.
func step20PreviewFrame(t *testing.T, page *rod.Page) *rod.Page {
	t.Helper()
	fEl, err := page.Element("iframe#preview")
	if err != nil {
		t.Fatalf("поиск iframe#preview: %v", err)
	}
	fPage, err := fEl.Frame()
	if err != nil {
		t.Fatalf("Frame() превью-iframe: %v", err)
	}
	return fPage
}

func TestStep20PreviewBridge(t *testing.T) {
	browserPath := requireBrowser(t)

	// Сентинел на хардкод-порту 8788 (src в web/index.html): iframe поначалу
	// загружает маркерную страницу сентинела, поэтому переустановка iframe.src
	// приложением на точный previewOrigin наблюдаема — потеря сброса оставила
	// бы iframe на сентинеле и приёмка моста невозможной. Занятый порт —
	// браузерный прогон пропускается (политика Шага 19).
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

	workDir := writeStep20Fixtures(t)

	// --- Стенд редактора: UI из embed.FS + heartbeat + JobsAPI (SSE-поток
	// /api/events обязателен: connectSSE приложения иначе получил бы 404).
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

	// GET /api/preview-config — зеркало cmd/siteforge.registerPreviewConfig:
	// nonce сессии превью и точный previewOrigin. Значения выставляются
	// тестовой горутиной после PreviewServer.Start() и защищены мьютексом:
	// обработчик вызывается из HTTP-горутины, поэтому happens-before через
	// мьютекс исключает гонку данных под -race.
	var preview *server.PreviewServer
	var previewOrigin string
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
		fmt.Fprintf(w, "{\"nonce\":%q,\"origin\":%q}\n", nonce, origin)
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

	// PreviewServer на случайном порту: точный origin выдаётся редактору через
	// /api/preview-config; CSP frame-ancestors разрешает встраивание в редактор.
	preview, err = server.NewPreviewServer("127.0.0.1:0", workDir, baseURL)
	if err != nil {
		t.Fatalf("NewPreviewServer: %v", err)
	}
	if err := preview.Start(); err != nil {
		t.Fatalf("PreviewServer.Start: %v", err)
	}
	previewOrigin = "http://" + preview.Addr()
	previewCfgMu.Lock()
	previewCfgNonce = preview.SessionNonce()
	previewCfgOriginV = previewOrigin
	previewCfgMu.Unlock()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		preview.Shutdown(ctx)
	})
	if strings.HasSuffix(previewOrigin, "/") {
		t.Fatalf("previewOrigin оканчивается на «/»: %q", previewOrigin)
	}

	// --- Стенд чужого origin: отдельный сервер evil-страницы, в которую
	// зашит РЕАЛЬНЫЙ nonce сессии превью — сообщения с валидной формой и
	// nonce, но чужим origin/source обязаны игнорироваться мостом.
	evilHTML := fmt.Sprintf(`<!doctype html>
<html lang="ru"><head><meta charset="utf-8"><title>evil</title></head>
<body><script>
(function () {
  var msgs = [
    { type: "SF_SELECT", nonce: %q, blockId: "sf-blk-999" },
    { type: "SF_HOVER", nonce: %q, blockId: "sf-blk-998" },
    { type: "SF_VIEWPORT_READY", nonce: %q },
    { type: "SF_SELECT", nonce: "wrong-nonce", blockId: "sf-blk-999" },
    { type: "SF_SELECT", nonce: %q, blockId: "sf-blk-999", extra: "evil" }
  ];
  var i = 0;
  (function next() {
    if (i >= msgs.length) {
      document.title = "EVIL-DONE";
      return;
    }
    try {
      parent.postMessage(msgs[i], %q);
    } catch (e) {
      // Родительское окно недоступно — сообщение не доставлено.
    }
    i += 1;
    setTimeout(next, 120);
  })();
})();
</script></body></html>`,
		preview.SessionNonce(), preview.SessionNonce(), preview.SessionNonce(), preview.SessionNonce(), baseURL)
	evilLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen evil-сервера: %v", err)
	}
	evilSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, evilHTML)
	})}
	go evilSrv.Serve(evilLn)
	evilURL := "http://" + evilLn.Addr().String()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		evilSrv.Shutdown(ctx)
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

	// domText/waitFor — опрос DOM с дедлайном (страница грузится асинхронно);
	// rod.Eval оборачивает выражение в (expr).apply(this, arguments).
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
	// frameTextEval — выражение в контексте превью-iframe с ретраями
	// (дескриптор frame устаревает во время навигации iframe).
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

	// 1. Цепочка «токен → ping → SSE» установлена: бейдж API ok.
	waitFor(30*time.Second, "бейдж API: ok", func() bool {
		return strings.Contains(domText(`document.getElementById("api-status").textContent`), "API: ok")
	})

	// 2. iframe.src переустановлен на ТОЧНЫЙ previewOrigin (хардкод в HTML —
	// 127.0.0.1:8788, previewOrigin — случайный порт: совпадение с
	// previewOrigin доказывает именно переустановку приложением).
	wantSrc := previewOrigin + "/"
	waitFor(30*time.Second, "iframe.src == точный previewOrigin", func() bool {
		return domText(`document.getElementById("preview").getAttribute("src")`) == wantSrc
	})
	// iframe реально загрузил фикстуру (не сентинел): заголовок документа.
	waitFor(30*time.Second, "iframe загрузил фикстуру Шага 20", func() bool {
		return frameTextEval(10*time.Second, `document.title`) == "Фикстура Шага 20"
	})

	// 3. sandbox-атрибут и тег инжектора с точными nonce/parent-origin.
	if got := domText(`document.getElementById("preview").getAttribute("sandbox")`); got != "allow-scripts allow-same-origin" {
		t.Errorf("sandbox iframe = %q, хочу %q", got, "allow-scripts allow-same-origin")
	}
	injRaw := frameTextEval(15*time.Second,
		`(function () {
			var s = document.querySelector('script[src="/__sf-injector.js"]');
			if (!s) return "MISSING";
			return JSON.stringify({ nonce: s.getAttribute("data-sf-nonce"), origin: s.getAttribute("data-sf-parent-origin") });
		})()`)
	if injRaw == "MISSING" || !strings.HasPrefix(injRaw, "{") {
		t.Fatalf("тег инжектора /__sf-injector.js в iframe не найден: %q", injRaw)
	}
	var inj struct {
		Nonce  string `json:"nonce"`
		Origin string `json:"origin"`
	}
	if err := json.Unmarshal([]byte(injRaw), &inj); err != nil {
		t.Fatalf("разбор атрибутов инжектора %q: %v", injRaw, err)
	}
	if inj.Nonce != preview.SessionNonce() {
		t.Errorf("data-sf-nonce = %q, хочу сессионный nonce превью", inj.Nonce)
	}
	if inj.Origin != baseURL {
		t.Errorf("data-sf-parent-origin = %q, хочу origin редактора %q", inj.Origin, baseURL)
	}
	// Инжектор отдаётся из Go/embed: приманка working/__sf-injector.js
	// игнорируется, контент — доверенный скрипт инспектора.
	resp, err := http.Get(previewOrigin + server.InjectorPath)
	if err != nil {
		t.Fatalf("GET %s: %v", server.InjectorPath, err)
	}
	injBodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	injBody := string(injBodyBytes)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("статус %s = %d, хочу 200", server.InjectorPath, resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/javascript") {
		t.Errorf("Content-Type %s = %q, хочу text/javascript", server.InjectorPath, ct)
	}
	if !strings.Contains(injBody, "SF_VIEWPORT_READY") || strings.Contains(injBody, "decoy-injector-loaded") {
		t.Errorf("%s отдаёт не доверенный Go/embed-инжектор (приманка или подмена)", server.InjectorPath)
	}

	// 4. SF_VIEWPORT_READY: #preview-status виден, #bridge-state — «готов».
	waitFor(30*time.Second, "мост готов (SF_VIEWPORT_READY)", func() bool {
		return domText(`JSON.stringify({ hidden: document.getElementById("preview-status").hidden, state: document.getElementById("bridge-state").textContent })`) ==
			`{"hidden":false,"state":"готов"}`
	})

	// 5. Реальное наведение и клик по блоку внутри iframe.
	fPage := step20PreviewFrame(t, page)
	blk2, err := fPage.Element("section.sf-blk-002")
	if err != nil {
		t.Fatalf("поиск блока sf-blk-002 в iframe: %v", err)
	}
	if err := blk2.Hover(); err != nil {
		t.Fatalf("наведение на sf-blk-002: %v", err)
	}
	waitFor(15*time.Second, "#hover-block == sf-blk-002", func() bool {
		return domText(`document.getElementById("hover-block").textContent`) == "sf-blk-002"
	})
	link, err := fPage.Element("section.sf-blk-002 a")
	if err != nil {
		t.Fatalf("поиск ссылки внутри sf-blk-002: %v", err)
	}
	if err := link.Click(proto.InputMouseButtonLeft, 1); err != nil {
		t.Fatalf("клик по ссылке внутри sf-blk-002: %v", err)
	}
	waitFor(15*time.Second, "#select-block == sf-blk-002 (класс selected)", func() bool {
		return domText(`JSON.stringify({ text: document.getElementById("select-block").textContent, selected: document.getElementById("select-block").classList.contains("selected") })`) ==
			`{"text":"sf-blk-002","selected":true}`
	})
	// Переход по ссылке перехвачен: iframe остался на фикстуре (донор не посещён).
	if got := frameTextEval(10*time.Second, `location.href`); got != wantSrc {
		t.Errorf("location iframe после клика = %q, хочу %q (перехват не сработал)", got, wantSrc)
	}

	// 6. Негативные кейсы A: чужой origin с ВАЛИДНЫМ nonce (evil-стенд).
	// Любое принятие таких сообщений изменило бы #select-block/#hover-block
	// на sf-blk-999/998 — проверяем неизменность DOM-статуса.
	injectEvil := fmt.Sprintf(`(function () {
		var f = document.createElement("iframe");
		f.id = "evil";
		f.src = %q + "/";
		f.style.cssText = "width:160px;height:80px;position:fixed;right:0;bottom:0";
		document.body.appendChild(f);
	})()`, evilURL)
	if _, err := page.Eval(`() => ` + injectEvil); err != nil {
		t.Fatalf("инъекция evil-iframe: %v", err)
	}
	time.Sleep(1500 * time.Millisecond) // очередь evil-сообщений (5 × 120ms) + запас
	assertBridgeUnchanged := func(stage string) {
		t.Helper()
		got := domText(`JSON.stringify({ hover: document.getElementById("hover-block").textContent, select: document.getElementById("select-block").textContent, selected: document.getElementById("select-block").classList.contains("selected"), state: document.getElementById("bridge-state").textContent })`)
		want := `{"hover":"sf-blk-002","select":"sf-blk-002","selected":true,"state":"готов"}`
		if got != want {
			t.Errorf("%s: DOM-статус моста изменился: %s (хотел %s)", stage, got, want)
		}
	}
	assertBridgeUnchanged("негативные сообщения чужого origin")
	if _, err := page.Eval(`() => { var f = document.getElementById("evil"); if (f) f.remove(); }`); err != nil {
		t.Fatalf("удаление evil-iframe: %v", err)
	}

	// 7. Негативные кейсы B: доверенный источник (origin+source верны), но
	// невалидные payload — неверный nonce, лишний ключ, blockId у
	// SF_VIEWPORT_READY, битый/инъекционный blockId, тип вне белого списка,
	// не-объектные payload. Навигация превью-iframe на negtest.html.
	if _, err := page.Eval(`() => { document.getElementById("preview").src = ` + fmt.Sprintf("%q", previewOrigin+"/negtest.html") + `; }`); err != nil {
		t.Fatalf("навигация iframe на negtest.html: %v", err)
	}
	waitFor(30*time.Second, "очередь негативных сообщений отправлена (NEG-DONE)", func() bool {
		return frameTextEval(10*time.Second, `document.title`) == "NEG-DONE"
	})
	time.Sleep(500 * time.Millisecond) // хвост очереди — запас на доставку
	assertBridgeUnchanged("негативные сообщения доверенного источника")
	// XSS-артефакты отсутствуют: вывод только через textContent, DOM не засорён.
	xss := domText(`JSON.stringify({ kids: document.getElementById("select-block").childElementCount, html: document.getElementById("select-block").innerHTML, hoverKids: document.getElementById("hover-block").childElementCount, bodyHasOnerror: document.body.innerHTML.indexOf("onerror") >= 0 })`)
	if !strings.Contains(xss, `"kids":0`) || !strings.Contains(xss, `"hoverKids":0`) ||
		!strings.Contains(xss, `"bodyHasOnerror":false`) || strings.Contains(xss, "<") {
		t.Errorf("XSS-артефакты в DOM после негативных сообщений: %s", xss)
	}

	// 8. Возврат к фикстуре и повторный выбор блока — состояние для скриншотов.
	if _, err := page.Eval(`() => { document.getElementById("preview").src = ` + fmt.Sprintf("%q", wantSrc) + `; }`); err != nil {
		t.Fatalf("возврат iframe на фикстуру: %v", err)
	}
	waitFor(30*time.Second, "повторная готовность моста после возврата", func() bool {
		return domText(`document.getElementById("bridge-state").textContent`) == "готов"
	})
	fPage = step20PreviewFrame(t, page)
	blk2, err = fPage.Element("section.sf-blk-002")
	if err != nil {
		t.Fatalf("поиск блока sf-blk-002 (повтор): %v", err)
	}
	if err := blk2.Hover(); err != nil {
		t.Fatalf("повторное наведение: %v", err)
	}
	waitFor(15*time.Second, "повторный #hover-block == sf-blk-002", func() bool {
		return domText(`document.getElementById("hover-block").textContent`) == "sf-blk-002"
	})

	// 9. Контрольные скриншоты: превью открыто, блок выбран.
	if err := os.MkdirAll(step20ShotsDir, 0o755); err != nil {
		t.Fatalf("каталог скриншотов %s: %v", step20ShotsDir, err)
	}
	shot, err := page.Screenshot(false, nil)
	if err != nil {
		t.Fatalf("скриншот desktop: %v", err)
	}
	shotPath := filepath.Join(step20ShotsDir, "step20-desktop-1440x900.png")
	if err := os.WriteFile(shotPath, shot, 0o644); err != nil {
		t.Fatalf("запись скриншота: %v", err)
	}
	if fi, err := os.Stat(shotPath); err == nil {
		t.Logf("скриншот desktop 1440x900: %s (%d байт)", shotPath, fi.Size())
	}
	if err := page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{
		Width: 390, Height: 844, DeviceScaleFactor: 1, Mobile: true,
	}); err != nil {
		t.Fatalf("вьюпорт 390x844: %v", err)
	}
	time.Sleep(500 * time.Millisecond) // даём переключению вьюпорта завершиться
	shot, err = page.Screenshot(false, nil)
	if err != nil {
		t.Fatalf("скриншот mobile: %v", err)
	}
	shotPath = filepath.Join(step20ShotsDir, "step20-mobile-390x844.png")
	if err := os.WriteFile(shotPath, shot, 0o644); err != nil {
		t.Fatalf("запись скриншота: %v", err)
	}
	if fi, err := os.Stat(shotPath); err == nil {
		t.Logf("скриншот mobile 390x844: %s (%d байт)", shotPath, fi.Size())
	}

	// 10. Приёмка «0 ошибок»: консоль чиста, ответов ≥ 400 у редактора нет.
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
