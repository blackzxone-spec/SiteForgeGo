// Тесты гуманитарного AI-редактора блоков (Шаг 16): преобразование свободного
// запроса пользователя в строгий JSON-патч через локальный httptest-сервер
// (Zero-Mock: реальные HTTP-запросы к mock-LLM, реальное хранилище проектов).
// Проверяются: состав промпта (контекст только выбранного блока), строгий
// JSON-контракт ответа (ErrStrictJSON), белый список операций редактора,
// валидация патча до предпросмотра, применение согласованного предпросмотра
// и контроль base_rev.
package ai

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"siteforge/internal/indexer"
	"siteforge/internal/patcher"
	"siteforge/internal/storage"
)

// editorHTML — рабочая копия с блоками: sf-blk-001 (секция с inline-тегами
// span/strong/br — маркеры 1/2/3), sf-blk-002 (кнопка-ссылка), sf-blk-003 (абзац).
const editorHTML = `<!DOCTYPE html>
<html><head><title>Тест</title></head>
<body>
<section class="sf-blk-001"><h2>Заголовок</h2><p>Текст <span class="hl">важный</span> и <strong>жирный</strong><br>продолжение</p></section>
<a class="sf-blk-002" href="#">Записаться</a>
<p class="sf-blk-003">Абзац</p>
</body></html>
`

func editorProject(t *testing.T) (*storage.Manager, string) {
	t.Helper()
	domMap := indexer.DOMMap{Blocks: []indexer.Block{
		{ID: "sf-blk-001", Type: indexer.TypeSection, Tag: "section", Path: "html[1]/body[1]/section[1]", Text: "Заголовок Текст важный и жирный продолжение"},
		{ID: "sf-blk-002", Type: indexer.TypeButton, Tag: "a", Path: "html[1]/body[1]/a[1]", Text: "Записаться"},
		{ID: "sf-blk-003", Type: indexer.TypeText, Tag: "p", Path: "html[1]/body[1]/p[1]", Text: "Абзац"},
	}}
	m, id := newAnonProject(t, editorHTML, domMap, storage.FactRegistry{})
	return m, id
}

func editorRev(t *testing.T, m *storage.Manager, id string) int {
	t.Helper()
	meta, err := m.ReadMeta(id)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	return meta.Rev
}

func newTestEditor(t *testing.T, worker *llmMock) (*Editor, *storage.Manager, string) {
	t.Helper()
	m, id := editorProject(t)
	pool := newAnonPool(t, worker, nil)
	ed, err := NewEditor(pool, m)
	if err != nil {
		t.Fatalf("NewEditor: %v", err)
	}
	return ed, m, id
}

// TestEditorProposeStyle — гуманитарный запрос «сделай кнопку оранжевой»
// превращается в валидный патч set_style; предпросмотр формируется ДО записи
// на диск (ревизия и файлы не меняются).
func TestEditorProposeStyle(t *testing.T) {
	mock := newLLMMock(t, `{"ops":[{"op":"set_style","prop":"background-color","value":"#f97316"}]}`)
	ed, m, id := newTestEditor(t, mock)
	rev := editorRev(t, m, id)

	preview, err := ed.Propose(context.Background(), id, "sf-blk-002", "сделай кнопку оранжевой")
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if preview.BaseRev != rev {
		t.Errorf("BaseRev предпросмотра = %d, текущая ревизия = %d", preview.BaseRev, rev)
	}
	if len(preview.Ops) != 1 || preview.Ops[0].Op != "set_style" || preview.Ops[0].ID != "sf-blk-002" ||
		preview.Ops[0].Prop != "background-color" || preview.Ops[0].Value != "#f97316" {
		t.Errorf("операции предпросмотра некорректны: %+v", preview.Ops)
	}
	if preview.Before != "Записаться" {
		t.Errorf("Before = %q, хочу «Записаться»", preview.Before)
	}
	// Промпт содержит контекст ТОЛЬКО выбранного блока и запрос пользователя.
	req := string(mock.lastRequest())
	if !strings.Contains(req, "сделай кнопку оранжевой") || !strings.Contains(req, "sf-blk-002") {
		t.Error("промпт не содержит запрос пользователя или ID блока")
	}
	if strings.Contains(req, "Текст важный и жирный") {
		t.Error("в промпт утекёк контекст другого блока (требуется контекст только выбранного блока)")
	}
	// До Apply состояние проекта не изменилось.
	if editorRev(t, m, id) != rev {
		t.Error("ревизия изменена на этапе предпросмотра")
	}
	if _, err := os.Stat(filepath.Join(m.ProjectDir(id), storage.DirWorking, "assets/css/custom_overrides.css")); !errors.Is(err, os.ErrNotExist) {
		t.Error("custom_overrides.css создан до Apply предпросмотра")
	}
}

