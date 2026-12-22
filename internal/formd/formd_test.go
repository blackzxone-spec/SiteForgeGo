package formd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testRemoteAddr = "203.0.113.7:54321"

// stubNotifier — перехватчик уведомлений для проверок без сети.
type stubNotifier struct {
	mu   sync.Mutex
	subs []*Submission
}

func (s *stubNotifier) Notify(sub *Submission) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subs = append(s.subs, sub)
}

func (s *stubNotifier) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.subs)
}

func newTestHandler(t *testing.T, cfg HandlerConfig) (*Handler, *Journal, *stubNotifier) {
	t.Helper()
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	stub := &stubNotifier{}
	if cfg.Notifier == nil {
		cfg.Notifier = stub
	}
	h := NewHandler(j, cfg)
	t.Cleanup(h.Close)
	return h, j, stub
}

func postForm(t *testing.T, h http.Handler, body string, contentType string, remoteAddr string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/forms/submit", strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	req.RemoteAddr = remoteAddr
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

const validBody = `{"name":"Иван Иванов","phone":"+7 900 123-45-67","email":"ivan@example.com","message":"Здравствуйте!","consent_pd":true}`

func savedApplications(t *testing.T, j *Journal) []string {
	t.Helper()
	ents, err := os.ReadDir(j.Dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var out []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "application-") {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestHoneypotSilentReject(t *testing.T) {
	h, j, stub := newTestHandler(t, HandlerConfig{})
	body := `{"name":"Бот Ботов","phone":"+7 900 000-00-00","website":"http://spam.example","consent_pd":true}`
	w := postForm(t, h, body, "application/json", testRemoteAddr)
	if w.Code != http.StatusOK {
		t.Fatalf("honeypot: код %d, ожидался 200 (тихий reject)", w.Code)
	}
	if apps := savedApplications(t, j); len(apps) != 0 {
		t.Errorf("honeypot: сохранено %v, ожидалось 0 заявок", apps)
	}
	if stub.count() != 0 {
		t.Errorf("honeypot: уведомлений %d, ожидалось 0", stub.count())
	}
}

func TestRateLimitPerIP(t *testing.T) {
	h, _, _ := newTestHandler(t, HandlerConfig{RateMax: 2, RateWindow: 10 * time.Minute})
	for i := 1; i <= 2; i++ {
		w := postForm(t, h, validBody, "application/json", testRemoteAddr)
		if w.Code != http.StatusOK {
			t.Fatalf("заявка %d: код %d, ожидался 200", i, w.Code)
		}
	}
	w := postForm(t, h, validBody, "application/json", testRemoteAddr)
	if w.Code != http.StatusTooManyRequests {
		t.Errorf("третья заявка: код %d, ожидался 429", w.Code)
	}
	// Другой IP не затронут лимитом первого.
	w = postForm(t, h, validBody, "application/json", "198.51.100.9:1111")
	if w.Code != http.StatusOK {
		t.Errorf("иной IP: код %d, ожидался 200", w.Code)
	}
}

func TestRateLimiterMapBounded(t *testing.T) {
	rl := newRateLimiter(5, time.Minute)
	defer rl.stop()
	now := time.Now()
	for i := 0; i < 5000; i++ {
		rl.allow(fmt.Sprintf("10.%d.%d.%d", i>>16, i>>8&255, i&255), now)
	}
	rl.mu.Lock()
	n := len(rl.entries)
	rl.mu.Unlock()
	if n > rl.maxEntries {
		t.Errorf("размер map %d > maxEntries %d (утечка памяти при переборе IP)", n, rl.maxEntries)
	}
}

func TestConsentPDRequired(t *testing.T) {
	h, j, stub := newTestHandler(t, HandlerConfig{})
	body := `{"name":"Иван Иванов","phone":"+7 900 123-45-67","consent_pd":false}`
	w := postForm(t, h, body, "application/json", testRemoteAddr)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("без согласия ПДн: код %d, ожидался 400", w.Code)
	}
	if apps := savedApplications(t, j); len(apps) != 0 {
		t.Errorf("без согласия ПДн сохранено %v", apps)
	}
	if stub.count() != 0 {
		t.Errorf("без согласия ПДн отправлено уведомлений: %d", stub.count())
	}
}

func TestConsentAdsOptional(t *testing.T) {
	h, j, _ := newTestHandler(t, HandlerConfig{})
	// Рекламный чекбокс отсутствует — заявка всё равно принимается.
	w := postForm(t, h, validBody, "application/json", testRemoteAddr)
	if w.Code != http.StatusOK {
		t.Fatalf("без рекламного чекбокса: код %d, ожидался 200", w.Code)
	}
	apps := savedApplications(t, j)
	if len(apps) != 1 {
		t.Fatalf("сохранено %v, ожидалась 1 заявка", apps)
	}
	data, err := os.ReadFile(filepath.Join(j.Dir, apps[0]))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var sub Submission
	if err := json.Unmarshal(data, &sub); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if !sub.ConsentPD {
		t.Error("consent_pd не сохранён как true")
	}
	if sub.ConsentAds {
		t.Error("consent_ads не должен быть true без чекбокса")
	}
	if sub.Name != "Иван Иванов" || sub.Phone != "+7 900 123-45-67" {
		t.Errorf("поля заявки сохранены некорректно: %+v", sub)
	}
}

func TestFormURLEncodedAccepted(t *testing.T) {
	h, j, _ := newTestHandler(t, HandlerConfig{})
	body := "name=Иван+Иванов&phone=%2B7+900+123-45-67&consent_pd=on"
	w := postForm(t, h, body, "application/x-www-form-urlencoded", testRemoteAddr)
	if w.Code != http.StatusOK {
		t.Fatalf("form-urlencoded: код %d, ожидался 200", w.Code)
	}
	if apps := savedApplications(t, j); len(apps) != 1 {
		t.Errorf("сохранено %v, ожидалась 1 заявка", apps)
	}
}

func TestContentTypeAndBodyLimit(t *testing.T) {
	h, _, _ := newTestHandler(t, HandlerConfig{MaxBody: 256})
	w := postForm(t, h, validBody, "text/plain", testRemoteAddr)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain: код %d, ожидался 415", w.Code)
	}
	big := `{"name":"` + strings.Repeat("ы", 512) + `","consent_pd":true}`
	w = postForm(t, h, big, "application/json", testRemoteAddr)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("перелим тела: код %d, ожидался 413", w.Code)
	}
}

