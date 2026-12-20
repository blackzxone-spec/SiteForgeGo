package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"siteforge/internal/storage"
)

// auditTestPage — синтетическая страница донора со всеми категориями фактов
// Шага 11 и безопасным контентом (даты с тире, диапазоны возраста, мелкие
// номера, относительные ссылки, форма без action), на котором ложных
// срабатываний не ожидается.
const auditTestPage = `<!doctype html>
<html lang="ru"><head><meta charset="utf-8"><title>Аудит фактов</title></head>
<body>
<section>
<h2>Контакты</h2>
<p>Звоните: +7 999 123-45-67 или 8 (495) 123-45-67, почта info@umnik-school.ru</p>
<p>Адрес: г. Москва, ул. Ленина, д. 10</p>
<p>Юрлицо: ООО «Умник», ИП Петров</p>
<p>ИНН 7712345678, ОГРН 1097746356866, лицензия № Л01-0012345/67</p>
<p>Более 65 000 учеников, 15 лет опыта, скидка 50%</p>
</section>
<section>
<h2>Ссылки и формы</h2>
<a href="https://vk.com/umnik">ВКонтакте</a>
<a href="https://t.me/umnik">Telegram</a>
<a href="tel:+79991234567">Позвонить</a>
<a href="mailto:info@umnik-school.ru">Написать</a>
<a href="/courses">Курсы</a>
<a href="#apply">Заявка</a>
</section>
<form action="https://crm.example.com/lead"><input type="text" name="name"><button type="submit">Отправить</button></form>
<form><button type="submit">Локальная форма</button></form>
<p>© 2020–2026 Школа. Занятия для детей 7–17 лет. Расписание: пн–пт 18:00.</p>
</body></html>`

// wantFact — ожидаемая запись реестра (категория + текст); привязка к блоку
// проверяется отдельно по карте DOMMap.
type wantFact struct {
	kind string
	text string
}

// auditTestPageFacts — полный ожидаемый реестр auditTestPage в порядке
// документа: 12 текстовых фактов, 4 факта ссылок, 1 факт формы.
var auditTestPageFacts = []wantFact{
	{storage.FactKindPhone, "+7 999 123-45-67"},
	{storage.FactKindPhone, "8 (495) 123-45-67"},
	{storage.FactKindEmail, "info@umnik-school.ru"},
	{storage.FactKindAddress, "Адрес: г. Москва"},
	{storage.FactKindLegal, "ООО «Умник»"},
	{storage.FactKindLegal, "ИП Петров"},
	{storage.FactKindINN, "ИНН 7712345678"},
	{storage.FactKindOGRN, "ОГРН 1097746356866"},
	{storage.FactKindLicense, "лицензия № Л01-0012345/67"},
	{storage.FactKindStat, "65 000 учеников"},
	{storage.FactKindStat, "15 лет опыта"},
	{storage.FactKindStat, "50%"},
	{storage.FactKindLink, "https://vk.com/umnik"},
	{storage.FactKindLink, "https://t.me/umnik"},
	{storage.FactKindPhone, "+79991234567"},
	{storage.FactKindEmail, "info@umnik-school.ru"},
	{storage.FactKindForm, "https://crm.example.com/lead"},
}

// checkRegistry проверяет базовый контракт реестра: порядок и текст фактов,
// статус unverified (verified=false), формат и последовательность ID sf-fact-NNN.
func checkRegistry(t *testing.T, reg *storage.FactRegistry, want []wantFact) {
	t.Helper()
	if reg == nil {
		t.Fatal("Audit вернул nil-реестр")
	}
	if len(reg.Facts) != len(want) {
		for i, f := range reg.Facts {
			t.Logf("факт %d: %s %q (block %s)", i, f.Kind, f.Text, f.BlockID)
		}
		t.Fatalf("число фактов %d, ожидалось %d", len(reg.Facts), len(want))
	}
	for i, f := range reg.Facts {
		if f.Kind != want[i].kind || f.Text != want[i].text {
			t.Errorf("факт %d: %q %q, ожидалось %q %q", i, f.Kind, f.Text, want[i].kind, want[i].text)
		}
		if f.Verified {
			t.Errorf("факт %s: verified=true, ожидался статус unverified (verified=false)", f.ID)
		}
		if wantID := fmt.Sprintf("sf-fact-%03d", i+1); f.ID != wantID {
			t.Errorf("факт %d: ID %q, ожидался %q (последовательность документа)", i, f.ID, wantID)
		}
	}
}

