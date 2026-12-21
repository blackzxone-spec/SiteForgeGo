package formd

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/mail"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// defaultMaxBody — лимит тела запроса: заявка компактна, 8 KiB с запасом.
	defaultMaxBody = 8 << 10
	// honeypotField — скрытое поле-ловушка для ботов (в UI не отображается).
	honeypotField = "website"
)

// ErrConsentPD — отсутствие обязательного согласия на обработку ПДн.
var ErrConsentPD = errors.New("formd: не подтверждено согласие на обработку персональных данных")

// noticer — минимальный интерфейс уведомителя (Notifier из notifier.go или заглушка в тестах).
type noticer interface {
	Notify(*Submission)
}

// HandlerConfig — настройки обработчика.
type HandlerConfig struct {
	MaxBody    int64         // лимит тела запроса, байт (0 → defaultMaxBody)
	RateMax    int           // заявок на IP за окно (0 → 5)
	RateWindow time.Duration // окно rate-limit (0 → 10 минут)
	Notifier   noticer       // может быть nil (тогда только локальная запись)
}

// Handler — HTTP-обработчик POST /api/forms/submit.
type Handler struct {
	journal  *Journal
	rl       *rateLimiter
	maxBody  int64
	notifier noticer
}

// NewHandler создаёт обработчик; при нулевых значениях конфигурации
// применяются значения по умолчанию.
func NewHandler(j *Journal, cfg HandlerConfig) *Handler {
	if cfg.MaxBody <= 0 {
		cfg.MaxBody = defaultMaxBody
	}
	if cfg.RateMax <= 0 {
		cfg.RateMax = 5
	}
	if cfg.RateWindow <= 0 {
		cfg.RateWindow = 10 * time.Minute
	}
	return &Handler{
		journal:  j,
		rl:       newRateLimiter(cfg.RateMax, cfg.RateWindow),
		maxBody:  cfg.MaxBody,
		notifier: cfg.Notifier,
	}
}

// Close освобождает фоновые ресурсы обработчика (janitor rate-limit'а).
func (h *Handler) Close() { h.rl.stop() }

