package patcher

// Тесты SEO-патчера (Шаг 24a). Zero-Mock: реальное хранилище storage.Manager
// в t.TempDir, реальные файлы working/ и urlmap.json, реальные транзакции
// storage.Mutate (снимки, WAL, ревизии).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"siteforge/internal/storage"
)

// seedSEOProject создаёт проект с захваченными страницами и картой urlmap:
// index ссылается на about (с якорем), на ./about и на courses, плюс
// абсолютная ссылка донора (не должна переписываться); about и courses
// перекрёстно связаны; blog/post.html (подкаталог) содержит ссылку
// «../about.html» (должна переписаться), «about.html» (ДРУГОЙ файл — не
// трогать) и ссылку с query+якорем.
func seedSEOProject(t *testing.T, m *storage.Manager, id, sourceURL string) {
	t.Helper()
	if _, err := m.Init(id, "Тест SEO", sourceURL); err != nil {
		t.Fatalf("Init: %v", err)
	}
	files := map[string]string{
		"working/index.html": `<!DOCTYPE html><html><head><title>Главная</title></head><body>
<a href="about.html#form">О нас</a>
<nav><a href="./about.html">О нас 2</a></nav>
<a href="courses.html">Курсы</a>
<a href="` + sourceURL + `about">донор</a>
</body></html>`,
		"working/about.html": `<!DOCTYPE html><html><head><title>О нас</title></head><body>
<a href="index.html">Домой</a><a href="courses.html">Курсы</a>
</body></html>`,
		"working/courses.html": `<!DOCTYPE html><html><head><title>Курсы</title></head><body>
<a href="about.html">О нас</a>
</body></html>`,
		"working/blog/post.html": `<!DOCTYPE html><html><head><title>Пост</title></head><body>
<a href="../about.html">наверх</a>
<a href="about.html">тот же каталог</a>
<a href="../about.html?v=2#sec">с query</a>
</body></html>`,
	}
	umap := storage.URLMap{Pages: []storage.URLPage{
		{OriginalURL: sourceURL, LocalFile: "working/index.html", SEOSlug: "index", Status: storage.URLStatusCaptured, Title: "Главная"},
		{OriginalURL: strings.TrimSuffix(sourceURL, "/") + "/about", LocalFile: "working/about.html", SEOSlug: "about", Status: storage.URLStatusCaptured},
		{OriginalURL: strings.TrimSuffix(sourceURL, "/") + "/courses", LocalFile: "working/courses.html", SEOSlug: "courses", Status: storage.URLStatusCaptured},
		{OriginalURL: strings.TrimSuffix(sourceURL, "/") + "/blog", LocalFile: "working/blog/post.html", SEOSlug: "post", Status: storage.URLStatusCaptured},
	}}
	err := m.Mutate(id, "build_working", func(tx *storage.Tx) error {
		for rel, content := range files {
			if err := tx.WriteFile(rel, []byte(content), 0o644); err != nil {
				return err
			}
		}
		return tx.WriteJSON(storage.FileURLMap, &umap)
	})
	if err != nil {
		t.Fatalf("Mutate(build_working): %v", err)
	}
}

func readSEOFile(t *testing.T, projDir, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(projDir, rel))
	if err != nil {
		t.Fatalf("чтение %s: %v", rel, err)
	}
	return string(data)
}

func mustURLMap(t *testing.T, m *storage.Manager, id string) storage.URLMap {
	t.Helper()
	var umap storage.URLMap
	if err := storage.ReadJSONFile(filepath.Join(m.ProjectDir(id), storage.FileURLMap), &umap); err != nil {
		t.Fatalf("чтение urlmap: %v", err)
	}
	return umap
}