// blocksByID — карта блоков карты DOMMap для структурных проверок привязки.
func blocksByID(t *testing.T, src []byte) map[string]Block {
	t.Helper()
	_, dm, err := Index(src)
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	byID := make(map[string]Block, len(dm.Blocks))
	for _, b := range dm.Blocks {
		byID[b.ID] = b
	}
	return byID
}

// TestAuditDetectsAllFactCategories проверяет полный контракт аудитора: все
// категории фактов обнаружены в порядке документа, каждая запись привязана к
// существующему блоку sf-blk-XXX верного типа и имеет статус unverified.
func TestAuditDetectsAllFactCategories(t *testing.T) {
	src := []byte(auditTestPage)
	reg, err := Audit(src)
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	checkRegistry(t, reg, auditTestPageFacts)

	byID := blocksByID(t, src)
	// Привязка текстовых фактов: все — внутри блоков <p>.
	for i := 0; i < 12; i++ {
		b, ok := byID[reg.Facts[i].BlockID]
		if !ok {
			t.Errorf("факт %s: блок %q отсутствует в карте DOMMap", reg.Facts[i].ID, reg.Facts[i].BlockID)
			continue
		}
		if b.Tag != "p" {
			t.Errorf("факт %s (%q): блок %s имеет тег %q, ожидался <p>", reg.Facts[i].ID, reg.Facts[i].Text, b.ID, b.Tag)
		}
	}
	// Ссылки (vk, t.me, tel:, mailto:) — блоки типа link (тег <a>).
	for _, i := range []int{12, 13, 14, 15} {
		b, ok := byID[reg.Facts[i].BlockID]
		if !ok {
			t.Errorf("факт %s: блок %q отсутствует в карте DOMMap", reg.Facts[i].ID, reg.Facts[i].BlockID)
			continue
		}
		if b.Type != TypeLink || b.Tag != "a" {
			t.Errorf("факт %s (%q): блок %s тип %q тег %q, ожидался link/<a>", reg.Facts[i].ID, reg.Facts[i].Text, b.ID, b.Type, b.Tag)
		}
	}
	// Форма с чужим action — блок типа form.
	if b, ok := byID[reg.Facts[16].BlockID]; !ok {
		t.Errorf("факт формы: блок %q отсутствует в карте DOMMap", reg.Facts[16].BlockID)
	} else if b.Type != TypeForm {
		t.Errorf("факт формы: блок %s тип %q, ожидался form", b.ID, b.Type)
	}
	// Факт лицензии привязан к блоку, текст которого содержит «лицензия».
	lic := reg.Facts[8]
	if b, ok := byID[lic.BlockID]; !ok || !strings.Contains(b.Text, "лицензия") {
		t.Errorf("факт лицензии %q привязан к блоку %q без текста «лицензия»", lic.Text, lic.BlockID)
	}
}

// auditSafePage — страница без фактов донора: даты с тире, диапазон возраста,
// мелкие номера, расписание, относительные ссылки и форма без action.
const auditSafePage = `<!doctype html>
<html lang="ru"><head><meta charset="utf-8"><title>Без фактов</title></head>
<body>
<section>
<h2>О школе</h2>
<p>© 2020–2026 Школа «Умник». Занятия для детей 7–17 лет. Расписание: пн–пт 18:00.</p>
<p>Группа 5 «Б». Кабинет 12. Договор от 01.09.2024 № 15.</p>
<a href="/about">О школе</a><a href="#top">Наверх</a>
</section>
<form><button type="submit">Связаться</button></form>
</body></html>`

// TestAuditNoFalsePositivesOnSafeContent проверяет отсутствие ложных
// срабатываний: безопасный контент не порождает ни одного факта, реестр
// возвращён (nil-slice не допускает: facts.json должен писаться как []).
func TestAuditNoFalsePositivesOnSafeContent(t *testing.T) {
	reg, err := Audit([]byte(auditSafePage))
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	if reg == nil || reg.Facts == nil {
		t.Fatalf("реестр должен быть непустой структурой (для записи facts.json), получено %#v", reg)
	}
	for _, f := range reg.Facts {
		t.Errorf("ложное срабатывание: %s %q (блок %s)", f.Kind, f.Text, f.BlockID)
	}
}

