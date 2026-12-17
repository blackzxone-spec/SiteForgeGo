// Атомарный JSON-патчер (Шаг 14, SPEC_v3.md §5): применение структурированных
// операций patch.json к блокам sf-blk-XXX рабочей копии проекта. Сырой HTML
// от модели запрещён: текст операций проходит через токенайзер маркеров
// <1>...</1> (markers.go) с html.EscapeString(). Все операции валидируются до
// записи и выполняются одной атомарной транзакцией storage.Mutate: при любой
// ошибке файл index.html, dom_map.json, custom_overrides.css и ревизия проекта
// остаются нетронутыми (частичная порча исключена), снимок ревизии — основа Undo.
package patcher

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"siteforge/internal/indexer"
	"siteforge/internal/storage"
)

// Sentinel-ошибки патчера.
var (
	// ErrRevisionConflict — base_rev патча не совпадает с текущей ревизией
	// проекта (SPEC_v3.md §5.1): патч устарел, применение отклонено целиком.
	ErrRevisionConflict = errors.New("патчер: конфликт ревизий base_rev")
	// ErrBlockNotFound — блок sf-blk-XXX отсутствует в рабочей копии.
	ErrBlockNotFound = errors.New("патчер: блок не найден")
)

const (
	// overridesCSSRel — путь custom_overrides.css внутри working/ (Шаг 14:
	// set_style пишется только сюда, по классу sf-blk-XXX).
	overridesCSSRel = "assets/css/custom_overrides.css"
	// domMapRel — путь карты блоков (пишется в корень проекта, см. Шаг 12).
	domMapRel = "dom_map.json"
)

// AllowedAttrs — белый список атрибутов операции set_attr (SPEC_v3.md §5.2).
var AllowedAttrs = map[string]bool{"alt": true, "title": true, "href": true}

// AllowedCSSProps — белый список CSS-свойств операции set_style (Шаг 14):
// только визуальные свойства, без поведенческих (@import, behavior, -moz-binding).
var AllowedCSSProps = map[string]bool{
	"color":            true,
	"background-color": true,
	"font-size":        true,
	"font-weight":      true,
	"font-style":       true,
	"text-align":       true,
	"letter-spacing":   true,
	"line-height":      true,
	"padding":          true,
	"margin":           true,
	"border-radius":    true,
	"max-width":        true,
}

var (
	blockIDRe    = regexp.MustCompile(`^sf-blk-\d{3}$`)
	unsafeCSSVal = regexp.MustCompile(`[;{}<>"'/*\\]|url\s*\(|expression\s*\(|javascript\s*:`)
)

// ParsePatch строго разбирает JSON патча модели: невалидный JSON, неизвестные
// поля (DisallowUnknownFields) и данные после основного значения отклоняются.
func ParsePatch(data []byte) (*storage.PatchDocument, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("патчер: пустой JSON патча")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var doc storage.PatchDocument
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("патчер: некорректный JSON патча: %w", err)
	}
	if dec.More() {
		return nil, errors.New("патчер: в JSON патча есть данные после основного значения")
	}
	return &doc, nil
}

// Applier применяет JSON-патчи к проектам хранилища.
type Applier struct {
	Mgr *storage.Manager
}

// NewApplier создаёт патчер поверх менеджера хранилища.
func NewApplier(mgr *storage.Manager) *Applier { return &Applier{Mgr: mgr} }

// checkPatchDoc проверяет форму документа патча до любых обращений
// к хранилищу (общая пре-проверка Apply и Validate).
func checkPatchDoc(doc *storage.PatchDocument) error {
	if doc == nil {
		return errors.New("патчер: не передан документ патча")
	}
	if doc.BaseRev < 1 {
		return fmt.Errorf("патчер: base_rev патча %d обязан быть >= 1", doc.BaseRev)
	}
	if len(doc.Ops) == 0 {
		return errors.New("патчер: патч не содержит операций")
	}
	return nil
}