// TestSEOSlugRename: переименование slug охватывает ВСЕ страницы проекта —
// файл переименован, urlmap обновлён, ссылки (href с якорем, ./путь,
// data-href) переписаны на всех страницах; абсолютные URL донора не тронуты.
func TestSEOSlugRename(t *testing.T) {
	m := storage.NewManagerAt(t.TempDir())
	const id = "seo-rename"
	seedSEOProject(t, m, id, "https://donor.example/")
	meta, _ := m.ReadMeta(id)

	report, err := ApplySEO(m, id, meta.Rev, []SEOPageEdit{
		{OriginalURL: "https://donor.example/about", Slug: "Contacts-Us"},
	})
	if err != nil {
		t.Fatalf("ApplySEO: %v", err)
	}
	// Сид намеренно содержит абсолютную ссылку донора в index.html —
	// детектор обязан её вернуть (переписывание ссылок её не тронуло).
	if len(report.DonorLeaks) != 1 || report.DonorLeaks[0].Value != "https://donor.example/about" {
		t.Errorf("ожидалась 1 утечка донора (абсолютная ссылка), получено: %v", report.DonorLeaks)
	}

	projDir := m.ProjectDir(id)
	// Файл переименован, старое имя отсутствует.
	if _, err := os.Stat(filepath.Join(projDir, "working/contacts-us.html")); err != nil {
		t.Errorf("working/contacts-us.html не создан: %v", err)
	}
	if _, err := os.Stat(filepath.Join(projDir, "working/about.html")); !os.IsNotExist(err) {
		t.Errorf("working/about.html должен быть удалён (err=%v)", err)
	}
	// urlmap обновлён.
	umap := mustURLMap(t, m, id)
	for _, p := range umap.Pages {
		if p.SEOSlug == "about" || p.LocalFile == "working/about.html" {
			t.Errorf("urlmap содержит старый слаг/путь: %+v", p)
		}
	}
	found := false
	for _, p := range umap.Pages {
		if p.LocalFile == "working/contacts-us.html" {
			found = p.SEOSlug == "contacts-us"
		}
	}
	if !found {
		t.Errorf("urlmap не содержит записи working/contacts-us.html: %+v", umap.Pages)
	}
	// Ссылки переписаны на ВСЕХ страницах (не только на переименованной).
	indexHTML := readSEOFile(t, projDir, "working/index.html")
	if !strings.Contains(indexHTML, `href="contacts-us.html#form"`) {
		t.Errorf("якорная ссылка не переписана в index.html: %s", indexHTML)
	}
	if strings.Contains(indexHTML, "about.html") {
		t.Errorf("ссылка ./about.html не переписана в index.html: %s", indexHTML)
	}
	if !strings.Contains(indexHTML, `href="https://donor.example/about"`) {
		t.Errorf("абсолютная ссылка донора изменена без надобности: %s", indexHTML)
	}
	coursesHTML := readSEOFile(t, projDir, "working/courses.html")
	if !strings.Contains(coursesHTML, `href="contacts-us.html"`) {
		t.Errorf("ссылка не переписана на другой странице (courses.html): %s", coursesHTML)
	}
	// Подкаталог: ../about.html переписан в ../contacts-us.html (query+якорь
	// сохранены), а «about.html» того же каталога — ДРУГОЙ файл, не тронут.
	blogHTML := readSEOFile(t, projDir, "working/blog/post.html")
	if !strings.Contains(blogHTML, `href="../contacts-us.html"`) {
		t.Errorf("ссылка ../about.html не переписана в blog/post.html: %s", blogHTML)
	}
	if !strings.Contains(blogHTML, `href="../contacts-us.html?v=2#sec"`) {
		t.Errorf("query+якорь не сохранены при переписывании: %s", blogHTML)
	}
	if !strings.Contains(blogHTML, `<a href="about.html">`) {
		t.Errorf("одноимённая ссылка подкаталога ложно переписана: %s", blogHTML)
	}
	// Ревизия выросла на 1.
	meta2, _ := m.ReadMeta(id)
	if meta2.Rev != meta.Rev+1 {
		t.Errorf("ревизия: было %d, стало %d", meta.Rev, meta2.Rev)
	}
}

// TestSEOSlugLinksDataHref: data-href и каноническая ссылка переписываются.
func TestSEOSlugLinksDataHref(t *testing.T) {
	m := storage.NewManagerAt(t.TempDir())
	const id = "seo-datahref"
	if _, err := m.Init(id, "Тест", "https://donor.example/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	umap := storage.URLMap{Pages: []storage.URLPage{
		{OriginalURL: "https://donor.example/", LocalFile: "working/index.html", SEOSlug: "index", Status: storage.URLStatusCaptured},
		{OriginalURL: "https://donor.example/a", LocalFile: "working/a.html", SEOSlug: "a", Status: storage.URLStatusCaptured},
	}}
	err := m.Mutate(id, "seed", func(tx *storage.Tx) error {
		if err := tx.WriteFile("working/index.html", []byte(
			`<html><head><link rel="canonical" href="a.html"></head><body><div data-href="a.html#x">x</div></body></html>`), 0o644); err != nil {
			return err
		}
		return tx.WriteFile("working/a.html", []byte(`<html><head><title>A</title></head><body></body></html>`), 0o644)
	})
	if err == nil {
		err = txWriteURLMap(t, m, id, &umap)
	}
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	meta, _ := m.ReadMeta(id)
	if _, err := ApplySEO(m, id, meta.Rev, []SEOPageEdit{{OriginalURL: "https://donor.example/a", Slug: "b"}}); err != nil {
		t.Fatalf("ApplySEO: %v", err)
	}
	indexHTML := readSEOFile(t, m.ProjectDir(id), "working/index.html")
	if !strings.Contains(indexHTML, `href="b.html"`) || !strings.Contains(indexHTML, `data-href="b.html#x"`) {
		t.Errorf("canonical/data-href не переписаны: %s", indexHTML)
	}
}

