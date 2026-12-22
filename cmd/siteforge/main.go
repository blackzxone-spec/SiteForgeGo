// Command siteforge — точка входа SiteForge Go: desktop-режим (окно в
// системном браузере) и server-режим (сервер/Docker с обязательной Basic
// Auth). Вшитый интерфейс берётся из корневого пакета siteforge.WebFS
// (//go:embed all:web, Шага 04).
package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"siteforge"
	"siteforge/internal/config"
	"siteforge/internal/jobs"
	"siteforge/internal/launcher"
	"siteforge/internal/scraper"
	"siteforge/internal/server"
	"siteforge/internal/storage"
)

const (
	// DefaultPort — порт серверного режима по умолчанию (SPEC_v3.md §2).
	DefaultPort = 8787
	// forbiddenPort — порт локального сервера инференса LLM; занят,
	// для серверов SiteForge запрещён (SPEC_v3.md §2, AGENTS.md §6).
	forbiddenPort = 8080
)

func main() {
	err := run(os.Args[1:], siteforge.WebFS)
	if errors.Is(err, flag.ErrHelp) {
		usage(os.Stdout)
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "siteforge:", err)
		os.Exit(1)
	}
}

// usage — справка по флагам CLI (выводим вручную: FlagSet создан
// с io.Discard, чтобы ошибки парсинга не засоряли тесты).
func usage(w io.Writer) {
	fmt.Fprint(w, `SiteForge Go — локальная платформа захвата и редактирования сайтов.

Использование:
  siteforge [флаги]

Флаги:
  --config путь     файл конфигурации (по умолчанию ~/.config/siteforge/config.json)
  --desktop         десктопный режим (по умолчанию): окно в системном браузере
  --server          серверный/Docker режим с обязательной Basic Auth
  --port число      порт серверного режима (по умолчанию 8787; 8080 запрещён)
  --auth-user имя   Basic Auth: имя пользователя (обязательно с --server)
  --auth-pass пароль Basic Auth: пароль (обязательно с --server)
`)
}

// run — корневая функция приложения (отделена от main ради тестируемости).
func run(args []string, web embed.FS) error {
	opts, err := parseOptions(args)
	if err != nil {
		return err
	}
	if opts.serverMode {
		return runServer(opts, web)
	}
	return runDesktop(opts, web)
}

type options struct {
	configPath string
	desktop    bool
	serverMode bool
	port       int
	authUser   string
	authPass   string
}

// parseOptions разбирает и валидирует флаги CLI. Режим по умолчанию —
// --desktop; --desktop и --server взаимоисключающи. Серверный режим
// требует обязательной Basic Auth (--auth-user и --auth-pass) и запрещает
// порт 8080 (занят локальным LLM).
func parseOptions(args []string) (*options, error) {
	fs := flag.NewFlagSet("siteforge", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		configPath string
		desktop    bool
		serverMode bool
		port       int
		authUser   string
		authPass   string
	)
	fs.StringVar(&configPath, "config", "", "путь к конфигу (по умолчанию ~/.config/siteforge/config.json)")
	fs.BoolVar(&desktop, "desktop", false, "десктопный режим (по умолчанию): окно в системном браузере")
	fs.BoolVar(&serverMode, "server", false, "серверный/Docker режим с обязательной Basic Auth")
	fs.IntVar(&port, "port", DefaultPort, "порт серверного режима")
	fs.StringVar(&authUser, "auth-user", "", "Basic Auth: имя пользователя (серверный режим)")
	fs.StringVar(&authPass, "auth-pass", "", "Basic Auth: пароль (серверный режим)")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if desktop && serverMode {
		return nil, errors.New("флаги --desktop и --server взаимоисключающи")
	}
	if !desktop && !serverMode {
		desktop = true // режим по умолчанию
	}

	opts := &options{
		configPath: configPath,
		desktop:    desktop,
		serverMode: serverMode,
		port:       port,
		authUser:   authUser,
		authPass:   authPass,
	}
	if err := opts.validate(); err != nil {
		return nil, err
	}
	return opts, nil
}