// Validate выполняет полный контроль валидности патча БЕЗ записи на диск:
// проверка base_rev, разбор и парсинг working/index.html, сбор блоков и фаза 1
// валидации всех операций (белые списки, маркеры <1>...</1>, диапазоны index).
// Используется AI-редактором (internal/ai/editor.go) для отбраковки ответа
// модели до формирования предпросмотра Diff; Apply повторно валидирует патч
// внутри транзакции независимо.
func (a *Applier) Validate(projectID string, doc *storage.PatchDocument) error {
	if a == nil || a.Mgr == nil {
		return errors.New("патчер: не задан менеджер хранилища")
	}
	if err := checkPatchDoc(doc); err != nil {
		return err
	}
	meta, err := a.Mgr.ReadMeta(projectID)
	if err != nil {
		return err
	}
	if doc.BaseRev != meta.Rev {
		return fmt.Errorf("%w: патч base_rev=%d, текущая ревизия проекта=%d", ErrRevisionConflict, doc.BaseRev, meta.Rev)
	}
	root, _, err := readWorkingDOM(a.Mgr, projectID)
	if err != nil {
		return err
	}
	blocks, err := collectBlocks(root)
	if err != nil {
		return err
	}
	_, _, err = validateOps(doc, blocks)
	return err
}

// BlockContext — контекст одного блока sf-blk-XXX для промптов AI-редактора:
// тег элемента и его исходное innerHTML (основа для токенайзера маркеров).
type BlockContext struct {
	ID        string
	Tag       string
	InnerHTML string
}

// ReadBlockContext извлекает из working/index.html проекта блок blockID и
// возвращает его тег и сериализованный innerHTML. Ошибка ErrBlockNotFound —
// если блок отсутствует; некорректный формат ID отклоняется до чтения диска.
func ReadBlockContext(mgr *storage.Manager, projectID, blockID string) (*BlockContext, error) {
	if mgr == nil {
		return nil, errors.New("патчер: не задан менеджер хранилища")
	}
	if !blockIDRe.MatchString(blockID) {
		return nil, fmt.Errorf("патчер: некорректный ID блока %q (ожидался sf-blk-XXX)", blockID)
	}
	root, _, err := readWorkingDOM(mgr, projectID)
	if err != nil {
		return nil, err
	}
	blocks, err := collectBlocks(root)
	if err != nil {
		return nil, err
	}
	el := findBlockByID(blocks, blockID)
	if el == nil {
		return nil, fmt.Errorf("%w: %s отсутствует в %s/index.html", ErrBlockNotFound, blockID, storage.DirWorking)
	}
	inner, err := renderChildren(el)
	if err != nil {
		return nil, err
	}
	return &BlockContext{ID: blockID, Tag: strings.ToLower(el.Data), InnerHTML: string(inner)}, nil
}

// readWorkingDOM читает и парсит working/index.html проекта; возвращает корень
// документа и путь к каталогу проекта.
func readWorkingDOM(mgr *storage.Manager, projectID string) (*html.Node, string, error) {
	projDir := mgr.ProjectDir(projectID)
	src, err := os.ReadFile(filepath.Join(projDir, storage.DirWorking, "index.html"))
	if err != nil {
		return nil, "", fmt.Errorf("патчер: не удалось прочитать %s/index.html: %w", storage.DirWorking, err)
	}
	root, err := html.Parse(bytes.NewReader(src))
	if err != nil {
		return nil, "", fmt.Errorf("патчер: разбор %s/index.html: %w", storage.DirWorking, err)
	}
	return root, projDir, nil
}

// Apply применяет документ патча к проекту одной атомарной транзакцией
// storage.Mutate: проверка base_rev до транзакции, валидация всех операций до
// записи, запись index.html + dom_map.json + custom_overrides.css только при
// успехе всех операций. При любой ошибке состояние проекта не меняется.
func (a *Applier) Apply(projectID string, doc *storage.PatchDocument) error {
	if a == nil || a.Mgr == nil {
		return errors.New("патчер: не задан менеджер хранилища")
	}
	if err := checkPatchDoc(doc); err != nil {
		return err
	}

	meta, err := a.Mgr.ReadMeta(projectID)
	if err != nil {
		return err
	}
	if doc.BaseRev != meta.Rev {
		return fmt.Errorf("%w: патч base_rev=%d, текущая ревизия проекта=%d", ErrRevisionConflict, doc.BaseRev, meta.Rev)
	}
	return a.Mgr.Mutate(projectID, "apply_patch", func(tx *storage.Tx) error {
		return applyDoc(a.Mgr, projectID, tx, doc)
	})
}

// styledOp — отложенная правка custom_overrides.css (собирается при валидации,
// применяется после всех DOM-операций).
type styledOp struct {
	blockID string
	prop    string
	value   string
}

