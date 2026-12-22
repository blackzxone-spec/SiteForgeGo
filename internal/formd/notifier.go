package formd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/smtp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SMTPConfig — параметры основного канала уведомлений (Email).
type SMTPConfig struct {
	Host     string
	Port     int
	Username string
	Password string
	From     string
	To       []string
	StartTLS bool
}

// TelegramConfig — параметры дополнительного канала. APIBase переопределяется
// в тестах; по умолчанию боевой api.telegram.org.
type TelegramConfig struct {
	BotToken string
	ChatID   string
	APIBase  string // пусто → https://api.telegram.org
}

// NotifierConfig — конфигурация уведомителя. FullTransfer=false (по умолчанию) —
// внешние каналы получают ТОЛЬКО обезличенный текст («Новая заявка №N, детали
// в локальной базе»); true — владелец явно разрешил передачу ПДн вовне.
type NotifierConfig struct {
	SMTP          SMTPConfig
	Telegram      TelegramConfig
	WebhookURL    string
	FullTransfer  bool
	QueueSize     int           // размер очереди (0 → 64)
	RetryAttempts int           // попыток на канал (0 → 3)
	RetryBackoff  time.Duration // базовая пауза ретрая (0 → 1s)
}

// permanentError помечает ошибку доставки, повтор которой бессмыслен:
// клиентская ошибка 4xx, кроме 429 (исчерпание лимита — единственное
// исключение, P3-6). Текст ошибки сохраняется без изменений.
type permanentError struct{ error }

func (e permanentError) Unwrap() error { return e.error }

// isPermanentStatus — 4xx, кроме 429: повтор запроса заведомо бесполезен.
func isPermanentStatus(code int) bool {
	return code >= 400 && code < 500 && code != http.StatusTooManyRequests
}

// Notifier — асинхронная очередь внешних уведомлений с ретраями. Notify
// никогда не блокирует вызывающего: при переполнении очереди заявка отбрасывается
// из уведомления (локальная запись уже выполнена) и учитывается в Drops().
type Notifier struct {
	cfg    NotifierConfig
	queue  chan *Submission
	drops  atomic.Int64
	fails  atomic.Int64
	wg     sync.WaitGroup
	closeM sync.Once
	// closeMu защищает от гонки Notify/Close: отправка в закрытый канал — panic.
	// Close держит write-локу на время close(queue), поэтому отправитель либо
	// успевает отправить под RLock, либо видит closed и дропает.
	closeMu sync.RWMutex
	closed  bool

	// Точки подмены для тестов.
	emailFn func(ctx context.Context, cfg SMTPConfig, subject, body string) error
	tgFn    func(ctx context.Context, cfg TelegramConfig, text string) error
	hookFn  func(ctx context.Context, url, text string) error
}

// NewNotifier создаёт уведомитель и запускает воркер очереди.
func NewNotifier(cfg NotifierConfig) *Notifier {
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 64
	}
	if cfg.RetryAttempts <= 0 {
		cfg.RetryAttempts = 3
	}
	if cfg.RetryBackoff <= 0 {
		cfg.RetryBackoff = time.Second
	}
	if cfg.Telegram.APIBase == "" {
		cfg.Telegram.APIBase = "https://api.telegram.org"
	}
	n := &Notifier{cfg: cfg, queue: make(chan *Submission, cfg.QueueSize)}
	if n.emailFn == nil {
		n.emailFn = sendEmail
	}
	if n.tgFn == nil {
		n.tgFn = sendTelegram
	}
	if n.hookFn == nil {
		n.hookFn = postWebhook
	}
	n.wg.Add(1)
	go n.worker()
	return n
}

// Notify ставит заявку в очередь без блокировки; при переполнении или после
// Close — дроп (локальная запись уже выполнена).
func (n *Notifier) Notify(sub *Submission) {
	n.closeMu.RLock()
	defer n.closeMu.RUnlock()
	if n.closed {
		n.drops.Add(1)
		return
	}
	select {
	case n.queue <- sub:
	default:
		n.drops.Add(1)
	}
}

// Close закрывает очередь и даёт воркеру дренировать остаток заявок.
func (n *Notifier) Close() {
	n.closeM.Do(func() {
		n.closeMu.Lock()
		n.closed = true
		close(n.queue)
		n.closeMu.Unlock()
		n.wg.Wait()
	})
}

// Stats — счётчики дропов (переполнение очереди) и неуспешных доставок.
func (n *Notifier) Stats() (drops, fails int64) {
	return n.drops.Load(), n.fails.Load()
}

func (n *Notifier) worker() {
	defer n.wg.Done()
	for sub := range n.queue {
		n.deliver(sub)
	}
}