// TestAuditFixtureStaticSchool — приёмочный тест Шага 11 на фикстуре
// testdata/fixtures/static_school: лицензия, ИНН/ОГРН/КПП, статистика и цифры,
// форма с чужим CRM-action и внешние ссылки (Telegram, VK, стор, счётчик).
func TestAuditFixtureStaticSchool(t *testing.T) {
	// Локальная схема пути (как fixtures.FixtureRoot): импорт fixtures даёт цикл indexer→fixtures→server→indexer.
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("не удалось определить путь к исходнику теста")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(thisFile)))
	src, err := os.ReadFile(filepath.Join(root, "testdata", "fixtures", "static_school", "index.html"))
	if err != nil {
		t.Fatalf("чтение фикстуры static_school: %v", err)
	}
	reg, err := Audit(src)
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	want := []wantFact{
		{storage.FactKindStat, "4 900"}, // цена курса
		{storage.FactKindStat, "12 лет опыта"},
		{storage.FactKindStat, "5 900"},
		{storage.FactKindStat, "4 500"},
		{storage.FactKindLicense, "лицензия № Л035-01298-77/00648392"},
		{storage.FactKindINN, "ИНН 7713245678"},
		{storage.FactKindNumber, "771301001"}, // КПП — реквизит без своего класса, выявлен как крупное число
		{storage.FactKindOGRN, "ОГРН 1097746356866"},
		{storage.FactKindStat, "12 000 выпускников"},
		{storage.FactKindForm, "https://crm.old-school-crm.ru/api/lead"},
		{storage.FactKindLink, "https://t.me/umnik_school"},
		{storage.FactKindLink, "https://vk.com/umnik_school"},
		{storage.FactKindLink, "https://play.google.com/store/apps/details?id=ru.umnik.app"},
		{storage.FactKindLink, "https://clck.ru/demo-counter"},
	}
	checkRegistry(t, reg, want)

	byID := blocksByID(t, src)
	// Реквизиты и статистика фикстуры — блоки <p>; форма — form; ссылки — link.
	for i := 0; i <= 8; i++ {
		b, ok := byID[reg.Facts[i].BlockID]
		if !ok {
			t.Errorf("факт %s: блок %q отсутствует в карте DOMMap", reg.Facts[i].ID, reg.Facts[i].BlockID)
			continue
		}
		if b.Tag != "p" {
			t.Errorf("факт %s (%q): блок %s тег %q, ожидался <p>", reg.Facts[i].ID, reg.Facts[i].Text, b.ID, b.Tag)
		}
	}
	if b, ok := byID[reg.Facts[9].BlockID]; !ok || b.Type != TypeForm {
		t.Errorf("факт формы привязан к %-q, ожидался блок form", reg.Facts[9].BlockID)
	}
	for _, i := range []int{10, 11, 12, 13} {
		b, ok := byID[reg.Facts[i].BlockID]
		if !ok || b.Type != TypeLink {
			t.Errorf("факт %s (%q) не привязан к блоку link", reg.Facts[i].ID, reg.Facts[i].Text)
		}
	}
	// Факт лицензии привязан к блоку с текстом «лицензия».
	lic := reg.Facts[4]
	if b, ok := byID[lic.BlockID]; !ok || !strings.Contains(b.Text, "лицензия") {
		t.Errorf("факт лицензии %q привязан к блоку %q без текста «лицензия»", lic.Text, lic.BlockID)
	}
}

// TestAuditStableOnIndexedHTML проверяет инвариант Шага 10–11: аудит исходного
// HTML и уже проиндексированного дают идентичный реестр (ID блоков стабильны).
func TestAuditStableOnIndexedHTML(t *testing.T) {
	src := []byte(auditTestPage)
	regRaw, err := Audit(src)
	if err != nil {
		t.Fatalf("Audit (исходный): %v", err)
	}
	indexed, _, err := Index(src)
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	regIndexed, err := Audit(indexed)
	if err != nil {
		t.Fatalf("Audit (проиндексированный): %v", err)
	}
	if !reflect.DeepEqual(regRaw, regIndexed) {
		t.Errorf("реестр зависит от повторной индексации:\n%+v\n---\n%+v", regRaw.Facts, regIndexed.Facts)
	}
}

// TestAuditEmptyInput проверяет отказ аудитора на пустом входе (контракт
// Index: пустой HTML донора — ошибка).
func TestAuditEmptyInput(t *testing.T) {
	for _, src := range [][]byte{nil, {}, []byte("   \n ")} {
		reg, err := Audit(src)
		if err == nil {
			t.Errorf("Audit(%q): ожидалась ошибка, реестр=%#v", src, reg)
		}
		if reg != nil {
			t.Errorf("Audit(%q): при ошибке реестр обязан быть nil", src)
		}
	}
}

