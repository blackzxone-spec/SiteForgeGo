// Аудитор фактов донора (Шаг 11, SPEC_v3.md §5.3 и §6.2): сканирует текст и
// ссылки проиндексированной страницы и формирует реестр фактов донора
// (storage.FactRegistry, facts.json) с привязкой к блокам sf-blk-XXX:
//
//   - контактные данные: телефоны (+7/8 и tel:), email (и mailto:), адреса;
//   - юридические реквизиты: ИНН, ОГРН/ОГРНИП, номера образовательных лицензий,
//     юридические формы с названием (ООО/ИП/АНО);
//   - статистика и цифры: числа с разрядными группами («65 000 учеников»),
//     проценты, годы опыта, крупные числа без разделителей;
//   - внешние ссылки: абсолютные http(s) и протокольно-относительные (соцсети,
//     мессенджеры, личный кабинет донора, сторы приложений);
//   - чужие формы: любой непустой <form action> — эндпоинт донора, подлежащий
//     замене обработчиком siteforge-formd (Шаг 25) до публикации.
//
// Каждая запись получает verified=false («unverified»): Deploy Gate (Шаг 26)
// блокирует публикацию, пока факт не подтверждён заменой либо блок не удалён.
// Детектирование детерминировано (регулярные выражения, порядок документа,
// стабильные ID sf-fact-NNN); LLM для этой задачи не вызывается
// (CRITICAL_REQUIREMENTS.md §5 «Детерминизм»).
//
// Audit не пишет в хранилище проекта: запись facts.json через storage.Mutate
// выполняет пайплайн Шага 12.
package indexer

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"

	"siteforge/internal/storage"
)

var (
	// rePhone — телефон в формате +7/8 с разделителями («+7 999 123-45-67»,
	// «8 (495) 123-45-67», «89991234567») либо международный формат: не менее
	// 10 цифр после «+» с разделителями.
	rePhone = regexp.MustCompile(`(?:\+7|8)[\s(]*\d{3}[)]?[\s-]*\d{2,3}[\s-]*\d{2}[\s-]*\d{2}|\+\d[\d\s().-]{8,18}\d`)

	// reEmail — email в тексте (практический паттерн, без строгой RFC-полноты).
	reEmail = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)

	// reINN — ИНН только с ключевым словом: голый разряд цифр не является
	// достоверным признаком ИНН (10 цифр — юридическое лицо, 12 — физическое).
	reINN = regexp.MustCompile(`(?i)инн\s*[:№]?\s*(?:\d{12}|\d{10})`)

	// reOGRN — ОГРН (13 цифр) или ОГРНИП (15 цифр) с ключевым словом.
	reOGRN = regexp.MustCompile(`(?i)огрн(?:ип)?\s*[:№]?\s*(?:\d{15}|\d{13})`)

	// reLicenseToken — номер в форме образовательной лицензии
	// («Л035-01298-77/00648392»): буква Л/L, 2–3 цифры, дефис/слэш, цифры.
	reLicenseToken = regexp.MustCompile(`[ЛL]\d{2,3}[-/][\d/-]{5,25}`)

	// reLicenseWord — номер лицензии после слова «лицензи*». В захват допускают
	// латиницу, цифры, №, дефис, слэш и единственную кириллическую Л (форма
	// номера); обычные русские слова в класс не входят и не захватываются.
	reLicenseWord = regexp.MustCompile(`(?i)лицензи[а-яёА-ЯЁ]*\s*(?:№|N\s*°)?\s*[:\-]?\s*((?:№\s*)?[A-Za-z0-9Лл\-./]{4,30})`)

	// reLegalForm — юридическая форма с названием: ООО/ИП/АНО (форма пишется
	// заглавными; «ИПОТЕКА» не совпадает — после формы должно идти название с
	// заглавной буквы; «ИП» внутри слова отсекается letterBoundary). Название
	// в кавычках-ёлочках захватывается целиком, без кавычек — словосочетанием.
	reLegalForm = regexp.MustCompile(`(?:ООО|ИП|АНО)\s*(?:«[^»]{2,40}»|[А-ЯЁЁ][а-яё\-]+(?:\s+[А-ЯЁЁ][а-яё\-]+)*)`)

	// reAddress — город («г. Москва», «город Казань») с опциональной улицей.
	reAddress = regexp.MustCompile(`(?:г\.|город)\s*[А-ЯЁ][а-яё\-.]+(?:\s*,\s*(?:ул\.|улица|пр-т|проспект|шоссе|бульвар|наб\.|переулок)\s*[^,]{2,50})?`)

	// reAddressWord — фрагмент после слова «адрес» (до первой запятой).
	reAddressWord = regexp.MustCompile(`(?i)адрес\s*[:\-]?\s*[^,]{5,80}`)

	// Статистика и цифры детектируются по тексту с замаскированными
	// контактно-реквизитными фрагментами: число внутри телефона или ИНН
	// не становится отдельным фактом.
	reGroupedNumber = regexp.MustCompile(`\d{1,3}(?:[ \t\x{00A0}]\d{3})+(?:\s*[а-яА-ЯёЁ]{3,20})?`)
	rePercent       = regexp.MustCompile(`\d{1,3}(?:[.,]\d+)?\s*%`)
	reExperience    = regexp.MustCompile(`(?i)(?:более|от|около|свыше)\s+\d{1,3}\s+(?:лет|года|году)|\d{1,3}\s+(?:лет|год|года)\s+(?:опыта|стажа)|с\s+\d{4}\s+год[ау]?`)
	reBigNumber     = regexp.MustCompile(`\d{5,}`)
)

