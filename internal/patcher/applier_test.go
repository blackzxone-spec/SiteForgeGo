// Тесты пакета internal/patcher (Шаг 14, SPEC_v3.md §5): токенайзер маркеров
// <1>...</1> (валидные, битые/незакрытые, вложенные теги, блокировка XSS) и
// атомарный JSON-патчер (успешное применение всех пяти операций, конфликт
// ревизий base_rev, несуществующий sf-blk-XXX, откат без частичной порчи,
// белый список CSS-свойств и атрибутов, запись в custom_overrides.css).
// Zero-Mock: реальные файлы реального хранилища, без заглушек.
package patcher

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"siteforge/internal/indexer"
	"siteforge/internal/storage"
)

// testHTML — рабочая копия с тремя блоками: sf-blk-001 (секция с inline-тегами
// span/strong/br — маркеры 1/2/3), sf-blk-002 и sf-blk-003 (абзацы).
const testHTML = `<!DOCTYPE html>
<html><head><title>Тест</title></head>
<body>
<section class="sf-blk-001"><h2>Заголовок</h2><p>Текст <span class="hl">важный</span> и <strong>жирный</strong><br>продолжение</p></section>
<p class="sf-blk-002">Абзац два</p>
<p class="sf-blk-003">Абзац три</p>
</body></html>
`

func newTestProject(t *testing.T) (*storage.Manager, string) {
	t.Helper()
	m := storage.NewManagerAt(t.TempDir())
	const id = "proj"
	if _, err := m.Init(id, "Тест", "https://example.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	domMap := indexer.DOMMap{Blocks: []indexer.Block{
		{ID: "sf-blk-001", Type: indexer.TypeSection, Tag: "section", Path: "html[1]/body[1]/section[1]", Text: "Заголовок Текст важный и жирный продолжение"},
		{ID: "sf-blk-002", Type: indexer.TypeText, Tag: "p", Path: "html[1]/body[1]/p[1]", Text: "Абзац два"},
		{ID: "sf-blk-003", Type: indexer.TypeText, Tag: "p", Path: "html[1]/body[1]/p[2]", Text: "Абзац три"},
	}}
	err := m.Mutate(id, "build_working", func(tx *storage.Tx) error {
		if err := tx.WriteFile(filepath.Join(storage.DirWorking, "index.html"), []byte(testHTML), 0o644); err != nil {
			return err
		}
		return tx.WriteJSON("dom_map.json", &domMap)
	})
	if err != nil {
		t.Fatalf("Mutate(build_working): %v", err)
	}
	return m, id
}

// currentRev — текущая ревизия проекта (после Init + build_working равна 2).
func currentRev(t *testing.T, m *storage.Manager, id string) int {
	t.Helper()
	meta, err := m.ReadMeta(id)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	return meta.Rev
}

func readWorking(t *testing.T, m *storage.Manager, id, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(m.ProjectDir(id), storage.DirWorking, rel))
	if err != nil {
		t.Fatalf("чтение working/%s: %v", rel, err)
	}
	return data
}

func readDOMMap(t *testing.T, m *storage.Manager, id string) indexer.DOMMap {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(m.ProjectDir(id), "dom_map.json"))
	if err != nil {
		t.Fatalf("чтение dom_map.json: %v", err)
	}
	var dm indexer.DOMMap
	if err := json.Unmarshal(data, &dm); err != nil {
		t.Fatalf("разбор dom_map.json: %v", err)
	}
	return dm
}

// patchJSON собирает patch.json с текущей ревизией проекта.
func patchJSON(t *testing.T, m *storage.Manager, id string, ops string) []byte {
	t.Helper()
	rev := currentRev(t, m, id)
	doc := map[string]any{"base_rev": rev, "ops": json.RawMessage(ops)}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("сборка патча: %v", err)
	}
	return data
}

