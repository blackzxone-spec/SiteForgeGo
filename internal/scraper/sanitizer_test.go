package scraper

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Unit: санитайзер HTML донора (Шаг 09)
// ---------------------------------------------------------------------------

// TestSanitizeRemovesScriptsAndNoscript проверяет полное удаление <script>
// (внешние счётчики, inline-трекеры, module-скрипты) и <noscript>-пикселей.
func TestSanitizeRemovesScriptsAndNoscript(t *testing.T) {
	src := `<!doctype html><html><head>
<script src="https://mc.yandex.ru/metrika/tag.js"></script>
<script>tracker(); ym(123, 'hit');</script>
<script type="module">import x from '/app.js';</script>
</head><body>
<noscript><img src="https://counter.example/pixel.gif?1" width="1" height="1"></noscript>
<noscript><iframe src="https://tags.example/fallback"></iframe></noscript>
<p>Контент школы танцев</p>
</body></html>`

	out, err := SanitizeHTML([]byte(src))
	if err != nil {
		t.Fatalf("SanitizeHTML: %v", err)
	}
	got := string(out)
	// Единственный <script> в выводе — тег подключения sf-runtime.js; все
	// донорские скрипты и noscript-пиксели вырезаны.
	if n := strings.Count(got, "<script"); n != 1 {
		t.Errorf("в выводе %d тегов <script>, ожидался 1 (только подключение рантайма): %s", n, firstLine(got))
	}
	for _, forbidden := range []string{"<noscript", "metrika", "mc.yandex", "tracker()", "pixel.gif", "tags.example", "import x"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("санитайзер не удалил %q; вывод: %s", forbidden, firstLine(got))
		}
	}
	if !strings.Contains(got, "Контент школы танцев") {
		t.Error("санитайзер удалил безопасный контент")
	}
}

// TestSanitizeRemovesInlineHandlers проверяет удаление всех on* атрибутов
// (onclick, ONLOAD в верхнем регистре, onmouseover, onfocus) при сохранении
// обычных атрибутов.
func TestSanitizeRemovesInlineHandlers(t *testing.T) {
	src := `<!doctype html><html><body>
<button onclick="openModal()" ONLOAD="init()">Записаться</button>
<a href="/courses" class="card" data-id="7" onmouseover="hover()" onfocus="focus()">Курсы</a>
<div onload="boot" style="color:red">Блок</div>
</body></html>`

	out, err := SanitizeHTML([]byte(src))
	if err != nil {
		t.Fatalf("SanitizeHTML: %v", err)
	}
	got := string(out)
	// Ни одного атрибута on* в дереве (значения обработчиков не должны выжить).
	for _, bad := range []string{"onclick=", "onload=", "onmouseover=", "onfocus="} {
		if strings.Contains(strings.ToLower(got), bad) {
			t.Errorf("санитайзер оставил обработчик %q: %s", bad, firstLine(got))
		}
	}
	// Обычные атрибуты сохранены.
	for _, keep := range []string{`href="/courses"`, `class="card"`, `data-id="7"`, `style="color:red"`} {
		if !strings.Contains(got, keep) {
			t.Errorf("санитайзер удалил обычный атрибут %s: %s", keep, firstLine(got))
		}
	}
}

// TestSanitizeRemovesVerificationMetas проверяет удаление мета-тегов верификации
// (Яндекс, Google, VK, регистронезависимо) и сохранение прочих мета-тегов.
func TestSanitizeRemovesVerificationMetas(t *testing.T) {
	src := `<!doctype html><html><head>
<meta charset="utf-8">
<meta name="yandex-verification" content="abc123">
<meta name="GOOGLE-SITE-VERIFICATION" content="google-site">
<meta name="Vk-Verification" content="vk-verify">
<meta name="description" content="Школа танцев">
<meta property="og:title" content="SiteForge">
</head><body><p>Тело</p></body></html>`

	out, err := SanitizeHTML([]byte(src))
	if err != nil {
		t.Fatalf("SanitizeHTML: %v", err)
	}
	got := strings.ToLower(string(out))
	for _, forbidden := range []string{"yandex-verification", "google-site-verification", "vk-verification", "abc123", "google-site", "vk-verify"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("санитайзер не удалил мета верификации %q: %s", forbidden, firstLine(got))
		}
	}
	for _, keep := range []string{"utf-8", `name="description"`, `property="og:title"`} {
		if !strings.Contains(string(out), keep) {
			t.Errorf("санитайзер удалил безопасный мета-тег %q: %s", keep, firstLine(got))
		}
	}
}