func (o *options) validate() error {
	if !o.serverMode {
		return nil
	}
	if o.port <= 0 || o.port > 65535 {
		return fmt.Errorf("--port %d: некорректный номер порта", o.port)
	}
	if o.port == forbiddenPort {
		return fmt.Errorf("порт %d запрещён для серверов SiteForge (занят локальным LLM, SPEC_v3.md §2)", forbiddenPort)
	}
	if o.authUser == "" {
		return errors.New("серверный режим требует --auth-user (Basic Auth обязательна, SPEC_v3.md §2)")
	}
	if o.authPass == "" {
		return errors.New("серверный режим требует --auth-pass (Basic Auth обязательна)")
	}
	return nil
}

// runServer — серверный/Docker режим: встроенный UI на --port под
// обязательной Basic Auth; graceful shutdown по SIGINT/SIGTERM.
func runServer(opts *options, web embed.FS) error {
	beats := &heartbeatTracker{}
	mux, err := newUIMux(web, beats)
	if err != nil {
		return err
	}
	handler := basicAuth(mux, opts.authUser, opts.authPass)

	addr := net.JoinHostPort("0.0.0.0", strconv.Itoa(opts.port))
	srv := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() {
		fmt.Fprintf(os.Stderr, "siteforge: серверный режим на %s (Basic Auth, пользователь %q)\n", addr, opts.authUser)
		err := srv.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()

	select {
	case err := <-serveErr:
		if err != nil {
			return fmt.Errorf("server: %w", err)
		}
		return nil
	case <-ctx.Done():
		fmt.Fprintln(os.Stderr, "siteforge: сигнал завершения — останавливаю сервер")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("server: сбой остановки: %w", err)
		}
		<-serveErr
		return nil
	}
}

// jobStateFile — имя файла состояния раннера задач (контракт internal/jobs,
// Шаги 18–19): хранится в каталоге данных рядом с projects/.
const jobStateFile = "job_state.json"

// selectStartupProject выбирает проект, к которому десктопный режим
// привязывает корень превью (working/) и донора (donor/): единственный
// проект хранилища либо последний обновлённый (персистентного «открытого
// проекта» нет; UpdatedAt — RFC3339 UTC, лексикографического сравнения
// достаточно; при равенстве — больший id, детерминизм). Пустая строка —
// проектов нет: превью получает пустой каталог-заглушку, UI показывает
// мастер создания. Нечитаемый проект в выбор не попадает.
func selectStartupProject(mgr *storage.Manager) (string, error) {
	entries, err := os.ReadDir(mgr.BaseDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	bestID, bestUpdated := "", ""
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		meta, err := mgr.ReadMeta(e.Name())
		if err != nil {
			continue
		}
		if meta.UpdatedAt > bestUpdated || (meta.UpdatedAt == bestUpdated && meta.ID > bestID) {
			bestID, bestUpdated = meta.ID, meta.UpdatedAt
		}
	}
	return bestID, nil
}

