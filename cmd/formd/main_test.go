package main

import (
	"testing"
	"time"
)

func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := loadConfig(nil, func(string) string { return "" })
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.addr != "127.0.0.1:8790" {
		t.Errorf("addr по умолчанию = %q", cfg.addr)
	}
	if cfg.dataDir != "./data/formd" {
		t.Errorf("dataDir по умолчанию = %q", cfg.dataDir)
	}
	if cfg.maxBody != 8<<10 || cfg.rateMax != 5 || cfg.rateWindow != 10*time.Minute {
		t.Errorf("лимиты по умолчанию: maxBody=%d rateMax=%d rateWindow=%v", cfg.maxBody, cfg.rateMax, cfg.rateWindow)
	}
	if cfg.notify.FullTransfer {
		t.Error("FullTransfer по умолчанию должен быть false (обезличенные уведомления)")
	}
	if cfg.notify.SMTP.Password != "" || cfg.notify.Telegram.BotToken != "" {
		t.Error("секреты не должны появляться из ничего")
	}
}

func TestLoadConfigEnvAndFlags(t *testing.T) {
	env := map[string]string{
		"FORMD_ADDR":          "0.0.0.0:9090",
		"FORMD_DATA_DIR":      "/var/lib/formd",
		"FORMD_RATE_MAX":      "3",
		"FORMD_SMTP_HOST":     "smtp.example.com",
		"FORMD_SMTP_PORT":     "465",
		"FORMD_SMTP_TO":       "a@x.com, b@x.com",
		"FORMD_SMTP_STARTTLS": "1",
		"FORMD_TG_TOKEN":      "tok",
		"FORMD_TG_CHAT":       "chat",
		"FORMD_FULL_TRANSFER": "true",
	}
	cfg, err := loadConfig(nil, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.addr != "0.0.0.0:9090" || cfg.dataDir != "/var/lib/formd" || cfg.rateMax != 3 {
		t.Errorf("env не применён: %+v", cfg)
	}
	if cfg.notify.SMTP.Host != "smtp.example.com" || cfg.notify.SMTP.Port != 465 || !cfg.notify.SMTP.StartTLS {
		t.Errorf("SMTP env не применён: %+v", cfg.notify.SMTP)
	}
	if len(cfg.notify.SMTP.To) != 2 || cfg.notify.SMTP.To[1] != "b@x.com" {
		t.Errorf("SMTP TO CSV: %v", cfg.notify.SMTP.To)
	}
	if cfg.notify.Telegram.BotToken != "tok" || !cfg.notify.FullTransfer {
		t.Errorf("Telegram/FullTransfer env не применены: %+v", cfg.notify)
	}

	// Флаг имеет приоритет над env.
	cfg, err = loadConfig([]string{"-addr", "127.0.0.1:7070"}, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("loadConfig с флагом: %v", err)
	}
	if cfg.addr != "127.0.0.1:7070" {
		t.Errorf("приоритет флага: addr = %q", cfg.addr)
	}
}

func TestLoadConfigBadFlag(t *testing.T) {
	if _, err := loadConfig([]string{"-rate-window", "не-длительность"}, func(string) string { return "" }); err == nil {
		t.Error("ожидалась ошибка некорректного флага -rate-window")
	}
}