// TestEditorProposeSetText — переприсвоение текста с маркерами: набор маркеров
// модели обязан совпадать с исходными inline-тегами блока.
func TestEditorProposeSetText(t *testing.T) {
	mock := newLLMMock(t, `{"ops":[{"op":"set_text","text":"Новый <1>важный</1> и <2>жирный</2><3/> текст"}]}`)
	ed, m, id := newTestEditor(t, mock)

	preview, err := ed.Propose(context.Background(), id, "sf-blk-001", "перепиши призыв дружелюбнее")
	if err != nil {
		t.Fatalf("Propose(set_text): %v", err)
	}
	if preview.After == "" || !strings.Contains(preview.After, "Новый") {
		t.Errorf("After предпросмотра не содержит новый текст: %q", preview.After)
	}
	if err := ed.ApplyPreview(id, preview); err != nil {
		t.Fatalf("ApplyPreview: %v", err)
	}
	html := readWorkingHTML(t, m, id)
	if !strings.Contains(html, "Новый <span") || !strings.Contains(html, "<br") {
		t.Errorf("маркеры не восстановлены в HTML: %s", html)
	}
}

// TestEditorProposeRejectsBrokenMarkers — маркер, отсутствующий в исходном
// блоке, отклоняется валидацией патчера ДО предпросмотра; состояние проекта
// не меняется.
func TestEditorProposeRejectsBrokenMarkers(t *testing.T) {
	mock := newLLMMock(t, `{"ops":[{"op":"set_text","text":"Текст с <9>чужим</9> маркером"}]}`)
	ed, m, id := newTestEditor(t, mock)
	rev := editorRev(t, m, id)

	if _, err := ed.Propose(context.Background(), id, "sf-blk-001", "перепиши"); err == nil {
		t.Fatal("битый маркер принят редактором")
	}
	if editorRev(t, m, id) != rev {
		t.Error("ревизия изменена при отклонённом ответе модели")
	}
	if readWorkingHTML(t, m, id) != editorHTML {
		t.Error("index.html изменён при отклонённом ответе модели")
	}
}

// TestEditorProposeStrictContract — нарушение строгого JSON-контракта
// (лишние поля, операция вне белого списка редактора, пустой ops) отклоняется
// с ErrStrictJSON.
func TestEditorProposeStrictContract(t *testing.T) {
	cases := map[string]string{
		"лишнее поле":         `{"ops":[{"op":"set_style","prop":"color","value":"#fff","extra":1}]}`,
		"операция вне списка": `{"ops":[{"op":"remove_block","text":""}]}`,
		"пустой ops":          `{"ops":[]}`,
		"посторонний текст":   "Вот патч: {\"ops\":[]} и пояснения",
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			mock := newLLMMock(t, reply)
			ed, m, id := newTestEditor(t, mock)
			_ = m
			rev := editorRev(t, m, id)
			_, err := ed.Propose(context.Background(), id, "sf-blk-003", "поменяй")
			if !errors.Is(err, ErrStrictJSON) {
				t.Errorf("ожидался ErrStrictJSON, получено: %v", err)
			}
			if editorRev(t, m, id) != rev {
				t.Error("ревизия изменена при невалидном ответе модели")
			}
		})
	}
}

