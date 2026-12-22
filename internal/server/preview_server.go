package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// DonorPath — префикс зарезервированного read-only маршрута донора
// (Шаг 23a): отдаётся из каталога donor/ проекта (SetDonorDir) без инжекции
// /__sf-injector.js; если donor-корень не задан — 404.
const DonorPath = "/__sf-donor"

// PreviewServer — превью клонированного сайта (127.0.0.1:8788): отдаёт
// ТОЛЬКО статические файлы каталога working/ текущего проекта и навязывает
// Content-Security-Policy: frame-ancestors, разрешающий встраивание в
// <iframe> исключительно редактору (SPEC_v3.md §2). Прочего контента,
// кроме статики, сервер не отдаёт и не исполняет.
//
// Шаг 20a: HTML-страницы превью дополняются доверенным инжектором
// (InjectorPath, Go/embed) с криптографическим sessionNonce текущей сессии;
// CSP-граница и изоляция от APIServer (:8787) сохраняются — инжектор
// подключается только здесь и не меняет заголовков безопасности.
type PreviewServer struct {
	addr         string
	root         string
	donorDir     string
	apiOrigin    string
	sessionNonce string
	httpSrv      *http.Server
	actualAddr   string
	// readAcquire/readRelease — парная координация отдаваемым из working/
	// файлам с мутациями проекта (P2-8): захват под per-project RLock
	// storage.Manager, чтобы restore (Undo/Redo) не переименовывал working/
	// во время served-чтения. nil (по умолчанию) — отдача без координации.
	readAcquire func()
	readRelease func()
}

