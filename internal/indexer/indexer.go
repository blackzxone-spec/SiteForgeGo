// Package indexer — стабильная семантическая индексация блоков страницы
// донора (Шаг 10, SPEC_v3.md §4.4): всем значимым элементам DOM присваиваются
// постоянные CSS-классы sf-blk-001..sf-blk-NNN и формируется карта блоков
// (dom_map.json) с типами element: section, hero, card, heading, text,
// button, image, form, link.
//
// Инвариант стабильности: элементы, уже несущие класс sf-blk-XXX, сохраняют
// свой ID при повторной индексации и после редактирования/вставки соседних
// блоков; новые блоки получают номера после максимума существующих. Индексатор
// только добавляет/чинит класс sf-blk-XXX — остальные атрибуты (data-sf-* для
// sf-runtime.js, локализованные пути ассетов, классы донора) не трогаются,
// структура HTML сохраняется.
//
// Разбор и сериализация — goquery + golang.org/x/net/html (doctype сохраняется,
// тот же паттерн, что в санитайзере Шага 09).
package indexer

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"
)

const (
	// BlockClassPrefix — префикс постоянного класса блока (SPEC_v3.md §4.4).
	BlockClassPrefix = "sf-blk-"

	// MaxBlockTextRunes — лимит текстового фрагмента в карте блоков.
	MaxBlockTextRunes = 120
)

// BlockType — тип блока карты (значения dom_map.json).
type BlockType string

const (
	TypeSection BlockType = "section"
	TypeHero    BlockType = "hero"
	TypeCard    BlockType = "card"
	TypeHeading BlockType = "heading"
	TypeText    BlockType = "text"
	TypeButton  BlockType = "button"
	TypeImage   BlockType = "image"
	TypeForm    BlockType = "form"
	TypeLink    BlockType = "link"
)

// Block — одна запись карты блоков (dom_map.json).
type Block struct {
	ID   string    `json:"id"`   // sf-blk-XXX
	Type BlockType `json:"type"` // section|hero|card|heading|text|button|image|form|link
	Tag  string    `json:"tag"`
	// Path — структурный путь для повторной локализации элемента без класса:
	// цепочка tag[n] от <html> (индекс — номер среди однотипных соседей).
	Path string `json:"path"`
	Text string `json:"text,omitempty"` // фрагмент текста (до MaxBlockTextRunes)
}

// DOMMap — карта блоков страницы (dom_map.json): блоки в порядке документа.
type DOMMap struct {
	Blocks []Block `json:"blocks"`
}

// inertSubtree — узлы, чьи поддерева не индексируются (исполняемый и служебный
// контент; <script>/«<noscript> к этому моменту уже удалены санитайзером).
var inertSubtree = map[string]bool{
	"script":   true,
	"style":    true,
	"noscript": true,
	"template": true,
}

// Index разбирает HTML донора, присваивает значимым элементам постоянные классы
// sf-blk-XXX и возвращает обновлённый HTML вместе с картой блоков.
//
// Детерминированность: обход — препорядок DFS от <body>; ID существующих
// элементов сохраняются, дубли существующих ID детерминированно ремонтируются
// на свободные номера (первый элемент сохраняет ID), новые получают
// max+1, max+2, ... Пустой вход — ошибка; nil-результаты при ошибке.
func Index(src []byte) ([]byte, *DOMMap, error) {
	if len(bytes.TrimSpace(src)) == 0 {
		return nil, nil, errors.New("indexer: не передан HTML донора для индексации")
	}

	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(src))
	if err != nil {
		return nil, nil, fmt.Errorf("indexer: разбор HTML донора: %w", err)
	}
	body := doc.Find("body").Get(0)
	if body == nil {
		return nil, nil, errors.New("indexer: в документе нет тела <body>")
	}

	// Максимум существующих номеров + 1 — стартовый счётчик новых блоков.
	next := maxExistingBlockNumber(body) + 1
	claimed := make(map[string]bool)

	var blocks []Block
	walkElements(body, func(n *html.Node) {
		kind, ok := classify(n)
		if !ok {
			return
		}
		blocks = append(blocks, Block{
			ID:   assignBlockID(n, &next, claimed),
			Type: kind,
			Tag:  strings.ToLower(n.Data),
			Path: nodePath(n),
			Text: excerpt(n),
		})
	})

	var buf bytes.Buffer
	if err := html.Render(&buf, doc.Get(0)); err != nil {
		return nil, nil, fmt.Errorf("indexer: сериализация HTML: %w", err)
	}
	return buf.Bytes(), &DOMMap{Blocks: blocks}, nil
}

