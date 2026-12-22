package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"siteforge/internal/ai"
	"siteforge/internal/config"
	"siteforge/internal/server"
	"siteforge/internal/storage"
)

const (
	// heartbeatInterval — период проверки watchdog'ом состояния heartbeat.
	heartbeatInterval = 5 * time.Second
	// heartbeatTimeout — допуск молчания фронтенда: окно считается
	// закрытым, если heartbeat не приходил дольше этого времени.
	heartbeatTimeout = 15 * time.Second
)

// heartbeatTracker — потокобезопасный счётчик heartbeat от фронтенда:
// серверный обработчик /heartbeat вызывает Beat(), watchdog сравнивает
// SilentFor() с допуском (Шаг 04, SPEC_v3.md §1).
type heartbeatTracker struct {
	lastNS atomic.Int64
}

// Beat фиксирует получение heartbeat от фронтенда.
func (h *heartbeatTracker) Beat() {
	h.lastNS.Store(time.Now().UnixNano())
}

// SilentFor возвращает длительность молчания фронтенда с последнего Beat().
func (h *heartbeatTracker) SilentFor() time.Duration {
	return time.Since(time.Unix(0, h.lastNS.Load()))
}

// heartbeatExpired — чистое решение watchdog'а: фронтенд замолчал дольше
// допуска (вынесено отдельно для юнит-тестов).
func heartbeatExpired(silent, timeout time.Duration) bool {
	return silent > timeout
}

// newUIMux строит маршрутизатор встроенного UI: статика из web/ и
// эндпоинт /heartbeat для контроля закрытия окна. Принимает fs.FS:
// в production — embed.FS, в тестах — os.DirFS корня репозитория.
func newUIMux(web fs.FS, beats *heartbeatTracker) (*http.ServeMux, error) {
	sub, err := fs.Sub(web, "web")
	if err != nil {
		return nil, fmt.Errorf("embed: не удалось выделить поддерево web/: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServerFS(sub))
	mux.HandleFunc("GET /heartbeat", func(w http.ResponseWriter, r *http.Request) {
		beats.Beat()
		w.WriteHeader(http.StatusNoContent)
	})
	return mux, nil
}

// registerPreviewConfig монтирует GET /api/preview-config (Шаг 20b): выдаёт
// редактору (web/js/bridge.js) сессионный nonce превью, точный previewOrigin
// для проверки postMessage из iframe и идентификатор проекта, к которому
// десктопный режим привязал превью (F2/UX-03: панели перестают быть inert
// без ручного ?project=; пустой project легален — проектов ещё нет).
// Префикс /api/ защищён APIServer'ом (X-SF-Token constant-time +
// Host/Origin), поэтому nonce не утекает на неавторизованные cross-origin
// запросы. Вызывать до APIServer.Start.
func registerPreviewConfig(mux *http.ServeMux, preview *server.PreviewServer, origin, project string) {
	mux.HandleFunc("GET /api/preview-config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, "{\"nonce\":%q,\"origin\":%q,\"project\":%q}\n", preview.SessionNonce(), origin, project)
	})
}

// newAIPool best-effort строит пул LLM-слотов (Шаг 21a): опрашивает
// GET {base_url}/models для заполнения model_id. Возвращает nil, если пул
// собрать нельзя (LLM-сервер не запущен или слот не сконфигурирован): AI-
// эндпоинты (предпросмотр инспектора, обезличивание мастера) тогда отвечают
// 503, остальные работают штатно. Ошибки AI не роняют запуск десктопного
// режима. Пул строится один раз и отдаётся и редактору блоков, и мастеру (22a).
func newAIPool(cfg *config.Config) *ai.Pool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, st := range config.AutoDetectProviders(ctx, cfg) {
		if st.Err != nil {
			fmt.Fprintf(os.Stderr, "siteforge: слот %q: %v\n", st.Provider, st.Err)
		}
	}
	pool, err := ai.NewPool(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "siteforge: пул LLM-слотов недоступен: %v\n", err)
		return nil
	}
	return pool
}

// newInspectorFromPool строит AI-редактор блоков из готового пула; nil-пул
// (LLM недоступен) — nil-редактор (предпросмотр патчей отвечает 503).
func newInspectorFromPool(pool *ai.Pool, mgr *storage.Manager) *ai.Editor {
	if pool == nil {
		return nil
	}
	ed, err := ai.NewEditor(pool, mgr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "siteforge: AI-редактор отключён: %v\n", err)
		return nil
	}
	return ed
}

// basicAuth — middleware обязательной Basic Auth (SPEC_v3.md §2:
// серверный режим не запускается без учёта). Сравнение учёток —
// constant-time (crypto/subtle).
func basicAuth(next http.Handler, user, pass string) http.Handler {
	wantUser := []byte(user)
	wantPass := []byte(pass)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUser, gotPass, ok := r.BasicAuth()
		if !ok ||
			subtle.ConstantTimeCompare([]byte(gotUser), wantUser) != 1 ||
			subtle.ConstantTimeCompare([]byte(gotPass), wantPass) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="SiteForge", charset="UTF-8"`)
			http.Error(w, "требуется аутентификация", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// startServer начинает слушать addr и отдаёт handler в горутине;
// возвращает сервер и слушатель (адрес может быть 127.0.0.1:0 — случайный порт).
func startServer(addr string, handler http.Handler) (*http.Server, net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("не удалось слушать %s: %w", addr, err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "siteforge: ошибка сервера: %v\n", err)
		}
	}()
	return srv, ln, nil
}
