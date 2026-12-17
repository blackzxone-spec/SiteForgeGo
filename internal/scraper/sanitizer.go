// Санитайзер HTML сайта-донора (Шаг 09, SPEC_v3.md §4.3): вырезание JS донора
// (аналитика, трекеры, пиксели, гидратация слайдеров/React), inline-обработчиков
// событий и мета-тегов верификации + подключение локального sf-runtime.js,
// который оживляет базовый интерактив (бургер-меню, табы, аккордеоны FAQ,
// модальные окна записи) в чистой статике.
//
// Разбор и сериализация — goquery + golang.org/x/net/html (doctype сохраняется,
// тот же паттерн, что и в локализации Шага 08).
package scraper

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"
)

// SFRuntimeSrc — относительный путь локального рантайма интерактива. Файл живёт
// в web/assets/sf-runtime.js (вшивается корневой пакет WebFS //go:embed all:web);
// санитайзер внедряет тег подключения, а сам файл экспортируется/подаётся
// предпросмотром рядом с index.html.
const SFRuntimeSrc = "sf-runtime.js"

// sfRuntimeTag — тег подключения sf-runtime.js. defer: рантайм вешает
// обработчики после разбора DOM и работает в статике без внешних зависимостей.
const sfRuntimeTag = `<script src="` + SFRuntimeSrc + `" defer></script>`

// verificationMetaNames — имена мета-тегов верификации (поисковые системы и
// соцсети), сопоставляются регистронезависимо по атрибуту name (Шаг 09).
var verificationMetaNames = map[string]bool{
	"yandex-verification":      true,
	"google-site-verification": true,
	"vk-verification":          true,
}

// SanitizeHTML очищает HTML донора (Шаг 09):
//   - удаляет все теги <script> (скрипты донора: счётчики, пиксели, гидратация);
//   - удаляет все теги <noscript> (фолбэки трекеров и пикселей);
//   - удаляет inline-обработчики событий: любой атрибут on* (onclick, onload,
//     onmouseover и т.д.) на любом элементе;
//   - удаляет мета-теги верификации (Яндекс, Google, VK);
//   - внедряет подключение локального sf-runtime.js перед </body>.
//
// Doctype и безопасное содержимое (текст, разметка, стили) сохраняются.
// Пустой вход — ошибка; разбор/сериализация — без проглоченных ошибок.
func SanitizeHTML(src []byte) ([]byte, error) {
	if len(bytes.TrimSpace(src)) == 0 {
		return nil, errors.New("scraper: не передан HTML донора для санитизации")
	}

	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(src))
	if err != nil {
		return nil, fmt.Errorf("scraper: разбор HTML донора: %w", err)
	}

	// Скрипты и noscript-пиксели донора (полное удаление — SPEC_v3.md §4.3).
	doc.Find("script").Remove()
	doc.Find("noscript").Remove()

	// Inline-обработчики: любой on* атрибут (парсер x/net/html приводит имена
	// атрибутов к нижнему регистру; EqualFold — защита от ручных сборок DOM).
	doc.Find("*").Each(func(_ int, s *goquery.Selection) {
		node := s.Get(0)
		kept := node.Attr[:0]
		for _, a := range node.Attr {
			if len(a.Key) > 2 && strings.EqualFold(a.Key[:2], "on") {
				continue
			}
			kept = append(kept, a)
		}
		node.Attr = kept
	})

	// Мета-теги верификации (Яндекс, Google, VK).
	doc.Find("meta").Each(func(_ int, s *goquery.Selection) {
		name := strings.ToLower(strings.TrimSpace(s.AttrOr("name", "")))
		if verificationMetaNames[name] {
			s.Remove()
		}
	})

	// Подключение локального sf-runtime.js перед </body> (parser всегда создаёт
	// <body>; ветка <html> — защита для нестандартных входов).
	if body := doc.Find("body"); body.Length() > 0 {
		body.Last().AppendHtml(sfRuntimeTag)
	} else if root := doc.Find("html"); root.Length() > 0 {
		root.AppendHtml(sfRuntimeTag)
	}

	// Сериализация (doctype сохраняется — тот же паттерн, что в Шаге 08).
	var buf bytes.Buffer
	if err := html.Render(&buf, doc.Get(0)); err != nil {
		return nil, fmt.Errorf("scraper: сериализация HTML: %w", err)
	}
	return buf.Bytes(), nil
}
