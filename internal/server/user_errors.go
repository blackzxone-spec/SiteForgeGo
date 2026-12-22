package server

// user_errors.go — граница «серверная ошибка → UI» (шаг F3, WR-01/WR-18).
// Служебные префиксы внутренних пакетов Go («патчер:», «storage:»,
// «splitview:», «server:» и т.п.) и байтовые лимиты не должны утекать в
// пользовательские сообщения. Сами sentinel-сообщения (ErrRevisionConflict и
// прочие, используемые через errors.Is) НЕ меняются — санитизируется только
// текст на точке записи ответа (writeJSONErrorExtra, http.Error-ветки).

import (
	"fmt"
	"strings"

	"siteforge/internal/jobs"
)

// goStatusRU — русская метка статуса задачи для пользовательских сообщений
// (единый глоссарий WR-03): сырые enum в тексте ошибок не показываем.
func goStatusRU(status jobs.Status) string {
	switch status {
	case jobs.StatusRunning:
		return "выполняется"
	case jobs.StatusSucceeded:
		return "завершена"
	case jobs.StatusFailed:
		return "ошибка"
	case jobs.StatusCanceled:
		return "отменена"
	case jobs.StatusInterrupted:
		return "прервана"
	default:
		return string(status)
	}
}

// userErrorPrefixes — служебные префиксы пакетов, снимаемые с сообщений об
// ошибках на границе API (WR-01). Порядок не важен: снимается один
// совпадающий префикс в начале строки.
var userErrorPrefixes = []string{
	"патчер: ", "patcher: ", "splitview: ", "wizard: ", "seo: ",
	"ai-settings: ", "ai: ", "deploy: ", "storage: ", "server: ",
	"scraper: ", "jobs: ", "indexer: ", "formd: ", "config: ", "ssh: ",
}

// sanitizeUserMessage снимает служебный префикс пакета из сообщения об
// ошибке перед отправкой в UI. Сообщения без известного префикса
// возвращаются без изменений.
func sanitizeUserMessage(msg string) string {
	for _, prefix := range userErrorPrefixes {
		if strings.HasPrefix(msg, prefix) {
			return strings.TrimSpace(msg[len(prefix):])
		}
	}
	return msg
}

// humanBytes — человекочитаемый лимит размера (WR-18): «8 МиБ» вместо
// «8388608 байт». Кратные 1 МиБ/1 КиБ значения выводятся без остатка.
func humanBytes(n int64) string {
	switch {
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d МиБ", n/(1<<20))
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%d КиБ", n/(1<<10))
	default:
		return fmt.Sprintf("%d байт", n)
	}
}
