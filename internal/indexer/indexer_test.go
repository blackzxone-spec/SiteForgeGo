package indexer

import (
	"bytes"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// indexTestPage — синтетическая страница донора: все девять типов блоков,
// вложенные значимые элементы, inert-узлы (script/template/style) и head.
const indexTestPage = `<!doctype html>
<html lang="ru"><head><meta charset="utf-8"><title>Школа танцев</title></head>
<body>
<header class="hero"><h1>Школа танцев</h1><a href="#enroll" class="btn">Записаться</a></header>
<nav><a href="/courses">Курсы</a><a href="/about">О нас</a></nav>
<section class="courses">
<h2>Наши курсы</h2>
<div class="card"><img src="assets/media/card1.jpg" alt="Карточка"><p>Бальные танцы</p><button data-sf-modal-open="modal-book">Записаться</button></div>
<div class="card course-card--hit"><h3>Групповые занятия</h3></div>
</section>
<form action="/enroll"><input type="text" name="name"><button type="submit">Отправить</button></form>
<p>Приём заявок открыт</p>
<script src="sf-runtime.js" defer></script>
</body></html>`

// blockIDPattern — формат постоянного класса блока (sf-blk-001..sf-blk-NNN).
var blockIDPattern = regexp.MustCompile(`^sf-blk-\d{3,}$`)

// TestIndexAssignsUniqueSequentialIDs проверяет присвоение уникальных
// последовательных ID всем значимым элементам в порядке документа.
func TestIndexAssignsUniqueSequentialIDs(t *testing.T) {
	_, dm, err := Index([]byte(indexTestPage))
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	seen := map[string]bool{}
	for i, b := range dm.Blocks {
		if !blockIDPattern.MatchString(b.ID) {
			t.Errorf("блок %d: ID %q не соответствует формату sf-blk-XXX", i, b.ID)
		}
		if seen[b.ID] {
			t.Errorf("блок %d: дубликат ID %q", i, b.ID)
		}
		seen[b.ID] = true
		if want := fmt.Sprintf("sf-blk-%03d", i+1); b.ID != want {
			t.Errorf("блок %d: ID %q, ожидался %q (порядок документа)", i, b.ID, want)
		}
	}
	// Ожидаемое число значимых элементов фикстуры: header, h1, a.btn, nav,
	// 2×a(меню), section, h2, div.card, img, p, button, div.card(2), h3,
	// form, button.submit, p(футер) = 17. input[type=text] и script не индексируются.
	if len(dm.Blocks) != 17 {
		t.Errorf("число блоков %d, ожидалось 17", len(dm.Blocks))
	}
}

// TestIndexClassification проверяет классификацию типов блоков (детерминированные
// ID фикстуры): hero, heading, button, section, link, card, image, text, form.
func TestIndexClassification(t *testing.T) {
	_, dm, err := Index([]byte(indexTestPage))
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	byID := map[string]Block{}
	for _, b := range dm.Blocks {
		byID[b.ID] = b
	}
	want := map[string]struct {
		typ  BlockType
		tag  string
		text string // подстрока текстового фрагмента
	}{
		"sf-blk-001": {TypeHero, "header", "Записаться"},
		"sf-blk-002": {TypeHeading, "h1", "Школа танцев"},
		"sf-blk-003": {TypeButton, "a", "Записаться"}, // class="btn"
		"sf-blk-004": {TypeSection, "nav", "Курсы"},
		"sf-blk-005": {TypeLink, "a", "Курсы"},
		"sf-blk-006": {TypeLink, "a", "О нас"},
		"sf-blk-007": {TypeSection, "section", "Наши курсы"},
		"sf-blk-008": {TypeHeading, "h2", "Наши курсы"},
		"sf-blk-009": {TypeCard, "div", "Бальные танцы"},
		"sf-blk-010": {TypeImage, "img", ""},
		"sf-blk-011": {TypeText, "p", "Бальные танцы"},
		"sf-blk-012": {TypeButton, "button", "Записаться"},
		"sf-blk-013": {TypeCard, "div", "Групповые занятия"}, // course-card--hit
		"sf-blk-014": {TypeHeading, "h3", "Групповые занятия"},
		"sf-blk-015": {TypeForm, "form", "Отправить"},
		"sf-blk-016": {TypeButton, "button", "Отправить"}, // type="submit"
		"sf-blk-017": {TypeText, "p", "Приём заявок открыт"},
	}
	for id, w := range want {
		b, ok := byID[id]
		if !ok {
			t.Errorf("блок %q не найден в карте", id)
			continue
		}
		if b.Type != w.typ {
			t.Errorf("блок %q: тип %q, ожидался %q", id, b.Type, w.typ)
		}
		if b.Tag != w.tag {
			t.Errorf("блок %q: тег %q, ожидался %q", id, b.Tag, w.tag)
		}
		if w.text != "" && !strings.Contains(b.Text, w.text) {
			t.Errorf("блок %q: текст %q не содержит %q", id, b.Text, w.text)
		}
	}
}

// TestIndexIdempotent проверяет инвариант стабильности: повторная индексация
// даёт байт-идентичный HTML и идентичную карту блоков.
func TestIndexIdempotent(t *testing.T) {
	out1, dm1, err := Index([]byte(indexTestPage))
	if err != nil {
		t.Fatalf("Index (1-й проход): %v", err)
	}
	out2, dm2, err := Index(out1)
	if err != nil {
		t.Fatalf("Index (2-й проход): %v", err)
	}
	if !bytes.Equal(out1, out2) {
		t.Error("повторная индексация изменила HTML")
	}
	if !reflect.DeepEqual(dm1, dm2) {
		t.Error("повторная индексация изменила карту блоков")
	}
}

// TestIndexStabilityUnderEditAndInsert проверяет главный инвариант Шага 10:
// редактирование соседних блоков и вставка нового блока ПЕРЕД существующими
// не меняет ID старых элементов; новые получают номера после максимума.
func TestIndexStabilityUnderEditAndInsert(t *testing.T) {
	indexed, _, err := Index([]byte(indexTestPage))
	if err != nil {
		t.Fatalf("Index (исходный): %v", err)
	}
	// Правка проиндексированной страницы (сценарий патчера): текст соседнего
	// блока изменён, новый секцион вставлен в начало body.
	edited := strings.Replace(string(indexed),
		`<h1 class="sf-blk-002">Школа танцев</h1>`,
		`<h1 class="sf-blk-002">Школа танцев — набор открыт</h1>`, 1)
	edited = strings.Replace(edited, "<body>",
		`<body><section class="about"><h2>О школе</h2></section>`, 1)

	_, dm, err := Index([]byte(edited))
	if err != nil {
		t.Fatalf("Index (после правки): %v", err)
	}

	byID := map[string]Block{}
	for _, b := range dm.Blocks {
		byID[b.ID] = b
	}
	type probe struct {
		id          string
		tag, marker string
	}
	for _, p := range []probe{
		{"sf-blk-001", "header", "Записаться"},
		{"sf-blk-002", "h1", "набор открыт"},
		{"sf-blk-007", "section", "Наши курсы"},
		{"sf-blk-009", "div", "Бальные танцы"},
		{"sf-blk-015", "form", "Отправить"},
		{"sf-blk-017", "p", "Приём заявок открыт"},
	} {
		b, ok := byID[p.id]
		if !ok {
			t.Errorf("ID %q потерян после правки соседних блоков", p.id)
			continue
		}
		if b.Tag != p.tag || !strings.Contains(b.Text, p.marker) {
			t.Errorf("ID %q переназначен: тег %q, текст %q (ожидается %q + %q)", p.id, b.Tag, b.Text, p.tag, p.marker)
		}
	}
	// Новый блок получает номер после максимума исходных (017 → 018),
	// его h2 — следующий свободный (019).
	var aboutOK bool
	for _, b := range dm.Blocks {
		if b.Tag == "section" && strings.Contains(b.Text, "О школе") {
			if b.ID != "sf-blk-018" {
				t.Errorf("новый секцион получил %q, ожидался sf-blk-018 (после максимума)", b.ID)
			}
			aboutOK = true
		}
		if b.Tag == "h2" && strings.Contains(b.Text, "О школе") && b.ID != "sf-blk-019" {
			t.Errorf("h2 нового секциона получил %q, ожидался sf-blk-019", b.ID)
		}
	}
	if !aboutOK {
		t.Error("новый блок «О школе» не найден в карте")
	}
}

// TestIndexPreservesDonorAttributes проверяет, что индексатор не ломает
// атрибуты донора: data-sf-* для sf-runtime.js, локализованные пути ассетов,
// существующие классы (ID добавляется токеном, не подменяя класс) и тег рантайма.
func TestIndexPreservesDonorAttributes(t *testing.T) {
	out, _, err := Index([]byte(indexTestPage))
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	got := string(out)
	for _, keep := range []string{
		`src="assets/media/card1.jpg"`,
		`data-sf-modal-open="modal-book"`,
		`<script src="sf-runtime.js"`,
		`class="hero sf-blk-001"`,
		`class="card sf-blk-009"`,
		`class="card course-card--hit sf-blk-013"`,
	} {
		if !strings.Contains(got, keep) {
			t.Errorf("индексатор изменил атрибут/разметку; нет %q в выводе: %s", keep, firstLine(got))
		}
	}
}

// TestIndexDuplicateExistingIDs проверяет детерминированный ремонт дублей:
// первый элемент сохраняет ID, дубль переназначается на свободный номер.
func TestIndexDuplicateExistingIDs(t *testing.T) {
	src := `<!doctype html><html><body>
<div class="card sf-blk-005">Первый</div>
<div class="card sf-blk-005">Дубль</div>
</body></html>`
	out, dm, err := Index([]byte(src))
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	if len(dm.Blocks) != 2 {
		t.Fatalf("число блоков %d, ожидалось 2", len(dm.Blocks))
	}
	if dm.Blocks[0].ID != "sf-blk-005" {
		t.Errorf("первый блок: ID %q, ожидался sf-blk-005", dm.Blocks[0].ID)
	}
	if dm.Blocks[1].ID != "sf-blk-006" {
		t.Errorf("дубль: ID %q, ожидался sf-blk-006 (макс+1)", dm.Blocks[1].ID)
	}
	got := string(out)
	if strings.Count(got, "sf-blk-005") != 1 || strings.Count(got, "sf-blk-006") != 1 {
		t.Errorf("классы в HTML не отремонтированы детерминированно: %s", firstLine(got))
	}
}

// TestIndexPathFormat проверяет структурный путь блока: цепочка tag[n] от
// <html>, детерминированная между прогонами.
func TestIndexPathFormat(t *testing.T) {
	_, dm, err := Index([]byte(indexTestPage))
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	var hero Block
	for _, b := range dm.Blocks {
		if b.Type == TypeHero {
			hero = b
			break
		}
	}
	if hero.Path != "html[1]>body[1]>header[1]" {
		t.Errorf("путь hero = %q, ожидался html[1]>body[1]>header[1]", hero.Path)
	}
	pathPat := regexp.MustCompile(`^[a-z0-9]+\[\d+\](>[a-z0-9]+\[\d+\])*$`)
	for _, b := range dm.Blocks {
		if !pathPat.MatchString(b.Path) {
			t.Errorf("блок %q: некорректный путь %q", b.ID, b.Path)
		}
	}
}

// TestIndexSkipsInertSubtrees проверяет, что inert-узлы (script, style,
// template) и head не индексируются и их содержимое не попадает в карту.
func TestIndexSkipsInertSubtrees(t *testing.T) {
	src := `<!doctype html>
<html><head><title>Заголовок страницы</title><style>.sf-blk-001{}</style></head>
<body>
<p>Видимый текст</p>
<template><button>Скрытая кнопка</button></template>
<script>var x = "<button>JS-кнопка</button>";</script>
</body></html>`
	_, dm, err := Index([]byte(src))
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	if len(dm.Blocks) != 1 || dm.Blocks[0].Type != TypeText {
		t.Fatalf("ожидался ровно 1 блок (text), получено: %+v", dm.Blocks)
	}
	if strings.Contains(dm.Blocks[0].Text, "Скрытая кнопка") || strings.Contains(dm.Blocks[0].Text, "JS-кнопка") {
		t.Errorf("блок %q включил содержимое inert-узла: %q", dm.Blocks[0].ID, dm.Blocks[0].Text)
	}
}

// TestIndexRejectsEmpty проверяет отказ на пустом входе (nil-результаты).
func TestIndexRejectsEmpty(t *testing.T) {
	for _, src := range [][]byte{nil, {}, []byte("   \n\t ")} {
		out, dm, err := Index(src)
		if err == nil {
			t.Errorf("ожидалась ошибка для входа длины %d", len(src))
		}
		if out != nil || dm != nil {
			t.Error("при ошибке должны возвращаться nil-результаты")
		}
	}
}

// TestIndexTextExcerptLimit проверяет обрезку текстового фрагмента карты
// блоков до MaxBlockTextRunes.
func TestIndexTextExcerptLimit(t *testing.T) {
	long := strings.Repeat("д", 300)
	src := "<!doctype html><html><body><p>" + long + "</p></body></html>"
	_, dm, err := Index([]byte(src))
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	if len(dm.Blocks) != 1 {
		t.Fatalf("число блоков %d, ожидалось 1", len(dm.Blocks))
	}
	if r := []rune(dm.Blocks[0].Text); len(r) > MaxBlockTextRunes+1 { // руны + многоточие
		t.Errorf("фрагмент текста %d рун, лимит %d", len(r), MaxBlockTextRunes)
	}
	if !strings.HasPrefix(dm.Blocks[0].Text, "ддд") {
		t.Error("фрагмент текста не начинается с исходного")
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