// applyDoc выполняет полный цикл внутри одной транзакции Mutate.
func applyDoc(mgr *storage.Manager, projectID string, tx *storage.Tx, doc *storage.PatchDocument) error {
	// Повторная проверка ревизии внутри транзакции (защита от гонки с другой
	// мутацией того же проекта; последовательный контур Шага 18 её не создаёт).
	cur, err := mgr.ReadMeta(projectID)
	if err != nil {
		return err
	}
	if doc.BaseRev != cur.Rev {
		return fmt.Errorf("%w: патч base_rev=%d, текущая ревизия проекта=%d", ErrRevisionConflict, doc.BaseRev, cur.Rev)
	}

	root, projDir, err := readWorkingDOM(mgr, projectID)
	if err != nil {
		return err
	}

	var domMap indexer.DOMMap
	if err := tx.ReadJSON(domMapRel, &domMap); err != nil {
		return fmt.Errorf("патчер: не удалось прочитать %s: %w", domMapRel, err)
	}

	blocks, err := collectBlocks(root)
	if err != nil {
		return err
	}

	// --- Фаза 1: валидация ВСЕХ операций до каких-либо изменений. ---
	styles, textBlocks, err := validateOps(doc, blocks)
	if err != nil {
		return err
	}

	// --- Фаза 2: применение операций в памяти (запись — только после успеха). ---
	blockList := blocks
	for _, op := range doc.Ops {
		el := findBlockByID(blockList, op.ID)
		if el == nil {
			return fmt.Errorf("%w: %s отсутствует в %s/index.html", ErrBlockNotFound, op.ID, storage.DirWorking)
		}
		switch op.Op {
		case storage.OpSetText:
			safe, err := safeTextFor(el, op.Text)
			if err != nil {
				return fmt.Errorf("патчер: set_text для %s: %w", op.ID, err)
			}
			if err := replaceChildren(el, safe); err != nil {
				return fmt.Errorf("патчер: set_text для %s: %w", op.ID, err)
			}
		case storage.OpSetStyle:
			// Стили откладываются до записи custom_overrides.css (после DOM-операций).
		case storage.OpSetAttr:
			setAttrVal(el, op.Prop, op.Value)
		case storage.OpRemoveBlock:
			if el.Parent == nil {
				return fmt.Errorf("патчер: remove_block для %s: блок не имеет родителя", op.ID)
			}
			el.Parent.RemoveChild(el)
			blockList, err = collectBlocks(root)
			if err != nil {
				return err
			}
		case storage.OpMoveBlock:
			pos := indexOfBlock(blockList, op.ID)
			target := blockList[pos]
			idx := *op.Index
			blockList = append(blockList[:pos:pos], blockList[pos+1:]...)
			if target.Parent != nil {
				target.Parent.RemoveChild(target)
			}
			if err := reinsertBlock(root, blockList, target, idx); err != nil {
				return fmt.Errorf("патчер: move_block для %s: %w", op.ID, err)
			}
			blockList, err = collectBlocks(root)
			if err != nil {
				return err
			}
		}
	}

	// --- Фаза 3: запись всех изменений одной транзакции. ---
	finalBlocks, err := collectBlocks(root)
	if err != nil {
		return err
	}
	if err := writeDOMMap(tx, domMap, finalBlocks, textBlocks); err != nil {
		return err
	}
	if len(styles) > 0 {
		if err := writeOverridesCSS(tx, projDir, styles); err != nil {
			return err
		}
	}
	var buf bytes.Buffer
	if err := html.Render(&buf, root); err != nil {
		return fmt.Errorf("патчер: сериализация %s/index.html: %w", storage.DirWorking, err)
	}
	if err := tx.WriteFile(filepath.Join(storage.DirWorking, "index.html"), buf.Bytes(), 0o644); err != nil {
		return err
	}
	return nil
}

