// URL-карта проекта (Шаг 17, steps/17_multipage_crawler.md): нормализация
// URL донора (редиректы, завершающий «/», UTM-метки, якоря и query-параметры),
// проверка same-origin, генерация SEO-сЛАГОВ и сборка storage.URLMap
// (urlmap.json: original_url -> local_file + seo_slug + status).
//
// Сам обход страниц выполняет crawler.go; здесь — детерминированные
// URL-хелперы без сетевых обращений.
package scraper

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"siteforge/internal/storage"
)

// UTM-метки: отбрасываются при нормализации — правило одно и
// предсказуемо: любой ключ query с префиксом «utm_» (регистронезависимо).
const utmParamPrefix = "utm_"

// NormalizeURL приводит ссылку донора к канонической форме для дедупликации
// и карты маршрутов:
//   - относительные ссылки разрешаются от базы (base; пустая — ссылка
//     обязательна абсолютной), якорь (#modal-order) сохраняется;
//   - схема приводится к нижнему регистру, хост — к нижнему регистру,
//     дефолтный порт схемы отбрасывается (http:80, https:443);
//   - UTM-метки (utm_*) удаляются из query, остальные query-параметры
//     сохраняются (сортировка ключей — детерминизм);
//   - завершающий «/» пути отбрасывается («/about/» ≡ «/about»); корень
//     остаётся «/»;
//   - допустимы только http/https с хостом.
func NormalizeURL(raw, base string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("scraper: пустой URL для нормализации")
	}

	var ref *url.URL
	if strings.TrimSpace(base) != "" {
		baseURL, err := url.Parse(strings.TrimSpace(base))
		if err != nil {
			return "", fmt.Errorf("scraper: некорректный базовый URL %q: %w", base, err)
		}
		refURL, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("scraper: некорректный URL %q: %w", raw, err)
		}
		ref = baseURL.ResolveReference(refURL)
	} else {
		parsed, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("scraper: некорректный URL %q: %w", raw, err)
		}
		ref = parsed
	}

	if (ref.Scheme != "http" && ref.Scheme != "https") || ref.Hostname() == "" {
		return "", fmt.Errorf("scraper: URL обязан быть http/https с хостом, получен %q", raw)
	}

	// Query без UTM-меток (детерминированная сортировка — url.Values.Encode).
	query := ref.Query()
	for key := range query {
		if strings.HasPrefix(strings.ToLower(key), utmParamPrefix) {
			query.Del(key)
		}
	}

	out := &url.URL{
		Scheme:   strings.ToLower(ref.Scheme),
		Host:     canonicalHostPort(ref),
		Path:     canonicalPath(ref.Path),
		Fragment: ref.Fragment,
	}
	if len(query) > 0 {
		out.RawQuery = query.Encode()
	}
	return out.String(), nil
}

// canonicalHostPort — хост в нижнем регистре с отбрасыванием дефолтного
// порта схемы (http:80, https:443); прочие порты сохраняются.
func canonicalHostPort(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		host += ":" + port
	}
	return host
}

// canonicalPath нормализует путь: пустой и «/» ≡ «/», завершающие «/»
// отбрасываются («/about/» → «/about»).
func canonicalPath(p string) string {
	if p == "" {
		return "/"
	}
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" {
		return "/"
	}
	return trimmed
}

// StripURLFragment отбрасывает якорь URL (ключ дедупликации обхода:
// «/about#modal-order» и «/about» — одна страница).
func StripURLFragment(rawURL string) string {
	if i := strings.IndexByte(rawURL, '#'); i >= 0 {
		return rawURL[:i]
	}
	return rawURL
}

// IsSameOrigin проверяет, что candidate принадлежит исходному origin
// (scheme + host с учётом дефолтных портов). Оба URL нормализуются;
// некорректный вход — ошибка (вызывающий код обязан отличить «чужой origin»
// от «битую ссылку»).
func IsSameOrigin(baseRaw, candidateRaw string) (bool, error) {
	baseNorm, err := NormalizeURL(baseRaw, "")
	if err != nil {
		return false, err
	}
	candNorm, err := NormalizeURL(candidateRaw, "")
	if err != nil {
		return false, err
	}
	baseU, _ := url.Parse(baseNorm) // нормализованный URL Guaranteed валиден
	candU, _ := url.Parse(candNorm) // (ошибка парсинга здесь недостижима)
	return baseU.Scheme == candU.Scheme && canonicalHostPort(baseU) == canonicalHostPort(candU), nil
}