// Audit сканирует HTML донора (исходный или уже проиндексированный — ID блоков
// стабильны) и возвращает реестр фактов, привязанных к блокам sf-blk-XXX.
// Порядок записей — порядок документа; ID — sf-fact-001..NNN. Все записи
// имеют verified=false («unverified», storage.Fact). Факты вне блоков
// sf-blk-XXX (голый текст непосредственно под <body> без размеченного блока)
// не фиксируются: факт обязан быть привязан к блоку для его замены или удаления.
func Audit(src []byte) (*storage.FactRegistry, error) {
	indexed, _, err := Index(src)
	if err != nil {
		return nil, fmt.Errorf("indexer: аудит фактов: %w", err)
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(indexed))
	if err != nil {
		return nil, fmt.Errorf("indexer: аудит фактов: разбор проиндексированного HTML: %w", err)
	}
	body := doc.Find("body").Get(0)
	if body == nil {
		return nil, errors.New("indexer: аудит фактов: в документе нет тела <body>")
	}

	facts := []storage.Fact{}
	seen := map[string]bool{}
	next := 1
	add := func(blockID, kind, text string) {
		if blockID == "" || text == "" {
			return
		}
		// Дедупликация в пределах блока: один и тот же факт в href и в видимом
		// тексте (<a href="mailto:x@y">x@y</a>) — одна запись.
		key := blockID + "\x00" + kind + "\x00" + text
		if seen[key] {
			return
		}
		seen[key] = true
		facts = append(facts, storage.Fact{
			ID:      fmt.Sprintf("sf-fact-%03d", next),
			BlockID: blockID,
			Kind:    kind,
			Text:    text,
		})
		next++
	}

	var walk func(n *html.Node, blockID string)
	walk = func(n *html.Node, blockID string) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			switch c.Type {
			case html.TextNode:
				if t := strings.TrimSpace(c.Data); t != "" {
					// Фрагмент привязывается к ближайшему блоку sf-blk-XXX;
					// детектирование — внутри одного текстового узла (фрагмент,
					// разрезанный инлайн-разметкой, ловится только в пределах узла).
					for _, s := range detectTextFacts(t) {
						add(blockID, s.kind, s.text)
					}
				}
			case html.ElementNode:
				tag := strings.ToLower(c.Data)
				if inertSubtree[tag] {
					continue
				}
				cur := blockID
				if tok, ok := blockToken(classAttr(c)); ok {
					cur = tok
				}
				switch tag {
				case "a":
					if kind, text, ok := classifyLink(attrVal(c, "href")); ok {
						add(cur, kind, text)
					}
				case "form":
					// Любой непустой action — чужой эндпоинт отправки: форма
					// подлежит замене siteforge-formd (Шаг 25) до публикации.
					if action := strings.TrimSpace(attrVal(c, "action")); action != "" {
						add(cur, storage.FactKindForm, action)
					}
				}
				walk(c, cur)
			}
		}
	}
	walk(body, "")

	return &storage.FactRegistry{Facts: facts}, nil
}

// classifyLink классифицирует href ссылки по категориям фактов: tel: — телефон,
// mailto: — email, абсолютные http(s) и протокольно-относительные — внешняя
// ссылка донора. Относительные и якорные ссылки — внутренняя навигация проекта
// и фактом не являются; javascript:/data: в аудитор не входят (скрипты донора
// удалены санитайзером Шага 09).
func classifyLink(href string) (kind, text string, ok bool) {
	href = strings.TrimSpace(href)
	if href == "" {
		return "", "", false
	}
	lower := strings.ToLower(href)
	switch {
	case strings.HasPrefix(lower, "tel:"):
		return storage.FactKindPhone, strings.TrimSpace(href[len("tel:"):]), true
	case strings.HasPrefix(lower, "mailto:"):
		return storage.FactKindEmail, strings.TrimSpace(href[len("mailto:"):]), true
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"), strings.HasPrefix(lower, "//"):
		return storage.FactKindLink, href, true
	}
	return "", "", false
}

