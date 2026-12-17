// Токенайзер маркеров <1>...</1> (Шаг 14, SPEC_v3.md §5.2): безопасные
// inline-теги исходного элемента (<span>, <strong>, <em>, <b>, <i>, <a>, <br>)
// сопоставляются с нумерованными маркерами (<1>...</1>, <2/>), а ответ модели
// собирается обратно ИСКЛЮЧИТЕЛЬНО из зарегистрированных маркеров: весь текст
// проходит через html.EscapeString(), посторонние теги (<script>, <iframe>,
// onerror-атрибуты) блокируются ошибкой. Это единственная разрешённая дорожка
// для HTML из ответа нейросети (AGENTS.md §6: прямой рендер HTML от LLM запрещён).
package patcher

import (
	"bytes"
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"

	xhtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// markerTagRe — синтаксис маркера в ответе модели: <N>, </N>, <N/>.
var markerTagRe = regexp.MustCompile(`^</?(\d+)(/)?>`)

// unsafeSchemeRe — запрещённые схемы URL (защита от javascript:-инъекций
// в восстановленных атрибутах href).
var unsafeSchemeRe = regexp.MustCompile(`(?i)^\s*(javascript|vbscript|data)\s*:`)

// allowedMarkerTags — белый список inline-тегов исходного элемента,
// сопоставляемых с маркерами (Шаг 14). Блочные теги (<p>, <h2>, <div>...)
// в маркерное пространство не входят: их содержимое остаётся, а сами теги
// при обратной сборке не восстанавливаются (set_text flatt-ит структуру
// блока до текста и разрешённых inline-маркеров).
var allowedMarkerTags = map[string]bool{
	"span":   true,
	"strong": true,
	"em":     true,
	"b":      true,
	"i":      true,
	"a":      true,
	"br":     true,
}

// markerAllowedAttrs — белые списки атрибутов для восстановленных тегов.
// Значения атрибутов при рендере экранируются html.EscapeString().
var markerAllowedAttrs = map[string]map[string]bool{
	"span":   {"class": true},
	"strong": {"class": true},
	"em":     {"class": true},
	"b":      {"class": true},
	"i":      {"class": true},
	"a":      {"class": true, "href": true},
}

// Marker — один зарегистрированный маркер: нумерованный слот исходного
// inline-тега с готовыми к вставке фрагментами открывающего/закрывающего тегов.
type Marker struct {
	N           int    // номер маркера (1-based, порядок препорядка в исходном элементе)
	Tag         string // исходный тег: span|strong|em|b|i|a|br
	SelfClosing bool   // true для односторонних маркеров (<br> → <3/>)
	OpenTag     string // открывающий тег с безопасными атрибутами, например <span class="x">
	CloseTag    string // закрывающий тег </span>; пуст для односторонних маркеров
}

// TokenizeHTML сканирует innerHTML исходного элемента и нумерует разрешённые
// inline-теги в порядке препорядка: <span> → <1>, вложенный <strong> → <2>,
// <br> → <3/> (односторонний). Неразрешённые теги (блочные, инерты) маркерами
// не становятся, но их содержимое обходится (вложенные маркеры нумеруются).
// Атрибуты восстанавливаются только по белому списку markerAllowedAttrs;
// href с опасной схемой (javascript:/vbscript:/data:) отбрасывается.
func TokenizeHTML(src []byte) ([]Marker, error) {
	if len(bytes.TrimSpace(src)) == 0 {
		return nil, nil // пустое содержимое элемента — маркеров нет
	}
	ctx := &xhtml.Node{Type: xhtml.ElementNode, Data: "div", DataAtom: atom.Div}
	nodes, err := xhtml.ParseFragment(bytes.NewReader(src), ctx)
	if err != nil {
		return nil, fmt.Errorf("патчер маркеров: разбор исходного содержимого элемента: %w", err)
	}
	var markers []Marker
	next := 1
	// handle маркирует сам элемент el (вызывается для каждого элементного
	// узла: корневых узлов фрагмента и детей — рекурсивно).
	var handle func(el *xhtml.Node)
	var visitChildren func(n *xhtml.Node)
	visitChildren = func(n *xhtml.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == xhtml.ElementNode {
				handle(c)
			}
		}
	}
	handle = func(el *xhtml.Node) {
		tag := strings.ToLower(el.Data)
		if !allowedMarkerTags[tag] {
			visitChildren(el) // неразрешённый тег: содержимое остаётся, тег не маркируется
			return
		}
		if tag == "br" {
			markers = append(markers, Marker{N: next, Tag: "br", SelfClosing: true, OpenTag: "<br>"})
			next++
			return
		}
		markers = append(markers, Marker{
			N:        next,
			Tag:      tag,
			OpenTag:  renderMarkerTag(tag, el),
			CloseTag: "</" + tag + ">",
		})
		next++
		visitChildren(el) // вложенные разрешённые теги получают следующие номера
	}
	for _, n := range nodes {
		if n.Type == xhtml.ElementNode {
			handle(n)
		}
	}
	return markers, nil
}