func (n *Notifier) deliver(sub *Submission) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	text := n.messageText(sub)
	subject := fmt.Sprintf("Новая заявка №%d", sub.ID)

	// При FullTransfer ПДн уходят вовне: каналы открытого текста (http://,
	// SMTP без StartTLS) для них запрещены — такой канал пропускается.
	secure := !n.cfg.FullTransfer

	if n.cfg.SMTP.Host != "" && len(n.cfg.SMTP.To) > 0 {
		if !secure && !n.cfg.SMTP.StartTLS {
			n.fails.Add(1)
		} else {
			n.withRetries(ctx, func(ctx context.Context) error {
				return n.emailFn(ctx, n.cfg.SMTP, subject, text)
			})
		}
	}
	if n.cfg.Telegram.BotToken != "" && n.cfg.Telegram.ChatID != "" {
		if !secure && !strings.HasPrefix(n.cfg.Telegram.APIBase, "https://") {
			n.fails.Add(1)
		} else {
			n.withRetries(ctx, func(ctx context.Context) error {
				return n.tgFn(ctx, n.cfg.Telegram, text)
			})
		}
	}
	if n.cfg.WebhookURL != "" {
		if !secure && !strings.HasPrefix(n.cfg.WebhookURL, "https://") {
			n.fails.Add(1)
		} else {
			n.withRetries(ctx, func(ctx context.Context) error {
				return n.hookFn(ctx, n.cfg.WebhookURL, text)
			})
		}
	}
}

// messageText формирует текст уведомления: по умолчанию строго обезличенный,
// ПДн добавляются только при явно включённом FullTransfer.
func (n *Notifier) messageText(sub *Submission) string {
	base := fmt.Sprintf("Новая заявка №%d, детали в локальной базе", sub.ID)
	if !n.cfg.FullTransfer {
		return base
	}
	var b strings.Builder
	b.WriteString(base)
	b.WriteString("\nИмя: ")
	b.WriteString(sub.Name)
	b.WriteString("\nТелефон: ")
	b.WriteString(sub.Phone)
	if sub.Email != "" {
		b.WriteString("\nEmail: ")
		b.WriteString(sub.Email)
	}
	if sub.Message != "" {
		b.WriteString("\nСообщение: ")
		b.WriteString(sub.Message)
	}
	return b.String()
}

func (n *Notifier) withRetries(ctx context.Context, fn func(context.Context) error) {
	attempts := n.cfg.RetryAttempts
	if attempts < 1 {
		attempts = 1 // защита от ручного конструирования Notifier с нулевой конфигурацией
	}
	var err error
	for attempt := 1; attempt <= attempts; attempt++ {
		if ctx.Err() != nil {
			break
		}
		if err = fn(ctx); err == nil {
			return
		}
		var pe permanentError
		if errors.As(err, &pe) {
			break // 4xx кроме 429: не зацикливаемся на постоянных ошибках (P3-6)
		}
		if attempt < attempts {
			// Линейная пауза с равным джиттером (P3-6): RetryBackoff*attempt
			// равномерно в [d/2, d].
			d := n.cfg.RetryBackoff * time.Duration(attempt)
			half := d / 2
			d = half + time.Duration(rand.Int64N(int64(half)+1))
			select {
			case <-ctx.Done():
			case <-time.After(d):
			}
		}
	}
	if err != nil {
		n.fails.Add(1)
	}
}

// sendEmail отправляет письмо через net/smtp. Заголовки From/To/Subject
// проходят проверку на CRLF (защита от header injection) до всякого диала.
func sendEmail(ctx context.Context, cfg SMTPConfig, subject, body string) error {
	for _, v := range append([]string{cfg.From, subject}, cfg.To...) {
		if strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("formd: недопустимые символы CRLF в заголовках письма")
		}
	}
	addr := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port))
	var auth smtp.Auth
	if cfg.Username != "" {
		auth = smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)
	}
	data := bytes.Buffer{}
	fmt.Fprintf(&data, "From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n%s\r\n",
		cfg.From, strings.Join(cfg.To, ", "), subject, body)

	if !cfg.StartTLS {
		return smtp.SendMail(addr, auth, cfg.From, cfg.To, data.Bytes())
	}
	conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	c, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		return err
	}
	defer c.Quit()
	if err := c.Hello("formd"); err != nil {
		return err
	}
	if err := c.StartTLS(nil); err != nil {
		return err
	}
	if auth != nil {
		if err := c.Auth(auth); err != nil {
			return err
		}
	}
	if err := c.Mail(cfg.From); err != nil {
		return err
	}
	for _, to := range cfg.To {
		if err := c.Rcpt(to); err != nil {
			return err
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(data.Bytes()); err != nil {
		return err
	}
	return w.Close()
}

func sendTelegram(ctx context.Context, cfg TelegramConfig, text string) error {
	payload, _ := json.Marshal(map[string]string{"chat_id": cfg.ChatID, "text": text})
	url := fmt.Sprintf("%s/bot%s/sendMessage", strings.TrimRight(cfg.APIBase, "/"), cfg.BotToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("formd: telegram API вернул %d", resp.StatusCode)
		if isPermanentStatus(resp.StatusCode) {
			return permanentError{err}
		}
		return err
	}
	return nil
}

func postWebhook(ctx context.Context, url, text string) error {
	payload, _ := json.Marshal(map[string]any{"text": text})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := fmt.Errorf("formd: вебхук вернул %d", resp.StatusCode)
		if isPermanentStatus(resp.StatusCode) {
			return permanentError{err}
		}
		return err
	}
	return nil
}

func httpClient() *http.Client {
	return &http.Client{Timeout: 10 * time.Second}
}
