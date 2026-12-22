package deploy

// Тесты детерминированного бренд-свипа (brandsweep.go): остатки донора на
// подстранице (токены бренда/домена в тексте, email/телефон, mailto:/tel:,
// внешняя ссылка и srcset на banned-хост) нейтрализуются свипом до зелёного
// Deploy Gate. Стиль — как в gate_test.go: проект собирается вручную в
// t.TempDir(), без storage.Manager и моков.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sweepSubpageHTML — подстраница с полным набором остатков донора: бренд в
// тексте и атрибуте, домен в тексте, email и телефон в тексте, mailto:/tel:,
// внешняя ссылка и srcset на домен донора. Внутренняя ссылка (../img/logo.png)
// валидна: CatLinks до свипа дают только донорские URL.
const sweepSubpageHTML = `<!DOCTYPE html><html lang="ru"><head><meta charset="utf-8"><title>Подстраница</title></head><body>
<div class="sf-blk-010">Школа «Ромашка» рада гостям</div>
<p>Пишите на info@donor-school.ru или звоните +7 900 123-45-67</p>
<p>Сайт donor-school.ru</p>
<a href="mailto:info@donor-school.ru">Написать</a>
<a href="tel:+79001234567">Позвонить</a>
<a href="https://donor-school.ru/lk">ЛК донора</a>
<img src="../img/logo.png" srcset="https://donor-school.ru/1x.jpg 640w" alt="Лого Ромашка">
</body></html>`

func readProjFile(t *testing.T, dir, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("чтение %s: %v", rel, err)
	}
	return string(data)
}

// Основной сценарий: донорский email/домен в тексте и mailto:/tel: на
// подстранице → до свипа Gate заблокирован (brand+links) → свип с глоссарием
// → Gate зелёный; чистые страницы (включая index.html с LLM-патчем) не
// тронуты; повторный свип идемпотентен.
func TestBrandSweep_SubpageResidueToGreenGate(t *testing.T) {
	files := cleanFiles()
	files["working/sub/page.html"] = sweepSubpageHTML
	dir := writeProject(t, files)
	indexBefore := readProjFile(t, dir, "working/index.html")

	rep, err := RunDeployGate(dir, GateOptions{})
	if err != nil {
		t.Fatalf("RunDeployGate (до свипа): %v", err)
	}
	if !rep.Blocked || rep.Counts[CatBrand] == 0 || rep.Counts[CatLinks] == 0 {
		t.Fatalf("ожидали блокировку brand+links до свипа, получено: counts=%+v", rep.Counts)
	}

	gloss := SweepGlossary{
		Name:  "Тестовая школа «Вектор»",
		Email: "info@example.com",
		Phone: "+7 (900) 000-00-00",
	}
	swRep, err := SweepBrandResidue(dir, SweepOptions{Glossary: gloss})
	if err != nil {
		t.Fatalf("SweepBrandResidue: %v", err)
	}
	if swRep.ChangedFiles != 1 || len(swRep.Files) != 1 || swRep.Files[0].File != "working/sub/page.html" {
		t.Fatalf("ожидали изменение только подстраницы, получено: %+v", swRep)
	}
	if swRep.Replacements == 0 {
		t.Fatalf("свип не сделал ни одной замены: %+v", swRep)
	}
	// index.html ((LLM-патч в боевом контуре) и чистые страницы не тронуты.
	if after := readProjFile(t, dir, "working/index.html"); after != indexBefore {
		t.Errorf("index.html изменён свипом (LLM-патч должен сохраняться без правок)")
	}

	rep, err = RunDeployGate(dir, GateOptions{})
	if err != nil {
		t.Fatalf("RunDeployGate (после свипа): %v", err)
	}
	if rep.Blocked {
		t.Fatalf("Gate не зелёный после свипа: %+v", rep.Blockers)
	}

	page := strings.ToLower(readProjFile(t, dir, "working/sub/page.html"))
	for _, banned := range []string{"ромашка", "donor-school.ru", "info@donor-school.ru", "+7 900 123-45-67", "+79001234567"} {
		if strings.Contains(page, banned) {
			t.Errorf("в подстранице остался остаток донора %q:\n%s", banned, page)
		}
	}
	for _, want := range []string{"info@example.com", "+7 (900) 000-00-00", "тестовая школа «вектор»", `href="#"`, "mailto:info@example.com"} {
		if !strings.Contains(page, want) {
			t.Errorf("в подстранице нет замены %q:\n%s", want, page)
		}
	}
	if !strings.Contains(page, "tel:+7 (900) 000-00-00") {
		t.Errorf("tel: не заменён глоссарным номером:\n%s", page)
	}

	// Идемпотентность: повторный свип не даёт изменений (глоссарные значения
	// и sentinel'ы protected).
	swRep2, err := SweepBrandResidue(dir, SweepOptions{Glossary: gloss})
	if err != nil {
		t.Fatalf("SweepBrandResidue (повтор): %v", err)
	}
	if swRep2.ChangedFiles != 0 || swRep2.Replacements != 0 {
		t.Fatalf("повторный свип не идемпотентен: %+v", swRep2)
	}
}

// Пустой глоссарий: контакты и токены удаляются («нейтрально убери факт»),
// mailto:/tel: получают sentinel "#", Gate зелёный, повтор идемпотентен.
func TestBrandSweep_EmptyGlossaryRemovesResidue(t *testing.T) {
	files := cleanFiles()
	files["working/sub/page.html"] = sweepSubpageHTML
	dir := writeProject(t, files)

	swRep, err := SweepBrandResidue(dir, SweepOptions{})
	if err != nil {
		t.Fatalf("SweepBrandResidue: %v", err)
	}
	if swRep.ChangedFiles != 1 {
		t.Fatalf("ожидали изменение подстраницы, получено: %+v", swRep)
	}
	rep, err := RunDeployGate(dir, GateOptions{})
	if err != nil {
		t.Fatalf("RunDeployGate: %v", err)
	}
	if rep.Blocked {
		t.Fatalf("Gate не зелёный после свипа с пустым глоссарием: %+v", rep.Blockers)
	}
	page := strings.ToLower(readProjFile(t, dir, "working/sub/page.html"))
	for _, banned := range []string{"ромашка", "donor-school.ru", "@donor", "+7", "tel:+"} {
		if strings.Contains(page, banned) {
			t.Errorf("в подстранице остался остаток %q:\n%s", banned, page)
		}
	}
	for _, want := range []string{"mailto:#", "tel:#", `href="#"`} {
		if !strings.Contains(page, want) {
			t.Errorf("в подстранице нет %q:\n%s", want, page)
		}
	}
	swRep2, err := SweepBrandResidue(dir, SweepOptions{})
	if err != nil {
		t.Fatalf("SweepBrandResidue (повтор): %v", err)
	}
	if swRep2.ChangedFiles != 0 {
		t.Fatalf("повторный свип с пустым глоссарием не идемпотентен: %+v", swRep2)
	}
}
