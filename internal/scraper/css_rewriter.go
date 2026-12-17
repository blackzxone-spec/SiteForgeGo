package scraper

import (
	"fmt"
	"net/url"
	"strings"
)

// cssTokenKind — вид лексемы CSS-токенайзера (Шаг 08).
type cssTokenKind int

const (
	cssTokenText     cssTokenKind = iota // дословный фрагмент (пробелы, селекторы, значения)
	cssTokenComment                      // /* ... */ (незакрытый комментарий — до конца потока)
	cssTokenString                       // "..." или '...' (Raw включает кавычки)
	cssTokenURLFunc                      // url(...) — Raw включает всё, Value — значение без кавычек
	cssTokenAtImport                     // ключевое слово @import (регистронезависимо)
)

// cssToken — одна лексема CSS.
type cssToken struct {
	Kind  cssTokenKind
	Raw   string // дословный фрагмент исходного текста
	Value string // для cssTokenURLFunc/cssTokenString — значение без кавычек и экранирования
}

// TokenizeCSS разбирает CSS-текст на лексемы ручным сканером (без regex —
// требование Шага 08). Комментарии и строки не смешиваются с кодом: url( внутри
// комментария или строки лексемой url(...) не считается. Регистронезависимость
// ключевых слов (@IMPORT, URL()) соблюдается.
func TokenizeCSS(src string) []cssToken {
	var tokens []cssToken
	textStart := 0
	flushText := func(end int) {
		if end > textStart {
			tokens = append(tokens, cssToken{Kind: cssTokenText, Raw: src[textStart:end]})
		}
	}

	i := 0
	for i < len(src) {
		rest := src[i:]

		// Комментарий /* ... */ (незакрытый — до конца потока).
		if strings.HasPrefix(rest, "/*") {
			flushText(i)
			end := strings.Index(src[i+2:], "*/")
			if end < 0 {
				tokens = append(tokens, cssToken{Kind: cssTokenComment, Raw: src[i:]})
				i = len(src)
			} else {
				j := i + 2 + end + 2
				tokens = append(tokens, cssToken{Kind: cssTokenComment, Raw: src[i:j]})
				i = j
			}
			textStart = i
			continue
		}

		// Строка "..." или '...' с поддержкой экранирования.
		if src[i] == '"' || src[i] == '\'' {
			flushText(i)
			j := scanCSSString(src, i)
			tokens = append(tokens, cssToken{Kind: cssTokenString, Raw: src[i:j], Value: unquoteCSS(src[i:j])})
			i = j
			textStart = i
			continue
		}

		// @import — ключевое слово на границе идентификатора.
		if matchCSSKeyword(src, i, "@import") && isKeywordBoundary(src, i) {
			flushText(i)
			tokens = append(tokens, cssToken{Kind: cssTokenAtImport, Raw: src[i : i+len("@import")]})
			i += len("@import")
			textStart = i
			continue
		}

		// url(...) — функция на границе идентификатора (чтобы myurl( не считалось).
		if matchCSSKeyword(src, i, "url(") && isKeywordBoundary(src, i) {
			flushText(i)
			j, value := scanURLFunc(src, i)
			tokens = append(tokens, cssToken{Kind: cssTokenURLFunc, Raw: src[i:j], Value: value})
			i = j
			textStart = i
			continue
		}

		i++
	}
	flushText(len(src))
	return tokens
}

// scanCSSString возвращает индекс сразу за закрывающей кавычкой строки,
// начинающейся с src[start] (кавычка или апостроф); экранированные символы
// пропускаются. Незакрытая строка — до конца потока.
func scanCSSString(src string, start int) int {
	quote := src[start]
	for i := start + 1; i < len(src); i++ {
		switch src[i] {
		case '\\':
			i++ // экранированный символ пропускается целиком
		case quote:
			return i + 1
		}
	}
	return len(src)
}

