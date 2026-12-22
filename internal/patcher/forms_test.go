package patcher

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/net/html"

	"siteforge/internal/storage"
)

// testFormsCfg — валидные ссылки документов школы для тестов патча форм.
func testFormsCfg() FormsConfig {
	return FormsConfig{
		PDPrivacyURL: "/docs/privacy-policy.html",
		AdsPolicyURL: "https://school.example/ads-consent.pdf",
	}
}

// inputsByName собирает все input документа по name (для проверок тестов).
func inputsByName(t *testing.T, doc []byte, name string) []*html.Node {
	t.Helper()
	root, err := html.Parse(strings.NewReader(string(doc)))
	if err != nil {
		t.Fatalf("разбор результата: %v", err)
	}
	var found []*html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && c.Data == "input" && attrVal(c, "name") == name {
				found = append(found, c)
			}
			walk(c)
		}
	}
	walk(root)
	return found
}

// hasAttr проверяет наличие атрибута (булевы required/checked имеют пустое значение).
func hasAttr(n *html.Node, key string) bool {
	for i := range n.Attr {
		if n.Attr[i].Key == key {
			return true
		}
	}
	return false
}

// firstForm возвращает первый <form> документа.
func firstForm(t *testing.T, doc []byte) *html.Node {
	t.Helper()
	root, err := html.Parse(strings.NewReader(string(doc)))
	if err != nil {
		t.Fatalf("разбор результата: %v", err)
	}
	var walk func(*html.Node) *html.Node
	walk = func(n *html.Node) *html.Node {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && c.Data == "form" {
				return c
			}
			if f := walk(c); f != nil {
				return f
			}
		}
		return nil
	}
	f := walk(root)
	if f == nil {
		t.Fatal("в результате нет ни одного <form>")
	}
	return f
}

const dirtyFormPage = `<!DOCTYPE html><html><head><title>Заявка</title></head><body>
<form action="https://crm.donor.example/lead" method="get" id="contact">
<input type="hidden" name="csrf_token" value="SECRET">
<input type="hidden" name="_token" value="SECRET2">
<input type="hidden" name="utm_source" value="donor">
<input type="text" name="name" required>
<input type="tel" name="phone">
<button type="submit">Отправить</button>
</form>
</body></html>`

// TestPatchFormsCleansForeignActionAndCSRF: чужой action и скрытые CSRF-токены
// удалены, привязка к /api/forms/submit + method="post", прочие hidden-поля
// и пользовательские поля не затронуты.
func TestPatchFormsCleansForeignActionAndCSRF(t *testing.T) {
	out, changed, err := PatchFormsHTML([]byte(dirtyFormPage), testFormsCfg())
	if err != nil {
		t.Fatalf("PatchFormsHTML: %v", err)
	}
	if !changed {
		t.Fatal("ожидалось изменение документа")
	}
	form := firstForm(t, out)
	if got := attrVal(form, "action"); got != formsSubmitEndpoint {
		t.Errorf("action = %q, ожидался %q", got, formsSubmitEndpoint)
	}
	if got := attrVal(form, "method"); !strings.EqualFold(got, "post") {
		t.Errorf("method = %q, ожидался post", got)
	}
	for _, bad := range []string{"csrf_token", "_token"} {
		if n := len(inputsByName(t, out, bad)); n != 0 {
			t.Errorf("CSRF-поле %q не удалено (найдено %d)", bad, n)
		}
	}
	if n := len(inputsByName(t, out, "utm_source")); n != 1 {
		t.Errorf("промежуточное hidden-поле utm_source должно сохраниться (найдено %d)", n)
	}
	if n := len(inputsByName(t, out, "name")); n != 1 {
		t.Errorf("пользовательское поле name потеряно (найдено %d)", n)
	}
	if strings.Contains(string(out), "crm.donor.example") || strings.Contains(string(out), "SECRET") {
		t.Error("в результате остались endpoint/значения чужой системы")
	}
}

