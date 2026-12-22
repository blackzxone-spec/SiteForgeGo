package e2e

// Шаг 19 — приёмка каркаса UI и живого лога в настоящем браузере (Zero-Mock):
// APIServer (X-SF-Token + Host/Origin) + JobsAPI + jobs.Runner с реальным
// состоянием + PreviewServer на 8788 + встроенный UI из siteforge.WebFS.
//
//Headless-браузер (go-rod + $SITEFORGE_BROWSER) проверяет:
//  1. UI загружается из embed.FS и устанавливает SSE-соединение (бейдж «API: подключено»);
//  2. живой лог и прогресс демо-задачи видны в панели логов;
//  3. итоговый статус «завершена» появляется в списке задач после завершения;
//  4. 0 ошибок консоли и 0 ответов ≥ 400 у эндпоинтов редактора (журнал
//     перехватывает статусы всех ответов 8787).
//
// Контрольные скриншоты (desktop 1440x900 и mobile 390x844) сохраняются в
// /tmp/siteforge-step19-shots/ — артефакты визуальной сверки, НЕ в git.
// PreviewServer занимает порт 8788 (порт превью спецификации): при занятости
// браузерный прогон пропускается.

import (
	"context"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"

	"siteforge"
	"siteforge/internal/jobs"
	"siteforge/internal/scraper"
	"siteforge/internal/server"
)

// shotsDir — каталог контрольных скриншотов Шага 19 (вне репозитория).
const shotsDir = "/tmp/siteforge-step19-shots"

