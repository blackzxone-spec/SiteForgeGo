package fixtures

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"siteforge/internal/server"
)

// TestFixtureRoot проверяет, что корень фикстур разрешается от исходника
// хелпера и содержит все четыре каталога фикстур.
func TestFixtureRoot(t *testing.T) {
	root, err := FixtureRoot()
	if err != nil {
		t.Fatalf("FixtureRoot: %v", err)
	}
	for _, name := range Names {
		info, err := os.Stat(filepath.Join(root, name))
		if err != nil || !info.IsDir() {
			t.Errorf("каталог фикстуры %q: %v", name, err)
		}
	}
}

// TestAllFixturesAvailable проверяет приёмку Шага 06: каждая фикстура
// доступна через тестовый сервер и содержит характерные маркеры.
func TestAllFixturesAvailable(t *testing.T) {
	if len(Names) != 4 {
		t.Fatalf("ожидалось 4 фикстуры, получено %d", len(Names))
	}
	markers := map[string]string{
		"static_school": "Школа «Умник»",
		"spa_cssom":     "insertRule",
		"lazy_media":    "data-original",
		"api_hydrated":  ApiKeyHeader,
	}
	for _, name := range Names {
		t.Run(name, func(t *testing.T) {
			s := Start(t, name)
			resp, err := s.Client().Get(s.URL() + "/")
			if err != nil {
				t.Fatalf("GET /: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("код ответа: получен %d, ожидался %d", resp.StatusCode, http.StatusOK)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("чтение тела: %v", err)
			}
			if !strings.Contains(string(body), markers[name]) {
				t.Errorf("маркер %q не найден в %s/index.html", markers[name], name)
			}
		})
	}
}

// TestStaticSchoolAssets проверяет доступность CSS, логотипа и изображений
// статической фикстуры (ресурсы для локализации Шага 08).
func TestStaticSchoolAssets(t *testing.T) {
	s := Start(t, "static_school")
	paths := []string{
		"/style.css", "/logo.svg",
		"/images/hero-bg.svg", "/images/math-320.svg", "/images/math-640.svg",
		"/images/code-320.svg", "/images/english-320.svg",
	}
	client := s.Client()
	for _, p := range paths {
		resp, err := client.Get(s.URL() + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: код %d, ожидался 200", p, resp.StatusCode)
		}
	}
}

// TestLazyMediaAssetChain проверяет всю цепочку ресурсов ленивой фикстуры:
// CSS с @import, шрифты, изображения, webp-двойник и SVG-спрайт.
func TestLazyMediaAssetChain(t *testing.T) {
	s := Start(t, "lazy_media")
	paths := []string{
		"/styles/main.css", "/styles/extra.css",
		"/fonts/font.woff2", "/sprite.svg",
		"/images/hero.svg", "/images/hero-mobile.svg", "/images/hero.webp", "/images/hero-bg.svg",
		"/images/student-320.svg", "/images/student-640.svg",
		"/images/course-320.svg", "/images/course-640.svg",
		"/images/pattern.svg", "/images/dots.svg",
		"/logo.svg",
	}
	client := s.Client()
	for _, p := range paths {
		resp, err := client.Get(s.URL() + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: код %d, ожидался 200", p, resp.StatusCode)
		}
	}

	// main.css действительно подключает extra.css через @import.
	resp, err := client.Get(s.URL() + "/styles/main.css")
	if err != nil {
		t.Fatalf("GET main.css: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("чтение main.css: %v", err)
	}
	if !strings.Contains(string(body), "@import") {
		t.Error("main.css не содержит @import")
	}
}

// TestApiHydratedClosedAPI проверяет закрытый API фикстуры api_hydrated:
// без кастомного заголовка и с неверным — 401, с верным — 200 и три курса.
func TestApiHydratedClosedAPI(t *testing.T) {
	s := Start(t, "api_hydrated")
	client := s.Client()
	url := s.URL() + ApiCoursesPath

	cases := []struct {
		name   string
		header string
		want   int
	}{
		{"без заголовка", "", http.StatusUnauthorized},
		{"неверный заголовок", "wrong-key", http.StatusUnauthorized},
		{"верный заголовок", ApiKeyValue, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, url, nil)
			if err != nil {
				t.Fatalf("запрос: %v", err)
			}
			if tc.header != "" {
				req.Header.Set(ApiKeyHeader, tc.header)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("код ответа: получен %d, ожидался %d", resp.StatusCode, tc.want)
			}
			if tc.want != http.StatusOK {
				return
			}
			var payload struct {
				Courses []struct {
					ID      int    `json:"id"`
					Title   string `json:"title"`
					Teacher string `json:"teacher"`
					Price   string `json:"price"`
				} `json:"courses"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
				t.Fatalf("decode JSON: %v", err)
			}
			if len(payload.Courses) != 3 {
				t.Errorf("ожидалось 3 курса, получено %d", len(payload.Courses))
			}
			for _, c := range payload.Courses {
				if c.Title == "" || c.Teacher == "" || c.Price == "" {
					t.Errorf("курс %+v: пустые поля", c)
				}
			}
		})
	}
}

// TestTestContourPermissionIsExplicit проверяет требование Шага 06: разрешение
// тестового контура явное. Клиент без разрешения (дефолт продакшена) блокирует
// запрос к серверу фикстур с ошибкой ssrf; клиент хелпера — разрешает.
func TestTestContourPermissionIsExplicit(t *testing.T) {
	s := Start(t, "static_school")

	plain := server.NewSSRFChecker().Client(2 * time.Second)
	resp, err := plain.Get(s.URL() + "/")
	if err == nil {
		resp.Body.Close()
		t.Fatal("клиент без разрешения должен блокировать сервер фикстур")
	}
	if !strings.Contains(err.Error(), "ssrf") {
		t.Errorf("ожидалась ошибка ssrf, получена: %v", err)
	}

	resp, err = s.Client().Get(s.URL() + "/")
	if err != nil {
		t.Fatalf("клиент тестового контура должен получать доступ: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("код ответа: получен %d, ожидался 200", resp.StatusCode)
	}
}