// scanURLFunc сканирует url(...) начиная с src[start] («url(») и возвращает
// индекс за закрывающей скобой plus неэкранированное значение. Значение может
// быть в кавычках (после «url(» и пробелов) или без них.
func scanURLFunc(src string, start int) (int, string) {
	i := start + len("url(")
	// Пробелы и табы перед значением.
	for i < len(src) && (src[i] == ' ' || src[i] == '\t' || src[i] == '\n' || src[i] == '\r' || src[i] == '\f') {
		i++
	}
	if i < len(src) && (src[i] == '"' || src[i] == '\'') {
		end := scanCSSString(src, i)
		value := unquoteCSS(src[i:end])
		// После строки — пробелы и закрывающая скобка.
		for end < len(src) && src[end] != ')' {
			end++
		}
		if end < len(src) {
			return end + 1, value
		}
		return end, value
	}
	// Значение без кавычек — до первой закрывающей скобки.
	end := strings.IndexByte(src[i:], ')')
	if end < 0 {
		return len(src), strings.TrimSpace(src[i:])
	}
	return i + end + 1, strings.TrimSpace(src[i : i+end])
}

// matchCSSKeyword проверяет регистронезависимое совпадение ключевого слова.
func matchCSSKeyword(src string, i int, kw string) bool {
	if i+len(kw) > len(src) {
		return false
	}
	return strings.EqualFold(src[i:i+len(kw)], kw)
}

// isKeywordBoundary — предыдущий символ не является символом идентификатора
// CSS (защита от «-webkit-url(», «myimport» и т.п.).
func isKeywordBoundary(src string, i int) bool {
	if i == 0 {
		return true
	}
	prev := src[i-1]
	switch {
	case prev >= 'a' && prev <= 'z', prev >= 'A' && prev <= 'Z', prev >= '0' && prev <= '9':
		return false
	case prev == '-', prev == '_', prev == '\\':
		return false
	}
	return true
}

// unquoteCSS снимает кавычки и раскрывает простейшие экранирования CSS-строки
// («\", «'», «\\»); произвольные escape-последовательности (_unicode_) оставлены
// как есть — они не встречаются в путях к ресурсам.
func unquoteCSS(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		s = s[1 : len(s)-1]
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			b.WriteByte(s[i+1])
			i++
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// CSSRefs возвращает список URL-ссылок из CSS-текста: @import (строчная и
// url()-формы) и все url(...). Ссылки данных (data:, blob:, javascript:)
// отбрасываются — они не скачиваются. Дубликаты сохранены в порядке появления.
func CSSRefs(src string) []string {
	tokens := TokenizeCSS(src)
	var refs []string
	seen := map[string]bool{}
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		lower := strings.ToLower(raw)
		if strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "blob:") || strings.HasPrefix(lower, "javascript:") {
			return
		}
		if !seen[raw] {
			seen[raw] = true
			refs = append(refs, raw)
		}
	}

	pendingImport := false
	for _, tok := range tokens {
		switch tok.Kind {
		case cssTokenAtImport:
			pendingImport = true
		case cssTokenURLFunc:
			// url(...) — ссылка (в т.ч. форма @import url(...)).
			add(tok.Value)
			pendingImport = false
		case cssTokenString:
			if pendingImport {
				// @import "style.css" — строчная форма импорта.
				add(tok.Value)
				pendingImport = false
			}
		default:
			// Пробелы/комментарии/текст между @import и его ссылкой сохраняют
			// ожидание; «;» вне ссылки означает конец объявления — сброс.
			if pendingImport && strings.Contains(tok.Raw, ";") {
				pendingImport = false
			}
		}
	}
	return refs
}