// TestSanitizeInjectsSFRuntime проверяет подключение локального sf-runtime.js:
// ровно один тег, внутри <body> перед </body>, doctype сохраняется.
func TestSanitizeInjectsSFRuntime(t *testing.T) {
	src := `<!doctype html><html><head><meta charset="utf-8"></head>
<body><p>Донор</p></body></html>`

	out, err := SanitizeHTML([]byte(src))
	if err != nil {
		t.Fatalf("SanitizeHTML: %v", err)
	}
	got := string(out)
	if n := strings.Count(got, SFRuntimeSrc); n != 1 {
		t.Errorf("тег sf-runtime.js найден %d раз(а), ожидался 1: %s", n, firstLine(got))
	}
	// Render сериализует булев атрибут как defer="": проверка по составным частям.
	if !strings.Contains(got, `src="`+SFRuntimeSrc+`"`) || !strings.Contains(got, "defer") {
		t.Errorf("тег подключения sf-runtime.js не найден: %s", firstLine(got))
	}
	if n := strings.Count(got, "<script"); n != 1 {
		t.Errorf("в выводе %d тегов <script>, ожидался 1 (только подключение рантайма): %s", n, firstLine(got))
	}
	tagAt := strings.Index(got, SFRuntimeSrc)
	bodyEnd := strings.Index(got, "</body>")
	if tagAt < 0 || bodyEnd < 0 || tagAt > bodyEnd {
		t.Errorf("тег sf-runtime.js должен стоять перед </body>: %s", firstLine(got))
	}
	if !strings.Contains(strings.ToLower(got), "<!doctype html>") {
		t.Error("doctype не сохранён")
	}
}

// TestSanitizePreservesSafeContent проверяет, что санитайзер не трогает
// безопасное содержимое: текст, ссылки, изображения, стили.
func TestSanitizePreservesSafeContent(t *testing.T) {
	src := `<!doctype html><html><head><style>.card{color:red}</style></head>
<body>
<h1>Школа танцев</h1>
<a href="/enroll">Записаться</a>
<img src="media/photo.jpg" alt="Занятие">
<p>Районы, кварталы, живые кварталы.</p>
</body></html>`

	out, err := SanitizeHTML([]byte(src))
	if err != nil {
		t.Fatalf("SanitizeHTML: %v", err)
	}
	got := string(out)
	for _, keep := range []string{"Школа танцев", `href="/enroll"`, `src="media/photo.jpg"`, ".card{color:red}", "Записаться"} {
		if !strings.Contains(got, keep) {
			t.Errorf("санитайзер удалил безопасное содержимое %q: %s", keep, firstLine(got))
		}
	}
}

// TestSanitizeRejectsEmpty проверяет отказ на пустом входе (без молчаливых
// пустых результатов).
func TestSanitizeRejectsEmpty(t *testing.T) {
	for _, src := range [][]byte{nil, {}, []byte("   \n\t ")} {
		if _, err := SanitizeHTML(src); err == nil {
			t.Errorf("ожидалась ошибка для входа длины %d", len(src))
		}
	}
}

// TestSFRuntimeAsset проверяет артефакт Шага 09: web/assets/sf-runtime.js —
// чистый Vanilla JS до 5 КБ без внешних зависимостей, со всеми четырьмя
// контрактами интерактива.
func TestSFRuntimeAsset(t *testing.T) {
	path := filepath.Join("..", "..", "web", "assets", "sf-runtime.js")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("чтение %s: %v", path, err)
	}
	if size := len(data); size > 5*1024 {
		t.Errorf("sf-runtime.js: размер %d байт превышает лимит 5 КБ", size)
	}
	src := string(data)
	// Без зависимостей: нет модулей, загрузок и сетевых каналов.
	for _, forbidden := range []string{"import ", "require(", "fetch(", "XMLHttpRequest", "from 'http"} {
		if strings.Contains(src, forbidden) {
			t.Errorf("sf-runtime.js содержит зависимостный маркер %q", forbidden)
		}
	}
	// Все четыре контракта интерактива на месте.
	for _, marker := range []string{"data-sf-burger", "data-sf-tab", "data-sf-acc-toggle", "data-sf-modal"} {
		if !strings.Contains(src, marker) {
			t.Errorf("sf-runtime.js: отсутствует контракт %q", marker)
		}
	}
}

// ---------------------------------------------------------------------------
// Integration: sf-runtime.js в headless-браузере (Шаг 09)
// ---------------------------------------------------------------------------