// validateOps — фаза 1 валидации: каждая операция патча проверяется на форму
// (checkExtraFields), белые списки операций/свойств/атрибутов, наличие блока и
// корректность маркеров <1>...</1>; возвращает отложенные правки CSS и множество
// ID блоков с обновлённым текстом. Никаких изменений состояния не вносит.
func validateOps(doc *storage.PatchDocument, blocks []*html.Node) ([]styledOp, map[string]bool, error) {
	var styles []styledOp
	textBlocks := make(map[string]bool) // ID блоков, для которых обновится Text карты
	for _, op := range doc.Ops {
		if !blockIDRe.MatchString(op.ID) {
			return nil, nil, fmt.Errorf("патчер: некорректный ID блока %q (ожидался sf-blk-XXX)", op.ID)
		}
		el := findBlockByID(blocks, op.ID)
		if el == nil {
			return nil, nil, fmt.Errorf("%w: %s отсутствует в %s/index.html", ErrBlockNotFound, op.ID, storage.DirWorking)
		}
		switch op.Op {
		case storage.OpSetText:
			if err := checkExtraFields(op, true, false); err != nil {
				return nil, nil, fmt.Errorf("операция set_text для %s: %w", op.ID, err)
			}
			if strings.TrimSpace(op.Text) == "" {
				return nil, nil, fmt.Errorf("патчер: set_text для %s: пустой текст", op.ID)
			}
			// Маркеры ответа модели обязаны соответствовать исходным inline-тегам блока.
			if _, err := safeTextFor(el, op.Text); err != nil {
				return nil, nil, fmt.Errorf("патчер: set_text для %s: %w", op.ID, err)
			}
			textBlocks[op.ID] = true
		case storage.OpSetStyle:
			if err := checkExtraFields(op, false, false); err != nil {
				return nil, nil, fmt.Errorf("операция set_style для %s: %w", op.ID, err)
			}
			if op.Prop == "" || op.Value == "" {
				return nil, nil, fmt.Errorf("патчер: set_style для %s: обязательны prop и value", op.ID)
			}
			if !AllowedCSSProps[op.Prop] {
				return nil, nil, fmt.Errorf("патчер: set_style для %s: свойство %q вне белого списка CSS-свойств", op.ID, op.Prop)
			}
			if unsafeCSSVal.MatchString(op.Value) {
				return nil, nil, fmt.Errorf("патчер: set_style для %s: значение %q содержит запрещённые символы или конструкции", op.ID, op.Value)
			}
			styles = append(styles, styledOp{blockID: op.ID, prop: op.Prop, value: op.Value})
		case storage.OpSetAttr:
			if err := checkExtraFields(op, false, false); err != nil {
				return nil, nil, fmt.Errorf("операция set_attr для %s: %w", op.ID, err)
			}
			if !AllowedAttrs[op.Prop] {
				return nil, nil, fmt.Errorf("патчер: set_attr для %s: атрибут %q вне белого списка (alt, title, href)", op.ID, op.Prop)
			}
			if op.Value == "" {
				return nil, nil, fmt.Errorf("патчер: set_attr для %s: пустое значение атрибута %q", op.ID, op.Prop)
			}
			if op.Prop == "href" && unsafeSchemeRe.MatchString(op.Value) {
				return nil, nil, fmt.Errorf("патчер: set_attr для %s: href с запрещённой схемой %q", op.ID, op.Value)
			}
		case storage.OpRemoveBlock:
			if err := checkExtraFields(op, false, false); err != nil {
				return nil, nil, fmt.Errorf("операция remove_block для %s: %w", op.ID, err)
			}
		case storage.OpMoveBlock:
			if err := checkExtraFields(op, false, true); err != nil {
				return nil, nil, fmt.Errorf("операция move_block для %s: %w", op.ID, err)
			}
			if op.Index == nil {
				return nil, nil, fmt.Errorf("патчер: move_block для %s: не задан index", op.ID)
			}
			if *op.Index < 0 || *op.Index > len(blocks)-1 {
				return nil, nil, fmt.Errorf("патчер: move_block для %s: index %d вне диапазона 0..%d", op.ID, *op.Index, len(blocks)-1)
			}
		default:
			return nil, nil, fmt.Errorf("патчер: неизвестная операция %q (разрешены set_text, set_style, set_attr, remove_block, move_block)", op.Op)
		}
	}
	return styles, textBlocks, nil
}

// safeTextFor валидирует ответ модели для блока el и возвращает безопасный HTML:
// маркеры <1>...</1> сверяются с исходными inline-тегами блока, текст экранируется.
func safeTextFor(el *html.Node, modelText string) (string, error) {
	inner, err := renderChildren(el)
	if err != nil {
		return "", err
	}
	markers, err := TokenizeHTML(inner)
	if err != nil {
		return "", err
	}
	return Reassemble(modelText, markers)
}

// replaceChildren заменяет содержимое элемента безопасным HTML-фрагментом
// (текст экранирован, разрешены только восстановленные маркеры).
func replaceChildren(el *html.Node, safeHTML string) error {
	ctx := &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
	nodes, err := html.ParseFragment(strings.NewReader(safeHTML), ctx)
	if err != nil {
		return fmt.Errorf("разбор безопасного фрагмента: %w", err)
	}
	for c := el.FirstChild; c != nil; {
		next := c.NextSibling
		el.RemoveChild(c)
		c = next
	}
	for _, n := range nodes {
		el.AppendChild(n)
	}
	return nil
}