// walkElements обходит элементные узлы в препорядке DFS (порядок документа),
// не заходя в поддерева inert-узлов (script/style/noscript/template).
func walkElements(n *html.Node, visit func(*html.Node)) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		visit(c)
		if inertSubtree[strings.ToLower(c.Data)] {
			continue
		}
		walkElements(c, visit)
	}
}

// classify определяет тип значимого элемента (детерминированные правила,
// приоритет сверху вниз; false — элемент не значим и не индексируется).
func classify(n *html.Node) (BlockType, bool) {
	tag := strings.ToLower(n.Data)
	class := attrVal(n, "class")

	switch tag {
	case "form":
		return TypeForm, true
	case "h1", "h2", "h3", "h4", "h5", "h6":
		return TypeHeading, true
	case "button":
		return TypeButton, true
	case "input":
		switch strings.ToLower(attrVal(n, "type")) {
		case "button", "submit", "reset":
			return TypeButton, true
		}
		return "", false
	case "img", "picture", "video", "svg":
		return TypeImage, true
	case "a":
		if !hasAttr(n, "href") {
			return "", false // декоративный якорь без ссылки
		}
		if attrVal(n, "role") == "button" || classHasKind(class, "btn") || classHasKind(class, "button") {
			return TypeButton, true
		}
		return TypeLink, true
	}

	// Переопределение hero/card по классам донора (div.card, section.hero,
	// course-card--hit и т.п.) — до классификации текста и секций.
	if classHasKind(class, "hero") {
		return TypeHero, true
	}
	if classHasKind(class, "card") {
		return TypeCard, true
	}

	switch tag {
	case "p", "blockquote", "li":
		return TypeText, true
	case "section", "article", "header", "footer", "nav", "aside", "main":
		return TypeSection, true
	}
	return "", false
}

// classHasKind проверяет класс донора на вид блока по токенам class-атрибута:
// точное совпадение, префикс "kind-" или суффикс "-kind" (course-card--hit —
// card; discard — не card). Регистронезависимо.
func classHasKind(class, kind string) bool {
	for _, tok := range strings.Fields(class) {
		t := strings.ToLower(tok)
		if t == kind || strings.HasPrefix(t, kind+"-") || strings.Contains(t, "-"+kind) {
			return true
		}
	}
	return false
}

// assignBlockID возвращает ID блока и фиксирует его как занятый:
//   - элемент уже несёт свободный sf-blk-XXX — ID сохраняется (стабильность);
//   - ID отсутствует или это дубль уже занятого — детерминированный ремонт:
//     классы sf-blk-* заменяются на следующий свободный номер (макс+1, макс+2...).
func assignBlockID(n *html.Node, next *int, claimed map[string]bool) string {
	if tok, ok := blockToken(classAttr(n)); ok && !claimed[tok] {
		claimed[tok] = true
		return tok
	}
	id := fmt.Sprintf("%s%03d", BlockClassPrefix, *next)
	*next++
	claimed[id] = true
	setBlockClass(n, id)
	// Атрибуты formatting-элементов парсер x/net/html сортирует при разборе
	// (клаузула Noah's Ark): повторная сортировка после правки класса даёт
	// байт-стабильный вывод (инвариант повторной индексации).
	normalizeParserAttrOrder(n)
	return id
}

// parserSortsAttrs — теги, атрибуты которых парсер x/net/html сортирует при
// разборе (addFormattingElement / Noah's Ark). Классы должны совпадать с
// HTML5 spec «formatting elements».
var parserSortsAttrs = map[string]bool{
	"a": true, "b": true, "big": true, "code": true, "em": true,
	"font": true, "i": true, "nobr": true, "s": true, "small": true,
	"strike": true, "strong": true, "tt": true, "u": true,
}

