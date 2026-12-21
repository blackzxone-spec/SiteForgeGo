package server

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"regexp"
	"strings"
)

// ---------------------------------------------------------------------------
// Инжектор превью (Шаг 20a): доверенный скрипт инспектора отдаётся из
// Go/embed по зарезервированному пути и внедряется PreviewServer'ом в каждую
// HTML-страницу превью (127.0.0.1:8788) с криптографическим session_nonce.
// Скрипт донора в working/ не участвует: санитайзер (Шаг 09) удаляет все
// <script> донора, а зарезервированный путь имеет приоритет над файлами
// каталога превью.
// ---------------------------------------------------------------------------

// InjectorPath — зарезервированный путь отдачи инжектора (не путать со
// статикой working/: файл с таким именем в каталоге превью игнорируется).
const InjectorPath = "/__sf-injector.js"

// injectorScript — доверенный скрипт инспектора (контракт postMessage —
// в шапке файла и в PreviewMessage ниже).
//
//go:embed assets/injector.js
var injectorScript []byte

// Контракт сообщений postMessage (SPEC_v3.md §2.2, steps/20_*.md). Белый
// список жёсткий: любое иное значение type отбрасывается получателем.
const (
	// MsgSFSelect — клик по блоку sf-blk-NNN (переход перехвачен).
	MsgSFSelect = "SF_SELECT"
	// MsgSFHover — наведение курсора на блок.
	MsgSFHover = "SF_HOVER"
	// MsgSFViewportReady — инспектор в iframe готов к работе.
	MsgSFViewportReady = "SF_VIEWPORT_READY"
	// MsgSFTestState — команда редактора iframe'у протестировать состояние
	// sf-runtime.js (Шаг 23a): payload строго {type, nonce, state}, state —
	// "burger" | "tabs" | "modal" | "reset"; принимает инжектор ТОЛЬКО при
	// event.origin === editor-origin и event.source === parent.
	MsgSFTestState = "SF_TEST_STATE"
	// MsgSFStateResult — ответ инжектора редактору (Шаг 23a): payload
	// {type, nonce, state, found, active}; targetOrigin — editor-origin.
	MsgSFStateResult = "SF_STATE_RESULT"
)

// blockIDPattern — формат идентификатора блока: только sf-blk-NNN (3+ цифры,
// как в internal/indexer). Любой HTML/посторонний текст в blockId отбрасывается.
var blockIDPattern = regexp.MustCompile(`^sf-blk-[0-9]{3,}$`)

// nonceBytesLen — длина сессионного nonce (256 бит, crypto/rand).
const nonceBytesLen = 32

// newSessionNonce генерирует криптографический сессионный nonce
// (base64url без выравнивания) для инжектируемых страниц превью.
func newSessionNonce() (string, error) {
	buf := make([]byte, nonceBytesLen)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("server: генерация session_nonce: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// PreviewMessage — безопасный формат payload postMessage между превью-iframe
// (:8788) и редактором (:8787): только JSON-plain-структура фиксированных
// полей, без HTML и без произвольных вложенных значений. Поля blockId
// достаточно для идентификации блока; текст/разметка в канал НЕ передаются.
type PreviewMessage struct {
	Type    string `json:"type"`
	Nonce   string `json:"nonce"`
	BlockID string `json:"blockId,omitempty"`
}

// ParsePreviewMessage строго разбирает JSON payload (DisallowUnknownFields —
// посторонние поля отбрасываются) и валидирует его по контракту Шага 20.
func ParsePreviewMessage(data []byte) (PreviewMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var m PreviewMessage
	if err := dec.Decode(&m); err != nil {
		return PreviewMessage{}, fmt.Errorf("server: разбор сообщения превью: %w", err)
	}
	return m, nil
}

// ValidatePreviewMessage проверяет сообщение по правилам защиты канала:
//   - type — только белый список (SF_SELECT, SF_HOVER, SF_VIEWPORT_READY);
//   - nonce — непустой и совпадающий с sessionNonce сессии (constant-time);
//   - blockId — строго sf-blk-NNN для SF_SELECT/SF_HOVER и отсутствие для
//     SF_VIEWPORT_READY (запрет HTML-инъекций и мусора в канале).
//
// Проверка event.source (=== previewIframe.contentWindow) выполняется на
// стороне браузера (bridge.js, Шаг 20b): в Go-канале она эквивалентна
// привязке сообщения к конкретной сессии через nonce.
func ValidatePreviewMessage(m PreviewMessage, wantNonce string) error {
	switch m.Type {
	case MsgSFSelect, MsgSFHover, MsgSFViewportReady:
	default:
		return fmt.Errorf("server: тип сообщения %q вне белого списка", m.Type)
	}
	if wantNonce == "" || m.Nonce == "" ||
		subtle.ConstantTimeCompare([]byte(m.Nonce), []byte(wantNonce)) != 1 {
		return errors.New("server: nonce сообщения не совпадает с сессионным")
	}
	switch m.Type {
	case MsgSFSelect, MsgSFHover:
		if !blockIDPattern.MatchString(m.BlockID) {
			return fmt.Errorf("server: blockId %q не соответствует sf-blk-NNN", m.BlockID)
		}
	case MsgSFViewportReady:
		if m.BlockID != "" {
			return errors.New("server: SF_VIEWPORT_READY не должен нести blockId")
		}
	}
	return nil
}

// injectInjectorTag формирует тег подключения инжектора с nonce и origin
// редактора. Значения экранируются html.EscapeString (запрет attribute-инъекции;
// nonce — base64url, origin валидируется на входе NewPreviewServer).
func injectInjectorTag(nonce, apiOrigin string) string {
	return `<script src="` + InjectorPath + `" data-sf-nonce="` + html.EscapeString(nonce) +
		`" data-sf-parent-origin="` + html.EscapeString(apiOrigin) + `" defer></script>`
}

// InjectInjectorScript внедряет тег инжектора в HTML-документ превью:
// перед последним </body> (регистронезависимо), при его отсутствии — в конец
// документа. Повторная инжекция не выполняется (защита от двойного тега при
// прокси-переобработке). Пустой документ и absence nonce — без изменений.
func InjectInjectorScript(doc []byte, nonce, apiOrigin string) []byte {
	if len(bytes.TrimSpace(doc)) == 0 || nonce == "" || apiOrigin == "" {
		return doc
	}
	if bytes.Contains(doc, []byte(InjectorPath)) {
		return doc
	}
	tag := []byte(injectInjectorTag(nonce, apiOrigin))
	lower := bytes.ToLower(doc)
	if idx := bytes.LastIndex(lower, []byte("</body>")); idx >= 0 {
		out := make([]byte, 0, len(doc)+len(tag))
		out = append(out, doc[:idx]...)
		out = append(out, tag...)
		out = append(out, doc[idx:]...)
		return out
	}
	out := make([]byte, 0, len(doc)+len(tag))
	out = append(out, doc...)
	return append(out, tag...)
}

// isInjectablePreviewPath — путь кандидата на HTML-инжекцию: каталог (index
// отдаёт http.FileServer) или расширение .html/.htm. Статика (css/js/изображения)
// не буферизуется и не видоизменяется.
func isInjectablePreviewPath(path string) bool {
	if strings.HasSuffix(path, "/") {
		return true
	}
	lower := strings.ToLower(path)
	return strings.HasSuffix(lower, ".html") || strings.HasSuffix(lower, ".htm")
}