// TestEmptyBodyRejected — пустое тело заявки (RC-6): JSON без тела — ошибка
// декодирования (EOF → 400), form-urlencoded без полей — ошибка валидации
// (пустое имя → 400); в обоих случаях запись в журнал и уведомление отсутствуют.
func TestEmptyBodyRejected(t *testing.T) {
	h, j, stub := newTestHandler(t, HandlerConfig{})
	if w := postForm(t, h, "", "application/json", testRemoteAddr); w.Code != http.StatusBadRequest {
		t.Errorf("пустое JSON-тело: код %d, ожидался 400: %s", w.Code, w.Body.String())
	}
	if w := postForm(t, h, "", "application/x-www-form-urlencoded", testRemoteAddr); w.Code != http.StatusBadRequest {
		t.Errorf("пустое form-urlencoded тело: код %d, ожидался 400: %s", w.Code, w.Body.String())
	}
	if apps := savedApplications(t, j); len(apps) != 0 {
		t.Errorf("сохранено %v, ожидалось 0 заявок", apps)
	}
	if stub.count() != 0 {
		t.Errorf("уведомлений %d, ожидалось 0", stub.count())
	}
}

// TestEmptyFormObjectRejected (RC-6): formd {} — JSON-тело с пустым объектом
// декодируется успешно, но все поля пусты: заявка отклоняется валидацией имени
// (400, текст об имени); запись в журнал и уведомление отсутствуют.
func TestEmptyFormObjectRejected(t *testing.T) {
	h, j, stub := newTestHandler(t, HandlerConfig{})
	w := postForm(t, h, `{}`, "application/json", testRemoteAddr)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("formd {}: код %d, ожидался 400: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "имя") {
		t.Errorf("formd {}: в ответе нет указания на ошибку имени: %s", w.Body.String())
	}
	if apps := savedApplications(t, j); len(apps) != 0 {
		t.Errorf("formd {}: сохранено %v, ожидалось 0 заявок", apps)
	}
	if stub.count() != 0 {
		t.Errorf("formd {}: уведомлений %d, ожидалось 0", stub.count())
	}
}