// TestClassifyLink проверяет классификацию href: tel:/mailto: — контакты,
// абсолютные и протокольно-относительные — внешние ссылки; относительные,
// якорные, пустые и javascript:/data: — не факты.
func TestClassifyLink(t *testing.T) {
	tests := []struct {
		href       string
		kind, text string
		ok         bool
	}{
		{"tel:+79991234567", storage.FactKindPhone, "+79991234567", true},
		{"TEL:+7 999 123-45-67", storage.FactKindPhone, "+7 999 123-45-67", true},
		{"mailto:Info@School.RU", storage.FactKindEmail, "Info@School.RU", true},
		{"https://vk.com/umnik", storage.FactKindLink, "https://vk.com/umnik", true},
		{"http://old-school.ru", storage.FactKindLink, "http://old-school.ru", true},
		{"HTTPS://t.me/x", storage.FactKindLink, "HTTPS://t.me/x", true},
		{"//clck.ru/counter", storage.FactKindLink, "//clck.ru/counter", true},
		{"/courses", "", "", false},
		{"#apply", "", "", false},
		{"", "", "", false},
		{"   ", "", "", false},
		{"javascript:void(0)", "", "", false},
		{"data:text/html;base64,PHN2Zw", "", "", false},
	}
	for _, tt := range tests {
		kind, text, ok := classifyLink(tt.href)
		if ok != tt.ok || kind != tt.kind || text != tt.text {
			t.Errorf("classifyLink(%q) = (%q, %q, %v), ожидалось (%q, %q, %v)",
				tt.href, kind, text, ok, tt.kind, tt.text, tt.ok)
		}
	}
}

// TestDetectTextFactOverlap проверяет детектирование текста и разрешение
// пересечений: числа внутри телефонов/ИНН не становятся отдельными фактами,
// «лицензия Л01-…» фиксируется один раз, безопасные фрагменты не ловятся.
func TestDetectTextFactOverlap(t *testing.T) {
	tests := []struct {
		name string
		text string
		want []wantFact
	}{
		{
			name: "ИНН не распадается на число",
			text: "ИНН 7712345678",
			want: []wantFact{{storage.FactKindINN, "ИНН 7712345678"}},
		},
		{
			name: "телефон не распадается на числа",
			text: "Звонок: 8 999 123-45-67",
			want: []wantFact{{storage.FactKindPhone, "8 999 123-45-67"}},
		},
		{
			name: "статистика и реквизиты в одном фрагменте",
			text: "65 000 учеников, ИНН 7712345678",
			want: []wantFact{
				{storage.FactKindStat, "65 000 учеников"},
				{storage.FactKindINN, "ИНН 7712345678"},
			},
		},
		{
			name: "ОГРНИП (15 цифр)",
			text: "ОГРНИП 315774600012345",
			want: []wantFact{{storage.FactKindOGRN, "ОГРНИП 315774600012345"}},
		},
		{
			name: "лицензия фиксируется один раз",
			text: "Лицензия № Л035-01298-77/00648392",
			want: []wantFact{{storage.FactKindLicense, "Лицензия № Л035-01298-77/00648392"}},
		},
		{
			name: "безопасные фрагменты",
			text: "2020–2026, 7–17 лет, 01.03.2024, кабинет 12",
			want: []wantFact{},
		},
		{
			name: "телефон и крупное число",
			text: "Тел +7 999 123-45-67, выпускников 65000",
			want: []wantFact{
				{storage.FactKindPhone, "+7 999 123-45-67"},
				{storage.FactKindNumber, "65000"},
			},
		},
		{
			name: "email",
			text: "Почта: school@umnik.ru",
			want: []wantFact{{storage.FactKindEmail, "school@umnik.ru"}},
		},
		{
			name: "адрес с улицей",
			text: "Адрес: г. Казань, ул. Баумана, 5",
			want: []wantFact{{storage.FactKindAddress, "Адрес: г. Казань"}},
		},
		{
			name: "годы опыта",
			text: "Более 20 лет опыта",
			want: []wantFact{{storage.FactKindStat, "Более 20 лет"}},
		},
		{
			name: "юридическая форма с названием",
			text: "ООО «Школа Умник»",
			want: []wantFact{{storage.FactKindLegal, "ООО «Школа Умник»"}},
		},
		{
			name: "ИП с фамилией",
			text: "ИП Иванов",
			want: []wantFact{{storage.FactKindLegal, "ИП Иванов"}},
		},
		{
			name: "ИП внутри слова — не форма",
			text: "НИП Иванов",
			want: []wantFact{},
		},
		{
			name: "ИПОТЕКА — не форма и не статистика",
			text: "ИПОТЕКА под 12 лет",
			want: []wantFact{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spans := detectTextFacts(tt.text)
			got := make([]wantFact, 0, len(spans))
			for _, s := range spans {
				got = append(got, wantFact{s.kind, s.text})
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("detectTextFacts(%q) = %+v, ожидалось %+v", tt.text, got, tt.want)
			}
		})
	}
}