// TestEditorApplyPreviewConflict — Apply согласованного предпросмотра меняет
// состояние проекта; устаревший base_rev отклоняется ErrRevisionConflict.
func TestEditorApplyPreviewAndConflict(t *testing.T) {
	mock := newLLMMock(t, `{"ops":[{"op":"set_style","prop":"color","value":"#ff0000"}]}`)
	ed, m, id := newTestEditor(t, mock)
	rev := editorRev(t, m, id)

	preview, err := ed.Propose(context.Background(), id, "sf-blk-003", "сделай текст красным")
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if err := ed.ApplyPreview(id, preview); err != nil {
		t.Fatalf("ApplyPreview: %v", err)
	}
	css, err := os.ReadFile(filepath.Join(m.ProjectDir(id), storage.DirWorking, "assets/css/custom_overrides.css"))
	if err != nil {
		t.Fatalf("custom_overrides.css не создан: %v", err)
	}
	if !strings.Contains(string(css), "color: #ff0000;") {
		t.Errorf("правило цвета не записано: %s", css)
	}
	if editorRev(t, m, id) != rev+1 {
		t.Error("ревизия не инкрементирована после Apply")
	}
	// Повторное применение того же предпросмотра (base_rev устарел) — конфликт.
	if err := ed.ApplyPreview(id, preview); !errors.Is(err, patcher.ErrRevisionConflict) {
		t.Errorf("ожидался ErrRevisionConflict, получено: %v", err)
	}
}

// TestEditorBlockNotFound — несуществующий sf-blk-XXX отклоняется до вызова LLM.
func TestEditorBlockNotFound(t *testing.T) {
	mock := newLLMMock(t, `{"ops":[{"op":"set_style","prop":"color","value":"#fff"}]}`)
	ed, _, id := newTestEditor(t, mock)

	if _, err := ed.Propose(context.Background(), id, "sf-blk-099", "поменяй"); !errors.Is(err, patcher.ErrBlockNotFound) {
		t.Fatalf("ожидался ErrBlockNotFound, получено: %v", err)
	}
	if mock.calls() != 0 {
		t.Errorf("LLM вызван %d раз(а) несмотря на отсутствующий блок", mock.calls())
	}
}

// TestEditorEmptyRequest — пустой запрос пользователя отклоняется без вызова LLM.
func TestEditorEmptyRequest(t *testing.T) {
	mock := newLLMMock(t, `{"ops":[{"op":"set_style","prop":"color","value":"#fff"}]}`)
	ed, _, id := newTestEditor(t, mock)

	if _, err := ed.Propose(context.Background(), id, "sf-blk-003", "   "); err == nil {
		t.Fatal("пустой запрос принят")
	}
	if mock.calls() != 0 {
		t.Error("LLM вызван при пустом запросе")
	}
}

// TestEditorPromptContainsBlockContext — в пользовательской части промпта
// присутствует исходное содержимое выбранного блока (для маркеров модели).
func TestEditorPromptContainsBlockContext(t *testing.T) {
	mock := newLLMMock(t, `{"ops":[{"op":"set_attr","prop":"title","value":"Записаться на курс"}]}`)
	ed, _, id := newTestEditor(t, mock)

	if _, err := ed.Propose(context.Background(), id, "sf-blk-002", "добавь подсказку"); err != nil {
		t.Fatalf("Propose(set_attr): %v", err)
	}
	reqBody := mock.lastRequest()
	var parsed map[string]any
	if err := json.Unmarshal(reqBody, &parsed); err != nil {
		t.Fatalf("разбор тела запроса mock-LLM: %v", err)
	}
	msgs, _ := parsed["messages"].([]any)
	if len(msgs) < 2 {
		t.Fatalf("в запросе %d сообщений, хочу >= 2", len(msgs))
	}
	userMsg, _ := msgs[len(msgs)-1].(map[string]any)
	content, _ := userMsg["content"].(string)
	if !strings.Contains(content, "Записаться") || !strings.Contains(content, "добавь подсказку") {
		t.Errorf("промпт не содержит контекст блока или запрос: %q", content)
	}
}