// statusRecorder — обёртка ResponseWriter для журнала ответов; метод Flush
// обязателен: SSE-обработчик JobsAPI проверяет http.Flusher.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func TestStep19UIShellLiveLog(t *testing.T) {
	browserPath := requireBrowser(t)

	// PreviewServer занимает 8788 (порт превью спецификации Шага 19): занятый
	// порт — браузерный прогон пропускается без отказа ворот качества.
	previewAddr := "127.0.0.1:8788"
	probe, err := net.Listen("tcp", previewAddr)
	if err != nil {
		t.Skipf("порт превью %s занят, браузерный прогон пропущен: %v", previewAddr, err)
	}
	probe.Close()

	if err := os.MkdirAll(shotsDir, 0o755); err != nil {
		t.Fatalf("каталог скриншотов %s: %v", shotsDir, err)
	}

	// --- Стенд: раннер задач (реальный state) → JobsAPI → APIServer.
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
	// проектов для селектора; стенд Шага 19 хранилища проектов не имеет —
	// зеркало отдаёт пустой список (журнал «0 ответов ≥ 400» не нарушается).
	mux.HandleFunc("GET /api/projects", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"projects":[]}`+"\n")
	})

	// GET /api/preview-config (Шаг 20b): web/app.js теперь всегда запрашивает
	// этот эндпоинт (initPreviewBridge); без маршрута журнал редактора
	// фиксировал бы 404. Стенд отдаёт реальные nonce и previewOrigin
	// PreviewServer (значения выставляются после Start, под мьютексом) —
	// проверка «0 ответов ≥ 400» не ослабляется.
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

	// Журнал ответов редактора: приёмка «0 ошибок/404» — любой ответ ≥ 400
	// от 8787 (статика, /session, /api/*) делает тест упавшим.
	var mu sync.Mutex
	var badResponses []string
	journal := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		mux.ServeHTTP(rec, r)
		if rec.status >= 400 {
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

	// PreviewServer на 8788: демо-страница working/, CSP frame-ancestors
	// разрешает встраивание в редактор (модель Шага 05).
	workDir := t.TempDir()
	demoPage := "<!doctype html><html lang=\"ru\"><head><meta charset=\"utf-8\"><title>Демо-превью</title></head>" +
		"<body><h1>SiteForge: демо-превью</h1><p>Рабочий каталог проекта.</p></body></html>"
	if err := os.WriteFile(filepath.Join(workDir, "index.html"), []byte(demoPage), 0o644); err != nil {
		t.Fatalf("запись демо-превью: %v", err)
	}
	preview, err := server.NewPreviewServer(previewAddr, workDir, baseURL)
	if err != nil {
		t.Fatalf("NewPreviewServer: %v", err)
	}
	if err := preview.Start(); err != nil {
		t.Fatalf("PreviewServer.Start: %v", err)
	}
	previewCfgMu.Lock()
	previewCfgNonce = preview.SessionNonce()
	previewCfgOriginV = "http://" + preview.Addr()
	previewCfgMu.Unlock()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		preview.Shutdown(ctx)
	})

	// --- Браузер: сессия, hooks консоли, desktop-вьюпорт.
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

	// Сборщик событий консоли: EachEvent возвращает блокирующую функцию —
	// её нужно вызывать в горутине; поток событий завершится с закрытием
	// браузерной сессии.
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

	// domText/waitFor — опрос DOM с дедлайном (страница грузится асинхронно).
	// rod.Eval оборачивает выражение в (expr).apply(this, arguments), поэтому
	// выражения передаются в функциональной форме «() => …».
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

	// 1. Цепочка «токен → ping → SSE» установлена: бейдж API подключено (WR-09).
	waitFor(30*time.Second, "бейдж API: подключено (SSE-соединение установлено)", func() bool {
		return strings.Contains(domText(`document.getElementById("api-status").textContent`), "API: подключено")
	})

	// 2. Демо-задача: живой лог и прогресс должны появиться в панели логов.
	spec := jobs.JobSpec{
		Kind:  "demo-step19",
		Label: "Демонстрационная задача Шага 19",
		Steps: []jobs.Step{
			{Name: "clone", Run: func(ctx context.Context, sc *jobs.StepContext) error {
				sc.Log("демо: клонирование страниц донора")
				for i := 1; i <= 3; i++ {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(400 * time.Millisecond):
					}
					if err := sc.Checkpoint(i, 3); err != nil {
						return err
					}
				}
				return nil
			}},
			{Name: "sanitize", Run: func(ctx context.Context, sc *jobs.StepContext) error {
				sc.Log("демо: санитизация и локализация ассетов")
				for i := 1; i <= 2; i++ {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(400 * time.Millisecond):
					}
					if err := sc.Checkpoint(i, 2); err != nil {
						return err
					}
				}
				return nil
			}},
		},
	}
	handle, err := runner.Submit(ctx, spec)
	if err != nil {
		t.Fatalf("Submit демо-задачи: %v", err)
	}

	waitFor(30*time.Second, "живой лог демо-задачи в панели UI", func() bool {
		return strings.Contains(domText(`document.getElementById("log-stream").textContent`), "демо: клонирование")
	})

	// Скриншот desktop: задача ещё выполняется — в кадре живой лог, строка
	// задачи и заполняющийся прогресс-бар.
	shot, err := page.Screenshot(false, nil)
	if err != nil {
		t.Fatalf("скриншот desktop: %v", err)
	}
	shotPath := filepath.Join(shotsDir, "step19-desktop-1440x900.png")
	if err := os.WriteFile(shotPath, shot, 0o644); err != nil {
		t.Fatalf("запись скриншота: %v", err)
	}
	t.Logf("скриншот desktop 1440x900: %s", shotPath)

	// 3. Состояние после завершения: итоговый статус виден в списке задач
	// (WR-03: русская метка «завершена», enum — в data-status бейджа).
	if err := handle.Wait(); err != nil {
		t.Fatalf("демо-задача завершилась ошибкой: %v", err)
	}
	waitFor(30*time.Second, "итоговый статус «завершена» в списке задач UI", func() bool {
		return strings.Contains(domText(`document.getElementById("jobs-list").textContent`), "завершена")
	})

	// Скриншот mobile 390x844: финальное состояние каркаса.
	if err := page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{
		Width: 390, Height: 844, DeviceScaleFactor: 1, Mobile: true,
	}); err != nil {
		t.Fatalf("вьюпорт 390x844: %v", err)
	}
	time.Sleep(300 * time.Millisecond) // даём переключению вьюпорта завершиться
	shot, err = page.Screenshot(false, nil)
	if err != nil {
		t.Fatalf("скриншот mobile: %v", err)
	}
	shotPath = filepath.Join(shotsDir, "step19-mobile-390x844.png")
	if err := os.WriteFile(shotPath, shot, 0o644); err != nil {
		t.Fatalf("запись скриншота: %v", err)
	}
	t.Logf("скриншот mobile 390x844: %s", shotPath)

	// 4. Приёмка «0 ошибок»: консоль чиста, ответов ≥ 400 у редактора нет.
	// Пауза: горутина сбора событий обязана доставить хвост консоли.
	time.Sleep(500 * time.Millisecond)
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
