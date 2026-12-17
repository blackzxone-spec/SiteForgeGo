// Package fixtures — тестовые стенды парсерных тестов SiteForge Go (Шаг 06):
// локальные сайты-фикстуры из testdata/fixtures и тестовый HTTP-сервер с
// явным разрешением тестового контура.
//
// Примечание: спецификация Шага 06 указывает целевой файл testdata/server_helper.go,
// однако тулчейн Go полностью игнорирует каталог testdata/ (Go-файлы там не
// компилируются, не проходят go vet и не могут импортироваться). Мёртвый хелпер
// нарушал бы правило Zero-Mock, поэтому работающий хелпер живёт в этом пакете
// (компилируется, проверяется, покрыт тестами), а сами фикстуры — HTML/CSS/SVG —
// остаются в testdata/fixtures/, где им и место по конвенции Go.
package fixtures

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"siteforge/internal/server"
)

const (
	// TestAllowCIDR — явное разрешение тестового контура: loopback локального
	// сервера фикстур. Разрешение выдаётся только внутри тестового хелпера;
	// дефолт SSRFChecker для продакшена не ослабляется (требование Шага 06).
	TestAllowCIDR = "127.0.0.1/32"

	// ApiKeyHeader / ApiKeyValue — кастомный заголовок закрытого API фикстуры
	// api_hydrated (сценарий REVERSE_ENGINEERING.md).
	ApiKeyHeader = "X-Course-Api-Key"
	ApiKeyValue  = "fixture-key-777"

	// ApiCoursesPath — закрытый эндпоинт списка курсов.
	ApiCoursesPath = "/api/courses"

	// clientTimeout — таймаут SSRF-клиента тестового контура.
	clientTimeout = 5 * time.Second
)

// Names — имена сайтов-фикстур (Шаг 06).
var Names = []string{"static_school", "spa_cssom", "lazy_media", "api_hydrated"}

// FixtureRoot возвращает абсолютный путь к testdata/fixtures.
// Путь вычисляется от расположения исходника хелпера, а не от рабочего
// каталога процесса, поэтому работает при запуске тестов из любого места.
func FixtureRoot() (string, error) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		return "", fmt.Errorf("fixtures: не удалось определить путь к исходнику хелпера")
	}
	// thisFile = <root>/internal/fixtures/fixtures.go
	root := filepath.Dir(filepath.Dir(filepath.Dir(thisFile)))
	return filepath.Join(root, "testdata", "fixtures"), nil
}

// Server — тестовый HTTP-сервер фикстуры вместе с SSRF-клиентом тестового контура.
type Server struct {
	t    testing.TB
	http *httptest.Server
	name string
}

// Start поднимает тестовый сервер для указанной фикстуры. Для api_hydrated
// дополнительно обслуживается закрытый API ApiCoursesPath (кастомный заголовок
// обязателен; без него — 401). Сервер закрывается автоматически через t.Cleanup.
func Start(t testing.TB, name string) *Server {
	t.Helper()
	root, err := FixtureRoot()
	if err != nil {
		t.Fatalf("fixtures: FixtureRoot: %v", err)
	}
	dir := filepath.Join(root, name)
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("fixtures: каталог фикстуры %q: %v", name, err)
	}

	var handler http.Handler = http.FileServer(http.Dir(dir))
	if name == "api_hydrated" {
		handler = withCoursesAPI(handler)
	}

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Server{t: t, http: srv, name: name}
}

// Name — имя фикстуры.
func (s *Server) Name() string { return s.name }

// URL — адрес поднятого сервера (scheme://host:port).
func (s *Server) URL() string { return s.http.URL }

// Client возвращает SSRF-safe клиент с явным разрешением тестового контура
// (TestAllowCIDR). Клиент без такого разрешения запросы к серверу фикстур
// заблокирует — это проверяется тестом TestTestContourPermissionIsExplicit.
func (s *Server) Client() *http.Client {
	s.t.Helper()
	client, err := NewTestClient(clientTimeout)
	if err != nil {
		s.t.Fatalf("fixtures: SSRF-клиент тестового контура: %v", err)
	}
	return client
}

// withCoursesAPI оборачивает раздачу файлов фикстуры закрытым API курсов.
func withCoursesAPI(files http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+ApiCoursesPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		payload := any(map[string]any{"courses": fixtureCourses()})
		if r.Header.Get(ApiKeyHeader) != ApiKeyValue {
			payload = map[string]string{"error": "unauthorized"}
			w.WriteHeader(http.StatusUnauthorized)
		}
		body, err := json.Marshal(payload)
		if err != nil {
			// json.Marshal литералов не ошибкивается; ветка — для полноты обработки ошибок.
			http.Error(w, "fixtures: внутренняя ошибка", http.StatusInternalServerError)
			return
		}
		// Ошибку записи в ResponseWriter не проверяем: при обрыве соединения
		// клиент уже недоступен, а httptest не даёт канала отчёта обработчику
		// (стандартная конвенция net/http).
		w.Write(body)
	})
	mux.Handle("/", files)
	return mux
}

// fixtureCourses — данные закрытого API фикстуры api_hydrated.
func fixtureCourses() []map[string]any {
	return []map[string]any{
		{"id": 1, "title": "Математика: подготовка к ОГЭ", "teacher": "Мария Соколова", "price": "4 900 ₽/месяц"},
		{"id": 2, "title": "Python: основы программирования", "teacher": "Иван Петров", "price": "5 900 ₽/месяц"},
		{"id": 3, "title": "Английский язык: Speaking Club", "teacher": "Анна Смирнова", "price": "4 500 ₽/месяц"},
	}
}

// NewTestClient возвращает SSRF-safe http.Client с явным разрешением
// тестового контура (loopback локального сервера фикстур). Дефолт
// SSRFChecker для продакшена не ослабляется: разрешение выдаётся только здесь —
// внутри тестового хелпера (требование Шага 06).
func NewTestClient(timeout time.Duration) (*http.Client, error) {
	checker := server.NewSSRFChecker()
	if err := checker.Allow(TestAllowCIDR); err != nil {
		return nil, fmt.Errorf("fixtures: разрешение тестового контура: %w", err)
	}
	return checker.Client(timeout), nil
}
