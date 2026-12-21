// Патчер форм (Шаг 25b, steps/25_formd_152fz.md): приведение всех <form>
// HTML-страниц рабочей копии (working/) к приёму заявок через siteforge-formd
// (152-ФЗ): удаление чужих action/внешних endpoint'ов и скрытых CSRF-токенов
// донорских систем, привязка action="/api/forms/submit" + method="post",
// скрытое honeypot-поле (паритет с formd.honeypotField = "website") и два
// отдельных НЕотмеченных чекбокса согласий: consent_pd (обязательное, на
// обработку ПДн) и consent_ads (необязательное, на рекламную рассылку) —
// имена и значения паритетны internal/formd (consentChecked: «true»/«on»/«1»).
// Ссылки на документы школы в label'ах валидируются (http/https/относительный
// путь; javascript:, data:, протокольно-относительные, кавычки/теги —
// запрещены; XSS-инъекция в href исключена). Повторный прогон идемпотентен:
// существующие чекбоксы/honeypot не дублируются, документ не переписывается.
package patcher

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"siteforge/internal/storage"
)

const (
	// formsSubmitEndpoint — эндпоинт приёма заявок siteforge-formd
	// (паритет с cmd/formd: mux.Handle("/api/forms/submit", ...)).
	formsSubmitEndpoint = "/api/forms/submit"
	// formsHoneypotName — имя скрытого поля-ловушки; паритет с
	// formd.honeypotField ("website") — импортировать formd из патчера нельзя
	// (цикл/связность), константа задублирована осознанно.
	formsHoneypotName = "website"
	// Имена чекбоксов согласий — паритет с internal/formd (handler.go, storage.go).
	formsConsentPDName  = "consent_pd"
	formsConsentAdsName = "consent_ads"
)

// FormsConfig — ссылки на документы школы для чекбоксов согласий.
// Пустая ссылка — чекбокс без <a> (только текст). Валидация: абсолютный
// http/https URL или относительный путь (см. validateFormsDocURL).
type FormsConfig struct {
	PDPrivacyURL string // документ политики обработки ПДн
	AdsPolicyURL string // документ согласия на рекламную рассылку
}

