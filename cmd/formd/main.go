// Command formd — лёгкий бинарник приёма заявок с продакшн-сайта (152-ФЗ).
// Конфигурация только через флаги и переменные окружения (без захардкоженных
// секретов);shutdown корректный: SIGINT/SIGTERM → Shutdown сервера → Close очереди уведомлений.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"siteforge/internal/formd"
)

type config struct {
	addr       string
	dataDir    string
	maxBody    int64
	rateMax    int
	rateWindow time.Duration
	notify     formd.NotifierConfig
}

// loadConfig собирает конфигурацию: флаг имеет приоритет над переменной
// окружения, затем значения по умолчанию. Секреты читаются только из env.
func loadConfig(args []string, getenv func(string) string) (config, error) {
	fs := flag.NewFlagSet("formd", flag.ContinueOnError)
	var (
		addr       = fs.String("addr", envOr(getenv, "FORMD_ADDR", "127.0.0.1:8790"), "адрес слушателя host:port")
		dataDir    = fs.String("data", envOr(getenv, "FORMD_DATA_DIR", "./data/formd"), "каталог локального журнала заявок (0700)")
		maxBody    = fs.Int64("max-body", int64(envInt(getenv, "FORMD_MAX_BODY", 8<<10)), "лимит тела запроса, байт")
		rateMax    = fs.Int("rate-max", envInt(getenv, "FORMD_RATE_MAX", 5), "заявок на IP за окно")
		rateWindow = fs.Duration("rate-window", durationOr(getenv, "FORMD_RATE_WINDOW", 10*time.Minute), "окно rate-limit")
	)
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}

	cfg := config{
		addr:       *addr,
		dataDir:    *dataDir,
		maxBody:    *maxBody,
		rateMax:    *rateMax,
		rateWindow: *rateWindow,
	}
	cfg.notify = formd.NotifierConfig{
		SMTP: formd.SMTPConfig{
			Host:     getenv("FORMD_SMTP_HOST"),
			Port:     envInt(getenv, "FORMD_SMTP_PORT", 587),
			Username: getenv("FORMD_SMTP_USER"),
			Password: getenv("FORMD_SMTP_PASS"),
			From:     getenv("FORMD_SMTP_FROM"),
			To:       splitCSV(getenv("FORMD_SMTP_TO")),
			StartTLS: envBool(getenv, "FORMD_SMTP_STARTTLS"),
		},
		Telegram: formd.TelegramConfig{
			BotToken: getenv("FORMD_TG_TOKEN"),
			ChatID:   getenv("FORMD_TG_CHAT"),
			APIBase:  getenv("FORMD_TG_API"),
		},
		WebhookURL: getenv("FORMD_WEBHOOK_URL"),
		// Полная передача ПДн вовне — только по явной команде владельца.
		FullTransfer: envBool(getenv, "FORMD_FULL_TRANSFER"),
	}
	return cfg, nil
}

func run(args []string, getenv func(string) string) error {
	cfg, err := loadConfig(args, getenv)
	if err != nil {
		return err
	}

	journal, err := formd.NewJournal(cfg.dataDir)
	if err != nil {
		return err
	}
	notifier := formd.NewNotifier(cfg.notify)
	handler := formd.NewHandler(journal, formd.HandlerConfig{
		MaxBody:    cfg.maxBody,
		RateMax:    cfg.rateMax,
		RateWindow: cfg.rateWindow,
		Notifier:   notifier,
	})
	defer handler.Close()

	mux := http.NewServeMux()
	mux.Handle("/api/forms/submit", handler)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})

	srv := &http.Server{
		Addr:              cfg.addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	listener, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return fmt.Errorf("formd: не удалось слушать %s: %w", cfg.addr, err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(listener) }()
	log.Printf("formd: приём заявок на http://%s, журнал %s", listener.Addr(), cfg.dataDir)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(stop)

	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			notifier.Close()
			return fmt.Errorf("formd: сервер остановлен с ошибкой: %w", err)
		}
	case <-stop:
		log.Print("formd: получен сигнал остановки")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		notifier.Close()
		return fmt.Errorf("formd: некорректный shutdown: %w", err)
	}
	notifier.Close()
	drops, fails := notifier.Stats()
	log.Printf("formd: остановлен; дропы уведомлений: %d, неуспешные доставки: %d", drops, fails)
	return nil
}

func main() {
	if err := run(os.Args[1:], os.Getenv); err != nil {
		log.Fatal(err)
	}
}

func envOr(getenv func(string) string, key, def string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(getenv func(string) string, key string, def int) int {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envBool(getenv func(string) string, key string) bool {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		// Допускаем «1»/«yes» как дружелюбные альтернативы.
		switch strings.ToLower(v) {
		case "1", "yes", "on":
			return true
		}
		return false
	}
	return b
}

func durationOr(getenv func(string) string, key string, def time.Duration) time.Duration {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func splitCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}