func applyRaw(t *testing.T, m *storage.Manager, id string, data []byte) error {
	t.Helper()
	doc, err := ParsePatch(data)
	if err != nil {
		t.Fatalf("ParsePatch: %v", err)
	}
	return NewApplier(m).Apply(id, doc)
}

// --- Токенайзер маркеров: валидные случаи ---------------------------------

func TestTokenizeHTMLValid(t *testing.T) {
	src := []byte(`<span class="a">текст <strong>жирный</strong></span><br>хвост`)
	markers, err := TokenizeHTML(src)
	if err != nil {
		t.Fatalf("TokenizeHTML: %v", err)
	}
	if len(markers) != 3 {
		t.Fatalf("маркеров = %d, хочу 3: %+v", len(markers), markers)
	}
	if markers[0].N != 1 || markers[0].Tag != "span" || markers[0].OpenTag != `<span class="a">` || markers[0].CloseTag != "</span>" || markers[0].SelfClosing {
		t.Errorf("маркер 1: %+v", markers[0])
	}
	if markers[1].N != 2 || markers[1].Tag != "strong" || markers[1].OpenTag != "<strong>" || markers[1].CloseTag != "</strong>" {
		t.Errorf("маркер 2 (вложенный): %+v", markers[1])
	}
	if markers[2].N != 3 || markers[2].Tag != "br" || !markers[2].SelfClosing || markers[2].OpenTag != "<br>" || markers[2].CloseTag != "" {
		t.Errorf("маркер 3 (br): %+v", markers[2])
	}
}

func TestTokenizeHTMLEscapesAttrsAndDropsDangerousHref(t *testing.T) {
	markers, err := TokenizeHTML([]byte(`<span class="a&b">x</span> <a href="/page?a=1&b=2">ссылка</a> <a href="javascript:alert(1)">опасная</a>`))
	if err != nil {
		t.Fatalf("TokenizeHTML: %v", err)
	}
	if len(markers) != 3 {
		t.Fatalf("маркеров = %d, хочу 3", len(markers))
	}
	if markers[0].OpenTag != `<span class="a&amp;b">` {
		t.Errorf("класс с & обязан экранироваться: %q", markers[0].OpenTag)
	}
	if markers[1].OpenTag != `<a href="/page?a=1&amp;b=2">` {
		t.Errorf("href обязан экранироваться: %q", markers[1].OpenTag)
	}
	if strings.Contains(markers[2].OpenTag, "javascript") {
		t.Errorf("href с javascript:-схемой обязан отбрасываться: %q", markers[2].OpenTag)
	}
}

func TestReassembleValid(t *testing.T) {
	markers, err := TokenizeHTML([]byte(`<span class="a">текст <strong>жирный</strong></span><br>`))
	if err != nil {
		t.Fatalf("TokenizeHTML: %v", err)
	}
	got, err := Reassemble(`До <1>важного</1> и <2>сильного</2><3/> хвост & дело`, markers)
	if err != nil {
		t.Fatalf("Reassemble: %v", err)
	}
	want := `До <span class="a">важного</span> и <strong>сильного</strong><br> хвост &amp; дело`
	if got != want {
		t.Errorf("Reassemble =\n%q\nхочу\n%q", got, want)
	}
}

func TestReassembleEscapesText(t *testing.T) {
	got, err := Reassemble(`5 < 6 & 7 > 3`, nil)
	if err != nil {
		t.Fatalf("Reassemble: %v", err)
	}
	if got != `5 &lt; 6 &amp; 7 &gt; 3` {
		t.Errorf("экранирование текста: %q", got)
	}
}

// --- Токенайзер маркеров: блокировка ---------------------------------------

