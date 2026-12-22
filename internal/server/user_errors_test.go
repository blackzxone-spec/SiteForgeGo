package server

// user_errors_test.go — граница «серверная ошибка → UI» (шаг F3, WR-01/WR-18):
// конверт ошибок не содержит служебных префиксов пакетов, лимиты читаемы.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSanitizeUserMessageStripsPrefixes(t *testing.T) {
	cases := []struct{ in, want string }{
		{"патчер: конфликт ревизий base_rev", "конфликт ревизий base_rev"},
		{"storage: не удалось создать каталог", "не удалось создать каталог"},
		{"server: потоковая отправка не поддерживается", "потоковая отправка не поддерживается"},
		{"ai-settings: проверка соединения не выполнена", "проверка соединения не выполнена"},
		{"splitview: донорский снапшот отсутствует", "донорский снапшот отсутствует"},
		{"обычное сообщение без префикса", "обычное сообщение без префикса"},
	}
	for _, c := range cases {
		if got := sanitizeUserMessage(c.in); got != c.want {
			t.Errorf("sanitizeUserMessage(%q) = %q, хочу %q", c.in, got, c.want)
		}
	}
}

func TestWriteJSONErrorEnvelopeNoPackagePrefix(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSONError(rec, http.StatusBadRequest, "server: не удалось прочитать запрос")
	body := rec.Body.String()
	for _, forbidden := range []string{"патчер:", "server:", "storage:", "splitview:", "wizard:"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("конверт ошибки содержит префикс %q: %s", forbidden, body)
		}
	}
	if !strings.Contains(body, "не удалось прочитать запрос") {
		t.Errorf("конверт ошибки потерял полезный текст: %s", body)
	}
	if rec.Code != http.StatusBadRequest {
		t.Errorf("статус = %d, хочу 400", rec.Code)
	}
}

func TestHumanBytes(t *testing.T) {
	cases := []struct {
		n    int64
		want string
	}{
		{8 << 20, "8 МиБ"},
		{1 << 20, "1 МиБ"},
		{4 << 10, "4 КиБ"},
		{9437184, "9 МиБ"},
		{512, "512 байт"},
	}
	for _, c := range cases {
		if got := humanBytes(c.n); got != c.want {
			t.Errorf("humanBytes(%d) = %q, хочу %q", c.n, got, c.want)
		}
	}
}

func TestGoStatusRU(t *testing.T) {
	if got := goStatusRU("succeeded"); got != "завершена" {
		t.Errorf("goStatusRU(succeeded) = %q", got)
	}
	if got := goStatusRU("unknown-enum"); got != "unknown-enum" {
		t.Errorf("неизвестный enum оставлен как есть: %q", got)
	}
}