// ruTranslit — минимальная транслитерация кириллицы для SEO-сЛАГОВ
// («Образование» → «obrazovanie»); Й/Ъ/Ы/Ь — по принятому компромиссу.
var ruTranslit = map[rune]string{
	'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e", 'ё': "yo",
	'ж': "zh", 'з': "z", 'и': "i", 'й': "y", 'к': "k", 'л': "l", 'м': "m",
	'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u",
	'ф': "f", 'х': "kh", 'ц': "ts", 'ч': "ch", 'ш': "sh", 'щ': "sch",
	'ъ': "", 'ы': "y", 'ь': "", 'э': "e", 'ю': "yu", 'я': "ya",
}

// maxSEOSlugLen — потолок длины слага (хвост обрезается, детерминированно).
const maxSEOSlugLen = 60

// SEOSlugFromPath строит SEO-слаг из пути URL: транслитерация кириллицы,
// нижний регистр, замена всех не-[a-z0-9] разделителей на «-», схлопывание
// повторов и обрезка краёв. Расширение .html/.htm отбрасывается. Пустой
// путь (корень) и путь без значимых символов → «index».
func SEOSlugFromPath(p string) string {
	p = strings.TrimSuffix(strings.TrimSuffix(p, ".html"), ".htm")
	var b strings.Builder
	b.Grow(len(p))
	prevDash := true // ведущие разделители отбрасываются
	for _, r := range strings.ToLower(p) {
		if repl, ok := ruTranslit[r]; ok {
			for _, t := range repl {
				b.WriteRune(t)
			}
			prevDash = false
			continue
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
			continue
		}
		if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > maxSEOSlugLen {
		slug = strings.Trim(slug[:maxSEOSlugLen], "-")
	}
	if slug == "" {
		return "index"
	}
	return slug
}

// LocalFileFor возвращает путь проекта рабочей копии для слага страницы:
// корень → «working/index.html», прочие → «working/<slug>.html».
func LocalFileFor(slug string) string {
	name := slug + ".html"
	if slug == "index" {
		name = "index.html"
	}
	return strings.Join([]string{storage.DirWorking, name}, "/")
}

// UniqueSlug устраняет коллизию сЛАГОВ суффиксом -2/-3/... (детерминированно,
// в порядке обхода). used содержит уже занятые сЛАГИ.
func UniqueSlug(slug string, used map[string]bool) string {
	if !used[slug] {
		used[slug] = true
		return slug
	}
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s-%d", slug, i)
		if !used[candidate] {
			used[candidate] = true
			return candidate
		}
	}
}

// BuildURLMap собирает urlmap.json из результатов обхода: захваченные
// страницы (в порядке обхода), затем отсечённые лимитом, затем внешние
// ссылки. Порядок детерминирован — снимки и diff предсказуемы.
func BuildURLMap(captured []CrawledPage, skippedLimit, external []string) storage.URLMap {
	pages := make([]storage.URLPage, 0, len(captured)+len(skippedLimit)+len(external))
	for _, p := range captured {
		pages = append(pages, storage.URLPage{
			OriginalURL: p.OriginalURL,
			LocalFile:   p.LocalFile,
			SEOSlug:     p.SEOSlug,
			Status:      storage.URLStatusCaptured,
			Title:       p.Title,
		})
	}
	for _, u := range skippedLimit {
		pages = append(pages, storage.URLPage{OriginalURL: u, Status: storage.URLStatusSkippedLimit})
	}
	for _, u := range external {
		pages = append(pages, storage.URLPage{OriginalURL: u, Status: storage.URLStatusExternal})
	}
	return storage.URLMap{Pages: pages}
}