// sfRuntimeTestPage — тестовая страница интерактива: бургер-меню, табы,
// аккордеон, модалка по якорю; рантайм подключается тегом src (как в экспорте).
const sfRuntimeTestPage = `<!doctype html>
<html lang="ru"><head><meta charset="utf-8"><title>sf-runtime интеграция</title></head>
<body>
<button id="burger" data-sf-burger aria-controls="site-nav" aria-expanded="false">Меню</button>
<nav id="site-nav" data-sf-menu><a href="#p1">Курсы</a></nav>

<div data-sf-tabs>
<button data-sf-tab="a" aria-selected="true">Ученики</button>
<button data-sf-tab="b" aria-selected="false">Преподаватели</button>
<section data-sf-tabpanel="a" class="sf-active">Ученики</section>
<section data-sf-tabpanel="b">Преподаватели</section>
</div>

<div>
<button data-sf-acc-toggle aria-expanded="false">Вопрос 1</button>
<div data-sf-acc-panel>Ответ 1</div>
</div>

<a id="book-link" href="#modal-book">Записаться</a>
<div id="modal-book" data-sf-modal>
<div>Форма записи</div>
<button data-sf-modal-close>Закрыть</button>
</div>
<script src="/sf-runtime.js" defer></script>
</body></html>`

// TestIntegrationSFRuntimeInteractive — интеграционный прогон Шага 09: рантайм
// из web/assets/sf-runtime.js, поданный по сети, оживляет в headless-браузере
// мобильное бургер-меню, табы, аккордеон и модальное окно записи (открытие по
// якорю, закрытие кнопкой и Escape). Прогон пропускается без браузера.
func TestIntegrationSFRuntimeInteractive(t *testing.T) {
	bin := requireBrowser(t)

	runtimeSrc, err := os.ReadFile(filepath.Join("..", "..", "web", "assets", "sf-runtime.js"))
	if err != nil {
		t.Fatalf("чтение sf-runtime.js: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/sf-runtime.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Write(runtimeSrc)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(sfRuntimeTestPage))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	sess, err := NewSession(ctx, BrowserOptions{BrowserPath: bin, Headless: true, Timeout: DefaultLaunchTimeout})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	page := sess.Page()
	if err := page.Navigate(srv.URL + "/"); err != nil {
		t.Fatalf("Navigate: %v", err)
	}

	// hasClass/attr — наблюдатели состояния после кликов.
	hasClass := func(sel, cls string) bool {
		v := page.MustEval(fmt.Sprintf(`() => {
			var el = document.querySelector(%q);
			return el ? el.classList.contains(%q) : false;
		}`, sel, cls))
		return v.Bool()
	}
	attr := func(sel, name string) string {
		el := page.MustElement(sel)
		v, err := el.Attribute(name)
		if err != nil {
			t.Fatalf("Attribute(%s, %s): %v", sel, name, err)
		}
		if v == nil {
			return ""
		}
		return *v
	}
	click := func(sel string) { page.MustElement(sel).MustClick() }

	// 1. Бургер-меню: открытие и закрытие.
	if hasClass("#site-nav", "sf-open") {
		t.Error("меню открыто до клика по бургеру")
	}
	click("#burger")
	if !hasClass("#site-nav", "sf-open") {
		t.Error("клик по бургеру не открыл мобильное меню")
	}
	if got := attr("#burger", "aria-expanded"); got != "true" {
		t.Errorf("aria-expanded бургера = %q, ожидалось true", got)
	}
	click("#burger")
	if hasClass("#site-nav", "sf-open") {
		t.Error("второй клик по бургеру не закрыл меню")
	}

	// 2. Табы: активна ровно одна панель.
	click(`[data-sf-tab="b"]`)
	if !hasClass(`[data-sf-tabpanel="b"]`, "sf-active") {
		t.Error("клик по табу b не активировал панель b")
	}
	if hasClass(`[data-sf-tabpanel="a"]`, "sf-active") {
		t.Error("панель a осталась активной после переключения")
	}
	if got := attr(`[data-sf-tab="b"]`, "aria-selected"); got != "true" {
		t.Errorf("aria-selected таба b = %q, ожидалось true", got)
	}

	// 3. Аккордеон (FAQ): раскрытие и закрытие.
	click("[data-sf-acc-toggle]")
	if !hasClass("[data-sf-acc-panel]", "sf-open") {
		t.Error("клик по заголовку аккордеона не раскрыл панель")
	}
	if got := attr("[data-sf-acc-toggle]", "aria-expanded"); got != "true" {
		t.Errorf("aria-expanded аккордеона = %q, ожидалось true", got)
	}

	// 4. Модальное окно записи: открытие по якорю, закрытие кнопкой и Escape.
	click("#book-link")
	if !hasClass("#modal-book", "sf-open") {
		t.Error("клик по якорю #modal-book не открыл модальное окно")
	}
	click("[data-sf-modal-close]")
	if hasClass("#modal-book", "sf-open") {
		t.Error("клик по кнопке закрытия не закрыл модалку")
	}
	click("#book-link")
	if !hasClass("#modal-book", "sf-open") {
		t.Fatal("повторное открытие модалки по якорю не сработало")
	}
	page.MustEval(`() => document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`)
	if hasClass("#modal-book", "sf-open") {
		t.Error("Escape не закрыл модальное окно")
	}
}
