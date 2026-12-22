package deploy

// brandsweep.go — детерминированный бренд-свип всех страниц working/
// ( закрытие разрыва «обезличивание index-only ↔ Brand Scan всех страниц»):
// LLM-обезличиватель (internal/ai) патчит только index.html, а Brand Scan и
// группа ссылок Deploy Gate проверяют ВСЕ страницы working/. Свип без LLM
// нейтрализует остатки донора на любой подстранице: токены бренда/домена
// (текст и атрибуты), донорские хосты в href/src/srcset/poster/data и
// meta-refresh, контакты в mailto:/tel: и в тексте/атрибутах. Replacement —
// значения глоссария школы (имя, email, телефон); при пустом значении
// глоссария остаток удаляется («нейтрально убрать факт» — политика промпта
// internal/ai). Глоссарные значения защищены от замены (идемпотентность:
// повторный прогон не даёт изменений).
//
// shortcut: запись — напрямую в файлы working/ (вне WAL/Undo storage):
// свип штатно выполняется внутри задачи обезличивания (wizard_audit_api.go)
// до пользовательских правок; апгрейд на storage.Mutate — если свипу понадобится
// откат.

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"siteforge/internal/storage"
)

// SweepGlossary — заменяющие значения глоссария школы пользователя.
// Подмножество ai.SchoolProfile (deploy не импортирует internal/ai —
// изоляция контрактов пакета): server извлекает значения из профиля мастера.
type SweepGlossary struct {
	Name  string // название школы: замена токенам бренда
	Email string // email: замена контактам mailto:/текста/атрибутов
	Phone string // телефон: замена контактам tel:/текста/атрибутов
}

// SweepOptions — параметры свипа. BrandTokens/DonorHosts/SocialHosts —
// passthrough-семантика GateOptions: токены и бан-хосты строятся теми же
// buildTokens/buildBannedHosts, что и Deploy Gate (parity блокеров).
type SweepOptions struct {
	BrandTokens []string
	DonorHosts  []string
	SocialHosts []string
	Glossary    SweepGlossary
}

// SweepFileReport — итог свипа одной страницы working/.
type SweepFileReport struct {
	File         string // относительный путь от projectDir (working/...)
	Replacements int    // число замен на странице
}

// SweepReport — итог свипа проекта.
type SweepReport struct {
	Pages        int               // HTML-файлов в working/
	ChangedFiles int               // страниц с изменениями
	Replacements int               // суммарное число замен
	Files        []SweepFileReport // только изменённые страницы, в порядке обхода
}

// sweepEmailRe/sweepPhoneRe — паритет с reEmail/rePhone internal/indexer/auditor.go
// (практический паттерн email; телефон +7/8 либо международный через «+»).
var (
	sweepEmailRe = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	sweepPhoneRe = regexp.MustCompile(`(?:\+7|8)[\s(]*\d{3}[)]?[\s-]*\d{2,3}[\s-]*\d{2}[\s-]*\d{2}|\+\d[\d\s().-]{8,18}\d`)
)

// sweepURLAttrs — атрибуты с URL-значениями: внешние URL на banned-хост
// заменяются на "#" (блокеров группы «ссылки» не остаётся).
var sweepURLAttrs = map[string]bool{"href": true, "src": true, "poster": true, "data": true}