// ResolveRef разрешает ссылку относительно URL самого файла (RFC 3986):
// абсолютные http(s)-адреса сохраняются, относительные и protocol-relative
// («//host/path») разрешаются от базы. Пустая ссылка и схемы data:/blob:/
// javascript: дают пустой результат без ошибки. Фрагмент (#...) отбрасывается.
func ResolveRef(baseStr, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", nil
	}
	lower := strings.ToLower(ref)
	if strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "blob:") || strings.HasPrefix(lower, "javascript:") {
		return "", nil
	}
	base, err := url.Parse(baseStr)
	if err != nil {
		return "", fmt.Errorf("scraper: некорректный базовый URL %q: %w", baseStr, err)
	}
	r, err := url.Parse(ref)
	if err != nil {
		return "", fmt.Errorf("scraper: некорректная ссылка %q: %w", ref, err)
	}
	if r.IsAbs() && r.Scheme != "" && r.Host != "" {
		// Абсолютный адрес донора: приводим к нормализованной форме.
		return r.String(), nil
	}
	resolved := base.ResolveReference(r)
	resolved.Fragment = ""
	return resolved.String(), nil
}

// RewriteCSS переписывает URL-ссылки в CSS-тексте: для каждого url(...) и
// каждой ссылки @import вызывается rewrite(rawRef). Если rewrite возвращает
// true, значение заменяется на returned-путь с сохранением стиля кавычек и
// общей структуры документа (комментарии, пробелы, селекторы — дословно).
func RewriteCSS(src string, rewrite func(rawRef string) (string, bool)) string {
	tokens := TokenizeCSS(src)
	var b strings.Builder
	b.Grow(len(src))

	pendingImport := false
	for _, tok := range tokens {
		switch tok.Kind {
		case cssTokenAtImport:
			b.WriteString(tok.Raw)
			pendingImport = true
		case cssTokenURLFunc:
			b.WriteString(rebuildURLFunc(tok, rewrite))
			pendingImport = false
		case cssTokenString:
			if pendingImport {
				if newURL, ok := rewrite(tok.Value); ok {
					b.WriteString(requoteCSS(tok.Raw, newURL))
				} else {
					b.WriteString(tok.Raw)
				}
				pendingImport = false
			} else {
				b.WriteString(tok.Raw)
			}
		default:
			b.WriteString(tok.Raw)
			if pendingImport && strings.Contains(tok.Raw, ";") {
				pendingImport = false
			}
		}
	}
	return b.String()
}

// rebuildURLFunc пересобирает лексему url(...) с новым значением, сохраняя
// стиль кавычек оригинала; значение, требующее кавычек (пробелы/кавычки/скобки),
// всегда берётся в двойные кавычки с экранированием.
func rebuildURLFunc(tok cssToken, rewrite func(string) (string, bool)) string {
	newURL, ok := rewrite(tok.Value)
	if !ok {
		return tok.Raw
	}
	// Стиль кавычек оригинала: символ сразу после «url(» и пробелов.
	rawAfter := tok.Raw[len("url("):]
	trimmed := strings.TrimLeft(rawAfter, " \t\n\r\f")
	origQuote := byte(0)
	if len(trimmed) > 0 && (trimmed[0] == '"' || trimmed[0] == '\'') {
		origQuote = trimmed[0]
	}
	if needsCSSQuote(newURL) {
		origQuote = '"'
	}
	if origQuote == 0 {
		return "url(" + newURL + ")"
	}
	return "url(" + string(origQuote) + escapeCSSString(newURL, origQuote) + string(origQuote) + ")"
}

// requoteCSS пересобирает CSS-строку с новым значением в исходном стиле кавычек.
func requoteCSS(rawToken, newValue string) string {
	quote := byte('"')
	if len(rawToken) > 0 && (rawToken[0] == '\'') {
		quote = '\''
	}
	if needsCSSQuote(newValue) && quote != '"' {
		quote = '"'
	}
	return string(quote) + escapeCSSString(newValue, quote) + string(quote)
}

// needsCSSQuote — значение требует кавычек (содержит пробелы, кавычки, скобки).
func needsCSSQuote(s string) bool {
	return strings.ContainsAny(s, " \t\n\r\f\"'()")
}

// escapeCSSString экранирует кавычки и обратный слэш внутри значения.
func escapeCSSString(s string, quote byte) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' || s[i] == quote {
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