func txWriteURLMap(t *testing.T, m *storage.Manager, id string, umap *storage.URLMap) error {
	t.Helper()
	return m.Mutate(id, "seed-urlmap", func(tx *storage.Tx) error {
		return tx.WriteJSON(storage.FileURLMap, umap)
	})
}

// TestSEOMetaTags: обновление/создание title, description, og:*, canonical;
// попытка инъекции через title экранируется рендерером.
func TestSEOMetaTags(t *testing.T) {
	m := storage.NewManagerAt(t.TempDir())
	const id = "seo-meta"
	seedSEOProject(t, m, id, "https://donor.example/")
	meta, _ := m.ReadMeta(id)

	_, err := ApplySEO(m, id, meta.Rev, []SEOPageEdit{{
		OriginalURL:   "https://donor.example/about",
		Title:         `Школа </title><script>alert(1)</script>`,
		Description:   "Лучшая школа города",
		OGTitle:       "OG заголовок",
		OGDescription: "OG описание",
		OGImage:       "assets/img/og.png",
		Canonical:     "https://school.example/about",
	}})
	if err != nil {
		t.Fatalf("ApplySEO: %v", err)
	}
	pages, err := ReadSEO(m, id)
	if err != nil {
		t.Fatalf("ReadSEO: %v", err)
	}
	var about PageSEO
	for _, p := range pages {
		if p.OriginalURL == "https://donor.example/about" {
			about = p
		}
	}
	if about.Title != "Школа </title><script>alert(1)</script>" {
		t.Errorf("title не совпадает: %q", about.Title)
	}
	if about.Description != "Лучшая школа города" || about.OGTitle != "OG заголовок" ||
		about.OGDescription != "OG описание" || about.OGImage != "assets/img/og.png" ||
		about.Canonical != "https://school.example/about" {
		t.Errorf("мета-теги применены неверно: %+v", about)
	}
	// Инъекция: в HTML не должно быть исполняемого <script> из значения title.
	htmlOut := readSEOFile(t, m.ProjectDir(id), "working/about.html")
	if strings.Contains(htmlOut, "<script>alert(1)</script>") {
		t.Errorf("инъекция script прошла в HTML: %s", htmlOut)
	}
	if !strings.Contains(htmlOut, "&lt;script&gt;") {
		t.Errorf("значение title не экранировано: %s", htmlOut)
	}
}

// TestSEOMetaURLValidation: javascript:/data: в canonical и og:image
// отклоняются; относительные пути и http/https разрешены.
func TestSEOMetaURLValidation(t *testing.T) {
	for _, tc := range []struct {
		field   string
		val     string
		wantErr bool
	}{
		{"canonical", "javascript:alert(1)", true},
		{"canonical", "data:text/html,x", true},
		{"canonical", "//evil.example/x", true},
		{"canonical", "https://school.example/about", false},
		{"canonical", "about.html", false},
		{"og:image", "javascript:alert(1)", true},
		{"og:image", "https://cdn.example/og.png", false},
	} {
		m := storage.NewManagerAt(t.TempDir())
		const id = "seo-urlval"
		seedSEOProject(t, m, id, "https://donor.example/")
		meta, _ := m.ReadMeta(id)
		edit := SEOPageEdit{OriginalURL: "https://donor.example/about"}
		if tc.field == "canonical" {
			edit.Canonical = tc.val
		} else {
			edit.OGImage = tc.val
		}
		_, err := ApplySEO(m, id, meta.Rev, []SEOPageEdit{edit})
		if tc.wantErr && err == nil {
			t.Errorf("%s=%q: ожидалась ошибка, получено nil", tc.field, tc.val)
		}
		if !tc.wantErr && err != nil {
			t.Errorf("%s=%q: неожиданная ошибка: %v", tc.field, tc.val, err)
		}
	}
}

// TestSEOSlugCollisionsAndInvalid: коллизии и невалидные сЛАГИ отклоняются,
// состояние проекта не меняется.
func TestSEOSlugCollisionsAndInvalid(t *testing.T) {
	cases := []struct {
		name    string
		edit    SEOPageEdit
		wantErr error
	}{
		{"пустой slug после trim", SEOPageEdit{OriginalURL: "https://donor.example/about", Slug: "   "}, nil}, // trim→пусто = без переименования
		{"traversal", SEOPageEdit{OriginalURL: "https://donor.example/about", Slug: "../etc"}, ErrSEOSlugInvalid},
		{"слэш", SEOPageEdit{OriginalURL: "https://donor.example/about", Slug: "a/b"}, ErrSEOSlugInvalid},
		{"пробел", SEOPageEdit{OriginalURL: "https://donor.example/about", Slug: "a b"}, ErrSEOSlugInvalid},
		{"коллизия с другой страницей", SEOPageEdit{OriginalURL: "https://donor.example/about", Slug: "courses"}, ErrSEOSlugCollision},
		{"коллизия с index", SEOPageEdit{OriginalURL: "https://donor.example/about", Slug: "INDEX"}, ErrSEOSlugCollision},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := storage.NewManagerAt(t.TempDir())
			const id = "seo-collide"
			seedSEOProject(t, m, id, "https://donor.example/")
			meta, _ := m.ReadMeta(id)
			_, err := ApplySEO(m, id, meta.Rev, []SEOPageEdit{tc.edit})
			if tc.wantErr == nil {
				if err != nil {
					t.Errorf("ожидалась успешная правка, получено: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr.Error()) {
				t.Errorf("ожидалась ошибка %v, получено: %v", tc.wantErr, err)
			}
			// Состояние не изменилось: ревизия та же, файл на месте.
			meta2, _ := m.ReadMeta(id)
			if meta2.Rev != meta.Rev {
				t.Errorf("ревизия изменилась при отклонённой правке: %d → %d", meta.Rev, meta2.Rev)
			}
			if _, err := os.Stat(filepath.Join(m.ProjectDir(id), "working/about.html")); err != nil {
				t.Errorf("about.html исчез после отклонённой правки: %v", err)
			}
		})
	}
}

// TestSEODonorLeakDetector: детектор находит остаточный домен донора в
// мета-тегах (content) и ссылках (href, data-href); чистая страница — 0.
func TestSEODonorLeakDetector(t *testing.T) {
	m := storage.NewManagerAt(t.TempDir())
	const id = "seo-leaks"
	if _, err := m.Init(id, "Тест", "https://Donor.Example/path/x"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	leakHTML := `<!DOCTYPE html><html><head>
<meta name="description" content="Школа на https://donor.example/about">
<meta property="og:image" content="https://DONOR.example/og.png">
</head><body>
<a href="https://donor.example/courses">Курсы донора</a>
<div data-href="http://donor.example/api">виджет</div>
<a href="/local-page.html">локальная</a>
</body></html>`
	err := m.Mutate(id, "seed", func(tx *storage.Tx) error {
		return tx.WriteFile("working/index.html", []byte(leakHTML), 0o644)
	})
	if err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	leaks, err := DetectDonorLeaks(m, id)
	if err != nil {
		t.Fatalf("DetectDonorLeaks: %v", err)
	}
	if len(leaks) != 4 {
		t.Fatalf("ожидалось 4 утечки, получено %d: %+v", len(leaks), leaks)
	}
	kinds := map[string]int{}
	for _, l := range leaks {
		kinds[l.Kind]++
		if l.File != "working/index.html" {
			t.Errorf("неверный файл утечки: %+v", l)
		}
	}
	if kinds[LeakKindMeta] != 2 || kinds[LeakKindLink] != 2 {
		t.Errorf("неверное распределение типов утечек: %v", kinds)
	}
}

// TestSEORevisionConflict: устаревший base_rev отклоняется ErrRevisionConflict.
func TestSEORevisionConflict(t *testing.T) {
	m := storage.NewManagerAt(t.TempDir())
	const id = "seo-rev"
	seedSEOProject(t, m, id, "https://donor.example/")
	meta, _ := m.ReadMeta(id)
	_, err := ApplySEO(m, id, meta.Rev-1, []SEOPageEdit{{OriginalURL: "https://donor.example/about", Title: "Новое"}})
	if err == nil || !strings.Contains(err.Error(), ErrRevisionConflict.Error()) {
		t.Fatalf("ожидался ErrRevisionConflict, получено: %v", err)
	}
}

// TestNormalizeSEOSlug: нормализация (trim, нижний регистр) и валидация.
func TestNormalizeSEOSlug(t *testing.T) {
	good := map[string]string{"  About-Us  ": "about-us", "index": "index", "a1-b2": "a1-b2"}
	for in, want := range good {
		got, err := NormalizeSEOSlug(in)
		if err != nil || got != want {
			t.Errorf("NormalizeSEOSlug(%q) = %q, %v; ожидалось %q", in, got, err, want)
		}
	}
	bad := []string{"", "   ", "../x", "a/b", `a\b`, "a..b", strings.Repeat("a", 61), "привет", "a_b"}
	for _, in := range bad {
		if _, err := NormalizeSEOSlug(in); err == nil {
			t.Errorf("NormalizeSEOSlug(%q): ожидалась ошибка", in)
		}
	}
}