// TestPatchFormsConsentAndHoneypot: оба чекбокса вставлены БЕЗ checked,
// consent_pd — обязательный, honeypot — скрыт (tabindex/aria-hidden/autocomplete),
// ссылки на документы школы корректны.
func TestPatchFormsConsentAndHoneypot(t *testing.T) {
	out, _, err := PatchFormsHTML([]byte(dirtyFormPage), testFormsCfg())
	if err != nil {
		t.Fatalf("PatchFormsHTML: %v", err)
	}
	cfg := testFormsCfg()

	pd := inputsByName(t, out, formsConsentPDName)
	if len(pd) != 1 {
		t.Fatalf("consent_pd: найдено %d, ожидался 1", len(pd))
	}
	if hasAttr(pd[0], "checked") {
		t.Error("consent_pd не должен быть отмечен (checked)")
	}
	if !hasAttr(pd[0], "required") {
		t.Error("consent_pd должен быть обязательным (required)")
	}
	ads := inputsByName(t, out, formsConsentAdsName)
	if len(ads) != 1 {
		t.Fatalf("consent_ads: найдено %d, ожидался 1", len(ads))
	}
	if hasAttr(ads[0], "required") {
		t.Error("consent_ads не должен быть обязательным (required)")
	}
	hp := inputsByName(t, out, formsHoneypotName)
	if len(hp) != 1 {
		t.Fatalf("honeypot: найдено %d, ожидался 1", len(hp))
	}
	for attr, want := range map[string]string{"tabindex": "-1", "aria-hidden": "true", "autocomplete": "off"} {
		if got := attrVal(hp[0], attr); got != want {
			t.Errorf("honeypot %s = %q, ожидался %q", attr, got, want)
		}
	}
	// Ссылки на документы: ищутся в label'ах чекбоксов.
	doc := string(out)
	if !strings.Contains(doc, `href="`+cfg.PDPrivacyURL+`"`) {
		t.Errorf("ссылка на политику ПДн %q не найдена в разметке", cfg.PDPrivacyURL)
	}
	if !strings.Contains(doc, `href="`+cfg.AdsPolicyURL+`"`) {
		t.Errorf("ссылка на условия рассылки %q не найдена в разметке", cfg.AdsPolicyURL)
	}
}

// TestPatchFormsIdempotent: повторный прогон не меняет документ побайтово
// и не дублирует чекбоксы/honeypot.
func TestPatchFormsIdempotent(t *testing.T) {
	first, changed, err := PatchFormsHTML([]byte(dirtyFormPage), testFormsCfg())
	if err != nil || !changed {
		t.Fatalf("первый прогон: changed=%v err=%v", changed, err)
	}
	second, changed2, err := PatchFormsHTML(first, testFormsCfg())
	if err != nil {
		t.Fatalf("второй прогон: %v", err)
	}
	if changed2 {
		t.Error("второй прогон должен вернуть changed=false")
	}
	if string(second) != string(first) {
		t.Error("второй прогон изменил байты документа")
	}
	for _, name := range []string{formsConsentPDName, formsConsentAdsName, formsHoneypotName} {
		if n := len(inputsByName(t, second, name)); n != 1 {
			t.Errorf("%s: после двух прогонов найдено %d, ожидался 1", name, n)
		}
	}
}

// TestPatchFormsNormalizesExistingConsents: если чекбоксы/honeypot уже есть —
// они не дублируются; донорский checked consent_pd снимается (152-ФЗ: согласие
// только активной отметкой), consent_pd получает required; непустой value
// донорского honeypot очищается (иначе formd отклонил бы все заявки как бота).
func TestPatchFormsNormalizesExistingConsents(t *testing.T) {
	src := `<!DOCTYPE html><html><body>
<form action="/old/submit" method="post">
<input type="checkbox" name="consent_pd" value="true" checked>
<input type="text" name="website" value="http://donor.example/track" tabindex="-1">
<input type="text" name="name">
<button type="submit">Отправить</button>
</form></body></html>`
	out, changed, err := PatchFormsHTML([]byte(src), testFormsCfg())
	if err != nil {
		t.Fatalf("PatchFormsHTML: %v", err)
	}
	if !changed { // action и honeypot value всё равно менялись
		t.Fatal("ожидались изменения документа")
	}
	for _, name := range []string{formsConsentPDName, formsHoneypotName} {
		if n := len(inputsByName(t, out, name)); n != 1 {
			t.Errorf("%s задублирован (найдено %d)", name, n)
		}
	}
	pd := inputsByName(t, out, formsConsentPDName)[0]
	if hasAttr(pd, "checked") {
		t.Error("донорская отметка consent_pd должна быть снята (152-ФЗ)")
	}
	if !hasAttr(pd, "required") {
		t.Error("consent_pd должен получить required")
	}
	// Непустой value донорского honeypot очищен.
	hp := inputsByName(t, out, formsHoneypotName)[0]
	if attrVal(hp, "value") != "" {
		t.Errorf("value honeypot должен быть очищен, получено %q", attrVal(hp, "value"))
	}
	// consent_ads отсутствовал — должен появиться рядом, без checked.
	ads := inputsByName(t, out, formsConsentAdsName)
	if len(ads) != 1 || hasAttr(ads[0], "checked") {
		t.Errorf("consent_ads должен быть добавлен ровно один раз без checked (найдено %d)", len(ads))
	}
}

// TestPatchFormsIdempotentNormalize: нормализация существующих чекбоксов
// идемпотентна — повторный прогон не меняет побайтово и не возвращает changed.
func TestPatchFormsIdempotentNormalize(t *testing.T) {
	src := `<!DOCTYPE html><html><body>
<form action="/old/submit" method="post">
<input type="checkbox" name="consent_pd" value="true" checked>
<input type="text" name="website" value="donor">
<input type="text" name="name">
<button type="submit">Отправить</button>
</form></body></html>`
	first, changed, err := PatchFormsHTML([]byte(src), testFormsCfg())
	if err != nil || !changed {
		t.Fatalf("первый прогон: changed=%v err=%v", changed, err)
	}
	second, changed2, err := PatchFormsHTML(first, testFormsCfg())
	if err != nil {
		t.Fatalf("второй прогон: %v", err)
	}
	if changed2 {
		t.Error("второй прогон нормализации должен вернуть changed=false")
	}
	if string(second) != string(first) {
		t.Error("второй прогон изменил байты документа")
	}
}

