package deploy

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Zero-Mock тесты Deploy Gate (Шаг 26): проекты собираются вручную в
// t.TempDir() (project.json, assets.json, facts.json, HTML working/),
// без storage.Manager и без моков.

const cleanProjectJSON = `{"id":"test","name":"Ромашка","source_url":"https://donor-school.ru/index.html","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-02T00:00:00Z","rev":1}`

const cleanAssetsJSON = `{"assets":[{"path":"working/img/logo.png","origin":"user_uploaded"},{"path":"working/css/site.css","origin":"safe_placeholder"}]}`

const cleanFactsJSON = `{"facts":[{"id":"sf-fact-001","block_id":"sf-blk-002","kind":"phone","text":"+7 900 123-45-67","verified":true},{"id":"sf-fact-002","block_id":"","kind":"license","text":"Л003-12345/01021992","verified":true}]}`

const cleanIndexHTML = `<!DOCTYPE html>
<html lang="ru"><head><meta charset="utf-8"><title>Набор в 1 класс</title></head>
<body>
<main>
<section class="sf-blk-001"><h1>Открыт набор</h1></section>
<nav><a href="about.html">О школе</a> | <a href="/contacts.html?from=menu#top">Контакты</a> | <a href="docs/plan.pdf">План занятий</a></nav>
<img src="img/logo.png" alt="эмблема">
<form action="/api/forms/submit" method="post">
<input type="text" name="name" value="">
<input type="text" name="website" value="" tabindex="-1" aria-hidden="true" autocomplete="off" style="position:absolute;left:-9999px;top:-9999px;width:1px;height:1px">
<label class="sf-consent"><input type="checkbox" name="consent_pd" value="true" required aria-required="true"> Согласие на обработку ПДн</label>
<label class="sf-consent"><input type="checkbox" name="consent_ads" value="true"> Согласие на рассылку</label>
<button type="submit">Отправить</button>
</form>
</main>
</body></html>`

const cleanAboutHTML = `<!DOCTYPE html><html lang="ru"><head><meta charset="utf-8"><title>О школе</title></head><body><a href="index.html">назад</a></body></html>`

const cleanContactsHTML = `<!DOCTYPE html><html lang="ru"><head><meta charset="utf-8"><title>Контакты</title></head><body><a href="index.html">назад</a></body></html>`

// cleanFiles — набор файлов полностью очищенного проекта (все 5 групп чисты).
func cleanFiles() map[string]string {
	return map[string]string{
		"project.json":          cleanProjectJSON,
		"assets.json":           cleanAssetsJSON,
		"facts.json":            cleanFactsJSON,
		"working/index.html":    cleanIndexHTML,
		"working/about.html":    cleanAboutHTML,
		"working/contacts.html": cleanContactsHTML,
		"working/docs/plan.pdf": "%PDF-1.4 dummy",
		"working/img/logo.png":  "\x89PNG\r\n\x1a\n dummy",
		"working/css/site.css":  "body{margin:0}",
	}
}