// TestBareRequestNoContentType (RC-6): «голая» заявка — POST без
// Content-Type и multipart-отправка формы: медиатип пустой/неизвестен →
// 415 до разбора тела; журнал и уведомления не затрагиваются.
func TestBareRequestNoContentType(t *testing.T) {
	h, j, stub := newTestHandler(t, HandlerConfig{})
	req := httptest.NewRequest(http.MethodPost, "/api/forms/submit", strings.NewReader(validBody))
	req.RemoteAddr = testRemoteAddr // Content-Type не установлен — bare-запрос
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("POST без Content-Type: код %d, ожидался 415: %s", w.Code, w.Body.String())
	}
	w = postForm(t, h, "--boundary--\r\n",
		"multipart/form-data; boundary=boundary", testRemoteAddr)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("multipart/form-data: код %d, ожидался 415: %s", w.Code, w.Body.String())
	}
	if apps := savedApplications(t, j); len(apps) != 0 {
		t.Errorf("сохранено %v, ожидалось 0 заявок", apps)
	}
	if stub.count() != 0 {
		t.Errorf("уведомлений %d, ожидалось 0", stub.count())
	}
}

func TestSavedWhenExternalChannelsDown(t *testing.T) {
	dir := t.TempDir()
	j, err := NewJournal(dir)
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	// Внешние каналы заведомо недоступны: закрытый порт на localhost.
	n := NewNotifier(NotifierConfig{
		SMTP:          SMTPConfig{Host: "127.0.0.1", Port: 1, From: "formd@example.com", To: []string{"owner@example.com"}},
		Telegram:      TelegramConfig{BotToken: "token", ChatID: "chat", APIBase: "http://127.0.0.1:1"},
		RetryAttempts: 2,
		RetryBackoff:  time.Millisecond,
	})
	h := NewHandler(j, HandlerConfig{Notifier: n})
	defer h.Close()

	w := postForm(t, h, validBody, "application/json", testRemoteAddr)
	if w.Code != http.StatusOK {
		t.Fatalf("при недоступных внешних каналах: код %d, ожидался 200", w.Code)
	}
	n.Close() // ждём drain очереди с ретраями

	apps := savedApplications(t, j)
	if len(apps) != 1 {
		t.Fatalf("заявка не сохранена локально: %v", apps)
	}
	drops, fails := n.Stats()
	if fails == 0 {
		t.Error("ожидался ненулевой счётчик неуспешных доставок при недоступных каналах")
	}
	if drops != 0 {
		t.Errorf("дропы %d при пустой очереди", drops)
	}
}

func TestAnonymizedNotificationByDefault(t *testing.T) {
	n := &Notifier{cfg: NotifierConfig{
		SMTP:     SMTPConfig{Host: "smtp.test", From: "formd@example.com", To: []string{"owner@example.com"}},
		Telegram: TelegramConfig{BotToken: "tok", ChatID: "chat"},
	}}
	var gotSubject, gotEmailBody, gotTGText string
	n.emailFn = func(_ context.Context, _ SMTPConfig, subject, body string) error {
		gotSubject, gotEmailBody = subject, body
		return nil
	}
	n.tgFn = func(_ context.Context, _ TelegramConfig, text string) error {
		gotTGText = text
		return nil
	}
	n.deliver(&Submission{ID: 42, Name: "Иван Иванов", Phone: "+7 900 123-45-67", Email: "ivan@example.com", Message: "Секрет"})

	for name, text := range map[string]string{"email": gotEmailBody, "telegram": gotTGText} {
		if !strings.Contains(text, "Новая заявка №42") || !strings.Contains(text, "детали в локальной базе") {
			t.Errorf("%s: обезличенный текст не найден: %q", name, text)
		}
		for _, pii := range []string{"Иван Иванов", "+7 900 123-45-67", "ivan@example.com", "Секрет"} {
			if strings.Contains(text, pii) {
				t.Errorf("%s: утечка ПДн %q в обезличенном уведомлении", name, pii)
			}
		}
	}
	if gotSubject != "Новая заявка №42" {
		t.Errorf("subject = %q", gotSubject)
	}
}