// TestPatchFormsRejectsUnsafeDocURL: javascript:/data:/протокольно-относительные
// ссылки и символы разметки в URL документов отклоняются (XSS-щит).
func TestPatchFormsRejectsUnsafeDocURL(t *testing.T) {
	for _, bad := range []string{
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"//evil.example/x",
		`/docs/policy.html" onfocus="alert(1)`,
		"../secret",
	} {
		if _, _, err := PatchFormsHTML([]byte(dirtyFormPage), FormsConfig{PDPrivacyURL: bad}); err == nil {
			t.Errorf("ожидалась ошибка для URL %q", bad)
		}
		if _, _, err := PatchFormsHTML([]byte(dirtyFormPage), FormsConfig{AdsPolicyURL: bad}); err == nil {
			t.Errorf("ожидалась ошибка для AdsPolicyURL %q", bad)
		}
	}
}

// TestApplyFormsWorkingCopy: патч всех HTML-страниц working() одной
// транзакцией; повторный ApplyForms не даёт изменений (идемпотентность
// на уровне рабочей копии).
func TestApplyFormsWorkingCopy(t *testing.T) {
	m := storage.NewManagerAt(t.TempDir())
	const id = "forms-152fz"
	if _, err := m.Init(id, "Тест форм", "https://donor.example/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	err := m.Mutate(id, "build_working", func(tx *storage.Tx) error {
		return tx.WriteFile("working/index.html", []byte(dirtyFormPage), 0o644)
	})
	if err != nil {
		t.Fatalf("Mutate(build_working): %v", err)
	}

	n, err := ApplyForms(m, id, testFormsCfg())
	if err != nil {
		t.Fatalf("ApplyForms: %v", err)
	}
	if n != 1 {
		t.Fatalf("ожидалась 1 изменённая страница, получено %d", n)
	}
	data, err := os.ReadFile(filepath.Join(m.ProjectDir(id), "working/index.html"))
	if err != nil {
		t.Fatalf("чтение результата: %v", err)
	}
	form := firstForm(t, data)
	if got := attrVal(form, "action"); got != formsSubmitEndpoint {
		t.Errorf("action в working/ = %q, ожидался %q", got, formsSubmitEndpoint)
	}
	if len(inputsByName(t, data, formsConsentPDName)) != 1 || len(inputsByName(t, data, formsHoneypotName)) != 1 {
		t.Error("чекбокс ПДн или honeypot отсутствуют в working/")
	}

	n2, err := ApplyForms(m, id, testFormsCfg())
	if err != nil {
		t.Fatalf("повторный ApplyForms: %v", err)
	}
	if n2 != 0 {
		t.Errorf("повторный ApplyForms должен вернуть 0 изменений, получено %d", n2)
	}
}

// TestPatchFormsBareForm (RC-6): «голая» форма — <form> вообще без атрибутов
// action/method: патчер привязывает action="/api/forms/submit" + method="post",
// вставляет honeypot и оба чекбокса согласий; повторный прогон идемпотентен.
func TestPatchFormsBareForm(t *testing.T) {
	src := `<!DOCTYPE html><html><body>
<form><input type="text" name="name"><button type="submit">Отправить</button></form>
</body></html>`
	out, changed, err := PatchFormsHTML([]byte(src), testFormsCfg())
	if err != nil {
		t.Fatalf("PatchFormsHTML: %v", err)
	}
	if !changed {
		t.Fatal("голая форма должна быть изменена (action/method)")
	}
	form := firstForm(t, out)
	if got := attrVal(form, "action"); got != formsSubmitEndpoint {
		t.Errorf("action = %q, ожидался %q", got, formsSubmitEndpoint)
	}
	if got := attrVal(form, "method"); !strings.EqualFold(got, "post") {
		t.Errorf("method = %q, ожидался post", got)
	}
	for _, name := range []string{formsConsentPDName, formsConsentAdsName, formsHoneypotName} {
		if n := len(inputsByName(t, out, name)); n != 1 {
			t.Errorf("%s: найдено %d, ожидалось 1", name, n)
		}
	}
	second, changed2, err := PatchFormsHTML(out, testFormsCfg())
	if err != nil {
		t.Fatalf("второй прогон: %v", err)
	}
	if changed2 {
		t.Error("второй прогон должен вернуть changed=false")
	}
	if string(second) != string(out) {
		t.Error("второй прогон изменил байты документа")
	}
}