func writeProject(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

func blockersOf(rep GateReport, cat string) []GateBlocker {
	var out []GateBlocker
	for _, b := range rep.Blockers {
		if b.Category == cat {
			out = append(out, b)
		}
	}
	return out
}

// Успешное прохождение: очищенный проект не блокируется, блокеров нет.
func TestDeployGate_CleanProjectPasses(t *testing.T) {
	dir := writeProject(t, cleanFiles())
	rep, err := RunDeployGate(dir, GateOptions{})
	if err != nil {
		t.Fatalf("неожиданная ошибка: %v", err)
	}
	if rep.Blocked {
		t.Fatalf("очищенный проект заблокирован: %+v", rep.Blockers)
	}
	if len(rep.Blockers) != 0 {
		t.Fatalf("ожидали 0 блокеров, получили %d: %+v", len(rep.Blockers), rep.Blockers)
	}
	for cat, n := range rep.Counts {
		if n != 0 {
			t.Errorf("счётчик %s = %d, ожидали 0", cat, n)
		}
	}
	if rep.Pages != 3 {
		t.Errorf("Pages = %d, ожидали 3 (index/about/contacts)", rep.Pages)
	}
}

// (a) assets.json: любой donor_unverified блокирует деплой.
func TestDeployGate_BlocksDonorUnverifiedAsset(t *testing.T) {
	files := cleanFiles()
	files["assets.json"] = `{"assets":[{"path":"working/img/logo.png","origin":"user_uploaded"},{"path":"working/img/hero.jpg","origin":"donor_unverified","url":"https://donor-school.ru/img/hero.jpg"}]}`
	rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	if !rep.Blocked || rep.Counts[CatAssets] != 1 {
		t.Fatalf("ожидали блокировку по assets, получено: %+v", rep)
	}
	b := blockersOf(rep, CatAssets)[0]
	if b.File != "assets.json" || !strings.Contains(b.Fragment, "hero.jpg") {
		t.Errorf("некорректный блокер: %+v", b)
	}
}

// (b) facts.json: неподтверждённый чужой факт (ИНН) блокирует деплой.
func TestDeployGate_BlocksUnverifiedFact(t *testing.T) {
	files := cleanFiles()
	files["facts.json"] = `{"facts":[{"id":"sf-fact-001","block_id":"sf-blk-003","kind":"inn","text":"ИНН 7701234567","verified":false},{"id":"sf-fact-002","kind":"license","text":"Л003-12345/01021992","verified":true}]}`
	rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	if !rep.Blocked || rep.Counts[CatFacts] != 1 {
		t.Fatalf("ожидали блокировку по facts, получено: %+v", rep)
	}
	b := blockersOf(rep, CatFacts)[0]
	if b.BlockID != "sf-blk-003" || !strings.Contains(b.Reason, "inn") {
		t.Errorf("некорректный блокер: %+v", b)
	}
}

// (c) ссылки: внешние на домен/соцсеть донора и битые внутренние блокируют;
// query/якоря и относительные пути от каталога файла не дают ложных срабатываний.
func TestDeployGate_BlocksDonorAndBrokenLinks(t *testing.T) {
	files := cleanFiles()
	leaky := strings.Replace(cleanIndexHTML, "</main>",
		`<a href="https://vk.com/romashka">ВК</a>
		 <a href="https://donor-school.ru/lk">ЛК донора</a>
		 <a href="missing.html">битая</a>
		 <a href="../../etc/passwd">traversal</a></main>`, 1)
	files["working/index.html"] = leaky
	rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	links := blockersOf(rep, CatLinks)
	if !rep.Blocked || len(links) != 4 {
		t.Fatalf("ожидали 4 link-блокера, получено %d: %+v", len(links), rep.Blockers)
	}
	var reasons []string
	for _, b := range links {
		reasons = append(reasons, b.Reason)
	}
	joined := strings.Join(reasons, "\n")
	// traversal «../../etc/passwd» клампится у корня working/ → «битая ссылка».
	for _, want := range []string{"vk.com", "donor-school.ru", "missing.html", "etc/passwd"} {
		if !strings.Contains(joined, want) {
			t.Errorf("в причинах нет %q: %v", want, reasons)
		}
	}
	// Ложных срабатываний на чистых страницах нет (about/contacts без блокеров).
	for _, b := range rep.Blockers {
		if b.File != "working/index.html" {
			t.Errorf("неожиданный блокер на %s: %+v", b.File, b)
		}
	}
}

// (d) формы: любое отступление от контракта formd блокирует деплой.
func TestDeployGate_BlocksFormViolations(t *testing.T) {
	consentPDLabel := `<label class="sf-consent"><input type="checkbox" name="consent_pd" value="true" required aria-required="true"> Согласие на обработку ПДн</label>`
	honeypotInput := `<input type="text" name="website" value="" tabindex="-1" aria-hidden="true" autocomplete="off" style="position:absolute;left:-9999px;top:-9999px;width:1px;height:1px">`
	cases := []struct {
		name   string
		mutate func(string) string
		want   string // подстрока ожидаемой причины
	}{
		{"чужой action", func(s string) string {
			return strings.Replace(s, `action="/api/forms/submit"`, `action="/api/old-send"`, 1)
		}, "/api/forms/submit"},
		{"голая форма без action", func(s string) string {
			return strings.Replace(s, ` action="/api/forms/submit"`, "", 1)
		}, `action формы ""`},
		{"method get", func(s string) string {
			return strings.Replace(s, `method="post"`, `method="get"`, 1)
		}, "post"},
		{"нет consent_pd", func(s string) string {
			return strings.Replace(s, consentPDLabel, "", 1)
		}, "consent_pd"},
		{"consent_pd отмечен", func(s string) string {
			return strings.Replace(s, `name="consent_pd" value="true" required`, `name="consent_pd" value="true" required checked`, 1)
		}, "предварительно отмечен"},
		{"нет honeypot", func(s string) string {
			return strings.Replace(s, honeypotInput, "", 1)
		}, "website"},
		{"honeypot непустой", func(s string) string {
			return strings.Replace(s, `name="website" value=""`, `name="website" value="spambot"`, 1)
		}, "непустое value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := cleanFiles()
			files["working/index.html"] = tc.mutate(cleanIndexHTML)
			rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
			if err != nil {
				t.Fatalf("ошибка: %v", err)
			}
			if !rep.Blocked || rep.Counts[CatForms] == 0 {
				t.Fatalf("ожидали блокировку по forms, получено: %+v", rep)
			}
			var joined string
			for _, b := range blockersOf(rep, CatForms) {
				joined += b.Reason + "\n"
				// 32b: у forms-блокеров непустой идентифицирующий фрагмент.
				if b.Fragment == "" {
					t.Errorf("forms-блокер без фрагмента: %+v", b)
				}
			}
			if !strings.Contains(joined, tc.want) {
				t.Errorf("в причинах форм нет %q: %s", tc.want, joined)
			}
		})
	}
}