func TestReassembleRejects(t *testing.T) {
	markers, err := TokenizeHTML([]byte(`<span class="a">текст</span> <strong>жирный</strong> <br>`))
	if err != nil {
		t.Fatalf("TokenizeHTML: %v", err)
	}
	cases := []struct {
		name string
		text string
		want string // ключевая фраза в сообщении об ошибке
	}{
		{"незакрытый маркер", `<1>текст`, "незакрытые маркеры"},
		{"лишнее закрытие", `</1>`, "непарен"},
		{"незарегистрированный номер", `<9>текст</9>`, "не зарегистрирован"},
		{"вложенность одного маркера", `<1><1>текст</1></1>`, "вложенность одного маркера"},
		{"самозакрывающаяся форма парного", `<1/>`, "самозакрывающаяся форма запрещена"},
		{"закрывающая форма для br", `<3/>текст</3>`, "не имеет закрывающей формы"},
		{"открывающая форма для br", `<3>`, "открывающая форма запрещена"},
		{"чужой тег script", `<1>текст</1><script>alert(1)</script>`, "посторонний тег"},
		{"чужой тег iframe", `<iframe src=x></iframe>`, "посторонний тег"},
		{"атрибут-инъекция внутри маркера", `<1 onclick=alert(1)>текст</1>`, "битый маркер"},
		{"битый маркер без закрывающей скобки", `цена <12`, "битый маркер"},
		{"нарушение порядка закрытия", `<1><2>текст</2>`, "незакрытые маркеры"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Reassemble(tc.text, markers)
			if err == nil {
				t.Fatalf("ожидалась ошибка для %q", tc.text)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ошибка %q не содержит %q", err.Error(), tc.want)
			}
		})
	}
}

// --- Патчер: успешное применение -------------------------------------------

func TestApplySetTextSuccess(t *testing.T) {
	m, id := newTestProject(t)

	patch := patchJSON(t, m, id, `[{"id":"sf-blk-001","op":"set_text","text":"Новый <2>текст</2> & <3/>"}]`)
	if err := applyRaw(t, m, id, patch); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	if rev := currentRev(t, m, id); rev != 3 {
		t.Errorf("ревизия = %d, хочу 3", rev)
	}
	html := string(readWorking(t, m, id, "index.html"))
	if !strings.Contains(html, "<strong>текст</strong>") {
		t.Errorf("маркер <2> не восстановлен в <strong>: %q", html)
	}
	if !strings.Contains(html, "&amp;") || !strings.Contains(html, "<br/>") {
		t.Errorf("текст не экранирован / br не восстановлен: %q", html)
	}
	if strings.Contains(html, "<h2>") || strings.Contains(html, "Заголовок") {
		t.Errorf("старое содержимое блока обязано быть заменено: %q", html)
	}

	dm := readDOMMap(t, m, id)
	if len(dm.Blocks) != 3 {
		t.Fatalf("блоков в карте = %d, хочу 3", len(dm.Blocks))
	}
	if !strings.Contains(dm.Blocks[0].Text, "Новый текст") {
		t.Errorf("Text карты блоков не обновлён: %q", dm.Blocks[0].Text)
	}
	if dm.Blocks[0].Type != indexer.TypeSection || dm.Blocks[0].Path == "" {
		t.Errorf("тип/путь блока обязаны сохраняться: %+v", dm.Blocks[0])
	}

	entries, err := m.ReadWAL(id)
	if err != nil {
		t.Fatalf("ReadWAL: %v", err)
	}
	last := entries[len(entries)-1]
	if last.Op != storage.WALopMutate || last.Rev != 3 {
		t.Errorf("последняя запись журнала: %+v", last)
	}
}

func TestApplySetAttrSuccess(t *testing.T) {
	m, id := newTestProject(t)
	patch := patchJSON(t, m, id, `[{"id":"sf-blk-002","op":"set_attr","prop":"title","value":"Подсказка"}]`)
	if err := applyRaw(t, m, id, patch); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	html := string(readWorking(t, m, id, "index.html"))
	if !strings.Contains(html, `title="Подсказка"`) {
		t.Errorf("атрибут title не применён: %q", html)
	}
}

