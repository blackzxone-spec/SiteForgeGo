// Гуманитарный AI-редактор блоков (Шаг 16, SPEC_v3.md §5): преобразование
// свободной текстовой команды пользователя («сделай кнопку оранжевой и
// перепиши призыв») в строгий JSON-патч для ОДНОГО выбранного блока
// sf-blk-XXX. Модель получает контекст только этого блока (тег и исходный
// innerHTML с маркерами <1>...</1>) и возвращает операции из белого списка
// set_text / set_style / set_attr; детерминированные операции (удаление,
// перемещение, скрытие, загрузка фото) выполняются без LLM через
// internal/patcher/direct.go и в промпт редактора не попадают.
//
// Пайплайн Propose:
//   - контекст блока извлекается patcher.ReadBlockContext (ошибка
//     ErrBlockNotFound — если блока нет в рабочей копии);
//   - системный промпт фиксирует контракт ответа (строгий JSON {"ops":[...]},
//     белые списки операций/CSS-свойств/атрибутов, правила маркеров, HEX-цвета);
//   - ответ модели разбирается строгим декодером CompleteJSON
//     (DisallowUnknownFields, ErrStrictJSON при любом расхождении);
//   - операции дополняются ID блока и текущей ревизией (base_rev) и проходят
//   - полную валидацию patcher.Applier.Validate до формирования предпросмотра:
//     невалидный патч модели отклоняется, состояние проекта не меняется;
//   - PatchPreview (блок, base_rev, операции, текст до/после) предназначен для
//     окна Diff: запись на диск происходит только явным ApplyPreview.
package ai

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"golang.org/x/net/html"

	"siteforge/internal/patcher"
	"siteforge/internal/storage"
)

// editorOps — белый список операций гуманитарного редактора: только правки
// содержимого и оформления выбранного блока. Удаление/перемещение/скрытие —
// детерминированные операции internal/patcher.DirectEditor (без LLM).
var editorOps = map[string]bool{
	storage.OpSetText:  true,
	storage.OpSetStyle: true,
	storage.OpSetAttr:  true,
}

// PatchPreview — предпросмотр патча AI-редактора для окна Diff (до записи
// на диск): операции уже валидны (patcher.Applier.Validate), base_rev зафиксирован.
type PatchPreview struct {
	ProjectID string
	BlockID   string
	BaseRev   int
	Ops       []storage.PatchOp
	// Before / After — текст блока до правки и после (для set_text After —
	// предложенный моделью текст с маркерами; если set_text отсутствует,
	// After равно Before).
	Before string
	After  string
}

// Editor — гуманитарный редактор блоков поверх пула LLM-слотов и патчера.
type Editor struct {
	pool    *Pool
	applier *patcher.Applier
}

// NewEditor создаёт редактор: пул слотов (используется слот worker) и
// менеджер хранилища (для контекста блока, валидации и применения патча).
func NewEditor(pool *Pool, mgr *storage.Manager) (*Editor, error) {
	if pool == nil {
		return nil, errors.New("ai: редактор: не передан пул слотов")
	}
	if mgr == nil {
		return nil, errors.New("ai: редактор: не передан менеджер хранилища")
	}
	return &Editor{pool: pool, applier: patcher.NewApplier(mgr)}, nil
}

// editorOp — одна операция в ответе модели (поле id отсутствует: редактор
// работает с одним блоком, ID проставляется детерминированно).
type editorOp struct {
	Op    string `json:"op"`
	Text  string `json:"text,omitempty"`
	Prop  string `json:"prop,omitempty"`
	Value string `json:"value,omitempty"`
}

// editorResponse — строгий JSON-контракт ответа модели редактора.
type editorResponse struct {
	Ops []editorOp `json:"ops"`
}

// Propose обрабатывает гуманитарный запрос пользователя к блоку blockID и
// возвращает валидный предпросмотр патча PatchPreview. Состояние проекта не
// меняется: запись на disk выполняется только ApplyPreview. Ошибки: блок не
// найден (patcher.ErrBlockNotFound), слот worker не настроен, ответ модели
// нарушает строгий JSON-контракт (ErrStrictJSON) или операция не проходит
// валидацию патчера (битые маркеры, свойство вне белого списка и т.п.).
func (e *Editor) Propose(ctx context.Context, projectID, blockID, request string) (*PatchPreview, error) {
	if e == nil || e.pool == nil || e.applier == nil {
		return nil, errors.New("ai: редактор: не инициализирован")
	}
	if strings.TrimSpace(request) == "" {
		return nil, errors.New("ai: редактор: пустой запрос пользователя")
	}
	worker, err := e.pool.Worker()
	if err != nil {
		return nil, err
	}

	ctx2, err := patcher.ReadBlockContext(e.applier.Mgr, projectID, blockID)
	if err != nil {
		return nil, err
	}
	meta, err := e.applier.Mgr.ReadMeta(projectID)
	if err != nil {
		return nil, err
	}

	req, err := e.buildRequest(ctx2, request)
	if err != nil {
		return nil, err
	}
	var resp editorResponse
	if _, err := worker.CompleteJSON(ctx, req, &resp); err != nil {
		return nil, err
	}
	if len(resp.Ops) == 0 {
		return nil, fmt.Errorf("%w: редактор: модель не вернула ни одной операции", ErrStrictJSON)
	}

	// Маппинг ответа в документ патча: ID блока и base_rev проставляются
	// детерминированно, операции ограничиваются белым списком редактора.
	ops := make([]storage.PatchOp, 0, len(resp.Ops))
	for _, op := range resp.Ops {
		if !editorOps[op.Op] {
			return nil, fmt.Errorf("%w: редактор: операция %q вне белого списка (set_text, set_style, set_attr)", ErrStrictJSON, op.Op)
		}
		ops = append(ops, storage.PatchOp{ID: blockID, Op: op.Op, Text: op.Text, Prop: op.Prop, Value: op.Value})
	}
	doc := &storage.PatchDocument{BaseRev: meta.Rev, Ops: ops}
	if err := e.applier.Validate(projectID, doc); err != nil {
		return nil, fmt.Errorf("ai: редактор: патч модели не прошёл валидацию: %w", err)
	}

	before := blockText([]byte(ctx2.InnerHTML))
	after := before
	for _, op := range ops {
		if op.Op == storage.OpSetText {
			after = op.Text
		}
	}
	return &PatchPreview{
		ProjectID: projectID,
		BlockID:   blockID,
		BaseRev:   meta.Rev,
		Ops:       ops,
		Before:    before,
		After:     after,
	}, nil
}