// (e) Brand Scan: остатки названия бренда и домена донора блокируют деплой;
// привязка к ближайшему data-sf-block / sf-blk-XXX.
func TestDeployGate_BlocksBrandResidue(t *testing.T) {
	files := cleanFiles()
	files["working/leak.html"] = `<!DOCTYPE html><html lang="ru"><head><meta charset="utf-8"><title> leak</title></head><body>
<div class="sf-blk-005">Школа «Ромашка» рада гостям</div>
<section data-sf-block="sf-blk-007"><p>Пишите на donor-school.ru</p></section>
<p>ООО Ромашка</p>
</body></html>`
	rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	if !rep.Blocked || rep.Counts[CatBrand] < 3 {
		t.Fatalf("ожидали ≥3 brand-блокера, получено: %+v", rep.Blockers)
	}
	byBlock := map[string]GateBlocker{}
	var fallback *GateBlocker
	for _, b := range blockersOf(rep, CatBrand) {
		if b.File != "working/leak.html" {
			t.Errorf("блокер не на leak.html: %+v", b)
		}
		if b.BlockID == "" {
			fb := b
			fallback = &fb
		} else {
			byBlock[b.BlockID] = b
		}
	}
	if b, ok := byBlock["sf-blk-005"]; !ok || !strings.Contains(b.Fragment, "ромашка") {
		t.Errorf("нет блокера с BlockID sf-blk-005 (бренд в тексте): %+v", byBlock)
	}
	if b, ok := byBlock["sf-blk-007"]; !ok || !strings.Contains(b.Fragment, "donor-school.ru") {
		t.Errorf("нет блокера с BlockID sf-blk-007 (домен в data-sf-block): %+v", byBlock)
	}
	if fallback == nil || !strings.Contains(fallback.Reason, "дополнительные вхождения") {
		t.Errorf("нет резервного блокера для вхождения вне размеченных блоков: %+v", rep.Blockers)
	}
}

// TestDeployGate_BrandServiceNameNotTokenized — регрессия 32b (прогон 32a):
// служебное имя проекта («Шаг 32a: …») не должно порождать бренд-токен «шаг»
// и ложные блокеры; домен донора при этом по-прежнему детектируется.
func TestDeployGate_BrandServiceNameNotTokenized(t *testing.T) {
	files := cleanFiles()
	files["project.json"] = `{"id":"test","name":"Шаг 32a: donor-school.ru","source_url":"https://donor-school.ru/index.html","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-02T00:00:00Z","rev":1}`
	files["working/index.html"] = `<!DOCTYPE html><html lang="ru"><head><meta charset="utf-8"><title>Прогон</title></head><body>
<p>Сделай шаг к знаниям, пиши на donor-school.ru</p>
</body></html>`
	rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	for _, b := range blockersOf(rep, CatBrand) {
		if strings.Contains(strings.ToLower(b.Reason), "шаг") {
			t.Errorf("служебное слово «шаг» попало в бренд-токены: %+v", b)
		}
	}
	foundDomain := false
	for _, b := range blockersOf(rep, CatBrand) {
		if strings.Contains(b.Reason, "donor-school.ru") {
			foundDomain = true
		}
	}
	if !foundDomain {
		t.Errorf("остаток домена донора не детектирован: %+v", blockersOf(rep, CatBrand))
	}
}