// renderChildren сериализует дочерние узлы элемента в HTML (исходник для токенайзера).
func renderChildren(el *html.Node) ([]byte, error) {
	var buf bytes.Buffer
	for c := el.FirstChild; c != nil; c = c.NextSibling {
		if err := html.Render(&buf, c); err != nil {
			return nil, fmt.Errorf("сериализация содержимого блока: %w", err)
		}
	}
	return buf.Bytes(), nil
}

// collectBlocks собирает элементы с классами sf-blk-XXX в порядке документа
// (препорядок DFS); дубли ID делают документ некорректным.
func collectBlocks(root *html.Node) ([]*html.Node, error) {
	var out []*html.Node
	seen := make(map[string]bool)
	var walk func(n *html.Node) error
	walk = func(n *html.Node) error {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode {
				continue
			}
			if id, ok := blockIDOf(c); ok {
				if seen[id] {
					return fmt.Errorf("патчер: дубликат класса блока %s в документе", id)
				}
				seen[id] = true
				out = append(out, c)
			}
			if err := walk(c); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(root); err != nil {
		return nil, err
	}
	return out, nil
}

func blockIDOf(n *html.Node) (string, bool) {
	for _, a := range n.Attr {
		if a.Key != "class" {
			continue
		}
		for _, tok := range strings.Fields(a.Val) {
			if blockIDRe.MatchString(tok) {
				return tok, true
			}
		}
	}
	return "", false
}

func findBlockByID(blocks []*html.Node, id string) *html.Node {
	for _, b := range blocks {
		if bid, ok := blockIDOf(b); ok && bid == id {
			return b
		}
	}
	return nil
}

func indexOfBlock(blocks []*html.Node, id string) int {
	for i, b := range blocks {
		if bid, ok := blockIDOf(b); ok && bid == id {
			return i
		}
	}
	return -1
}

// isAncestor проверяет, является ли anc предком узла n.
func isAncestor(anc, n *html.Node) bool {
	for p := n.Parent; p != nil; p = p.Parent {
		if p == anc {
			return true
		}
	}
	return false
}

// reinsertBlock вставляет detached-блок target на позицию idx в текущем списке
// блоков: относительно блока-референса (idx < len) или в конец списка (idx == len).
func reinsertBlock(root *html.Node, blockList []*html.Node, target *html.Node, idx int) error {
	if idx < 0 || idx > len(blockList) {
		return fmt.Errorf("index %d вне диапазона 0..%d", idx, len(blockList))
	}
	if len(blockList) == 0 {
		body := findBody(root)
		if body == nil {
			return errors.New("в документе нет <body> для вставки блока")
		}
		body.AppendChild(target)
		return nil
	}
	if idx == len(blockList) {
		// Вставка в конец: после последнего блока его родителя.
		last := blockList[len(blockList)-1]
		if isAncestor(target, last) {
			return errors.New("перемещение сделало бы блок предком самого себя")
		}
		if last.Parent == nil {
			return errors.New("блок-референс не имеет родителя")
		}
		last.Parent.InsertBefore(target, nil)
		return nil
	}
	ref := blockList[idx]
	if isAncestor(target, ref) {
		return errors.New("перемещение сделало бы блок предком самого себя")
	}
	if ref.Parent == nil {
		return errors.New("блок-референс не имеет родителя")
	}
	ref.Parent.InsertBefore(target, ref)
	return nil
}

func findBody(root *html.Node) *html.Node {
	var found *html.Node
	var walk func(*html.Node) bool
	walk = func(n *html.Node) bool {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode {
				continue
			}
			if strings.EqualFold(c.Data, "body") {
				found = c
				return true
			}
			if walk(c) {
				return true
			}
		}
		return false
	}
	walk(root)
	return found
}

// setAttrVal устанавливает атрибут элемента (замена существующего или добавление).
func setAttrVal(n *html.Node, key, val string) {
	for i := range n.Attr {
		if n.Attr[i].Key == key {
			n.Attr[i].Val = val
			return
		}
	}
	n.Attr = append(n.Attr, html.Attribute{Key: key, Val: val})
}

