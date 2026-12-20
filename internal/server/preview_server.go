package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)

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
	apiOrigin    string
	sessionNonce string
	httpSrv      *http.Server
	actualAddr   string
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
		if !isInjectablePreviewPath(r.URL.Path) || r.Method != http.MethodGet {
			files.ServeHTTP(w, r)
			return
		}
		// HTML-страницы буферизуются для инжекции тега скрипта; объём страниц
		// превью ограничен рабочими копиями локального захвата.
		bw := &bufferedWriter{hdr: w.Header(), Body: &bytes.Buffer{}}
		files.ServeHTTP(bw, r)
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