// textSpan — обнаруженный факт-фрагмент текста (границы [start, end)).
type textSpan struct {
	start, end int
	kind       string
	text       string
}

// detectTextFacts обнаруживает факты в текстовом фрагменте. Детектирование
// двухступенчатое: сначала контакты и юридические реквизиты (email, телефон,
// ИНН, ОГРН, лицензия, юридическая форма, адрес), затем статистика и цифры
// по тексту с замаскированными найденными фрагментами. Пересечения разрешаются
// жадно: побеждает совпадение с меньшим начала (при равных началах — более
// длинное), поэтому «лицензия Л01-…» фиксируется один раз, а числа внутри
// телефона или ИНН не становятся отдельными фактами. Результат отсортирован
// по позиции.
func detectTextFacts(text string) []textSpan {
	collect := func(haystack string, re *regexp.Regexp, kind string) []textSpan {
		var out []textSpan
		for _, m := range re.FindAllStringIndex(haystack, -1) {
			if !digitBoundary(haystack, m[0], m[1]) {
				continue
			}
			out = append(out, textSpan{start: m[0], end: m[1], kind: kind, text: haystack[m[0]:m[1]]})
		}
		return out
	}

	spans := collect(text, reEmail, storage.FactKindEmail)
	spans = append(spans, collect(text, rePhone, storage.FactKindPhone)...)
	spans = append(spans, collect(text, reINN, storage.FactKindINN)...)
	spans = append(spans, collect(text, reOGRN, storage.FactKindOGRN)...)
	spans = append(spans, collect(text, reLicenseWord, storage.FactKindLicense)...)
	spans = append(spans, collect(text, reLicenseToken, storage.FactKindLicense)...)
	for _, m := range reLegalForm.FindAllStringIndex(text, -1) {
		if letterBoundary(text, m[0]) {
			spans = append(spans, textSpan{start: m[0], end: m[1], kind: storage.FactKindLegal, text: text[m[0]:m[1]]})
		}
	}
	spans = append(spans, collect(text, reAddressWord, storage.FactKindAddress)...)
	spans = append(spans, collect(text, reAddress, storage.FactKindAddress)...)
	spans = resolveOverlaps(spans)

	masked := []byte(text)
	for _, s := range spans {
		for i := s.start; i < s.end; i++ {
			masked[i] = ' '
		}
	}
	rest := string(masked)
	stats := collect(rest, reGroupedNumber, storage.FactKindStat)
	stats = append(stats, collect(rest, rePercent, storage.FactKindStat)...)
	stats = append(stats, collect(rest, reExperience, storage.FactKindStat)...)
	stats = append(stats, collect(rest, reBigNumber, storage.FactKindNumber)...)

	all := append(spans, resolveOverlaps(stats)...)
	slices.SortStableFunc(all, func(a, b textSpan) int {
		return cmp.Compare(a.start, b.start)
	})
	return all
}

// resolveOverlaps отбрасывает совпадения, перехлестывающие уже взятое:
// сортировка по началу, при равных началах — более длинное первое.
func resolveOverlaps(spans []textSpan) []textSpan {
	slices.SortStableFunc(spans, func(a, b textSpan) int {
		return cmp.Or(
			cmp.Compare(a.start, b.start),
			cmp.Compare(b.end, a.end),
		)
	})
	out := spans[:0]
	end := -1
	for _, s := range spans {
		if s.start < end {
			continue
		}
		out = append(out, s)
		end = s.end
	}
	return out
}

// digitBoundary: совпадение допустимо, если оно не встроено в более длинный
// разряд цифр (соседние символы — не цифры). Защита от «хвостов» длинных
// номеров, которые статистические паттерны могли бы принять за отдельные факты.
func digitBoundary(text string, start, end int) bool {
	if start > 0 && isASCIIDigit(text[start-1]) {
		return false
	}
	return end >= len(text) || !isASCIIDigit(text[end])
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

// letterBoundary: совпадение не является хвостом слова (предыдущий символ — не
// буква и не цифра). Защита от «ИП» внутри слов («НИП Иванов» — не юридическая
// форма). DecodeLastRuneInString корректно обрабатывает многобайтовую кириллицу.
func letterBoundary(text string, start int) bool {
	if start == 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(text[:start])
	return !unicode.IsLetter(r) && !unicode.IsDigit(r)
}
