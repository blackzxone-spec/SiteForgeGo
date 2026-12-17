package server

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Шаг 20a: сессионный nonce, инжекция тега, валидация postMessage-контракта
// ---------------------------------------------------------------------------

func TestNewSessionNonceUniqueAndBase64URL(t *testing.T) {
	a, err := newSessionNonce()
	if err != nil {
		t.Fatalf("newSessionNonce: %v", err)
	}
	b, err := newSessionNonce()
	if err != nil {
		t.Fatalf("newSessionNonce: %v", err)
	}
	if a == b {
		t.Error("nonce двух сессий совпали — генерация не криптографическая")
	}
	if len(a) < 32 {
		t.Errorf("длина nonce = %d, ожидаются криптографически стойкие 32+ символа", len(a))
	}
	if strings.ContainsAny(a, "+/=") {
		t.Errorf("nonce %q не base64url (содержит +, / или =)", a)
	}
}

func TestInjectInjectorScriptPlacement(t *testing.T) {
	const nonce = "test-nonce-0123456789abcdefghij"
	const origin = "http://127.0.0.1:8787"

	t.Run("перед закрывающим body", func(t *testing.T) {
		doc := []byte("<html><body><p>hi</p></body></html>")
		out := string(InjectInjectorScript(doc, nonce, origin))
		if !strings.Contains(out, `<script src="`+InjectorPath+`"`) {
			t.Errorf("тег инжектора не внедрён: %s", out)
		}
		if !strings.Contains(out, `data-sf-nonce="`+nonce+`"`) {
			t.Errorf("nonce не передан инжектору: %s", out)
		}
		if !strings.Contains(out, `data-sf-parent-origin="`+origin+`"`) {
			t.Errorf("origin редактора не передан: %s", out)
		}
		idx := strings.Index(out, "<script")
		if idx > strings.Index(out, "</body>") {
			t.Error("тег должен стоять до </body>")
		}
	})

	t.Run("регистронезависимый BODY", func(t *testing.T) {
		doc := []byte("<html><BODY>x</BODY></html>")
		out := string(InjectInjectorScript(doc, nonce, origin))
		if !strings.Contains(out, InjectorPath) || strings.Index(out, "<script") > strings.Index(strings.ToUpper(out), "</BODY>") {
			t.Errorf("инжекция при </BODY> не сработала: %s", out)
		}
	})

	t.Run("без body — в конец документа", func(t *testing.T) {
		doc := []byte("<html><p>fragment</p>")
		out := string(InjectInjectorScript(doc, nonce, origin))
		if !strings.HasSuffix(out, "</script>") {
			t.Errorf("ожидается дозапись в конец: %s", out)
		}
	})

	t.Run("повторная инжекция исключена", func(t *testing.T) {
		doc := []byte("<html><body></body></html>")
		once := InjectInjectorScript(doc, nonce, origin)
		twice := InjectInjectorScript(once, nonce, origin)
		if strings.Count(string(twice), InjectorPath) != 1 {
			t.Errorf("двойной тег инжектора: %s", twice)
		}
	})

	t.Run("пустой вход и пустые параметры — без изменений", func(t *testing.T) {
		if got := InjectInjectorScript(nil, nonce, origin); got != nil {
			t.Error("nil-документ обязан оставаться nil")
		}
		doc := []byte("<html></html>")
		if got := InjectInjectorScript(doc, "", origin); string(got) != string(doc) {
			t.Error("пустой nonce обязан исключать инжекцию")
		}
		if got := InjectInjectorScript(doc, nonce, ""); string(got) != string(doc) {
			t.Error("пустой origin обязан исключать инжекцию")
		}
	})

	t.Run("экранирование attribute-инъекции", func(t *testing.T) {
		// Невозможный на практике, но допустимый API-вызов: спецсимволы в
		// параметрах не должны рвать атрибуты тега.
		out := string(InjectInjectorScript([]byte("<body></body>"), `a"b`, `o"r`))
		if strings.Contains(out, `"a"b"`) || strings.Contains(out, `"o"r"`) {
			t.Errorf("attribute-инъекция не экранирована: %s", out)
		}
	})
}

func TestIsInjectablePreviewPath(t *testing.T) {
	yes := []string{"/", "/index.html", "/about.HTML", "/page.htm", "/sub/dir/"}
	no := []string{"/assets/app.css", "/sf-runtime.js", "/img/photo.png", "/index.html.bak"}
	for _, p := range yes {
		if !isInjectablePreviewPath(p) {
			t.Errorf("%q обязан попадать под инжекцию", p)
		}
	}
	for _, p := range no {
		if isInjectablePreviewPath(p) {
			t.Errorf("%q не должен попадать под инжекцию", p)
		}
	}
}