// SweepBrandResidue выполняет детерминированный бренд-свип всех HTML-файлов
// working/ проекта projectDir. Ошибка — только при недоступности входных
// данных (нет project.json/хоста донора — fail-closed, как у RunDeployGate;
// нечитаемый файл). Изменённые страницы перезаписываются на месте.
func SweepBrandResidue(projectDir string, opts SweepOptions) (*SweepReport, error) {
	meta, err := readProjectMeta(projectDir)
	if err != nil {
		return nil, err
	}
	donorHost := ""
	if u, pErr := url.Parse(meta.SourceURL); pErr == nil {
		donorHost = strings.ToLower(u.Hostname())
	}
	if donorHost == "" {
		return nil, fmt.Errorf("deploy: свип: %s не содержит хост донора — свип невозможен (fail-closed)", storage.FileProjectMeta)
	}
	gateOpts := GateOptions{BrandTokens: opts.BrandTokens, DonorHosts: opts.DonorHosts, SocialHosts: opts.SocialHosts}
	// Доменные токены (хост донора, апекс, DonorHosts) в тексте удаляются,
	// брендовые (имя проекта / BrandTokens) — заменяются названием школы:
	// в глоссарии домена нет, политика internal/ai — «нейтрально убери факт».
	domToks := map[string]bool{}
	addDom := func(h string) {
		h = normalizeHost(h)
		if utf8.RuneCountInString(h) >= brandMinRunes {
			domToks[h] = true
		}
	}
	addDom(donorHost)
	if apex := apexHost(donorHost); apex != "" {
		addDom(apex)
	}
	for _, h := range opts.DonorHosts {
		addDom(h)
	}
	c := &sweepCtx{
		banned:  buildBannedHosts(donorHost, gateOpts),
		tokens:  buildTokens(donorHost, gateOpts, meta.Name),
		domToks: domToks,
		gloss:   opts.Glossary,
	}

	files, err := workingHTMLFiles(projectDir)
	if err != nil {
		return nil, err
	}
	report := &SweepReport{Pages: len(files)}
	for _, rel := range files {
		src, rErr := os.ReadFile(filepath.Join(projectDir, rel))
		if rErr != nil {
			return nil, fmt.Errorf("deploy: свип: чтение %s: %w", rel, rErr)
		}
		root, pErr := html.Parse(bytes.NewReader(src))
		if pErr != nil {
			return nil, fmt.Errorf("deploy: свип: разбор %s: %w", rel, pErr)
		}
		n := c.sweepNode(root)
		if n == 0 {
			continue
		}
		var buf bytes.Buffer
		if rErr := html.Render(&buf, root); rErr != nil {
			return nil, rErr
		}
		if rErr := os.WriteFile(filepath.Join(projectDir, rel), buf.Bytes(), 0o644); rErr != nil {
			return nil, fmt.Errorf("deploy: свип: запись %s: %w", rel, rErr)
		}
		report.ChangedFiles++
		report.Replacements += n
		report.Files = append(report.Files, SweepFileReport{File: rel, Replacements: n})
	}
	return report, nil
}

// sweepCtx — состояние свипа одного проекта: бан-хосты, токены, глоссарий.
type sweepCtx struct {
	banned  []string
	tokens  []string
	domToks map[string]bool // доменные токены: замена — удаление, не имя школы
	gloss   SweepGlossary
}

// sweepNode рекурсивно чистит текстовые/комментарий-узлы и атрибуты узла.
func (c *sweepCtx) sweepNode(n *html.Node) int {
	count := 0
	switch n.Type {
	case html.TextNode, html.CommentNode:
		if s, k := c.sweepText(n.Data); k > 0 {
			n.Data = s
			count += k
		}
	case html.ElementNode:
		for i := range n.Attr {
			// Идентификаторы блока — не бренд: parity с Brand Scan (scanBrand).
			if n.Attr[i].Key == "class" || n.Attr[i].Key == "data-sf-block" {
				continue
			}
			if nv, k := c.sweepAttr(n, n.Attr[i].Key, n.Attr[i].Val); k > 0 {
				n.Attr[i].Val = nv
				count += k
			}
		}
	}
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		count += c.sweepNode(ch)
	}
	return count
}

// sweepAttr — правило конкретного атрибута; при отсутствии спец-правила —
// общий текстовый свип значения (parity: Brand Scan сканирует токенами все
// атрибуты, кроме class/data-sf-block).
func (c *sweepCtx) sweepAttr(n *html.Node, key, v string) (string, int) {
	low := strings.ToLower(strings.TrimSpace(v))
	switch {
	case strings.HasPrefix(low, "mailto:"):
		return c.sweepMailto(v)
	case strings.HasPrefix(low, "tel:"):
		return c.sweepTel(v)
	case key == "srcset":
		return c.sweepSrcset(v)
	case sweepURLAttrs[key]:
		if nv, k := c.sweepURLValue(v); k > 0 {
			return nv, k
		}
		return c.sweepText(v)
	case n.DataAtom == atom.Meta && key == "content" &&
		strings.EqualFold(strings.TrimSpace(attrVal(n, "http-equiv")), "refresh"):
		// Мета-редирект на banned-хост: content обнуляется (metaRefreshURL
		// не найдёт ключ url — блокер группы «ссылки» не возникает).
		if u := metaRefreshURL(v); u != "" {
			if hh, err := url.Parse(u); err == nil && hostBanned(hh.Hostname(), c.banned) {
				return "#", 1
			}
		}
		return c.sweepText(v)
	default:
		return c.sweepText(v)
	}
}