// ApplyPreview применяет согласованный предпросмотр через patcher.Applier
// (полная повторная валидация операций и контроль base_rev внутри транзакции
// storage.Mutate). При конфликте ревизий или невалидном патче состояние
// проекта остаётся нетронутым (patcher.ErrRevisionConflict).
func (e *Editor) ApplyPreview(projectID string, preview *PatchPreview) error {
	if e == nil || e.applier == nil {
		return errors.New("ai: редактор: не инициализирован")
	}
	if preview == nil {
		return errors.New("ai: редактор: не передан предпросмотр патча")
	}
	doc := &storage.PatchDocument{BaseRev: preview.BaseRev, Ops: preview.Ops}
	return e.applier.Apply(projectID, doc)
}

// buildRequest собирает промпт редактора: системная часть фиксирует строгий
// JSON-контракт и белые списки, пользовательская — контекст блока и запрос.
func (e *Editor) buildRequest(ctx2 *patcher.BlockContext, request string) (Request, error) {
	cssProps := sortedKeys(patcher.AllowedCSSProps)
	attrs := sortedKeys(patcher.AllowedAttrs)
	var b strings.Builder
	b.WriteString("Ты — редактор блоков страницы SiteForge Go. Пользователь описывает правку выбранного блока свободным текстом. ")
	b.WriteString("Преобразуй запрос в строгий JSON-патч этого блока.\n\n")
	b.WriteString("Формат ответа — ЕДИНСТВЕННЫЙ строгий JSON: {\"ops\":[{\"op\":\"set_text\",\"text\":\"...\"},")
	b.WriteString("{\"op\":\"set_style\",\"prop\":\"...\",\"value\":\"...\"},{\"op\":\"set_attr\",\"prop\":\"...\",\"value\":\"...\"}]}. ")
	b.WriteString("Поля id и index не использовать. Никакого текста вне JSON.\n\n")
	b.WriteString("Правила операций:\n")
	b.WriteString("1. set_text — новый текст блока. ")
	b.WriteString("Inline-теги исходного текста представлены маркерами <1>...</1> и <N/>: ")
	b.WriteString("набор, порядок и вложенность маркеров обязаны ТОЧНО совпадать с исходным содержимым блока, ")
	b.WriteString("посторонние HTML-теги запрещены, текст не пустой.\n")
	fmt.Fprintf(&b, "2. set_style — оформление. Разрешённые свойства: %s. ", strings.Join(cssProps, ", "))
	b.WriteString("Цвета — только в HEX-формате (#rrggbb); значения без символов ;{}<>\"'/*\\ и без url(...).\n")
	fmt.Fprintf(&b, "3. set_attr — атрибуты. Разрешённые атрибуты: %s; значение не пустое; href без схем javascript:/vbscript:/data:.\n", strings.Join(attrs, ", "))
	b.WriteString("4. Если запрос требует удаления, перемещения, скрытия блока или замены изображения — не выполняй их: ")
	b.WriteString("верни только те операции, которые выразимы правилами 1–3 (для изображения — set_attr alt/title или ничего).\n")
	b.WriteString("5. Не выдумывай факты, лицензии и статистику; сохраняй язык и тон исходного текста.\n")

	var u strings.Builder
	fmt.Fprintf(&u, "Блок %s (тег <%s>), текущее содержимое:\n%s\n\n", ctx2.ID, ctx2.Tag, ctx2.InnerHTML)
	fmt.Fprintf(&u, "Запрос пользователя: %s\n", strings.TrimSpace(request))
	fmt.Fprintf(&u, "Верни строгий JSON {\"ops\":[...]} с операциями только для блока %s.\n", ctx2.ID)

	return Request{
		Messages: []Message{
			{Role: RoleSystem, Content: b.String()},
			{Role: RoleUser, Content: u.String()},
		},
	}, nil
}

// blockText извлекает текст из HTML-фрагмента (предпросмотр Diff: текст до правки).
func blockText(inner []byte) string {
	if len(strings.TrimSpace(string(inner))) == 0 {
		return ""
	}
	root, err := html.Parse(strings.NewReader(string(inner)))
	if err != nil {
		return strings.TrimSpace(string(inner))
	}
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			sb.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return strings.Join(strings.Fields(sb.String()), " ")
}

// sortedKeys — детерминированный порядок ключей карты для промпта.
func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