func TestFullTransferIncludesPIIOnlyWhenEnabled(t *testing.T) {
	n := &Notifier{cfg: NotifierConfig{FullTransfer: true}}
	text := n.messageText(&Submission{ID: 7, Name: "Иван Иванов", Phone: "+7 900 123-45-67"})
	if !strings.Contains(text, "Иван Иванов") || !strings.Contains(text, "+7 900 123-45-67") {
		t.Errorf("FullTransfer=true не передал ПДн: %q", text)
	}
	n.cfg.FullTransfer = false
	text = n.messageText(&Submission{ID: 7, Name: "Иван Иванов", Phone: "+7 900 123-45-67"})
	if strings.Contains(text, "Иван Иванов") {
		t.Errorf("FullTransfer=false утекает ПДн: %q", text)
	}
}

func TestSMTPHeaderInjectionRejected(t *testing.T) {
	cfg := SMTPConfig{Host: "127.0.0.1", Port: 25, From: "x@y\r\nBcc: evil@target.com", To: []string{"owner@example.com"}}
	err := sendEmail(context.Background(), cfg, "Subject", "body")
	if err == nil || !strings.Contains(err.Error(), "CRLF") {
		t.Fatalf("инъекция в From: err = %v, ожидалась ошибка CRLF", err)
	}
	cfg = SMTPConfig{Host: "127.0.0.1", Port: 25, From: "x@y", To: []string{"owner@example.com"}}
	err = sendEmail(context.Background(), cfg, "Новая заявка\r\nBcc: evil", "body")
	if err == nil || !strings.Contains(err.Error(), "CRLF") {
		t.Fatalf("инъекция в Subject: err = %v, ожидалась ошибка CRLF", err)
	}
}

func TestJournalPermissionsAndNumbering(t *testing.T) {
	dir := t.TempDir()
	j, err := NewJournal(dir)
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	id, err := j.Append(&Submission{Name: "Тест", Phone: "+7 900 000-00-00", ConsentPD: true})
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if id != 1 {
		t.Errorf("первый номер = %d, ожидался 1", id)
	}
	di, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("Stat dir: %v", err)
	}
	if di.Mode().Perm() != 0o700 {
		t.Errorf("права каталога %o, ожидалось 0700", di.Mode().Perm())
	}
	fi, err := os.Stat(filepath.Join(dir, "application-000001.json"))
	if err != nil {
		t.Fatalf("Stat файла заявки: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("права файла %o, ожидалось 0600", fi.Mode().Perm())
	}
	// После «рестарта» нумерация продолжается, номера не переиспользуются.
	j2, err := NewJournal(dir)
	if err != nil {
		t.Fatalf("NewJournal (reopen): %v", err)
	}
	id2, err := j2.Append(&Submission{Name: "Тест 2", Phone: "+7 900 000-00-01", ConsentPD: true})
	if err != nil {
		t.Fatalf("Append (reopen): %v", err)
	}
	if id2 != 2 {
		t.Errorf("второй номер = %d, ожидался 2", id2)
	}
}

func TestHandlerMethodNotAllowed(t *testing.T) {
	h, _, _ := newTestHandler(t, HandlerConfig{})
	req := httptest.NewRequest(http.MethodGet, "/api/forms/submit", nil)
	req.RemoteAddr = testRemoteAddr
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: код %d, ожидался 405", w.Code)
	}
}