// NewPreviewServer создаёт сервер превью для каталога working/ проекта;
// apiOrigin — origin редактора для заголовка CSP frame-ancestors
// (например, "http://127.0.0.1:8787").
func NewPreviewServer(addr, workingDir, apiOrigin string) (*PreviewServer, error) {
	info, err := os.Stat(workingDir)
	if err != nil {
		return nil, fmt.Errorf("server: каталог превью %s: %w", workingDir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("server: каталог превью %s не является каталогом", workingDir)
	}
	if apiOrigin == "" {
		return nil, errors.New("server: превью: не задан origin API для CSP frame-ancestors")
	}
	nonce, err := newSessionNonce()
	if err != nil {
		return nil, err
	}
	return &PreviewServer{addr: addr, root: workingDir, apiOrigin: apiOrigin, sessionNonce: nonce}, nil
}

// SessionNonce возвращает криптографический nonce текущей сессии превью:
// тот жеnonce редактор (bridge.js, Шаг 20b) сверяет с event.data.nonce
// входящих postMessage-сообщений из preview-iframe.
func (s *PreviewServer) SessionNonce() string { return s.sessionNonce }

// SetDonorDir задаёт read-only корень донора (каталог donor/ проекта,
// Шаг 23a): файлы доступны по маршруту DonorPath без инжекции инспектора.
// Пустая строка отключает маршрут (404). Вызывать до Start.
func (s *PreviewServer) SetDonorDir(dir string) error {
	if dir == "" {
		s.donorDir = ""
		return nil
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("server: каталог донора %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("server: каталог донора %s не является каталогом", dir)
	}
	s.donorDir = dir
	return nil
}

// SetReadLock задаёт координацию чтений превью с мутациями проекта (P2-8):
// acquire вызывается на каждый запрос перед отдачей статики working/,
// release — по её завершении (обычно mgr.ReadLock/mgr.ReadUnlock выбранного
// проекта). Вызвать до Start; оба аргумента задаются парой или оба nil.
func (s *PreviewServer) SetReadLock(acquire, release func()) {
	if acquire == nil || release == nil {
		s.readAcquire, s.readRelease = nil, nil
		return
	}
	s.readAcquire, s.readRelease = acquire, release
}

// withReadLock выполняет fn под захватом чтения, если он задан (P2-8).
func (s *PreviewServer) withReadLock(fn func()) {
	if s.readAcquire != nil {
		s.readAcquire()
		defer s.readRelease()
	}
	fn()
}

// Addr возвращает фактический адрес слушателя (после Start).
func (s *PreviewServer) Addr() string {
	if s.actualAddr != "" {
		return s.actualAddr
	}
	return s.addr
}

// Handler возвращает обработчик превью: CSP-заголовок + раздача статики +
// инжекция доверенного скрипта инспектора в HTML-страницы (Шаг 20a).
// http.Dir/http.FileServer гарантируют нормализацию путей: файлы вне
// working/ (path traversal) недоступны. Зарезервированный путь InjectorPath
// отдаётся из Go/embed и имеет приоритет над файлами каталога превью.
func (s *PreviewServer) Handler() http.Handler {
	files := http.FileServer(http.Dir(s.root))
	csp := "frame-ancestors " + s.apiOrigin
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// no-store обязателен: валидация только по Last-Modified (секундная
		// гранулярность) не гарантирует свежий CSS после Undo — мутация и
		// откат попадают в одну секунду, браузер получает 304 и оставляет
		// устаревшее правило цвета в iframe.
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", csp)
		if r.URL.Path == InjectorPath {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			w.Write(injectorScript)
			return
		}
		// Маршрут донора (Шаг 23a): строго read-only статика каталога donor/,
		// БЕЗ инжекции инспектора; path traversal исключён http.Dir (нормализация
		// и отказ на ".."), Cache-Control: no-store и CSP как у превью.
		if r.URL.Path == DonorPath || strings.HasPrefix(r.URL.Path, DonorPath+"/") {
			if s.donorDir == "" {
				http.NotFound(w, r)
				return
			}
			if r.URL.Path == DonorPath {
				http.Redirect(w, r, DonorPath+"/", http.StatusMovedPermanently)
				return
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				http.Error(w, "метод не поддерживается", http.StatusMethodNotAllowed)
				return
			}
			donor := http.FileServer(http.Dir(s.donorDir))
			http.StripPrefix(DonorPath+"/", donor).ServeHTTP(w, r)
			return
		}
		if !isInjectablePreviewPath(r.URL.Path) || r.Method != http.MethodGet {
			s.withReadLock(func() { files.ServeHTTP(w, r) })
			return
		}
		// HTML-страницы буферизуются для инжекции тега скрипта; объём страниц
		// превью ограничен рабочими копиями локального захвата.
		bw := &bufferedWriter{hdr: w.Header(), Body: &bytes.Buffer{}}
		s.withReadLock(func() { files.ServeHTTP(bw, r) })
		status := bw.status
		if status == 0 {
			status = http.StatusOK
		}
		if status != http.StatusOK {
			// Ошибочные ответы (404 и т.п.) не видоизменяются.
			w.WriteHeader(status)
			w.Write(bw.Body.Bytes())
			return
		}
		body := InjectInjectorScript(bw.Body.Bytes(), s.sessionNonce, s.apiOrigin)
		// Длина тела изменилась инжекцией — заголовок Content-Length от
		// http.ServeContent устарел; пересчитываем (nil — чанкированный режим).
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.WriteHeader(status)
		w.Write(body)
	})
}

// bufferedWriter перехватывает тело ответа http.FileServer для постобработки;
// заголовки пишутся напрямую в исходный ResponseWriter.
type bufferedWriter struct {
	hdr    http.Header
	Body   *bytes.Buffer
	status int
}

func (b *bufferedWriter) Header() http.Header { return b.hdr }

func (b *bufferedWriter) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.Body.Write(p)
}

func (b *bufferedWriter) WriteHeader(status int) {
	if b.status == 0 {
		b.status = status
	}
}

// Start слушает s.addr и обслуживает Handler.
func (s *PreviewServer) Start() error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("server: preview-сервер %s: %w", s.addr, err)
	}
	s.actualAddr = ln.Addr().String()
	s.httpSrv = &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := s.httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "server: ошибка preview-сервера: %v\n", err)
		}
	}()
	return nil
}

// Shutdown корректно останавливает сервер.
func (s *PreviewServer) Shutdown(ctx context.Context) error {
	if s.httpSrv == nil {
		return nil
	}
	if err := s.httpSrv.Shutdown(ctx); err != nil {
		return fmt.Errorf("server: остановка preview-сервера: %w", err)
	}
	return nil
}