// Устойчивость: битый JSON/HTML и отсутствие каталогов не вызывают паник.
func TestDeployGate_NoPanicsOnBrokenInput(t *testing.T) {
	t.Run("битый facts.json", func(t *testing.T) {
		files := cleanFiles()
		files["facts.json"] = `{"facts": [сломан`
		rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
		if err == nil {
			t.Fatalf("ожидали ошибку на битом JSON, отчёт: %+v", rep)
		}
	})
	t.Run("нет project.json", func(t *testing.T) {
		files := cleanFiles()
		delete(files, "project.json")
		if _, err := RunDeployGate(writeProject(t, files), GateOptions{}); err == nil {
			t.Fatal("ожидали ошибку при отсутствии project.json")
		}
	})
	t.Run("битый HTML", func(t *testing.T) {
		files := cleanFiles()
		files["working/broken.html"] = `<div><p><form><input name="заголовок`
		rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
		if err != nil {
			t.Fatalf("парсер HTML не должен ронять гейт: %v", err)
		}
		_ = rep
	})
	t.Run("нет working/", func(t *testing.T) {
		files := map[string]string{
			"project.json": cleanProjectJSON,
			"assets.json":  cleanAssetsJSON,
			"facts.json":   cleanFactsJSON,
		}
		rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
		if err != nil {
			t.Fatalf("отсутствие working/ не ошибка: %v", err)
		}
		if rep.Blocked || rep.Pages != 0 {
			t.Fatalf("неожиданный отчёт: %+v", rep)
		}
	})
}

// Регрессия критического бага ревью: fragmentAround смешивал байтовый индекс
// strings.Index с руновым — на кириллице >fragmentContext рун до токена срез
// паниковал. Проверяем: паники нет, фрагмент содержит токен.
func TestDeployGate_FragmentAroundNoPanic(t *testing.T) {
	tok := "ромашка"
	text := strings.ToLower(strings.Repeat("а", 100) + tok + strings.Repeat("б", 100))
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("паника fragmentAround на кириллице: %v", r)
		}
	}()
	frag := fragmentAround(text, tok)
	if !strings.Contains(frag, tok) {
		t.Fatalf("фрагмент не содержит токен: %q", frag)
	}
}

// www-апекс: source_url www.donor.ru не должен оставлять апекс и поддомены
// незаблокированными.
func TestDeployGate_WwwApexBanned(t *testing.T) {
	files := cleanFiles()
	files["project.json"] = strings.Replace(cleanProjectJSON, "https://donor-school.ru/index.html", "https://www.donor-apex.ru/index.html", 1)
	files["working/index.html"] = strings.Replace(cleanIndexHTML, "</main>", `<a href="https://donor-apex.ru/x">апекс</a></main>`, 1)
	rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	if !rep.Blocked || rep.Counts[CatLinks] == 0 {
		t.Fatalf("ожидали блокировку апекса www-донора: %+v", rep.Blockers)
	}
}

// Обход контракта формы через formaction submit-кнопки.
func TestDeployGate_FormactionBypass(t *testing.T) {
	files := cleanFiles()
	files["working/index.html"] = strings.Replace(cleanIndexHTML,
		`<button type="submit">Отправить</button>`,
		`<button type="submit" formaction="https://donor-school.ru/old">Отправить</button>`, 1)
	rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	if !rep.Blocked || rep.Counts[CatForms] == 0 {
		t.Fatalf("ожидали блокировку formaction-обхода: %+v", rep.Blockers)
	}
}