// Проверка отсутствия частичной записи: после успешных Append временных
// файлов не остаётся, файл — валидный JSON.
func TestNoPartialWriteArtifacts(t *testing.T) {
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	for i := 1; i <= 3; i++ {
		if _, err := j.Append(&Submission{Name: "Тест", Phone: "+7 900 000-00-00", ConsentPD: true}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	ents, _ := os.ReadDir(j.Dir)
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("остался временный файл %s (частичная запись)", e.Name())
		}
	}
	data, err := os.ReadFile(filepath.Join(j.Dir, "application-000003.json"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !json.Valid(bytes.TrimSpace(data)) {
		t.Error("файл заявки не является валидным JSON")
	}
}

// Ревью 25a п.1: best-effort counter мог устареть — восстановление номера
// обязано брать max(counter, скан каталога), иначе заявка затрётся.
func TestStaleCounterRecoveredByScan(t *testing.T) {
	dir := t.TempDir()
	j, err := NewJournal(dir)
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	if _, err := j.Append(&Submission{Name: "Первая", Phone: "+7 900 000-00-00", ConsentPD: true}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	// Имитация сбоя записи counter: откатываем счётчик к устаревшему значению.
	if err := os.WriteFile(filepath.Join(dir, "counter"), []byte("0\n"), 0o600); err != nil {
		t.Fatalf("WriteFile counter: %v", err)
	}
	j2, err := NewJournal(dir)
	if err != nil {
		t.Fatalf("NewJournal (reopen): %v", err)
	}
	id, err := j2.Append(&Submission{Name: "Вторая", Phone: "+7 900 000-00-01", ConsentPD: true})
	if err != nil {
		t.Fatalf("Append (reopen): %v", err)
	}
	if id != 2 {
		t.Errorf("номер = %d, ожидалось 2 (скан должен перебить устаревший counter)", id)
	}
	// Первая заявка не затёрта.
	data, err := os.ReadFile(filepath.Join(dir, "application-000001.json"))
	if err != nil {
		t.Fatalf("заявка №1 пропала: %v", err)
	}
	if !strings.Contains(string(data), "Первая") {
		t.Error("заявка №1 перезаписана чужими данными")
	}
}

// Ревью 25a п.2: даже при коллизии номеров Append не затирает существующий файл.
func TestAppendCollisionGuard(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "application-000001.json"), []byte(`{"id":1}`), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	j := &Journal{Dir: dir, n: 0} // нумерация намеренно устарела
	id, err := j.Append(&Submission{Name: "Тест", Phone: "+7 900 000-00-00", ConsentPD: true})
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if id != 2 {
		t.Errorf("коллизийный guard: id = %d, ожидалось 2", id)
	}
}

// Ревью 25a п.3: Notify после Close не должен паниковать (send on closed channel).
func TestNotifyAfterCloseNoPanic(t *testing.T) {
	n := NewNotifier(NotifierConfig{})
	n.Close()
	n.Notify(&Submission{ID: 1}) // не должно быть panic
	drops, _ := n.Stats()
	if drops != 1 {
		t.Errorf("drops = %d, ожидался 1", drops)
	}
}

// Ревью 25a п.6: при FullTransfer=true каналы открытого текста пропускаются.
func TestFullTransferBlocksInsecureChannels(t *testing.T) {
	n := &Notifier{cfg: NotifierConfig{
		FullTransfer: true,
		WebhookURL:   "http://example.com/hook",
		Telegram:     TelegramConfig{BotToken: "tok", ChatID: "chat", APIBase: "http://api.test"},
	}}
	hookCalled, tgCalled := false, false
	n.hookFn = func(_ context.Context, _, _ string) error { hookCalled = true; return nil }
	n.tgFn = func(_ context.Context, _ TelegramConfig, _ string) error { tgCalled = true; return nil }
	n.deliver(&Submission{ID: 1, Name: "Иван", Phone: "+7 900 000-00-00"})
	if hookCalled || tgCalled {
		t.Error("при FullTransfer http-каналы не должны вызываться")
	}
	if _, fails := n.Stats(); fails != 2 {
		t.Errorf("fails = %d, ожидалось 2 (пропущенных небезопасных канала)", fails)
	}
	// Тот же вебхук по https — разрешён.
	n.cfg.WebhookURL = "https://example.com/hook"
	n.cfg.Telegram.APIBase = "https://api.test"
	hookCalled, tgCalled = false, false
	n.deliver(&Submission{ID: 2, Name: "Иван", Phone: "+7 900 000-00-00"})
	if !hookCalled || !tgCalled {
		t.Error("https-каналы при FullTransfer должны вызываться")
	}
}
