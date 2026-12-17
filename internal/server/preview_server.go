package server

import (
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
type PreviewServer struct {
	addr       string
	root       string
	apiOrigin  string
	httpSrv    *http.Server
	actualAddr string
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
	return &PreviewServer{addr: addr, root: workingDir, apiOrigin: apiOrigin}, nil
}

// Addr возвращает фактический адрес слушателя (после Start).
func (s *PreviewServer) Addr() string {
	if s.actualAddr != "" {
		return s.actualAddr
	}
	return s.addr
}

// Handler возвращает обработчик превью: CSP-заголовок + раздача статики.
// http.Dir/http.FileServer гарантируют нормализацию путей: файлы вне
// working/ (path traversal) недоступны.
func (s *PreviewServer) Handler() http.Handler {
	files := http.FileServer(http.Dir(s.root))
	csp := "frame-ancestors " + s.apiOrigin
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", csp)
		files.ServeHTTP(w, r)
	})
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