// disabled-согласие: пользователь не может дать активную отметку (152-ФЗ).
func TestDeployGate_DisabledConsent(t *testing.T) {
	files := cleanFiles()
	files["working/index.html"] = strings.Replace(cleanIndexHTML,
		`name="consent_pd" value="true" required`,
		`name="consent_pd" value="true" required disabled`, 1)
	rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	if !rep.Blocked || rep.Counts[CatForms] == 0 {
		t.Fatalf("ожидали блокировку disabled-согласия: %+v", rep.Blockers)
	}
}

// meta http-equiv=refresh на домен донора — носитель ссылки.
func TestDeployGate_MetaRefreshDonor(t *testing.T) {
	files := cleanFiles()
	files["working/index.html"] = strings.Replace(cleanIndexHTML, "</head>",
		`<meta http-equiv="refresh" content="0;url=https://donor-school.ru/new"></head>`, 1)
	rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	if !rep.Blocked || rep.Counts[CatLinks] == 0 {
		t.Fatalf("ожидали блокировку meta-refresh на донора: %+v", rep.Blockers)
	}
}

// Ссылка из подкаталога, выходящая за working/ (на project.json), должна
// блокироваться, а не проходить по существованию файла вне working/.
func TestDeployGate_LinkEscapesWorking(t *testing.T) {
	files := cleanFiles()
	files["working/sub/page.html"] = `<!DOCTYPE html><html><body><a href="../../project.json">метаданные</a></body></html>`
	rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	if !rep.Blocked || rep.Counts[CatLinks] == 0 {
		t.Fatalf("ожидали блокировку выхода за working/: %+v", rep.Blockers)
	}
}

// srcset с донорским URL — носитель ссылки.
func TestDeployGate_SrcsetDonor(t *testing.T) {
	files := cleanFiles()
	files["working/index.html"] = strings.Replace(cleanIndexHTML,
		`<img src="img/logo.png" alt="эмблема">`,
		`<img src="img/logo.png" alt="эмблема" srcset="img/logo.png 1x, https://donor-school.ru/wide.jpg 2x">`, 1)
	rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	if !rep.Blocked || rep.Counts[CatLinks] == 0 {
		t.Fatalf("ожидали блокировку srcset на донора: %+v", rep.Blockers)
	}
}

// Ревью qwen4-max (26a): «//\tvk.com» не должен обходить бан — браузер
// вырезает управляющие символы из URL перед разбором.
func TestDeployGate_ControlCharsInProtocolRelativeLink(t *testing.T) {
	files := cleanFiles()
	leaky := strings.Replace(cleanIndexHTML, "</main>",
		"<a href=\"//\tvk.com/romashka\">ВК</a></main>", 1)
	files["working/index.html"] = leaky
	rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	links := blockersOf(rep, CatLinks)
	if len(links) != 1 || !strings.Contains(links[0].Reason, "vk.com") {
		t.Fatalf("ожидали 1 vk.com-блокер, получено %d: %+v", len(links), rep.Blockers)
	}
}

// Ревью qwen4-max (26a): banned-хост в CSS url()/JS-литералах ловится
// текстовым сканом; частичные совпадения (devvk.com) — не блокер.
func TestDeployGate_BannedHostInCssJs(t *testing.T) {
	files := cleanFiles()
	files["working/css/leak.css"] = "body{background:url(https://vk.com/bg.png)}\n"
	files["working/app.js"] = "// devvk.com — не совпадение\nvar u='https://ok.ru/x';\n"
	rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
	if err != nil {
		t.Fatalf("ошибка: %v", err)
	}
	links := blockersOf(rep, CatLinks)
	if len(links) != 2 {
		t.Fatalf("ожидали 2 CSS/JS-блокера (vk.com, ok.ru), получено %d: %+v", len(links), rep.Blockers)
	}
	for _, b := range links {
		if strings.Contains(b.Reason, "devvk") {
			t.Errorf("ложное срабатывание на devvk.com: %+v", b)
		}
	}
}