// normalizeParserAttrOrder повторяет сортировку атрибутов парзера (Namespace,
// Key, Val) для formatting-элементов — иначе добавленный класс sf-blk-XXX
// менял бы порядок атрибутов между проходами индексации.
func normalizeParserAttrOrder(n *html.Node) {
	if !parserSortsAttrs[strings.ToLower(n.Data)] {
		return
	}
	slices.SortStableFunc(n.Attr, func(x, y html.Attribute) int {
		return cmp.Or(
			cmp.Compare(x.Namespace, y.Namespace),
			cmp.Compare(x.Key, y.Key),
			cmp.Compare(x.Val, y.Val),
		)
	})
}

// blockToken возвращает первый (наименьший по разряду обхода) токен класса
// sf-blk-<цифры>.
func blockToken(class string) (string, bool) {
	var best string
	bestNum := -1
	for _, tok := range strings.Fields(class) {
		if !strings.HasPrefix(tok, BlockClassPrefix) {
			continue
		}
		num, err := strconv.Atoi(tok[len(BlockClassPrefix):])
		if err != nil || num < 0 {
			continue
		}
		if bestNum < 0 || num < bestNum {
			best, bestNum = tok, num
		}
	}
	return best, bestNum >= 0
}

// setBlockClass заменяет все токены sf-blk-* на один новый (ремонт дублей и
// первичное добавление); прочие классы донора сохраняются в исходном порядке.
func setBlockClass(n *html.Node, id string) {
	var kept []string
	for _, tok := range strings.Fields(classAttr(n)) {
		if strings.HasPrefix(tok, BlockClassPrefix) {
			continue
		}
		kept = append(kept, tok)
	}
	kept = append(kept, id)
	setAttr(n, "class", strings.Join(kept, " "))
}

// maxExistingBlockNumber — максимум номеров sf-blk-XXX во всём подерева
// (предскан счётчика новых ID; 0, если классов ещё нет — отсчёт с sf-blk-001).
func maxExistingBlockNumber(body *html.Node) int {
	max := 0
	walkElements(body, func(n *html.Node) {
		if tok, ok := blockToken(classAttr(n)); ok {
			num, _ := strconv.Atoi(tok[len(BlockClassPrefix):])
			if num > max {
				max = num
			}
		}
	})
	return max
}

// nodePath строит структурный путь элемента: цепочка tag[n] от <html>, где n —
// 1-based номер среди однотипных element-соседей.
func nodePath(n *html.Node) string {
	var segs []string
	for cur := n; cur != nil && cur.Type == html.ElementNode; cur = cur.Parent {
		idx := 1
		for s := cur.PrevSibling; s != nil; s = s.PrevSibling {
			if s.Type == html.ElementNode && strings.EqualFold(s.Data, cur.Data) {
				idx++
			}
		}
		segs = append(segs, fmt.Sprintf("%s[%d]", strings.ToLower(cur.Data), idx))
	}
	for i, j := 0, len(segs)-1; i < j; i, j = i+1, j-1 {
		segs[i], segs[j] = segs[j], segs[i]
	}
	return strings.Join(segs, ">")
}

// excerpt возвращает текстовый фрагмент поддерева (пробелы сохранены как есть,
// пробельные по краям обрезаны), урезанный до MaxBlockTextRunes рун.
func excerpt(n *html.Node) string {
	var b strings.Builder
	var collect func(*html.Node)
	collect = func(c *html.Node) {
		if c.Type == html.TextNode {
			b.WriteString(c.Data)
		}
		for ch := c.FirstChild; ch != nil; ch = ch.NextSibling {
			collect(ch)
		}
	}
	collect(n)
	s := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(s) > MaxBlockTextRunes {
		s = string([]rune(s)[:MaxBlockTextRunes]) + "…"
	}
	return s
}

// ---------------------------------------------------------------------------
// Атрибуты узла (x/net/html): парсер приводит ключи к нижнему регистру.
// ---------------------------------------------------------------------------

func classAttr(n *html.Node) string { return attrVal(n, "class") }

func attrVal(n *html.Node, name string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, name) {
			return a.Val
		}
	}
	return ""
}

func hasAttr(n *html.Node, name string) bool {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, name) {
			return true
		}
	}
	return false
}

func setAttr(n *html.Node, name, val string) {
	for i := range n.Attr {
		if strings.EqualFold(n.Attr[i].Key, name) {
			n.Attr[i].Val = val
			return
		}
	}
	n.Attr = append(n.Attr, html.Attribute{Key: name, Val: val})
}