// runDesktop — десктопный режим: API-сервер на cfg.ui_addr (сессионный
// токен, проверки Host/Origin, встроенный фронтенд), preview-сервер на
// cfg.preview_addr (:8788) и окно в системном браузере с изолированным
// профилем.
func runDesktop(opts *options, web embed.FS) error {
	cfg, err := config.Load(opts.configPath)
	if err != nil {
		return err
	}

	beats := &heartbeatTracker{}
	uiMux, err := newUIMux(web, beats)
	if err != nil {
		return err
	}

	// Шаг 19: раннер фоновых задач и эндпоинты управления/SSE живого лога
	// на том же маршрутизаторе (префикс /api/ наследует X-SF-Token и
	// Host/Origin от APIServer). Состояние задач — job_state.json в каталоге
	// данных рядом с projects/; каталог создаст storage.WriteJSONAtomic при
	// первой записи.
	mgr, err := storage.NewManager(false)
	if err != nil {
		return fmt.Errorf("desktop: хранилище проектов: %w", err)
	}
	runner, err := jobs.NewRunner(filepath.Join(filepath.Dir(mgr.BaseDir), jobStateFile))
	if err != nil {
		return fmt.Errorf("desktop: раннер задач: %w", err)
	}
	server.NewJobsAPI(runner).Register(uiMux)

	// P1-3 (v1.0.1): создание проекта и запуск захвата донора
	// (storage.Manager.Init, scraper.Capture через jobs.Runner). Регистрация
	// до APIServer.Start: маршруты /api/* наследуют X-SF-Token и Host/Origin.
	// scraper.Capture инжектируется в server пакетом функцией: server не
	// импортирует scraper (тесты краулера импортируют server — иначе
	// import cycle; см. комментарий server.CaptureFunc).
	captureDonor := func(ctx context.Context, target, outDir string) ([]string, int, error) {
		res, err := scraper.Capture(ctx, scraper.CaptureOptions{
			URL:     target,
			OutDir:  outDir,
			Browser: scraper.BrowserOptions{Headless: true},
		})
		if err != nil {
			return nil, 0, err
		}
		return res.Warnings, len(res.WrittenPaths), nil
	}
	server.NewProjectsAPI(mgr, runner, captureDonor).Register(uiMux)

	// Шаг 21a: эндпоинты панели правки блока (состояние блока sf-blk-XXX,
	// предпросмотр и применение AI-патча с проверкой base_rev, прямые
	// детерминированные правки, загрузка изображений, Undo/Redo). AI-редактор
	// строится best-effort: при недоступном слоте worker предпросмотр патчей
	// отвечает 503, остальные эндпоинты работают. Регистрация до APIServer.Start:
	// маршруты /api/* наследуют X-SF-Token и Host/Origin от APIServer'а.
	aiPool := newAIPool(cfg)
	server.NewInspectorAPI(mgr, newInspectorFromPool(aiPool, mgr)).Register(uiMux)

	// Шаг 22a: эндпоинты мастера профиля школы и панели аудита (профиль,
	// запуск обезличивания через jobs.Runner, сводка фактов/ассетов/ссылок с
	// индикатором Deploy Gate, мутации под контролем base_rev). Регистрация
	// до APIServer.Start: маршруты /api/* наследуют X-SF-Token и Host/Origin.
	// Без LLM (aiPool == nil) запуск обезличивания отвечает 503, запуск не
	// ломается; без активного проекта маршруты отвечают 404.
	server.NewWizardAPI(mgr, runner, aiPool).Register(uiMux)

	// Шаг 23a: Split-View API — конфигурация сравнения «ДО / ПОСЛЕ» и запуск
	// визуальной регрессии (internal/analyzer). Регистрация до APIServer.Start:
	// маршруты /api/* наследуют X-SF-Token и Host/Origin.
	server.NewSplitViewAPI(mgr).Register(uiMux)

	// Шаг 24a: SEO API (slug страниц, мета-теги, детектор остатков домена
	// донора) и API настроек ИИ-слотов (base_url/api_key/model_id, список
	// моделей, проверка соединения со счётчиком токенов; api_key маскируется
	// в ответах). Регистрация до APIServer.Start: маршруты /api/* наследуют
	// X-SF-Token и Host/Origin.
	server.NewSEOAPI(mgr).Register(uiMux)
	if cfgPath, resolveErr := config.ResolvePath(opts.configPath); resolveErr != nil {
		fmt.Fprintf(os.Stderr, "siteforge: API настроек ИИ отключён (путь к конфигурации недоступен): %v\n", resolveErr)
	} else {
		server.NewAISettingsAPI(cfgPath).Register(uiMux)
	}

	// Шаг 28b: эндпоинты деплоя — продакшн-сборка с Deploy Gate и SSH-выкладка
	// с откатом (internal/deploy). Регистрация до APIServer.Start: маршруты
	// /api/* наследуют X-SF-Token и Host/Origin.
	server.NewDeployAPI(mgr).Register(uiMux)

	// Шаг 20b/F2: preview-сервер (:8788) и передача сессионных параметров
	// редактору. Корень превью и донор привязаны к выбранному проекту
	// (единственный/последний обновлённый): working/ выбранного проекта —
	// корень превью, donor/ — read-only корень /__sf-donor/. Проектов нет —
	// пустой каталог-заглушка (UI показывает мастер создания).
	// shortcut: корень превью фиксируется при старте; смена проекта в UI
	// (?project=) перенацеливает панели, но не iframe — пересоздание root
	// при смене проекта требует SetRoot превью-сервера (отдельный шаг).
	project, err := selectStartupProject(mgr)
	if err != nil {
		return fmt.Errorf("desktop: выбор проекта превью: %w", err)
	}
	previewRoot := filepath.Join(filepath.Dir(mgr.BaseDir), "preview")
	if project != "" {
		previewRoot = filepath.Join(mgr.ProjectDir(project), storage.DirWorking)
	}
	if err := os.MkdirAll(previewRoot, 0o755); err != nil {
		return fmt.Errorf("desktop: каталог превью: %w", err)
	}
	previewSrv, err := server.NewPreviewServer(cfg.PreviewAddr, previewRoot, "http://"+cfg.UIAddr)
	if err != nil {
		return fmt.Errorf("desktop: preview-сервер: %w", err)
	}
	if project != "" {
		// P2-8: отдача превью сериализуется с Undo/Redo (restore переименовывает
		// working/): читатель iframe не получит ENOENT в окне переименования.
		previewSrv.SetReadLock(func() { mgr.ReadLock(project) }, func() { mgr.ReadUnlock(project) })
	}
	// Read-only корень донора /__sf-donor/ — donor/ выбранного проекта
	// (пустой каталог легален: маршрут тогда отдаёт 404 на файлы).
	if project != "" {
		donor := filepath.Join(mgr.ProjectDir(project), storage.DirDonor)
		if info, statErr := os.Stat(donor); statErr == nil && info.IsDir() {
			if err := previewSrv.SetDonorDir(donor); err != nil {
				return fmt.Errorf("desktop: каталог донора: %w", err)
			}
		}
	}
	if err := previewSrv.Start(); err != nil {
		return fmt.Errorf("desktop: preview-сервер на %s: %w", cfg.PreviewAddr, err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if shutdownErr := previewSrv.Shutdown(shutdownCtx); shutdownErr != nil {
			fmt.Fprintf(os.Stderr, "siteforge: сбой остановки preview-сервера: %v\n", shutdownErr)
		}
	}()
	// /api/preview-config: nonce + точный previewOrigin + проект превью
	// для bridge.js (префикс /api/ под X-SF-Token и Host/Origin APIServer'ом).
	registerPreviewConfig(uiMux, previewSrv, "http://"+previewSrv.Addr(), project)

	apiSrv, err := server.NewAPIServer(cfg.UIAddr)
	if err != nil {
		return fmt.Errorf("desktop: API-сервер: %w", err)
	}
	if err := apiSrv.Start(uiMux); err != nil {
		return fmt.Errorf("desktop: API-сервер на %s: %w", cfg.UIAddr, err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if shutdownErr := apiSrv.Shutdown(shutdownCtx); shutdownErr != nil {
			fmt.Fprintf(os.Stderr, "siteforge: сбой остановки API-сервера: %v\n", shutdownErr)
		}
	}()

	browserPath, err := launcher.FindBrowser(cfg.BrowserPath)
	if err != nil {
		return err
	}
	profileDir, err := launcher.NewProfileDir()
	if err != nil {
		return fmt.Errorf("desktop: временный профиль: %w", err)
	}
	defer func() {
		if removeErr := launcher.RemoveProfileDir(profileDir); removeErr != nil {
			fmt.Fprintf(os.Stderr, "siteforge: %v\n", removeErr)
		}
	}()

	appURL := "http://" + cfg.UIAddr
	args, err := launcher.BuildArgs(profileDir, appURL, cfg.ExtraFlags)
	if err != nil {
		return err
	}
	cmd, err := launcher.Start(browserPath, args)
	if err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "siteforge: десктопный режим: %s (браузер %s, профиль %s)\n", appURL, browserPath, profileDir)
	return waitDesktop(cmd, beats)
}

// waitDesktop ожидает завершения окна браузера: cmd.Wait() в горутине +
// heartbeat-контроль от фронтенда. Если фронтенд замолчал дольше допуска
// (окно закрыто вне контроля процесса), браузер завершается принудительно.
// SIGINT/SIGTERM от пользователя — чистый выход с кодом 0.
func waitDesktop(cmd *exec.Cmd, beats *heartbeatTracker) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	beats.Beat() // допуск отсчитываем от момента запуска процесса
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			killBrowser(cmd)
			<-done
			return nil
		case <-ticker.C:
			if heartbeatExpired(beats.SilentFor(), heartbeatTimeout) {
				killBrowser(cmd)
				<-done
				return fmt.Errorf("desktop: heartbeat фронтенда прерван (допуск %v) — окно закрыто", heartbeatTimeout)
			}
		}
	}
}

// killBrowser best-effort завершает процесс браузера; результат Wait()
// забирает вызывающий код, зомби не остаётся. Ошибку уже завершившегося
// процесса намеренно не обрабатываем: цель — остановить процесс.
func killBrowser(cmd *exec.Cmd) {
	if cmd.Process != nil {
		cmd.Process.Kill()
	}
}