// ServeHTTP обрабатывает заявку: rate-limit → лимит/тип тела → honeypot →
// валидация → АТОМАРНАЯ ЛОКАЛЬНАЯ ЗАПИСЬ (до любых сетевых вызовов, 152-ФЗ)
// → постановка в очередь уведомлений. ПДн в логи и внешние каналы не выводятся.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": "error", "message": "метод не поддерживается"})
		return
	}

	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip == "" {
		ip = r.RemoteAddr
	}
	if !h.rl.allow(ip, time.Now()) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"status": "error", "message": "слишком много заявок, попробуйте позже"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.maxBody)
	var form formData
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
	switch mediaType {
	case "application/json":
		var body struct {
			Name       string `json:"name"`
			Phone      string `json:"phone"`
			Email      string `json:"email"`
			Message    string `json:"message"`
			Website    string `json:"website"` // honeypot
			ConsentPD  *bool  `json:"consent_pd"`
			ConsentAds *bool  `json:"consent_ads"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			h.writeBodyError(w, err)
			return
		}
		form = formData{
			Name: body.Name, Phone: body.Phone, Email: body.Email, Message: body.Message,
			Website: body.Website,
		}
		if body.ConsentPD != nil {
			form.ConsentPD = *body.ConsentPD
		}
		if body.ConsentAds != nil {
			form.ConsentAds = *body.ConsentAds
		}
	case "application/x-www-form-urlencoded":
		if err := r.ParseForm(); err != nil {
			h.writeBodyError(w, err)
			return
		}
		form = formData{
			Name:       r.FormValue("name"),
			Phone:      r.FormValue("phone"),
			Email:      r.FormValue("email"),
			Message:    r.FormValue("message"),
			Website:    r.FormValue(honeypotField),
			ConsentPD:  consentChecked(r.FormValue("consent_pd")),
			ConsentAds: consentChecked(r.FormValue("consent_ads")),
		}
	default:
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"status": "error", "message": "неподдерживаемый Content-Type"})
		return
	}

	// Honeypot: бот заполнил скрытое поле — тихий reject без сохранения,
	// без уведомления и без логирования (ответ как у успеха, чтобы не обучать спамера).
	if strings.TrimSpace(form.Website) != "" {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
		return
	}

	if err := form.validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": "error", "message": err.Error()})
		return
	}

	sub := &Submission{
		CreatedAt:  time.Now().UTC(),
		IP:         ip,
		Name:       strings.TrimSpace(form.Name),
		Phone:      strings.TrimSpace(form.Phone),
		Email:      strings.TrimSpace(form.Email),
		Message:    strings.TrimSpace(form.Message),
		ConsentPD:  form.ConsentPD,
		ConsentAds: form.ConsentAds,
	}
	// 152-ФЗ: сначала локальная запись, только потом какие-либо сетевые вызовы.
	id, err := h.journal.Append(sub)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"status": "error", "message": "не удалось сохранить заявку"})
		return
	}
	// 2. Уведомление — асинхронно и обезличенно по умолчанию (notifier.go).
	if h.notifier != nil {
		h.notifier.Notify(sub)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "id": id})
}

func (h *Handler) writeBodyError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"status": "error", "message": "тело запроса слишком большое"})
		return
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{"status": "error", "message": "некорректное тело запроса"})
}

// formData — нормализованные поля заявки до валидации.
type formData struct {
	Name, Phone, Email, Message, Website string
	ConsentPD, ConsentAds                bool
}

// consentChecked трактует значение чекбокса формы: отметка — «true»/«on»/«1».
func consentChecked(v string) bool {
	switch v {
	case "true", "on", "1":
		return true
	}
	return false
}

func (f formData) validate() error {
	if n := utf8.RuneCountInString(strings.TrimSpace(f.Name)); n < 2 || n > 100 {
		return errors.New("укажите имя (от 2 до 100 символов)")
	}
	if !validPhone(f.Phone) {
		return errors.New("укажите телефон в корректном формате")
	}
	if em := strings.TrimSpace(f.Email); em != "" {
		if len(em) > 254 {
			return errors.New("адрес email слишком длинный")
		}
		if _, err := mail.ParseAddress(em); err != nil {
			return errors.New("некорректный email")
		}
	}
	if n := utf8.RuneCountInString(f.Message); n > 2000 {
		return errors.New("сообщение слишком длинное (до 2000 символов)")
	}
	if !f.ConsentPD {
		return ErrConsentPD
	}
	return nil
}

// validPhone: 10–20 символов из цифр, пробелов и разделителей +()--, не менее 10 цифр.
func validPhone(s string) bool {
	digits := 0
	for _, r := range strings.TrimSpace(s) {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r == ' ' || r == '(' || r == ')' || r == '-' || r == '+':
		default:
			return false
		}
	}
	return digits >= 10 && len(strings.TrimSpace(s)) <= 20
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// rateLimiter — счётчик заявок на IP в скользящем окне с janitor'ом:
// записи автоматически удаляются, число записей ограничено maxEntries (защита от
// неограниченного роста при переборе IP). Ключ лимита — RemoteAddr запроса:
// выкладывайте formd напрямую либо ставьте лимит на уровне reverse-proxy
// (за прокси все клиенты делят один IP).
type rateLimiter struct {
	mu         sync.Mutex
	max        int
	window     time.Duration
	maxEntries int
	entries    map[string]*rateEntry
	done       chan struct{}
	stopOnce   sync.Once
}

type rateEntry struct {
	count    int
	resetAt  time.Time
	lastSeen time.Time
}

func newRateLimiter(max int, window time.Duration) *rateLimiter {
	rl := &rateLimiter{
		max:        max,
		window:     window,
		maxEntries: 4096,
		entries:    make(map[string]*rateEntry),
		done:       make(chan struct{}),
	}
	go rl.janitor()
	return rl
}

func (rl *rateLimiter) allow(ip string, now time.Time) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	e, ok := rl.entries[ip]
	if !ok || !now.Before(e.resetAt) {
		e = &rateEntry{resetAt: now.Add(rl.window)}
		rl.entries[ip] = e
		if len(rl.entries) > rl.maxEntries {
			rl.evictLeastRecentlySeenLocked()
		}
	}
	e.count++
	e.lastSeen = now
	return e.count <= rl.max
}

// evictLeastRecentlySeenLocked удаляет запись с самым давним обращением:
// вытеснение по «самому раннему resetAt» наказывало бы легитимных старых
// клиентов (их окно сбрасывалось бы раньше) — LRU по lastSeen честнее.
func (rl *rateLimiter) evictLeastRecentlySeenLocked() {
	var victimIP string
	var victimSeen time.Time
	for ip, e := range rl.entries {
		if victimIP == "" || e.lastSeen.Before(victimSeen) {
			victimIP, victimSeen = ip, e.lastSeen
		}
	}
	if victimIP != "" {
		delete(rl.entries, victimIP)
	}
}

func (rl *rateLimiter) janitor() {
	ticker := time.NewTicker(rl.window)
	defer ticker.Stop()
	for {
		select {
		case <-rl.done:
			return
		case now := <-ticker.C:
			rl.mu.Lock()
			for ip, e := range rl.entries {
				if !now.Before(e.resetAt) {
					delete(rl.entries, ip)
				}
			}
			rl.mu.Unlock()
		}
	}
}

func (rl *rateLimiter) stop() { rl.stopOnce.Do(func() { close(rl.done) }) }
