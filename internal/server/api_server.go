package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// tokenBytesLen — длина криптографического сессионного токена (256 бит).
const tokenBytesLen = 32

// APIServer — сервер API/редактора (127.0.0.1:8787): случайный
// криптографический сессионный токен X-SF-Token, проверка Host и Origin
// (блокировка межсайтовых запросов и DNS rebinding, SPEC_v3.md §2).
type APIServer struct {
	addr         string
	expectedHost string
	actualAddr   string
	token        string
	httpSrv      *http.Server
}

// NewAPIServer создаёт сервер API и генерирует сессионный токен при старте
// (crypto/rand, base64url без выравнивания).
func NewAPIServer(addr string) (*APIServer, error) {
	buf := make([]byte, tokenBytesLen)
	if _, err := rand.Read(buf); err != nil {
		return nil, fmt.Errorf("server: генерация сессионного токена: %w", err)
	}
	return &APIServer{
		addr:         addr,
		expectedHost: addr,
		token:        base64.RawURLEncoding.EncodeToString(buf),
	}, nil
}

// Token возвращает сессионный токен (передаётся UI при старте).
func (s *APIServer) Token() string { return s.token }

// Addr возвращает фактический адрес слушателя (после Start).
func (s *APIServer) Addr() string {
	if s.actualAddr != "" {
		return s.actualAddr
	}
	return s.addr
}

// Start слушает s.addr и обслуживает Handler, оборачивающий app middleware'ами.
// При порту 0 ожидаемый Host обновляется на фактический адрес слушателя.
func (s *APIServer) Start(app http.Handler) error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("server: API-сервер %s: %w", s.addr, err)
	}
	s.actualAddr = ln.Addr().String()
	s.expectedHost = s.actualAddr
	s.httpSrv = &http.Server{Handler: s.Handler(app), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := s.httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "server: ошибка API-сервера: %v\n", err)
		}
	}()
	return nil
}

// Shutdown корректно останавливает сервер.
func (s *APIServer) Shutdown(ctx context.Context) error {
	if s.httpSrv == nil {
		return nil
	}
	if err := s.httpSrv.Shutdown(ctx); err != nil {
		return fmt.Errorf("server: остановка API-сервера: %w", err)
	}
	return nil
}

// Handler возвращает корневой обработчик: middleware Host/Origin + сессионный
// токен + сервисные эндпоинты /session и /api/ping поверх приложения app.
func (s *APIServer) Handler(app http.Handler) http.Handler {
	return s.validateOrigin(s.tokenGate(app))
}

// validateOrigin блокирует межсайтовые запросы: Host обязан совпадать с
// адресом слушателя (защита от DNS rebinding: чужой домен, резолвящийся
// в 127.0.0.1, получит чужой Host), а Origin при наличии — равняться
// http://<expectedHost>. Origin: null (sandboxed iframe превью) блокируется.
func (s *APIServer) validateOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != s.expectedHost {
			http.Error(w, "некорректный Host", http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+s.expectedHost {
			http.Error(w, "некорректный Origin", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// tokenGate проверяет X-SF-Token для запросов к /api/ (constant-time
// сравнение), отдаёт точку выдачи токена /session и health-проверку /api/ping.
func (s *APIServer) tokenGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/session" && r.Method == http.MethodGet:
			// Выдача токена: защищена middleware Host/Origin (cross-site
			// токен не получит), токен для запроса не требуется.
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, "{\"token\":%q}\n", s.token)
		case strings.HasPrefix(r.URL.Path, "/api/"):
			if !s.validToken(r) {
				http.Error(w, "отсутствует или неверен сессионный токен", http.StatusUnauthorized)
				return
			}
			if r.URL.Path == "/api/ping" && r.Method == http.MethodGet {
				w.Write([]byte("pong"))
				return
			}
			next.ServeHTTP(w, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func (s *APIServer) validToken(r *http.Request) bool {
	got := r.Header.Get("X-SF-Token")
	if got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}