// ApplyForms патчит все HTML-страницы working() проекта одной транзакцией
// storage.Mutate (снимок — основа Undo) и возвращает число изменённых страниц.
// Отсутствие working/ — не ошибка (0 изменений). Ошибки валидации ссылок
// возвращаются ДО снятия снимка.
func ApplyForms(mgr *storage.Manager, projectID string, cfg FormsConfig) (int, error) {
	if err := cfg.validate(); err != nil {
		return 0, err
	}
	projDir := mgr.ProjectDir(projectID)
	files, err := workingHTMLFiles(projDir)
	if err != nil {
		return 0, err
	}
	changed := 0
	err = mgr.Mutate(projectID, "forms_152fz", func(tx *storage.Tx) error {
		for _, rel := range files {
			src, rErr := os.ReadFile(filepath.Join(projDir, rel))
			if rErr != nil {
				return fmt.Errorf("патчер: чтение %s: %w", rel, rErr)
			}
			out, didChange, pErr := PatchFormsHTML(src, cfg)
			if pErr != nil {
				return fmt.Errorf("патчер: %s: %w", rel, pErr)
			}
			if !didChange {
				continue
			}
			if wErr := tx.WriteFile(rel, out, 0o644); wErr != nil {
				return wErr
			}
			changed++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return changed, nil
}

// PatchFormsHTML нормализует все <form> документа для отправки в formd.
// Возвращает исходный src БЕЗ пересериализации, если изменений не было
// (идемпотентность повторного прогона побайтово).
func PatchFormsHTML(src []byte, cfg FormsConfig) ([]byte, bool, error) {
	if err := cfg.validate(); err != nil {
		return nil, false, err
	}
	root, err := html.Parse(bytes.NewReader(src))
	if err != nil {
		return nil, false, fmt.Errorf("патчер: разбор HTML: %w", err)
	}
	changed := false
	walkTree(root, func(n *html.Node) {
		if n.Type == html.ElementNode && n.DataAtom == atom.Form {
			if patchForm(n, cfg) {
				changed = true
			}
		}
	})
	if !changed {
		return src, false, nil
	}
	var buf bytes.Buffer
	if err := html.Render(&buf, root); err != nil {
		return nil, false, fmt.Errorf("патчер: сериализация HTML: %w", err)
	}
	return buf.Bytes(), true, nil
}

// patchForm приводит один <form> к контракту formd; возвращает, изменился ли
// узел (атрибуты action/method, удаление CSRF, honeypot, чекбоксы согласий).
func patchForm(form *html.Node, cfg FormsConfig) bool {
	changed := false
	if attrVal(form, "action") != formsSubmitEndpoint {
		setAttrVal(form, "action", formsSubmitEndpoint)
		changed = true
	}
	if !strings.EqualFold(attrVal(form, "method"), "post") {
		setAttrVal(form, "method", "post")
		changed = true
	}

	// Удаление скрытых CSRF-токенов чужих систем (имя содержит
	// csrf/token/nonce/authenticity — регистронезависимо); прочие hidden
	// поля (utm_*, redirect и т.п.) не трогаем.
	var victims []*html.Node
	walkTree(form, func(n *html.Node) {
		if n.Type != html.ElementNode || n.DataAtom != atom.Input {
			return
		}
		if !strings.EqualFold(attrVal(n, "type"), "hidden") {
			return
		}
		if isCSRFName(attrVal(n, "name")) {
			victims = append(victims, n)
		}
	})
	for _, v := range victims {
		if v.Parent != nil {
			v.Parent.RemoveChild(v)
			changed = true
		}
	}

	// Honeypot: канонический узел вставляется, если поля нет; если донорский
	// input[name=website] уже есть — нормализуем: пустой value (formd
	// трактует непустой website как бота и отклоняет заявку) и скрытые атрибуты.
	if hp := findInputNamed(form, formsHoneypotName); hp != nil {
		if attrVal(hp, "value") != "" {
			setAttrVal(hp, "value", "")
			changed = true
		}
		for key, val := range map[string]string{"tabindex": "-1", "aria-hidden": "true", "autocomplete": "off"} {
			if !hasNodeAttr(hp, key) {
				setAttrVal(hp, key, val)
				changed = true
			}
		}
	} else {
		hp, hErr := html.ParseFragment(strings.NewReader(
			`<input type="text" name="`+formsHoneypotName+`" value="" tabindex="-1" `+
				`aria-hidden="true" autocomplete="off" `+
				`style="position:absolute;left:-9999px;top:-9999px;width:1px;height:1px">`), form)
		if hErr != nil {
			return changed // honeypot — не критично для контракта, не роняем патч
		}
		form.AppendChild(hp[0])
		changed = true
	}

	// Нормализация уже существующих чекбоксов согласий (152-ФЗ: согласие
	// только активной отметкой пользователя): снятие донорского checked,
	// обязательный consent_pd получает required.
	for _, c := range []struct {
		name     string
		required bool
	}{{formsConsentPDName, true}, {formsConsentAdsName, false}} {
		walkTree(form, func(n *html.Node) {
			if n.Type != html.ElementNode || n.DataAtom != atom.Input || attrVal(n, "name") != c.name {
				return
			}
			if hasNodeAttr(n, "checked") {
				removeAttr(n, "checked")
				changed = true
			}
			if c.required && !hasNodeAttr(n, "required") {
				setAttrVal(n, "required", "")
				changed = true
			}
		})
	}

	// Чекбоксы согласий: вставляем перед первой кнопкой отправки (или в конец),
	// только если соответствующего поля ещё нет (идемпотентность).
	insertAt := firstSubmitControl(form)
	if findInputNamed(form, formsConsentPDName) == nil {
		label, lErr := html.ParseFragment(strings.NewReader(consentMarkup(formsConsentPDName,
			"Я даю согласие на обработку персональных данных", "политика обработки ПДн", cfg.PDPrivacyURL, true)), form)
		if lErr == nil {
			insertConsent(form, insertAt, label[0])
			changed = true
		}
	}
	if findInputNamed(form, formsConsentAdsName) == nil {
		label, lErr := html.ParseFragment(strings.NewReader(consentMarkup(formsConsentAdsName,
			"Я согласен(а) на получение рекламной рассылки", "условия рассылки", cfg.AdsPolicyURL, false)), form)
		if lErr == nil {
			insertConsent(form, insertAt, label[0])
			changed = true
		}
	}
	return changed
}

// consentMarkup собирает <label> с чекбоксом и ссылкой на документ школы.
// URL уже прошёл validateFormsDocURL (без кавычек/тегов/управляющих символов),
// html.ParseFragment+html.Render дополнительно экранируют атрибут при рендере.
func consentMarkup(name, text, linkText, url string, required bool) string {
	req := ""
	if required {
		req = ` required aria-required="true"`
	}
	link := ""
	if url != "" {
		link = ` <a href="` + url + `">` + linkText + `</a>`
	}
	return `<label class="sf-consent"><input type="checkbox" name="` + name +
		`" value="true"` + req + `> ` + text + link + `</label>`
}

// insertConsent вставляет label чекбокса перед узлом before (только если
// before — прямая дочерняя нода формы; иначе — в конец формы).
func insertConsent(form, before, label *html.Node) {
	if before != nil && before.Parent == form {
		form.InsertBefore(label, before)
		return
	}
	form.AppendChild(label)
}

// firstSubmitControl возвращает первый элемент отправки формы: input
// type=submit/image либо button (type=submit или без type — по умолчанию submit).
func firstSubmitControl(form *html.Node) *html.Node {
	var found *html.Node
	walkTree(form, func(n *html.Node) {
		if found != nil {
			return
		}
		switch n.DataAtom {
		case atom.Input:
			if t := strings.ToLower(attrVal(n, "type")); t == "submit" || t == "image" {
				found = n
			}
		case atom.Button:
			if t := strings.ToLower(attrVal(n, "type")); t == "" || t == "submit" {
				found = n
			}
		}
	})
	return found
}

// findInputNamed возвращает первый input с данным name в поддереве (nil, если нет).
func findInputNamed(root *html.Node, name string) *html.Node {
	var found *html.Node
	walkTree(root, func(n *html.Node) {
		if found != nil || n.Type != html.ElementNode || n.DataAtom != atom.Input {
			return
		}
		if attrVal(n, "name") == name {
			found = n
		}
	})
	return found
}

// hasNodeAttr проверяет наличие атрибута у узла.
func hasNodeAttr(n *html.Node, key string) bool {
	for i := range n.Attr {
		if n.Attr[i].Key == key {
			return true
		}
	}
	return false
}

// removeAttr удаляет атрибут узла по ключу.
func removeAttr(n *html.Node, key string) {
	for i := range n.Attr {
		if n.Attr[i].Key == key {
			n.Attr = append(n.Attr[:i], n.Attr[i+1:]...)
			return
		}
	}
}

// isCSRFName эвристика имени скрытого CSRF-токена чужой системы.
func isCSRFName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	return strings.Contains(n, "csrf") || strings.Contains(n, "token") ||
		strings.Contains(n, "nonce") || strings.Contains(n, "authenticity")
}

// validateFormsDocURL: абсолютный http/https или относительный путь;
// javascript:, data:, протокольно-относительные («//host»), traversal,
// управляющие символы и символы разметки (" ' < > `) запрещены (XSS-щит).
func validateFormsDocURL(field, v string) error {
	if v == "" {
		return nil
	}
	if strings.ContainsAny(v, "\"'<>`\\") {
		return fmt.Errorf("патчер: ссылка %q: символы разметки запрещены", field)
	}
	return validateSEOURLField(field, v)
}

// validate проверяет обе ссылки конфигурации до начала мутации.
func (c FormsConfig) validate() error {
	if err := validateFormsDocURL(formsConsentPDName, c.PDPrivacyURL); err != nil {
		return err
	}
	return validateFormsDocURL(formsConsentAdsName, c.AdsPolicyURL)
}

// attrVal возвращает значение атрибута элемента (пустая строка, если нет).
func attrVal(n *html.Node, key string) string {
	for i := range n.Attr {
		if n.Attr[i].Key == key {
			return n.Attr[i].Val
		}
	}
	return ""
}

// walkTree обходит всех потомков n в порядке прямой видимости (fn на самом n не вызывается).
func walkTree(n *html.Node, fn func(*html.Node)) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		fn(c)
		walkTree(c, fn)
	}
}