// Тест агрегации блокеров (P1-1, RC-1): группировка по (category, file,
// reason), потолок sample ID, дедупликация ID и флаг truncated.
func TestAggregateGateBlockers(t *testing.T) {
	groups, truncated := AggregateGateBlockers(nil)
	if len(groups) != 0 || truncated {
		t.Errorf("пустой список: %+v, truncated=%v", groups, truncated)
	}
	blockers := []GateBlocker{
		{Category: CatFacts, File: "facts.json", Reason: "r", BlockID: "sf-blk-001", Fragment: "f1"},
		{Category: CatFacts, File: "facts.json", Reason: "r", BlockID: "sf-blk-002", Fragment: "f2"},
		{Category: CatFacts, File: "facts.json", Reason: "r", BlockID: "sf-blk-001", Fragment: "f3"}, // дубль ID
		{Category: CatLinks, File: "working/index.html", Reason: "r2"},
	}
	groups, truncated = AggregateGateBlockers(blockers)
	if len(groups) != 2 || !truncated {
		t.Fatalf("ожидали 2 группы и truncated=true: %+v %v", groups, truncated)
	}
	g := groups[0]
	if g.Count != 3 || g.SampleFragment != "f1" {
		t.Errorf("группа 1: %+v", g)
	}
	if len(g.SampleBlockIDs) != 2 || g.SampleBlockIDs[0] != "sf-blk-001" || g.SampleBlockIDs[1] != "sf-blk-002" {
		t.Errorf("sample ID (дубликаты отсеиваются): %v", g.SampleBlockIDs)
	}
	// Потолок выборки: 7 уникальных ID → 5 в sample, truncated=true.
	var many []GateBlocker
	for i := 1; i <= 7; i++ {
		many = append(many, GateBlocker{Category: CatFacts, File: "facts.json", Reason: "r",
			BlockID: fmt.Sprintf("sf-blk-%03d", i)})
	}
	groups, truncated = AggregateGateBlockers(many)
	if len(groups) != 1 || !truncated || len(groups[0].SampleBlockIDs) != 5 {
		t.Fatalf("потолок выборки: %+v truncated=%v", groups, truncated)
	}
}

// Регрессия P1-4 (RC-4): матчинг по границам слова — короткий токен не
// сматчится с hex-цветом/хэшем и с частью более длинного дефисного хоста
// (ложных срабатываний нет); размеченный блок claim'ится и из инлайновых
// атрибутов (alt), резервный блокер получает фрагмент из атрибута.
func TestDeployGate_BrandWordBoundaryAndAttrs(t *testing.T) {
	t.Run("hex и длинный хост — без ложных срабатываний", func(t *testing.T) {
		files := cleanFiles()
		files["project.json"] = `{"id":"test","name":"Точка 123","source_url":"https://donor-school.ru/index.html","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-02T00:00:00Z","rev":1}`
		files["working/index.html"] = `<!DOCTYPE html><html lang="ru"><head><meta charset="utf-8"><title>Готово</title></head><body>
<div style="background:#ff1234;color:#a1b2c3">Код 9f12345e</div>
<p>Зеркало my-donor-school.ru.local не трогать</p>
</body></html>`
		rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
		if err != nil {
			t.Fatalf("ошибка: %v", err)
		}
		if rep.Blocked {
			t.Fatalf("ложные блокеры Brand Scan (подстрока внутри hex/дефисного хоста): %+v", rep.Blockers)
		}
	})
	t.Run("claim из alt-атрибута + резерв по тексту", func(t *testing.T) {
		files := cleanFiles()
		files["working/leak.html"] = `<!DOCTYPE html><html lang="ru"><head><meta charset="utf-8"><title> leak</title></head><body>
<section data-sf-block="sf-blk-009"><img src="img/logo.png" alt="Логотип Ромашка"></section>
<p>ООО Ромашка</p>
</body></html>`
		rep, err := RunDeployGate(writeProject(t, files), GateOptions{})
		if err != nil {
			t.Fatalf("ошибка: %v", err)
		}
		var claimed, fallback *GateBlocker
		for _, b := range blockersOf(rep, CatBrand) {
			if b.BlockID == "sf-blk-009" {
				claimed = &b
			}
			if b.BlockID == "" {
				fallback = &b
			}
		}
		if claimed == nil || !strings.Contains(claimed.Fragment, "ромашка") {
			t.Errorf("нет claim'а из alt-атрибута блока sf-blk-009: %+v", blockersOf(rep, CatBrand))
		}
		if fallback == nil || !strings.Contains(fallback.Reason, "дополнительные вхождения") {
			t.Errorf("нет резервного блокера для текстового вхождения: %+v", blockersOf(rep, CatBrand))
		}
	})
}