func TestApplySetStyleWritesOverridesCSS(t *testing.T) {
	m, id := newTestProject(t)

	// Первая правка: правило создаётся.
	patch := patchJSON(t, m, id, `[{"id":"sf-blk-002","op":"set_style","prop":"letter-spacing","value":"3px"}]`)
	if err := applyRaw(t, m, id, patch); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	css := string(readWorking(t, m, id, "assets/css/custom_overrides.css"))
	if !strings.Contains(css, ".sf-blk-002") || !strings.Contains(css, "letter-spacing: 3px;") {
		t.Fatalf("custom_overrides.css: %q", css)
	}

	// Вторая правка того же свойства: правило обновляется, без дублирования.
	patch = patchJSON(t, m, id, `[{"id":"sf-blk-002","op":"set_style","prop":"letter-spacing","value":"5px"}]`)
	if err := applyRaw(t, m, id, patch); err != nil {
		t.Fatalf("Apply (обновление): %v", err)
	}
	css = string(readWorking(t, m, id, "assets/css/custom_overrides.css"))
	if !strings.Contains(css, "letter-spacing: 5px;") || strings.Contains(css, "3px") {
		t.Errorf("обновление свойства: %q", css)
	}
	if strings.Count(css, ".sf-blk-002") != 1 {
		t.Errorf("дублей правила быть не должно: %q", css)
	}
	if rev := currentRev(t, m, id); rev != 4 {
		t.Errorf("ревизия = %d, хочу 4", rev)
	}
}

func TestApplyRemoveBlock(t *testing.T) {
	m, id := newTestProject(t)
	patch := patchJSON(t, m, id, `[{"id":"sf-blk-002","op":"remove_block"}]`)
	if err := applyRaw(t, m, id, patch); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	html := string(readWorking(t, m, id, "index.html"))
	if strings.Contains(html, "sf-blk-002") {
		t.Errorf("блок обязан быть удалён: %q", html)
	}
	dm := readDOMMap(t, m, id)
	if len(dm.Blocks) != 2 {
		t.Fatalf("блоков в карте = %d, хочу 2", len(dm.Blocks))
	}
	for _, b := range dm.Blocks {
		if b.ID == "sf-blk-002" {
			t.Error("удалённый блок остался в карте блоков")
		}
	}
}

func TestApplyMoveBlock(t *testing.T) {
	m, id := newTestProject(t)

	// Перемещение sf-blk-003 на позицию 0: порядок в DOM и в карте — 003, 001, 002.
	patch := patchJSON(t, m, id, `[{"id":"sf-blk-003","op":"move_block","index":0}]`)
	if err := applyRaw(t, m, id, patch); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	html := string(readWorking(t, m, id, "index.html"))
	i3, i1 := strings.Index(html, "sf-blk-003"), strings.Index(html, "sf-blk-001")
	if i3 < 0 || i1 < 0 || i3 > i1 {
		t.Errorf("порядок блоков не изменён: %q", html)
	}
	dm := readDOMMap(t, m, id)
	if len(dm.Blocks) != 3 || dm.Blocks[0].ID != "sf-blk-003" || dm.Blocks[1].ID != "sf-blk-001" || dm.Blocks[2].ID != "sf-blk-002" {
		t.Errorf("порядок карты блоков: %+v", dm.Blocks)
	}

	// Перемещение в конец: index == len списка после удаления.
	patch = patchJSON(t, m, id, `[{"id":"sf-blk-001","op":"move_block","index":2}]`)
	if err := applyRaw(t, m, id, patch); err != nil {
		t.Fatalf("Apply (в конец): %v", err)
	}
	dm = readDOMMap(t, m, id)
	if len(dm.Blocks) != 3 || dm.Blocks[2].ID != "sf-blk-001" {
		t.Errorf("перемещение в конец: %+v", dm.Blocks)
	}
	html = string(readWorking(t, m, id, "index.html"))
	i1, i3 = strings.Index(html, "sf-blk-001"), strings.Index(html, "sf-blk-003")
	if i1 < 0 || i3 < 0 || i1 < i3 {
		t.Errorf("sf-blk-001 обязан стать последним: %q", html)
	}
}