func TestParsePreviewMessageStrict(t *testing.T) {
	ok := []byte(`{"type":"SF_SELECT","nonce":"n1","blockId":"sf-blk-001"}`)
	m, err := ParsePreviewMessage(ok)
	if err != nil {
		t.Fatalf("валидное сообщение отклонено: %v", err)
	}
	if m.Type != MsgSFSelect || m.BlockID != "sf-blk-001" {
		t.Errorf("неверный разбор: %+v", m)
	}

	bad := []byte(`{"type":"SF_SELECT","nonce":"n1","blockId":"sf-blk-001","evil":"<script>"}`)
	if _, err := ParsePreviewMessage(bad); err == nil {
		t.Error("постороннее поле payload обязано отклоняться (DisallowUnknownFields)")
	}
	if _, err := ParsePreviewMessage([]byte(`{"type":`)); err == nil {
		t.Error("битый JSON обязан отклоняться")
	}
}

func TestValidatePreviewMessageContract(t *testing.T) {
	const nonce = "session-nonce-xyz"

	cases := []struct {
		name      string
		msg       PreviewMessage
		wantNonce string
		ok        bool
	}{
		{"валидный SF_SELECT", PreviewMessage{Type: MsgSFSelect, Nonce: nonce, BlockID: "sf-blk-001"}, nonce, true},
		{"валидный SF_HOVER", PreviewMessage{Type: MsgSFHover, Nonce: nonce, BlockID: "sf-blk-123"}, nonce, true},
		{"валидный SF_VIEWPORT_READY", PreviewMessage{Type: MsgSFViewportReady, Nonce: nonce}, nonce, true},
		{"неверный nonce", PreviewMessage{Type: MsgSFSelect, Nonce: "wrong", BlockID: "sf-blk-001"}, nonce, false},
		{"пустой nonce сообщения", PreviewMessage{Type: MsgSFSelect, BlockID: "sf-blk-001"}, nonce, false},
		{"пустой сессионный nonce", PreviewMessage{Type: MsgSFSelect, Nonce: nonce, BlockID: "sf-blk-001"}, "", false},
		{"тип вне белого списка", PreviewMessage{Type: "SF_EVIL", Nonce: nonce, BlockID: "sf-blk-001"}, nonce, false},
		{"blockId с HTML-инъекцией", PreviewMessage{Type: MsgSFSelect, Nonce: nonce, BlockID: `<img src=x onerror=alert(1)>`}, nonce, false},
		{"blockId без номера", PreviewMessage{Type: MsgSFSelect, Nonce: nonce, BlockID: "sf-blk-"}, nonce, false},
		{"blockId с одним номером", PreviewMessage{Type: MsgSFSelect, Nonce: nonce, BlockID: "sf-blk-1"}, nonce, false},
		{"чужой класс", PreviewMessage{Type: MsgSFSelect, Nonce: nonce, BlockID: "donor-block"}, nonce, false},
		{"VIEWPORT_READY с blockId", PreviewMessage{Type: MsgSFViewportReady, Nonce: nonce, BlockID: "sf-blk-001"}, nonce, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidatePreviewMessage(tc.msg, tc.wantNonce)
			if tc.ok && err != nil {
				t.Errorf("валидное сообщение отклонено: %v", err)
			}
			if !tc.ok && err == nil {
				t.Error("невалидное сообщение принято")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Интеграция с реальным PreviewServer (httptest-порт, Zero-Mock)
// ---------------------------------------------------------------------------

func newTestPreviewServer(t *testing.T, files map[string]string) *PreviewServer {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	ps, err := NewPreviewServer("127.0.0.1:0", root, "http://127.0.0.1:8787")
	if err != nil {
		t.Fatalf("NewPreviewServer: %v", err)
	}
	if err := ps.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if tr, ok := http.DefaultTransport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := ps.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	return ps
}

func TestPreviewServerInjectsNonceIntoHTML(t *testing.T) {
	ps := newTestPreviewServer(t, map[string]string{
		"index.html": "<!doctype html><html><head><script src=\"sf-runtime.js\" defer></script></head>" +
			"<body><section class=\"sf-blk-001\">Текст</section></body></html>",
		"assets/app.css": "body{}",
	})
	base := "http://" + ps.Addr()

	// Корневой HTML: тег инжектора с nonce сессии и origin редактора.
	resp, err := http.Get(base + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	buf := &strings.Builder{}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("чтение тела /: %v", err)
	}
	buf.Write(body)
	bodyStr := buf.String()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус / = %d", resp.StatusCode)
	}
	if !strings.Contains(bodyStr, `<script src="`+InjectorPath+`"`) {
		t.Errorf("инжектор не подключён к корневой странице: %s", bodyStr)
	}
	if !strings.Contains(bodyStr, `data-sf-nonce="`+ps.SessionNonce()+`"`) {
		t.Error("nonce в теге инжектора не совпадает с SessionNonce() сервера")
	}
	if !strings.Contains(bodyStr, `data-sf-parent-origin="http://127.0.0.1:8787"`) {
		t.Error("origin редактора не передан инжектору")
	}
	// Границы безопасности сохранены: CSP frame-ancestors без изменений.
	if csp := resp.Header.Get("Content-Security-Policy"); csp != "frame-ancestors http://127.0.0.1:8787" {
		t.Errorf("CSP изменена инжекцией: %q", csp)
	}
	// Совместимость с санитизацией: тег sf-runtime.js донора/рантайма сохранён.
	if !strings.Contains(bodyStr, "sf-runtime.js") {
		t.Error("подключение sf-runtime.js потеряно после инжекции")
	}

	// Вложенная HTML-страница тоже инжектируется.
	resp2, err := http.Get(base + "/index.html")
	if err != nil {
		t.Fatalf("GET /index.html: %v", err)
	}
	body2, err := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if err != nil {
		t.Fatalf("чтение тела /index.html: %v", err)
	}
	if !strings.Contains(string(body2), InjectorPath) {
		t.Error("вложенная HTML-страница не инжектирована")
	}

	// Статика не видоизменяется.
	resp3, err := http.Get(base + "/assets/app.css")
	if err != nil {
		t.Fatalf("GET css: %v", err)
	}
	body3, err := io.ReadAll(resp3.Body)
	resp3.Body.Close()
	if err != nil {
		t.Fatalf("чтение тела css: %v", err)
	}
	if strings.Contains(string(body3), InjectorPath) || string(body3) != "body{}" {
		t.Errorf("CSS видоизменён инжекцией: %q", string(body3))
	}

	// 404 не инжектируется.
	resp4, err := http.Get(base + "/missing.html")
	if err != nil {
		t.Fatalf("GET missing: %v", err)
	}
	body4, err := io.ReadAll(resp4.Body)
	resp4.Body.Close()
	if err != nil {
		t.Fatalf("чтение тела missing: %v", err)
	}
	if resp4.StatusCode != http.StatusNotFound {
		t.Errorf("статус missing = %d, хочу 404", resp4.StatusCode)
	}
	if strings.Contains(string(body4), InjectorPath) {
		t.Error("инжекция не должна затрагивать ответы 404")
	}
}

func TestPreviewServerServesInjectorFromEmbed(t *testing.T) {
	// Файл-имитатор в working/ не должен подменять доверенный скрипт:
	// зарезервированный путь отдаётся из Go/embed.
	ps := newTestPreviewServer(t, map[string]string{
		"index.html":           "<html><body></body></html>",
		"__sf-injector.js":     "console.log('EVIL-DONOR-SHADOW')",
		"assets/sf-runtime.js": "/* runtime */",
	})
	resp, err := http.Get("http://" + ps.Addr() + InjectorPath)
	if err != nil {
		t.Fatalf("GET injector: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("чтение тела инжектора: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус инжектора = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
		t.Errorf("Content-Type инжектора = %q", ct)
	}
	if strings.Contains(string(body), "EVIL-DONOR-SHADOW") {
		t.Error("файл working/ подменил доверенный инжектор из embed")
	}
	// Контракт сообщений присутствует в отдаваемом скрипте.
	for _, msg := range []string{MsgSFSelect, MsgSFHover, MsgSFViewportReady} {
		if !strings.Contains(string(body), msg) {
			t.Errorf("в инжекторе нет типа сообщения %s", msg)
		}
	}
}

func TestPreviewServerNonceUniquePerSession(t *testing.T) {
	a := newTestPreviewServer(t, map[string]string{"index.html": "<html><body></body></html>"})
	b := newTestPreviewServer(t, map[string]string{"index.html": "<html><body></body></html>"})
	if a.SessionNonce() == b.SessionNonce() {
		t.Error("nonce двух сессий превью совпали")
	}
}

// Шаг 20b: инжекция тега <script> изменяет длину тела HTML — заголовок
// Content-Length от http.ServeContent устаревает; обработчик обязан
// пересчитать его под фактический размер внедрённого документа.
func TestPreviewServerContentLengthAfterInjection(t *testing.T) {
	ps := newTestPreviewServer(t, map[string]string{
		"index.html": "<html><body><p>превью</p></body></html>",
	})
	resp, err := http.Get("http://" + ps.Addr() + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("чтение тела: %v", err)
	}
	if !strings.Contains(string(body), InjectorPath) {
		t.Fatalf("инжекция не произошла, тест Content-Length некорректен")
	}
	want := strconv.Itoa(len(body))
	if got := resp.Header.Get("Content-Length"); got != want {
		t.Errorf("Content-Length = %s, после инжекции обязан быть %s (длина тела %d)", got, want, len(body))
	}
}