// renderMarkerTag рендерит открывающий тег с атрибутами из белого списка;
// значения атрибутов экранируются, опасные href отбрасываются.
func renderMarkerTag(tag string, n *xhtml.Node) string {
	var b strings.Builder
	b.WriteString("<")
	b.WriteString(tag)
	allowed := markerAllowedAttrs[tag]
	for _, a := range n.Attr {
		if !allowed[a.Key] {
			continue
		}
		if a.Key == "href" && unsafeSchemeRe.MatchString(a.Val) {
			continue
		}
		b.WriteString(" " + a.Key + `="` + html.EscapeString(a.Val) + `"`)
	}
	b.WriteString(">")
	return b.String()
}

// Reassemble обратная сборка ответа модели: текст разбивается на токены по
// разрешённым маркерам, каждый текстовый фрагмент экранируется через
// html.EscapeString(), восстанавливаются только зарегистрированные маркеры
// с исходными безопасными атрибутами. Блокировка (ошибка): незарегистрированный
// номер маркера, битый/незакрытый/непарный маркер, вложенность одного маркера,
// самозакрывающаяся форма парного маркера и ЛЮБОЙ посторонний тег
// (<script>, <iframe>, <img onerror=...> и т.п.).
func Reassemble(text string, markers []Marker) (string, error) {
	byNum := make(map[int]Marker, len(markers))
	for _, m := range markers {
		if _, dup := byNum[m.N]; dup {
			return "", fmt.Errorf("патчер маркеров: дубликат маркера <%d>", m.N)
		}
		byNum[m.N] = m
	}

	var out, lit strings.Builder
	flushLit := func() {
		if lit.Len() > 0 {
			out.WriteString(html.EscapeString(lit.String()))
			lit.Reset()
		}
	}

	var stack []int
	for i := 0; i < len(text); {
		if text[i] != '<' {
			lit.WriteByte(text[i])
			i++
			continue
		}
		rest := text[i:]
		if loc := markerTagRe.FindStringIndex(rest); loc != nil && loc[0] == 0 {
			token := rest[:loc[1]]
			closing := token[1] == '/'
			selfClosing := strings.HasSuffix(token, "/>")
			core := strings.TrimSuffix(strings.TrimPrefix(token, "<"), ">")
			core = strings.TrimSuffix(core, "/") // <N/>
			core = strings.TrimPrefix(core, "/") // </N>
			n, err := strconv.Atoi(core)
			if err != nil {
				return "", fmt.Errorf("патчер маркеров: битый маркер %q", snippet(text, i))
			}
			mk, ok := byNum[n]
			if !ok {
				return "", fmt.Errorf("патчер маркеров: маркер <%d> не зарегистрирован в исходном элементе (фрагмент %q)", n, snippet(text, i))
			}
			switch {
			case selfClosing:
				if !mk.SelfClosing {
					return "", fmt.Errorf("патчер маркеров: маркер <%d> (тег <%s>) — парный, самозакрывающаяся форма запрещена", n, mk.Tag)
				}
				flushLit()
				out.WriteString(mk.OpenTag)
			case closing:
				if mk.SelfClosing {
					return "", fmt.Errorf("патчер маркеров: маркер <%d> (тег <br>) не имеет закрывающей формы", n)
				}
				if len(stack) == 0 || stack[len(stack)-1] != n {
					return "", fmt.Errorf("патчер маркеров: маркер </%d> непарен: не закрыт соответствующий открывающий маркер или нарушен порядок вложенности", n)
				}
				stack = stack[:len(stack)-1]
				flushLit()
				out.WriteString(mk.CloseTag)
			default:
				if mk.SelfClosing {
					return "", fmt.Errorf("патчер маркеров: маркер <%d> — односторонний тег <br>, открывающая форма запрещена (используйте форму <N/>)", n)
				}
				for _, s := range stack {
					if s == n {
						return "", fmt.Errorf("патчер маркеров: вложенность одного маркера <%d> запрещена", n)
					}
				}
				stack = append(stack, n)
				flushLit()
				out.WriteString(mk.OpenTag)
			}
			i += loc[1]
			continue
		}

		// Не синтаксис маркера: посторонний тег — блокируем; литеральный '<' — экранируем.
		after := rest[1:]
		if len(after) == 0 {
			lit.WriteByte('<')
			i++
			continue
		}
		if isASCIILetter(after[0]) || (after[0] == '/' && len(after) > 1 && isASCIILetter(after[1])) {
			return "", fmt.Errorf("патчер маркеров: заблокирован посторонний тег %q (разрешены только маркеры <1>...</1>)", snippet(text, i))
		}
		if isASCIIDigit(after[0]) || (after[0] == '/' && len(after) > 1 && isASCIIDigit(after[1])) {
			return "", fmt.Errorf("патчер маркеров: битый маркер %q (ожидался синтаксис <N>, </N> или <N/>)", snippet(text, i))
		}
		lit.WriteByte('<')
		i++
	}
	if len(stack) > 0 {
		opened := make([]string, len(stack))
		for j, n := range stack {
			opened[j] = fmt.Sprintf("<%d>", n)
		}
		return "", fmt.Errorf("патчер маркеров: незакрытые маркеры %s", strings.Join(opened, ", "))
	}
	flushLit()
	return out.String(), nil
}

// snippet возвращает короткий фрагмент текста вокруг позиции i для сообщений об ошибках.
func snippet(text string, i int) string {
	lo := i
	if lo > 20 {
		lo = i - 20
	}
	hi := i + 24
	if hi > len(text) {
		hi = len(text)
	}
	return text[lo:hi]
}

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }
