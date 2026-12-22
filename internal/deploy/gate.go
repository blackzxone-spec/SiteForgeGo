// Package deploy — Deploy Gate (Шаг 26, steps/26_deploy_gate.md): строгий
// автоматический аудит проекта перед экспортом продакшн-сборки или деплоем
// на домен. Пять групп блокеров: assets.json (donor_unverified), facts.json
// (неподтверждённые факты), ссылки (донор/соцсети/ЛК + битые внутренние),
// формы (контракт siteforge-formd 152-ФЗ) и Brand Scan (остатки бренда и
// домена донора). Наличие хотя бы одного блокера блокирует деплой.
//
// Полнота urlmap.json (skipped_limit) отдельной группой не проверяется:
// недоскопированные страницы выявляются группой битых внутренних ссылок.
//
// Публичный API пакета (A7/P2-9): ExportZIP и GenerateNginxConfig намеренно
// экспортированы — задокументированы как публичный API пакета, покрыты тестами
// того же пакета и предназначены для повторного использования; пакет лежит в
// internal/ и не может импортироваться извне модуля.
package deploy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"siteforge/internal/storage"
)

// Категории блокеров Deploy Gate (ключи GateReport.Counts).
const (
	CatAssets = "assets" // assets.json: donor_unverified
	CatFacts  = "facts"  // facts.json: неподтверждённые факты
	CatLinks  = "links"  // внешние ссылки донора/соцсети/ЛК + битые внутренние
	CatForms  = "forms"  // формы: контракт siteforge-formd (152-ФЗ)
	CatBrand  = "brand"  // Brand Scan: остатки бренда и домена донора
)

// Контракт форм — паритет с internal/patcher/forms.go и cmd/formd.
const (
	formAction      = "/api/forms/submit"
	honeypotName    = "website"
	consentPDName   = "consent_pd"
	consentAdsName  = "consent_ads"
	blockIDPrefix   = "sf-blk-"
	fragmentRunes   = 120 // лимит фрагмента в блокере
	fragmentContext = 40  // контекст вокруг совпадения (руны)
	brandMinRunes   = 3   // минимальная длина токена Brand Scan
	nameWordMin     = 3   // минимальная длина слова, извлечённого из имени проекта
)

// defaultSocialHosts — встроенный список соцсетей: внешние ссылки на них
// считаются остатками донора (дополняется GateOptions.SocialHosts).
var defaultSocialHosts = []string{
	"vk.com", "vk.ru", "ok.ru", "facebook.com", "instagram.com",
	"x.com", "twitter.com", "t.me", "telegram.me", "youtube.com",
	"youtu.be", "linkedin.com", "pinterest.com", "tiktok.com",
	"dzen.ru", "rutube.ru",
}

var blockIDRe = regexp.MustCompile(`^` + blockIDPrefix + `[0-9]{3,}$`)

// GateOptions — вход параметры аудита.
type GateOptions struct {
	// BrandTokens — дополнительные токены бренда донора (регистр не
	// важен). Если пусты, токены извлекаются из имени проекта (project.json).
	BrandTokens []string
	// DonorHosts — дополнительные хосты донора (личный кабинет, зеркала):
	// запрещены во внешних ссылках и сканируются как токены Brand Scan.
	DonorHosts []string
	// SocialHosts — дополнение к встроенному списку соцсетей.
	SocialHosts []string
}

// GateBlocker — одно нарушение: категория, файл проекта, ближайший блок
// sf-blk-XXX (пусто, если не найден), причина и текстовый фрагмент.
type GateBlocker struct {
	Category string `json:"category"`
	File     string `json:"file"`
	BlockID  string `json:"block_id,omitempty"`
	Reason   string `json:"reason"`
	Fragment string `json:"fragment,omitempty"`
}

// GateReport — результат аудита: Blocked блокирует деплой при первом же
// блокере; Counts — счётчики блокеров по пяти группам (всегда инициализирован).
type GateReport struct {
	Blocked  bool           `json:"blocked"`
	Blockers []GateBlocker  `json:"blockers"`
	Counts   map[string]int `json:"counts"`
	Pages    int            `json:"pages"`
}

// GateBlockedError — структурированный отчёт о блокировке сборки (32b):
// Error() — короткий итог для UI/API, Report — полные Counts и список блокеров
// (вместо склеенной строки из всех причин, раздувавшей ответ до сотен КБ).
type GateBlockedError struct{ Report GateReport }

func (e *GateBlockedError) Error() string {
	return fmt.Sprintf("deploy: Gate заблокирован (%d блокеров)", len(e.Report.Blockers))
}

// blockerSampleLimit — потолок числа sample ID блока в агрегированной группе
// (P1-1): полная выгрузка — ?blockers=full.
const blockerSampleLimit = 5

// GateBlockerAggregate — агрегированная группа блокеров Deploy Gate для
// 400-ответа deploy/build (P1-1): блокеры с одинаковыми (category, file,
// reason) слиты в одну группу с числом вхождений, выборкой ID блоков
// (до blockerSampleLimit) и примерным фрагментом.
type GateBlockerAggregate struct {
	Category       string   `json:"category"`
	File           string   `json:"file"`
	Reason         string   `json:"reason"`
	Count          int      `json:"count"`
	SampleBlockIDs []string `json:"sample_block_ids,omitempty"`
	SampleFragment string   `json:"sample_fragment,omitempty"`
}

// AggregateGateBlockers сливает блокеры в группы по (category, file, reason),
// сохраняя порядок первого появления. Второй результат — признак того, что
// список неполон: дубликаты слиты либо ID блоков обрезаны до выборки
// (полный список доступен через ?blockers=full).
func AggregateGateBlockers(blockers []GateBlocker) ([]GateBlockerAggregate, bool) {
	truncated := false
	order := make([]string, 0, len(blockers))
	groups := make(map[string]*GateBlockerAggregate, len(blockers))
	seenIDs := make(map[string]map[string]bool, len(blockers))
	for _, b := range blockers {
		key := b.Category + "\x00" + b.File + "\x00" + b.Reason
		g, ok := groups[key]
		if !ok {
			g = &GateBlockerAggregate{Category: b.Category, File: b.File, Reason: b.Reason}
			groups[key] = g
			seenIDs[key] = map[string]bool{}
			order = append(order, key)
		}
		g.Count++
		if b.BlockID != "" && !seenIDs[key][b.BlockID] {
			seenIDs[key][b.BlockID] = true
			if len(g.SampleBlockIDs) < blockerSampleLimit {
				g.SampleBlockIDs = append(g.SampleBlockIDs, b.BlockID)
			} else {
				truncated = true
			}
		}
		if g.SampleFragment == "" {
			g.SampleFragment = b.Fragment
		}
	}
	out := make([]GateBlockerAggregate, 0, len(order))
	for _, key := range order {
		out = append(out, *groups[key])
	}
	if len(blockers) > len(out) {
		truncated = true
	}
	return out, truncated
}

// RunDeployGate выполняет полный аудит проекта каталога projectDir.
// Ошибка возвращается только при недоступности входных данных (нет
// project.json, битый JSON, нечитаемые файлы); найденные нарушения — это
// блокеры отчёта, а не ошибки.
func RunDeployGate(projectDir string, opts GateOptions) (GateReport, error) {
	report := GateReport{Counts: map[string]int{
		CatAssets: 0, CatFacts: 0, CatLinks: 0, CatForms: 0, CatBrand: 0,
	}}
	add := func(b GateBlocker) {
		report.Blockers = append(report.Blockers, b)
		report.Counts[b.Category]++
	}

	meta, err := readProjectMeta(projectDir)
	if err != nil {
		return report, err
	}
	assets, err := readRegistry[storage.AssetRegistry](filepath.Join(projectDir, storage.FileAssetRegistry))
	if err != nil {
		return report, err
	}
	facts, err := readRegistry[storage.FactRegistry](filepath.Join(projectDir, storage.FileFactRegistry))
	if err != nil {
		return report, err
	}

	donorHost := ""
	if u, pErr := url.Parse(meta.SourceURL); pErr == nil {
		donorHost = strings.ToLower(u.Hostname())
	}
	// Fail-closed: без хоста донора бан домена и домен-токен Brand Scan
	// молча отключились бы — аудит без источника недопустим.
	if donorHost == "" {
		return report, fmt.Errorf("deploy: %s не содержит хост донора — аудит невозможен (fail-closed)", storage.FileProjectMeta)
	}
	banned := buildBannedHosts(donorHost, opts)
	tokens := buildTokens(donorHost, opts, meta.Name)

	// Группа 1: assets.json — ни одного файла со статусом donor_unverified.
	for _, a := range assets.Assets {
		if a.Origin == storage.OriginDonorUnverified {
			frag := a.Path
			if a.URL != "" {
				frag += " (" + a.URL + ")"
			}
			add(GateBlocker{Category: CatAssets, File: storage.FileAssetRegistry,
				Reason: "ассет донора не локализован и не проверен (donor_unverified)", Fragment: frag})
		}
	}

	// Группа 2: facts.json — ни одного неподтверждённого факта.
	for _, f := range facts.Facts {
		if !f.Verified {
			add(GateBlocker{Category: CatFacts, File: storage.FileFactRegistry, BlockID: f.BlockID,
				Reason:   fmt.Sprintf("неподтверждённый чужой факт (kind=%s)", f.Kind),
				Fragment: truncateRunes(strings.TrimSpace(f.Text), fragmentRunes)})
		}
	}

	// Группы 3–5: HTML-страницы рабочей копии.
	files, err := workingHTMLFiles(projectDir)
	if err != nil {
		return report, err
	}
	report.Pages = len(files)
	for _, rel := range files {
		src, rErr := os.ReadFile(filepath.Join(projectDir, rel))
		if rErr != nil {
			return report, fmt.Errorf("deploy: чтение %s: %w", rel, rErr)
		}
		root, pErr := html.Parse(bytes.NewReader(src))
		if pErr != nil {
			return report, fmt.Errorf("deploy: разбор %s: %w", rel, pErr)
		}
		scanLinks(root, rel, projectDir, banned, add)
		scanForms(root, rel, add)
		scanBrand(root, rel, tokens, add)
	}

	// Группа 5b: CSS/JS рабочей копии — banned-хосты текстом (ревью qwen4-max, 26a).
	assetFiles, err := workingAssetTextFiles(projectDir)
	if err != nil {
		return report, err
	}
	for _, rel := range assetFiles {
		src, rErr := os.ReadFile(filepath.Join(projectDir, rel))
		if rErr != nil {
			return report, fmt.Errorf("deploy: чтение %s: %w", rel, rErr)
		}
		low := strings.ToLower(string(src))
		for _, host := range banned {
			if hostInTextIsolated(low, host) {
				add(GateBlocker{Category: CatLinks, File: rel,
					Reason:   "banned-хост в CSS/JS: " + host,
					Fragment: fragmentAround(low, host)})
			}
		}
	}

	report.Blocked = len(report.Blockers) > 0
	return report, nil
}

// --- входные данные ---------------------------------------------------------------

func readProjectMeta(projectDir string) (*storage.ProjectMeta, error) {
	data, err := os.ReadFile(filepath.Join(projectDir, storage.FileProjectMeta))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("deploy: %s не найден (аудит невозможен)", storage.FileProjectMeta)
		}
		return nil, fmt.Errorf("deploy: чтение %s: %w", storage.FileProjectMeta, err)
	}
	var meta storage.ProjectMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("deploy: разбор %s: %w", storage.FileProjectMeta, err)
	}
	return &meta, nil
}

// readRegistry читает JSON-реестр проекта; отсутствие файла — пустой реестр,
// битый JSON — ошибка (без паник).
func readRegistry[T any](file string) (T, error) {
	var v T
	data, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return v, nil
		}
		return v, fmt.Errorf("deploy: чтение %s: %w", filepath.Base(file), err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return v, nil
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return v, fmt.Errorf("deploy: разбор %s: %w", filepath.Base(file), err)
	}
	return v, nil
}

// workingHTMLFiles — отсортированный список относительных путей HTML-файлов
// working/; отсутствие каталога не ошибка (паритет internal/patcher).
func workingHTMLFiles(projDir string) ([]string, error) {
	return workingFilesWithExt(projDir, ".html", ".htm")
}

// workingAssetTextFiles — отсортированный список .css/.js-файлов working/ для
// текстового скана banned-хостов (url()/@import в CSS и строковые литералы в JS
// не покрываются разбором HTML-ссылок; ревью qwen4-max, 26a).
func workingAssetTextFiles(projDir string) ([]string, error) {
	return workingFilesWithExt(projDir, ".css", ".js")
}

func workingFilesWithExt(projDir string, exts ...string) ([]string, error) {
	var files []string
	root := filepath.Join(projDir, storage.DirWorking)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil // симлинки/специальные файлы не сканируются
		}
		for _, ext := range exts {
			if strings.ToLower(filepath.Ext(p)) == ext {
				rel, rErr := filepath.Rel(projDir, p)
				if rErr != nil {
					return rErr
				}
				files = append(files, rel)
				break
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("deploy: обход %s/: %w", storage.DirWorking, err)
	}
	return files, nil
}

// --- хосты и токены -----------------------------------------------------------------

func buildBannedHosts(donorHost string, opts GateOptions) []string {
	raw := []string{donorHost}
	// Апекс (registrable domain) тоже в бан: hostBanned накрывает поддомены
	// (www., lk., shop.) через HasSuffix("."+b), иначе source_url
	// www.donor.ru / shop.donor.ru оставлял апекс и зеркала незаблокированными.
	if apex := apexHost(donorHost); apex != "" {
		raw = append(raw, apex)
	}
	raw = append(raw, opts.DonorHosts...)
	raw = append(raw, defaultSocialHosts...)
	raw = append(raw, opts.SocialHosts...)
	seen := map[string]bool{}
	hosts := make([]string, 0, len(raw))
	for _, h := range raw {
		h = normalizeHost(h)
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		hosts = append(hosts, h)
	}
	return hosts
}

// normalizeHost — нижний регистр, отбрасывание юзеринфо/порта/конечной точки.
// Порядок важен: сначала порт (иначе «donor.ru.:443» оставит «donor.ru.»),
// затем конечная точка. Скобочный IPv6 («[::1]:8080») — берём содержимое
// скобок; голой IPv6 («::1») порт не режем (двоеточия внутри адреса).
func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if i := strings.Index(h, "@"); i >= 0 {
		h = h[i+1:]
	}
	if strings.HasPrefix(h, "[") {
		if j := strings.Index(h, "]"); j >= 0 {
			h = h[1:j]
		}
	} else if strings.Count(h, ":") == 1 {
		if i := strings.Index(h, ":"); i >= 0 {
			h = h[:i]
		}
	}
	h = strings.TrimSuffix(h, ".")
	return h
}

// multiLabelPublicSuffixes — частые многометочные публичные суффиксы: для
// них апекс — последние ТРИ метки (donor.co.uk), а не две (co.uk — банил бы
// весь суффикс).
var multiLabelPublicSuffixes = map[string]bool{
	"co.uk": true, "org.uk": true, "me.uk": true, "ac.uk": true,
	"com.br": true, "com.au": true, "net.au": true, "org.au": true,
	"co.jp": true, "co.nz": true, "com.cn": true, "com.tr": true,
	"com.mx": true, "co.in": true, "co.za": true, "com.sg": true,
}

// apexHost — апекс (registrable domain) для поддомена; "" если хост уже апекс
// или публичный суффикс. Для www.donor.ru/shop.donor.ru → donor.ru; для
// donor.co.uk (многометочный суффикс) → donor.co.uk (не co.uk).
func apexHost(h string) string {
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return ""
	}
	last2 := labels[len(labels)-2] + "." + labels[len(labels)-1]
	if multiLabelPublicSuffixes[last2] {
		if len(labels) < 3 {
			return ""
		}
		return labels[len(labels)-3] + "." + last2
	}
	if len(labels) < 3 {
		return "" // уже апекс (две метки)
	}
	return last2
}

// hostBanned — хост совпадает с запрещённым или является его поддоменом.
func hostBanned(host string, banned []string) bool {
	host = normalizeHost(host)
	for _, b := range banned {
		if host == b || strings.HasSuffix(host, "."+b) {
			return true
		}
	}
	return false
}

// buildTokens собирает токены Brand Scan: домен донора (+ апекс),
// дополнительные хосты донора и токены бренда (из opts либо из имени проекта).
// brandServiceStop — служебные маркеры в имени проекта («Шаг 32a: …», тестовые
// прогоны): не являются брендом и дают ложные блокеры Brand Scan (32b).
// Явные BrandTokens (GateOptions) перекрывают список — фильтр не применяется.
var brandServiceStop = map[string]bool{
	"шаг": true, "step": true, "stage": true, "фаза": true, "phase": true,
	"тест": true, "test": true, "демо": true, "demo": true,
	"прогон": true, "run": true, "черновик": true, "draft": true,
}

func buildTokens(donorHost string, opts GateOptions, projectName string) []string {
	seen := map[string]bool{}
	var tokens []string
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if utf8.RuneCountInString(s) < brandMinRunes || seen[s] {
			return
		}
		seen[s] = true
		tokens = append(tokens, s)
	}
	add(donorHost)
	if apex := apexHost(donorHost); apex != "" {
		add(apex)
	}
	for _, h := range opts.DonorHosts {
		add(h)
	}
	if len(opts.BrandTokens) > 0 {
		for _, t := range opts.BrandTokens {
			add(t)
		}
	} else {
		for _, w := range strings.FieldsFunc(strings.ToLower(projectName), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}) {
			if utf8.RuneCountInString(w) >= nameWordMin && !brandServiceStop[w] {
				add(w)
			}
		}
	}
	return tokens
}

// --- группа ссылок ------------------------------------------------------------------

// linkAttrSet — теги и атрибуты, проверяемые на запрещённый хост (группа
// «ссылки»); action формы намеренно исключён (проверяется в группе «формы»).
var linkAttrSet = map[atom.Atom][]string{
	atom.A:      {"href"},
	atom.Link:   {"href"},
	atom.Area:   {"href"},
	atom.Base:   {"href"},
	atom.Img:    {"src", "srcset"},
	atom.Script: {"src"},
	atom.Iframe: {"src"},
	atom.Source: {"src", "srcset"},
	atom.Video:  {"src", "srcset", "poster"},
	atom.Audio:  {"src", "poster"},
	atom.Embed:  {"src"},
	atom.Object: {"data"},
	atom.Input:  {"src"}, // input[type=image]
}

func scanLinks(root *html.Node, fileRel, projectDir string, banned []string, add func(GateBlocker)) {
	seen := map[string]bool{}
	addOnce := func(b GateBlocker) {
		key := b.File + "|" + b.Reason
		if seen[key] {
			return
		}
		seen[key] = true
		add(b)
	}
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode {
				bid := nearestBlockID(c)
				if attrs, ok := linkAttrSet[c.DataAtom]; ok {
					for _, name := range attrs {
						for _, u := range extractURLs(name, attrVal(c, name)) {
							checkLinkValue(u, fileRel, projectDir, banned, bid, addOnce)
						}
					}
				}
				// meta http-equiv=refresh — редирект-носитель донорского URL.
				if c.DataAtom == atom.Meta && strings.EqualFold(attrVal(c, "http-equiv"), "refresh") {
					if u := metaRefreshURL(attrVal(c, "content")); u != "" {
						checkLinkValue(u, fileRel, projectDir, banned, bid, addOnce)
					}
				}
			}
			walk(c)
		}
	}
	walk(root)
}

// extractURLs извлекает URL-кандидаты из значения атрибута: srcset — список
// «url descriptor» через запятую; иначе — всё значение целиком.
func extractURLs(attr, v string) []string {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	if attr == "srcset" {
		var out []string
		for _, part := range strings.Split(v, ",") {
			f := strings.Fields(part)
			if len(f) == 0 {
				continue
			}
			u := strings.ToLower(f[0])
			// srcset: проверяем только внешние URL (донор/соцсети); внутренние
			// кандидаты и data:URI пропускаем — иначе base64-запятые и URL
			// с запятой в пути дают ложноположительные «битые внутренние ссылки».
			if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "//") {
				out = append(out, f[0])
			}
		}
		return out
	}
	return []string{v}
}

// metaRefreshURL извлекает URL из content мета-редиректа: разбор по спецификации
// (ключ «url» до первого «=», произвольный регистр и пробелы, кавычки вокруг
// значения) — не литеральный поиск «url=» (ловил бы «curl=» и пропускал «URL =»).
func metaRefreshURL(content string) string {
	for _, part := range strings.Split(content, ";") {
		k, val, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "url") {
			return strings.Trim(strings.TrimSpace(val), `"'`)
		}
	}
	return ""
}

// baseDirWithinWorking — каталог HTML-файла относительно корня working/
// (slash-путь, "" для корня): "working/sub/page.html" → "sub".
func baseDirWithinWorking(fileRel string) string {
	dir := filepath.ToSlash(filepath.Dir(fileRel))
	if dir == storage.DirWorking {
		return ""
	}
	return strings.TrimPrefix(dir, storage.DirWorking+"/")
}

// resolveWithinWorking разрешает slash-путь p относительно базы base (тоже
// slash, относительно working/) с клампингом «..» у корня working/ — как
// браузер, который не поднимается выше корня сайта. Возвращает путь
// относительно working/ ("" = корень).
func resolveWithinWorking(base, p string) string {
	var segs []string
	if base != "" {
		segs = strings.Split(base, "/")
	}
	for _, s := range strings.Split(p, "/") {
		switch s {
		case "", ".":
			continue
		case "..":
			if len(segs) > 0 {
				segs = segs[:len(segs)-1]
			}
			// кламп у корня: выше working/ не поднимаемся
		default:
			segs = append(segs, s)
		}
	}
	return strings.Join(segs, "/")
}

// checkLinkValue классифицирует значение href/src: внешний http/https (или
// протокольно-относительный) — проверка хоста по banning-списку; иной схем
// (mailto:, tel:, javascript:, data:) — вне зоны гейта; относительный путь —
// проверка существования файла в working/ (query/якоря отбрасываются,
// путь разрешается от каталога HTML-файла).
func checkLinkValue(raw, fileRel, projectDir string, banned []string, blockID string, add func(GateBlocker)) {
	v := strings.TrimSpace(raw)
	low := strings.ToLower(v)
	if strings.HasPrefix(low, "#") || strings.HasPrefix(low, "javascript:") {
		return
	}
	if strings.HasPrefix(low, "//") {
		// Браузер вырезает ASCII tab/CR/LF из URL и (special-authority-ignore-slashes)
		// съедает все ведущие слэши, трактует backslash как slash: вырезаем
		// управляющие символы и нормализуем в "//host/..." перед разбором, иначе
		// "//\tvk.com", ///vk.com, //\vk.com и //user@vk.com обходят бан.
		cleaned := strings.Map(func(r rune) rune {
			if r == '\t' || r == '\r' || r == '\n' {
				return -1
			}
			return r
		}, v)
		normalized := "//" + strings.TrimLeft(strings.ReplaceAll(cleaned, `\`, "/"), "/")
		u, err := url.Parse(normalized)
		// Fail-closed (ревью qwen4-max, 26a): неразбираемый протокольно-относительный
		// URL или пустой хост = бан непроверяем — блокер, а не молчаливый пропуск.
		if err != nil || u.Hostname() == "" {
			add(GateBlocker{Category: CatLinks, File: fileRel, BlockID: blockID,
				Reason: "неразбираемый протокольно-относительный URL: " + v, Fragment: v})
			return
		}
		if hostBanned(u.Hostname(), banned) {
			add(GateBlocker{Category: CatLinks, File: fileRel, BlockID: blockID,
				Reason: "внешняя ссылка на домен/соцсеть донора: " + v, Fragment: v})
		}
		return
	}
	if strings.Contains(v, ":") {
		u, err := url.Parse(v)
		if err == nil && u.Scheme != "" {
			// Реальная схема: http/https — проверка хоста; прочие (mailto:,
			// tel:, javascript:, data:) — вне зоны гейта.
			if u.Scheme == "http" || u.Scheme == "https" {
				if hostBanned(u.Hostname(), banned) {
					add(GateBlocker{Category: CatLinks, File: fileRel, BlockID: blockID,
						Reason: "внешняя ссылка на домен/соцсеть донора: " + v, Fragment: v})
				}
			}
			return
		}
		// err != nil или пустая схема — путь вида "docs/a:b.html": продолжаем
		// внутреннюю проверку (не теряем битые ссылки с двоеточием).
	}
	// Внутренняя относительная/корневая ссылка.
	p := v
	if i := strings.IndexAny(p, "#?"); i >= 0 {
		p = p[:i]
	}
	if decoded, err := url.PathUnescape(p); err == nil {
		p = decoded
	}
	if p == "" {
		return
	}
	// Резолв в slash-пути относительно working/ с клампингом «..» у корня
	// (браузер не поднимается выше корня сайта = working/).
	base := baseDirWithinWorking(fileRel)
	var relSlash string
	if strings.HasPrefix(p, "/") {
		relSlash = resolveWithinWorking("", p)
	} else {
		relSlash = resolveWithinWorking(base, p)
	}
	rel := filepath.Join(storage.DirWorking, filepath.FromSlash(relSlash))
	candidate := filepath.Join(projectDir, rel)
	// shortcut: os.Stat следует симлинкам; симлинк из working/ наружу не
	// детектируется — апгрейд на EvalSymlinks, если в working/ появятся симлинки.
	st, err := os.Stat(candidate)
	switch {
	case err != nil:
		// Файл не найден — битая ссылка.
		add(GateBlocker{Category: CatLinks, File: fileRel, BlockID: blockID,
			Reason: "битая внутренняя ссылка (файл не найден в working/): " + v, Fragment: v})
	case st.IsDir():
		// Ссылка на каталог — требуем index.html или index.htm внутри.
		if _, err2 := os.Stat(filepath.Join(candidate, "index.html")); err2 != nil {
			if _, err3 := os.Stat(filepath.Join(candidate, "index.htm")); err3 != nil {
				add(GateBlocker{Category: CatLinks, File: fileRel, BlockID: blockID,
					Reason: "битая внутренняя ссылка (в каталоге нет index.html/index.htm): " + v, Fragment: v})
			}
		}
	default:
		// Обычный файл существует — ссылка валидна.
	}
}

// --- группа форм --------------------------------------------------------------------

func scanForms(root *html.Node, fileRel string, add func(GateBlocker)) {
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && c.DataAtom == atom.Form {
				checkForm(c, fileRel, add)
			}
			walk(c)
		}
	}
	walk(root)
}

// formFragment — идентифицирующие атрибуты <form> как фрагмент блокера (32b):
// раньше у forms-блокеров fragment был пуст.
func formFragment(form *html.Node) string {
	var parts []string
	for _, name := range []string{"id", "class", "data-form", "action", "method"} {
		if v := strings.TrimSpace(attrVal(form, name)); v != "" {
			parts = append(parts, name+"="+v)
		}
	}
	frag := strings.Join(parts, " ")
	if r := []rune(frag); len(r) > fragmentRunes {
		return string(r[:fragmentRunes]) + "…"
	}
	return frag
}

func checkForm(form *html.Node, fileRel string, addOrig func(GateBlocker)) {
	bid := nearestBlockID(form)
	// 32b: все формы-блокеры получают идентифицирующий фрагмент <form>.
	frag := formFragment(form)
	add := func(b GateBlocker) {
		if b.Fragment == "" {
			b.Fragment = frag
		}
		addOrig(b)
	}
	// shortcut: контролы, ассоциированные через form="id" снаружи <form>, не
	// учитываются; патчер (internal/patcher/forms.go) вставляет все контролы
	// внутрь формы, поэтому association-обход вне модели угроз этого пайплайна.
	if attrVal(form, "action") != formAction {
		add(GateBlocker{Category: CatForms, File: fileRel, BlockID: bid,
			Reason: fmt.Sprintf("action формы %q должен быть %s", attrVal(form, "action"), formAction)})
	}
	if !strings.EqualFold(attrVal(form, "method"), "post") {
		add(GateBlocker{Category: CatForms, File: fileRel, BlockID: bid,
			Reason: fmt.Sprintf("method формы %q должен быть post", attrVal(form, "method"))})
	}
	// Два отдельных чекбокса согласий без предварительно отметки.
	for _, name := range []string{consentPDName, consentAdsName} {
		inputs := inputsNamed(form, name)
		if len(inputs) == 0 {
			add(GateBlocker{Category: CatForms, File: fileRel, BlockID: bid,
				Reason: "отсутствует чекбокс согласия " + name})
			continue
		}
		for _, in := range inputs {
			if t := strings.ToLower(attrVal(in, "type")); t != "checkbox" {
				add(GateBlocker{Category: CatForms, File: fileRel, BlockID: bid,
					Reason: fmt.Sprintf("%s: type=%q должен быть checkbox", name, t)})
			}
			if hasAttr(in, "checked") {
				add(GateBlocker{Category: CatForms, File: fileRel, BlockID: bid,
					Reason: name + ": чекбокс предварительно отмечен (152-ФЗ: только активная отметка пользователя)"})
			}
			// shortcut: скрытость через style/display не проверяется; disabled
			// физически запрещает активную отметку (152-ФЗ) — блокируем.
			if hasAttr(in, "disabled") {
				add(GateBlocker{Category: CatForms, File: fileRel, BlockID: bid,
					Reason: name + ": чекбокс disabled — пользователь не может дать активную отметку (152-ФЗ)"})
			}
		}
	}
	// Скрытое honeypot-поле с пустым значением (formd отклоняет непустое).
	// shortcut: видимость honeypot не проверяется (видимое поле «website»
	// путает пользователя); апгрейд — проверка aria-hidden/offscreen-style.
	hps := inputsNamed(form, honeypotName)
	if len(hps) == 0 {
		add(GateBlocker{Category: CatForms, File: fileRel, BlockID: bid,
			Reason: "отсутствует honeypot-поле " + honeypotName})
	}
	for _, hp := range hps {
		t := strings.ToLower(attrVal(hp, "type"))
		if t == "" {
			t = "text" // дефолтный type у input — text
		}
		if t != "text" && t != "hidden" {
			add(GateBlocker{Category: CatForms, File: fileRel, BlockID: bid,
				Reason: fmt.Sprintf("honeypot %s: type=%q должен быть text/hidden", honeypotName, t)})
		}
		if attrVal(hp, "value") != "" {
			add(GateBlocker{Category: CatForms, File: fileRel, BlockID: bid,
				Reason: "honeypot-поле " + honeypotName + " имеет непустое value (заявка будет отклонена как бот)"})
		}
	}
	// Обход контракта через formaction/formmethod submit-контролов: кнопка
	// может отправить данные мимо formd при верном action самой формы.
	var walkSubmit func(n *html.Node)
	walkSubmit = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && isSubmitControl(c) {
				// Присутствующий пустой formaction="" / formmethod="" тоже обход:
				// пустой formaction = отправка на URL документа, formmethod="" = GET.
				if hasAttr(c, "formaction") && attrVal(c, "formaction") != formAction {
					add(GateBlocker{Category: CatForms, File: fileRel, BlockID: bid,
						Reason: fmt.Sprintf("formaction submit-контрола %q обходит %s", attrVal(c, "formaction"), formAction)})
				}
				if hasAttr(c, "formmethod") && !strings.EqualFold(attrVal(c, "formmethod"), "post") {
					add(GateBlocker{Category: CatForms, File: fileRel, BlockID: bid,
						Reason: fmt.Sprintf("formmethod submit-контрола %q должен быть post", attrVal(c, "formmethod"))})
				}
			}
			walkSubmit(c)
		}
	}
	walkSubmit(form)
}

// isSubmitControl — button (по умолчанию submit) либо input[type=submit|image].
func isSubmitControl(n *html.Node) bool {
	t := strings.ToLower(attrVal(n, "type"))
	switch n.DataAtom {
	case atom.Button:
		return t == "submit" || t == ""
	case atom.Input:
		return t == "submit" || t == "image"
	}
	return false
}

// inputsNamed собирает все input с данным name в поддереве формы.
func inputsNamed(root *html.Node, name string) []*html.Node {
	var found []*html.Node
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && c.DataAtom == atom.Input && attrVal(c, "name") == name {
				found = append(found, c)
			}
			walk(c)
		}
	}
	walk(root)
	return found
}

// --- Brand Scan ---------------------------------------------------------------------

// scanBrand ищет остатки токенов бренда/домена в тексте и атрибутах HTML:
// привязка к ближайшему блоку data-sf-block / sf-blk-XXX (пост-order: самый
// глубокий размеченный узел claim'ит токен первым); совпадения вне размеченных
// блоков покрываются резервным блокером с пустым BlockID (ложноотрицательных
// пропусков блокировки не допускается).
//
// P1-4: матчинг по границам слова — токен не совпадает внутри цепочки
// буквенно-цифровых символов (hex-цвет «#ff1234», хэш, часть более длинного
// дефисного хоста «my-donor-school.ru»); размеченный блок claim'ится не
// только из текста, но и из инлайновых атрибутов своего поддерева (class /
// data-sf-block — идентификаторы блока, а не бренд — из скана исключены).
//
// shortcut: граница слова отбрасывает словоформы бренда («ромашке» не
// сматчится с «ромашка»), и claim один раз на токен (второй размеченный
// блок с тем же токеном адресзуется только резервным блокером, блокировка
// сохраняется); апгрейд — стем-матчинг с морфологическим словарём и claim
// по каждому блоку.
func scanBrand(root *html.Node, fileRel string, tokens []string, add func(GateBlocker)) {
	if len(tokens) == 0 {
		return
	}
	// Нижний регистр текстов поддеревьев (однократный обход, пост-order).
	texts := map[*html.Node]string{}
	var compute func(n *html.Node) string
	compute = func(n *html.Node) string {
		var b strings.Builder
		if n.Type == html.TextNode || n.Type == html.CommentNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			b.WriteString(compute(c))
		}
		s := strings.ToLower(b.String())
		texts[n] = s
		return s
	}
	compute(root)
	docText := texts[root]

	// P1-4: символом слова считается буква (любого алфавита, включая
	// кириллицу), цифра, «_» или «-»; совпадение внутри цепочки символов
	// слова (hex-цвет, хэш, часть более длинного хоста) не считается.
	isWordRune := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
	}
	countTok := func(s, tok string) int {
		if tok == "" {
			return 0
		}
		n, rest := 0, s
		for {
			i := strings.Index(rest, tok)
			if i < 0 {
				return n
			}
			prevOK := i == 0
			if !prevOK {
				r, _ := utf8.DecodeLastRuneInString(rest[:i])
				prevOK = !isWordRune(r)
			}
			nextOK := i+len(tok) >= len(rest)
			if !nextOK {
				r, _ := utf8.DecodeRuneInString(rest[i+len(tok):])
				nextOK = !isWordRune(r)
			}
			if prevOK && nextOK {
				n++
				rest = rest[i+len(tok):]
			} else {
				rest = rest[i+1:]
			}
		}
	}
	// Атрибуты-идентификаторы блока — не бренд: исключены из скана атрибутов
	// (иначе токен вида «001» сматчился бы с классом sf-blk-001 каждого блока).
	isBlockAttr := func(key string) bool { return key == "class" || key == "data-sf-block" }

	// Суммарное число вхождений: текст (по текстовым узлам — склейка
	// поддеревьев склеивает соседние узлы и искажает границы) + значения
	// инлайновых атрибутов. firstAttr — первое значение атрибута с токеном
	// (фрагмент резервного блокера, когда токен встретился только в атрибутах).
	total := make(map[string]int, len(tokens))
	firstAttr := make(map[string]string, len(tokens))
	var walkAttrs func(n *html.Node)
	walkAttrs = func(n *html.Node) {
		if n.Type == html.ElementNode {
			for _, a := range n.Attr {
				if isBlockAttr(a.Key) {
					continue
				}
				av := strings.ToLower(a.Val)
				if av == "" {
					continue
				}
				for _, tok := range tokens {
					if k := countTok(av, tok); k > 0 {
						total[tok] += k
						if _, ok := firstAttr[tok]; !ok {
							firstAttr[tok] = av
						}
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walkAttrs(c)
		}
	}
	walkAttrs(root)
	for n, s := range texts {
		if n.Type != html.TextNode && n.Type != html.CommentNode {
			continue
		}
		for _, tok := range tokens {
			total[tok] += countTok(s, tok)
		}
	}

	// Claim размеченных узлов (пост-order: глубокий блок — ближайший). P1-4:
	// блок claim'ится не только из текста, но и из инлайновых атрибутов
	// своего поддерева (alt/title/style/…; идентификаторы блока class /
	// data-sf-block исключены).
	attrText := func(n *html.Node) string {
		var b strings.Builder
		var walkN func(m *html.Node)
		walkN = func(m *html.Node) {
			if m.Type == html.ElementNode {
				for _, a := range m.Attr {
					if isBlockAttr(a.Key) {
						continue
					}
					if v := strings.ToLower(a.Val); v != "" {
						b.WriteString(v)
						b.WriteByte(' ')
					}
				}
			}
			for c := m.FirstChild; c != nil; c = c.NextSibling {
				walkN(c)
			}
		}
		walkN(n)
		return b.String()
	}
	claimed := make(map[string]int, len(tokens))
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		if n.Type != html.ElementNode {
			return
		}
		id := blockIDOf(n)
		if id == "" {
			return
		}
		st := texts[n]
		at := attrText(n)
		for _, tok := range tokens {
			ct := countTok(st, tok)
			ca := countTok(at, tok)
			if ct+ca == 0 {
				continue
			}
			if claimed[tok] != 0 {
				continue
			}
			claimed[tok] = ct + ca
			frag := ""
			if ct > 0 {
				frag = fragmentAround(st, tok)
			}
			if frag == "" {
				frag = fragmentAround(at, tok)
			}
			add(GateBlocker{Category: CatBrand, File: fileRel, BlockID: id,
				Reason:   "остаток бренда/домена донора: " + tok,
				Fragment: frag})
		}
	}
	walk(root)

	// Резерв: вхождения вне claim'нутого блока (в т.ч. только в атрибутах);
	// фрагмент — из текста, иначе из первого атрибута с токеном.
	for _, tok := range tokens {
		if rest := total[tok] - claimed[tok]; rest > 0 {
			frag := fragmentAround(docText, tok)
			if frag == "" {
				frag = fragmentAround(firstAttr[tok], tok)
			}
			add(GateBlocker{Category: CatBrand, File: fileRel,
				Reason:   fmt.Sprintf("остаток бренда/домена донора: %s (дополнительные вхождения: %d)", tok, rest),
				Fragment: frag})
		}
	}
}

// blockIDOf возвращает идентификатор блока узла: атрибут data-sf-block либо
// класс sf-blk-XXX (формат паритет с internal/server/preview_inject.go).
func blockIDOf(n *html.Node) string {
	if v := strings.TrimSpace(attrVal(n, "data-sf-block")); v != "" && blockIDRe.MatchString(v) {
		return v
	}
	for _, tok := range strings.Fields(attrVal(n, "class")) {
		if blockIDRe.MatchString(tok) {
			return tok
		}
	}
	return ""
}

// nearestBlockID ищет ближайший размеченный блок по цепочке предков (включая сам узел).
func nearestBlockID(n *html.Node) string {
	for ; n != nil; n = n.Parent {
		if n.Type == html.ElementNode {
			if id := blockIDOf(n); id != "" {
				return id
			}
		}
	}
	return ""
}

// hostInTextIsolated — presence host в тексте как отдельного хоста: границы
// [a-z0-9-] слева (кроме точки = поддомен) и [a-z0-9.-] справа запрещены,
// иначе частичные совпадения вида devvk.com / vk.com.br давали бы ложные
// блоферы (ревью qwen4-max, 26a).
func hostInTextIsolated(low, host string) bool {
	isHostChar := func(c byte) bool {
		return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-'
	}
	start := 0
	for {
		i := strings.Index(low[start:], host)
		if i < 0 {
			return false
		}
		i += start
		prevOK := i == 0
		if !prevOK {
			prevOK = low[i-1] == '.' || !isHostChar(low[i-1])
		}
		nextOK := i+len(host) >= len(low)
		if !nextOK {
			c := low[i+len(host)]
			nextOK = !(isHostChar(c) || c == '.')
		}
		if prevOK && nextOK {
			return true
		}
		start = i + 1
	}
}

// fragmentAround вырезает фрагмент ±fragmentContext рун вокруг первого
// вхождения tok, сворачивая пробелы и обрезая до fragmentRunes.
func fragmentAround(loweredText, tok string) string {
	byteIdx := strings.Index(loweredText, tok)
	if byteIdx < 0 {
		return ""
	}
	runes := []rune(loweredText)
	// strings.Index возвращает БАЙТОВЫЙ индекс; перед срезом рунов переводим
	// его в руновый (иначе на кириллице start/end смещены и срез паникует).
	idx := utf8.RuneCountInString(loweredText[:byteIdx])
	tokRunes := utf8.RuneCountInString(tok)
	start := idx - fragmentContext
	if start < 0 {
		start = 0
	}
	end := idx + tokRunes + fragmentContext
	if end > len(runes) {
		end = len(runes)
	}
	if start > end {
		start = end
	}
	return truncateRunes(strings.Join(strings.Fields(string(runes[start:end])), " "), fragmentRunes)
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// --- низкоуровневые хелперы (паритет internal/patcher) ------------------------------

func attrVal(n *html.Node, key string) string {
	for i := range n.Attr {
		if n.Attr[i].Key == key {
			return n.Attr[i].Val
		}
	}
	return ""
}

func hasAttr(n *html.Node, key string) bool {
	for i := range n.Attr {
		if n.Attr[i].Key == key {
			return true
		}
	}
	return false
}