// --- Патчер: отказ и атомарность -------------------------------------------

func TestApplyXSSBlocked(t *testing.T) {
	m, id := newTestProject(t)
	before := readWorking(t, m, id, "index.html")
	revBefore := currentRev(t, m, id)

	// Приёмочный тест Шага 14: XSS-попытка через ответ модели.
	patch := patchJSON(t, m, id, `[{"id":"sf-blk-001","op":"set_text","text":"<1>Текст</1><script>alert(1)</script>"}]`)
	err := applyRaw(t, m, id, patch)
	if err == nil {
		t.Fatal("XSS-патч обязан быть отклонён")
	}
	if !strings.Contains(err.Error(), "посторонний тег") {
		t.Errorf("ошибка %q обязана объяснять блокировку постороннего тега", err.Error())
	}
	after := readWorking(t, m, id, "index.html")
	if string(before) != string(after) {
		t.Error("index.html изменён несмотря на отказ — частичная порча")
	}
	if rev := currentRev(t, m, id); rev != revBefore {
		t.Errorf("ревизия изменилась после отказа: %d != %d", rev, revBefore)
	}
	if _, err := os.Stat(filepath.Join(m.ProjectDir(id), storage.DirWorking, "assets", "css", "custom_overrides.css")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("custom_overrides.css не обязан появляться при отказе: %v", err)
	}
}

func TestApplyRevisionConflict(t *testing.T) {
	m, id := newTestProject(t)
	before := readWorking(t, m, id, "index.html")

	for _, stale := range []int{1, 99} {
		doc := &storage.PatchDocument{
			BaseRev: stale,
			Ops:     []storage.PatchOp{{ID: "sf-blk-002", Op: storage.OpSetAttr, Prop: "title", Value: "X"}},
		}
		err := NewApplier(m).Apply(id, doc)
		if !errors.Is(err, ErrRevisionConflict) {
			t.Errorf("base_rev=%d: ошибка %v, хочу ErrRevisionConflict", stale, err)
		}
	}
	if string(before) != string(readWorking(t, m, id, "index.html")) {
		t.Error("index.html изменён при конфликте ревизий")
	}
	if rev := currentRev(t, m, id); rev != 2 {
		t.Errorf("ревизия = %d, хочу 2 (без изменений)", rev)
	}
}

func TestApplyBlockNotFound(t *testing.T) {
	m, id := newTestProject(t)
	before := readWorking(t, m, id, "index.html")
	patch := patchJSON(t, m, id, `[{"id":"sf-blk-999","op":"set_text","text":"текст"}]`)
	err := applyRaw(t, m, id, patch)
	if !errors.Is(err, ErrBlockNotFound) {
		t.Fatalf("ошибка %v, хочу ErrBlockNotFound", err)
	}
	if string(before) != string(readWorking(t, m, id, "index.html")) {
		t.Error("index.html изменён при отсутствующем блоке")
	}
	if rev := currentRev(t, m, id); rev != 2 {
		t.Errorf("ревизия = %d, хочу 2", rev)
	}
}

func TestApplyRollbackOnBadOp(t *testing.T) {
	m, id := newTestProject(t)
	beforeHTML := readWorking(t, m, id, "index.html")
	beforeMap, err := os.ReadFile(filepath.Join(m.ProjectDir(id), "dom_map.json"))
	if err != nil {
		t.Fatalf("чтение dom_map.json: %v", err)
	}

	// Валидная первая операция + невалидная вторая (свойство вне белого списка):
	// ни одна запись не выполняется, состояние проекта нетронуто.
	patch := patchJSON(t, m, id, `[
		{"id":"sf-blk-001","op":"set_text","text":"Новый текст"},
		{"id":"sf-blk-002","op":"set_style","prop":"behavior","value":"url(#default#usercontent)"}
	]`)
	err = applyRaw(t, m, id, patch)
	if err == nil {
		t.Fatal("патч с невалидным свойством обязан быть отклонён")
	}
	if !strings.Contains(err.Error(), "белого списка") {
		t.Errorf("ошибка %q обязана ссылаться на белый список CSS-свойств", err.Error())
	}
	if string(beforeHTML) != string(readWorking(t, m, id, "index.html")) {
		t.Error("index.html изменён при отклонённом патче — частичная порча")
	}
	afterMap, err := os.ReadFile(filepath.Join(m.ProjectDir(id), "dom_map.json"))
	if err != nil {
		t.Fatalf("чтение dom_map.json: %v", err)
	}
	if string(beforeMap) != string(afterMap) {
		t.Error("dom_map.json изменён при отклонённом патче")
	}
	if rev := currentRev(t, m, id); rev != 2 {
		t.Errorf("ревизия = %d, хочу 2", rev)
	}
}