// writeOverridesCSS применяет правки set_style к custom_overrides.css:
// существующее правило .sf-blk-XXX дополняется/обновляется по свойству,
// отсутствующее правило добавляется в конец файла.
func writeOverridesCSS(tx *storage.Tx, projDir string, styles []styledOp) error {
	rel := filepath.Join(storage.DirWorking, overridesCSSRel)
	existing, err := os.ReadFile(filepath.Join(projDir, storage.DirWorking, overridesCSSRel))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("патчер: не удалось прочитать %s: %w", overridesCSSRel, err)
	}
	css := string(existing)
	for _, ch := range styles {
		css = upsertCSSRule(css, ch)
	}
	return tx.WriteFile(rel, []byte(css), 0o644)
}

// upsertCSSRule добавляет в CSS строку правила для блока или обновляет
// существующее свойство в правиле того же блока.
func upsertCSSRule(css string, ch styledOp) string {
	sel := "." + ch.blockID
	line := "  " + ch.prop + ": " + ch.value + ";"
	ruleRe := regexp.MustCompile(`(?s)` + regexp.QuoteMeta(sel) + `\s*\{[^}]*\}`)
	if loc := ruleRe.FindStringIndex(css); loc != nil {
		rule := css[loc[0]:loc[1]]
		open := strings.Index(rule, "{")
		body := rule[open+1 : len(rule)-1]
		lines := strings.Split(body, "\n")
		replaced := false
		for i, ln := range lines {
			trimmed := strings.TrimSpace(ln)
			if trimmed == "" {
				continue
			}
			if strings.HasPrefix(trimmed, ch.prop+":") {
				lines[i] = line
				replaced = true
			}
		}
		if !replaced {
			lines = append(lines, line)
		}
		newRule := sel + " {\n" + strings.Join(lines, "\n") + "\n}"
		return css[:loc[0]] + newRule + css[loc[1]:]
	}
	if !strings.HasSuffix(css, "\n") && css != "" {
		css += "\n"
	}
	return css + sel + " {\n" + line + "\n}\n"
}

// writeDOMMap пересобирает карту блоков по финальному порядку DOM: записи
// сохраняются по ID (type/path/tag), Text обновляется для блоков set_text,
// удалённые блоки из карты исчезают, перемещённые меняют порядок.
func writeDOMMap(tx *storage.Tx, domMap indexer.DOMMap, finalBlocks []*html.Node, textBlocks map[string]bool) error {
	oldByID := make(map[string]indexer.Block, len(domMap.Blocks))
	for _, b := range domMap.Blocks {
		oldByID[b.ID] = b
	}
	newBlocks := make([]indexer.Block, 0, len(finalBlocks))
	for _, el := range finalBlocks {
		id, _ := blockIDOf(el)
		b := indexer.Block{ID: id, Tag: strings.ToLower(el.Data)}
		if old, ok := oldByID[id]; ok {
			b.Type = old.Type
			b.Tag = old.Tag
			b.Path = old.Path
			b.Text = old.Text
		}
		if textBlocks[id] {
			b.Text = textExcerpt(el, indexer.MaxBlockTextRunes)
		}
		newBlocks = append(newBlocks, b)
	}
	domMap.Blocks = newBlocks
	return tx.WriteJSON(domMapRel, &domMap)
}

// textExcerpt — текстовый фрагмент элемента для карты блоков (лимит indexer.MaxBlockTextRunes).
func textExcerpt(n *html.Node, limit int) string {
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(x *html.Node) {
		if x.Type == html.TextNode {
			sb.WriteString(x.Data)
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	text := strings.Join(strings.Fields(sb.String()), " ")
	runes := []rune(text)
	if len(runes) > limit {
		text = string(runes[:limit]) + "…"
	}
	return text
}

// checkExtraFields контролирует форму операции: у каждой операции заполнены
// только её поля (строгое соответствие белому списку SPEC_v3.md §5.2).
func checkExtraFields(op storage.PatchOp, wantText, wantIndex bool) error {
	if !wantText && op.Text != "" {
		return fmt.Errorf("операция %q не использует поле text", op.Op)
	}
	if op.Op != storage.OpSetStyle && op.Op != storage.OpSetAttr && (op.Prop != "" || op.Value != "") {
		return fmt.Errorf("операция %q не использует поля prop/value", op.Op)
	}
	if !wantIndex && op.Index != nil {
		return fmt.Errorf("операция %q не использует поле index", op.Op)
	}
	return nil
}
