package scraper_test

// TestLocalizeSSRFBlocked вынесен во ВНЕШНИЙ тест-пакет: тест строит клиент
// из production server.NewSSRFChecker(), а internal/server импортирует
// internal/scraper (projects_api.go, P1-3) — во внутреннем пакете scraper
// это «import cycle not allowed in test»; внешний пакет цикл размыкает.

import (
	"context"
	"strings"
	"testing"
	"time"

	"siteforge/internal/fixtures"
	"siteforge/internal/scraper"
	"siteforge/internal/server"
	"siteforge/internal/storage"
)

func TestLocalizeSSRFBlocked(t *testing.T) {
	srv := fixtures.Start(t, "static_school")
	mgr := storage.NewManagerAt(t.TempDir())
	if _, err := mgr.Init("ssrf-test", "Тест локализации", srv.URL()+"/"); err != nil {
		t.Fatalf("Init проекта: %v", err)
	}

	// Продакшн-дефолт SSRFChecker: loopback заблокирован (разрешений нет).
	blocked := server.NewSSRFChecker().Client(10 * time.Second)
	localizer, err := scraper.NewLocalizer(blocked, mgr, "ssrf-test")
	if err != nil {
		t.Fatalf("NewLocalizer: %v", err)
	}

	pageHTML := []byte(`<html><head><link rel="stylesheet" href="style.css"></head><body><img src="logo.svg"></body></html>`)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	result, err := localizer.Localize(ctx, scraper.LocalizeOptions{HTML: pageHTML, PageURL: srv.URL() + "/"})
	if err != nil {
		t.Fatalf("Localize: %v", err)
	}
	if len(result.Registry.Assets) != 0 {
		t.Errorf("реестр не пуст: %+v", result.Registry.Assets)
	}
	if len(result.Failures) < 2 {
		t.Fatalf("ожидались ошибки по всем ресурсам, получено: %+v", result.Failures)
	}
	for _, f := range result.Failures {
		if !strings.Contains(f.Error, "ssrf") {
			t.Errorf("ошибка без ssrf-маркера: %+v", f)
		}
	}
}