// sweepURLValue — внешний URL на banned-хост → "#".
func (c *sweepCtx) sweepURLValue(v string) (string, int) {
	low := strings.ToLower(strings.TrimSpace(v))
	if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") && !strings.HasPrefix(low, "//") {
		return v, 0
	}
	u, err := url.Parse(strings.TrimSpace(v))
	if err != nil || u.Hostname() == "" {
		// Неразбираемый URL с префиксом внешнего вида: fail-closed parity с
		// checkLinkValue — обнуляем значение (блокеры «неразбираемый URL» нет).
		return "#", 1
	}
	if hostBanned(u.Hostname(), c.banned) {
		return "#", 1
	}
	return v, 0
}

// sweepSrcset — banned-кандидаты srcset заменяются на "#" (дескрипторы
// ширины сохраняются; чистые кандидаты не трогаются).
func (c *sweepCtx) sweepSrcset(v string) (string, int) {
	parts := strings.Split(v, ",")
	count := 0
	for i, p := range parts {
		f := strings.Fields(p)
		if len(f) == 0 {
			continue
		}
		u := f[0]
		low := strings.ToLower(u)
		if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") && !strings.HasPrefix(low, "//") {
			continue
		}
		if hh, err := url.Parse(u); err == nil && hostBanned(hh.Hostname(), c.banned) {
			parts[i] = strings.Replace(p, u, "#", 1)
			count++
		}
	}
	return strings.Join(parts, ","), count
}

// sweepMailto — контакт mailto: заменяется значением глоссария (при пустом —
// "#"): контакты страницы приходят только из глоссария (политика internal/ai).
func (c *sweepCtx) sweepMailto(v string) (string, int) {
	addr := strings.TrimSpace(v[len("mailto:"):])
	if i := strings.IndexAny(addr, "?"); i >= 0 {
		addr = addr[:i]
	}
	if addr == "#" { // sentinel предыдущего прогона: идемпотентность
		return v, 0
	}
	if c.gloss.Email != "" && strings.EqualFold(addr, strings.TrimSpace(c.gloss.Email)) {
		return v, 0
	}
	if c.gloss.Email != "" {
		return "mailto:" + c.gloss.Email, 1
	}
	return "mailto:#", 1
}

// sweepTel — контакт tel: заменяет номер глоссария (при пустом — "#");
// совпадение с глоссарным номером по цифрам — идемпотентность.
func (c *sweepCtx) sweepTel(v string) (string, int) {
	num := strings.TrimSpace(v[len("tel:"):])
	if num == "#" { // sentinel предыдущего прогона: идемпотентность
		return v, 0
	}
	if c.gloss.Phone != "" && digitsOnly(num) == digitsOnly(c.gloss.Phone) {
		return v, 0
	}
	if c.gloss.Phone != "" {
		return "tel:" + c.gloss.Phone, 1
	}
	return "tel:#", 1
}

// sweepMatch — кандидат на замену в тексте: байтовый диапазон и замена.
type sweepMatch struct {
	start, end int
	repl       string
}