func TestApplyWhitelistRejections(t *testing.T) {
	cases := []struct {
		name string
		ops  string
		want string
	}{
		{"CSS-свойство вне белого списка", `[{"id":"sf-blk-002","op":"set_style","prop":"behavior","value":"x"}]`, "белого списка"},
		{"инъекция в значение CSS", `[{"id":"sf-blk-002","op":"set_style","prop":"color","value":"red;} body {"}]`, "запрещённые символы"},
		{"атрибут вне белого списка", `[{"id":"sf-blk-002","op":"set_attr","prop":"onclick","value":"alert(1)"}]`, "белого списка"},
		{"href с javascript:-схемой", `[{"id":"sf-blk-002","op":"set_attr","prop":"href","value":"javascript:alert(1)"}]`, "запрещённой схемой"},
		{"неизвестная операция", `[{"id":"sf-blk-002","op":"exec_script","value":"x"}]`, "неизвестная операция"},
		{"index вне диапазона", `[{"id":"sf-blk-002","op":"move_block","index":9}]`, "вне диапазона"},
		{"пустой set_text", `[{"id":"sf-blk-002","op":"set_text","text":"  "}]`, "пустой текст"},
		{"лишнее поле у операции", `[{"id":"sf-blk-002","op":"remove_block","text":"x"}]`, "не использует поле text"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, id := newTestProject(t)
			before := readWorking(t, m, id, "index.html")
			patch := patchJSON(t, m, id, tc.ops)
			err := applyRaw(t, m, id, patch)
			if err == nil {
				t.Fatalf("ожидалась ошибка: %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ошибка %q не содержит %q", err.Error(), tc.want)
			}
			if string(before) != string(readWorking(t, m, id, "index.html")) {
				t.Error("index.html изменён при отклонённом патче")
			}
			if rev := currentRev(t, m, id); rev != 2 {
				t.Errorf("ревизия = %d, хочу 2", rev)
			}
		})
	}
}

func TestParsePatchStrict(t *testing.T) {
	cases := []struct {
		name string
		data string
	}{
		{"пустой ввод", ``},
		{"невалидный JSON", `{"base_rev":1,`},
		{"неизвестное поле документа", `{"base_rev":1,"ops":[],"extra":true}`},
		{"неизвестное поле операции", `{"base_rev":1,"ops":[{"id":"sf-blk-001","op":"set_text","text":"x","evil":1}]}`},
		{"данные после значения", `{"base_rev":1,"ops":{}}{}`},
		{"несовпадение типа", `{"base_rev":"нет","ops":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParsePatch([]byte(tc.data)); err == nil {
				t.Errorf("ожидалась ошибка разбора: %s", tc.name)
			}
		})
	}
}

func TestApplyEmptyPatch(t *testing.T) {
	m, id := newTestProject(t)
	if err := applyRaw(t, m, id, []byte(`{"base_rev":2,"ops":[]}`)); err == nil {
		t.Fatal("пустой список операций обязан отклоняться")
	}
	if rev := currentRev(t, m, id); rev != 2 {
		t.Errorf("ревизия = %d, хочу 2", rev)
	}
}
