package launcher

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writeExecutable создаёт исполняемый файл-заглушку для тестов поиска.
func writeExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("создание исполняемого файла: %v", err)
	}
	return path
}

func TestFindBrowserConfiguredPath(t *testing.T) {
	dir := t.TempDir()
	fake := writeExecutable(t, dir, "my-browser")

	got, err := FindBrowser(fake)
	if err != nil {
		t.Fatalf("FindBrowser: %v", err)
	}
	if got != fake {
		t.Errorf("путь = %q, хочу %q (config.browser_path имеет высший приоритет)", got, fake)
	}
}

func TestFindBrowserConfiguredMissing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-browser")
	if _, err := FindBrowser(missing); err == nil {
		t.Fatal("несуществующий config.browser_path обязан сообщаться ошибкой, а не молча замещаться")
	}
}

func TestFindBrowserConfiguredNotExecutable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "not-exec")
	if err := os.WriteFile(path, []byte("data"), 0o644); err != nil {
		t.Fatalf("подготовка: %v", err)
	}
	if _, err := FindBrowser(path); err == nil {
		t.Fatal("неисполняемый файл обязан отклоняться")
	}
}

func TestFindBrowserEnvFallback(t *testing.T) {
	dir := t.TempDir()
	fake := writeExecutable(t, dir, "env-browser")
	t.Setenv(EnvBrowser, fake)

	got, err := FindBrowser("")
	if err != nil {
		t.Fatalf("FindBrowser: %v", err)
	}
	if got != fake {
		t.Errorf("путь = %q, хочу %q ($%s)", got, EnvBrowser, fake)
	}
}

func TestFindBrowserPriority(t *testing.T) {
	dir := t.TempDir()
	configured := writeExecutable(t, dir, "configured-browser")
	fromEnv := writeExecutable(t, dir, "env-browser")
	t.Setenv(EnvBrowser, fromEnv)

	got, err := FindBrowser(configured)
	if err != nil {
		t.Fatalf("FindBrowser: %v", err)
	}
	if got != configured {
		t.Errorf("config.browser_path обязан побеждать $%s: %q", EnvBrowser, got)
	}
}

func TestFindBrowserPathSearch(t *testing.T) {
	binDir := t.TempDir()
	// Присутствует только второй кандидат — chromium-browser.
	expected := writeExecutable(t, binDir, "chromium-browser")
	t.Setenv("PATH", binDir)
	t.Setenv(EnvBrowser, "")

	got, err := FindBrowser("")
	if err != nil {
		t.Fatalf("FindBrowser: %v", err)
	}
	if got != expected {
		t.Errorf("путь = %q, хочу %q (поиск в PATH)", got, expected)
	}
}

func TestFindBrowserNoneFound(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // пустой каталог: кандидатов нет
	t.Setenv(EnvBrowser, "")

	_, err := FindBrowser("")
	if err == nil {
		t.Fatal("отсутствие браузера обязано сообщаться ошибкой")
	}
	if !strings.Contains(err.Error(), "браузер не найден") {
		t.Errorf("неинформативная ошибка: %v", err)
	}
}

func TestBuildArgs(t *testing.T) {
	args, err := BuildArgs("/tmp/siteforge-profile", "http://127.0.0.1:8787", []string{"--flag-a", "--flag-b"})
	if err != nil {
		t.Fatalf("BuildArgs: %v", err)
	}
	want := []string{
		"--user-data-dir=/tmp/siteforge-profile",
		"--app=http://127.0.0.1:8787",
		"--flag-a",
		"--flag-b",
	}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %q, хочу %q", args, want)
	}
	// Хардкод --ozone-platform запрещён спецификацией (SPEC_v3.md §1).
	for _, a := range args {
		if strings.Contains(a, "ozone") {
			t.Errorf("в аргументах запрещён хардкод ozone-флага: %q", a)
		}
	}
}

func TestBuildArgsNoExtraFlags(t *testing.T) {
	args, err := BuildArgs("/tmp/p", "http://127.0.0.1:8787", nil)
	if err != nil {
		t.Fatalf("BuildArgs: %v", err)
	}
	if len(args) != 2 {
		t.Errorf("длина args = %d, хочу 2: %q", len(args), args)
	}
}

func TestBuildArgsRejectsBadInput(t *testing.T) {
	if _, err := BuildArgs("", "http://x", nil); err == nil {
		t.Error("пустой профиль обязан отклоняться")
	}
	if _, err := BuildArgs("/tmp/p", "", nil); err == nil {
		t.Error("пустой URL обязан отклоняться")
	}
	if _, err := BuildArgs("/tmp/p", "http://x", []string{"--ok", "   "}); err == nil {
		t.Error("пустой элемент extra_flags обязан отклоняться")
	}
}

func TestProfileDirLifecycle(t *testing.T) {
	dir, err := NewProfileDir()
	if err != nil {
		t.Fatalf("NewProfileDir: %v", err)
	}
	t.Cleanup(func() { RemoveProfileDir(dir) })

	if !strings.HasPrefix(filepath.Base(dir), "siteforge-ui-") {
		t.Errorf("имя профиля %q не отвечает шаблону siteforge-ui-*", filepath.Base(dir))
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		t.Errorf("каталог профиля не создан: %v", err)
	}

	if err := RemoveProfileDir(dir); err != nil {
		t.Fatalf("RemoveProfileDir: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("профиль не удалён: %v", err)
	}
}

func TestRemoveProfileDirIdempotent(t *testing.T) {
	// Отсутствующий путь и пустая строка — успешный результат (годен для defer).
	if err := RemoveProfileDir(filepath.Join(t.TempDir(), "no-such-dir")); err != nil {
		t.Errorf("удаление отсутствующего профиля: %v", err)
	}
	if err := RemoveProfileDir(""); err != nil {
		t.Errorf("пустой путь профиля: %v", err)
	}
}