// sweepText — детерминированная замена в тексте (узлы, значения атрибутов):
// email и телефон (паритет reEmail/rePhone indexer) и токены бренда/домена с
// word-границами (паритет countTok scanBrand). Вхождения значений глоссария
// защищены (идемпотентность); перекрывающиеся кандидаты application-проходом
// берруются первыми по позиции (email целиком «съедает» токен внутри себя).
func (c *sweepCtx) sweepText(s string) (string, int) {
	if s == "" {
		return s, 0
	}
	prot := c.protectedRanges(s)
	var ms []sweepMatch
	for _, loc := range sweepEmailRe.FindAllStringIndex(s, -1) {
		ms = append(ms, sweepMatch{loc[0], loc[1], c.gloss.Email})
	}
	for _, loc := range sweepPhoneRe.FindAllStringIndex(s, -1) {
		m := s[loc[0]:loc[1]]
		if c.gloss.Phone != "" && digitsOnly(m) == digitsOnly(c.gloss.Phone) {
			continue
		}
		ms = append(ms, sweepMatch{loc[0], loc[1], c.gloss.Phone})
	}
	for _, tok := range c.tokens {
		repl := c.gloss.Name
		if c.domToks[tok] {
			repl = ""
		}
		for _, b := range findTokBounds(s, tok) {
			ms = append(ms, sweepMatch{b[0], b[1], repl})
		}
	}
	sort.SliceStable(ms, func(i, j int) bool {
		if ms[i].start != ms[j].start {
			return ms[i].start < ms[j].start
		}
		return ms[i].end > ms[j].end
	})
	var b strings.Builder
	pos, applied := 0, 0
	for _, m := range ms {
		if m.start < pos || inRanges(prot, m.start, m.end) {
			continue
		}
		b.WriteString(s[pos:m.start])
		b.WriteString(m.repl)
		pos = m.end
		applied++
	}
	if applied == 0 {
		return s, 0
	}
	b.WriteString(s[pos:])
	return b.String(), applied
}

// protectedRanges — байтовые диапазоны вхождений значений глоссария
// (регистронезависимо): глоссарные значения не заменяются повторным проходом.
func (c *sweepCtx) protectedRanges(s string) [][2]int {
	var out [][2]int
	for _, v := range []string{c.gloss.Name, c.gloss.Email, c.gloss.Phone} {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		for off := 0; off < len(s); {
			st, en := icIndex(s[off:], v, 0)
			if st < 0 {
				break
			}
			out = append(out, [2]int{off + st, off + en})
			off += en
		}
	}
	return out
}

// inRanges — диапазон [start,end) пересекается с хотя бы одним защищённым диапазоном.
func inRanges(prot [][2]int, start, end int) bool {
	for _, p := range prot {
		if start < p[1] && p[0] < end {
			return true
		}
	}
	return false
}

// findTokBounds — все вхождения tok в s с word-границами (паритет isWordRune
// scanBrand: символы слова — буквы любого алфавита, цифры, «_», «-»);
// регистронезависимо, utf8-корректно (оффсеты — в байтах исходного s).
func findTokBounds(s, tok string) [][2]int {
	if tok == "" {
		return nil
	}
	tokRunes := []rune(tok)
	var out [][2]int
	isWordRune := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
	}
	for i := 0; i < len(s); {
		size := foldMatchLen(s[i:], tokRunes)
		if size == 0 {
			_, sz := utf8.DecodeRuneInString(s[i:])
			if sz <= 0 {
				break
			}
			i += sz
			continue
		}
		end := i + size
		prevOK := i == 0
		if !prevOK {
			pr, _ := utf8.DecodeLastRuneInString(s[:i])
			prevOK = !isWordRune(pr)
		}
		nextOK := end >= len(s)
		if !nextOK {
			nr, _ := utf8.DecodeRuneInString(s[end:])
			nextOK = !isWordRune(nr)
		}
		if prevOK && nextOK {
			out = append(out, [2]int{i, end})
		}
		i += size
	}
	return out
}

// foldMatchLen — число байт s, занятых ведущим регистронезависимым вхождением
// sub (0 — если не совпало); сравнение руна-в-рун (unicode.EqualFold).
func foldMatchLen(s string, sub []rune) int {
	j := 0
	for _, tr := range sub {
		tr = unicode.ToLower(tr)
		if j >= len(s) {
			return 0
		}
		r, size := utf8.DecodeRuneInString(s[j:])
		if r == utf8.RuneError && size <= 1 {
			return 0
		}
		if unicode.ToLower(r) != tr {
			return 0
		}
		j += size
	}
	return j
}

// icIndex — первое регистронезависимое вхождение sub в s, начиная с start
// (байтовые оффсеты в s; -1,-1 если не найдено).
func icIndex(s, sub string, start int) (int, int) {
	subRunes := []rune(sub)
	for i := start; i < len(s); {
		if size := foldMatchLen(s[i:], subRunes); size > 0 {
			return i, i + size
		}
		_, sz := utf8.DecodeRuneInString(s[i:])
		if sz <= 0 {
			break
		}
		i += sz
	}
	return -1, -1
}

// digitsOnly — только цифры (сравнение телефонных номеров без форматирования).
func digitsOnly(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}
