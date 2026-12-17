// Package launcher — запуск десктопного окна SiteForge Go в системном
// браузере: поиск исполняемого файла, изолированный временный профиль,
// сборка аргументов запуска (Шаг 04, SPEC_v3.md §1).
//
// Хардкод --ozone-platform запрещён: совместимость с Wayland/Hyprland
// настраивается через config.extra_flags пользователя.
package launcher

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// EnvBrowser — переменная окружения с путём к браузеру (приоритет выше
// поиска в PATH, ниже config.browser_path).
const EnvBrowser = "SITEFORGE_BROWSER"

// BrowserCandidates — порядок поиска браузера в PATH (SPEC_v3.md §1).
var BrowserCandidates = []string{"chromium", "chromium-browser", "google-chrome-stable"}

// ProfilePrefix — префикс временного профиля браузера (os.MkdirTemp).
const ProfilePrefix = "siteforge-ui-*"

// FindBrowser определяет исполняемый файл браузера по цепочке приоритетов:
// configured (config.browser_path) -> $SITEFORGE_BROWSER -> chromium /
// chromium-browser / google-chrome-stable в PATH. Явно указанный путь
// обязан существовать и быть исполняемым — опечатка в конфигурации
// сообщается ошибкой, а не «молчаливым» переходом к следующему источнику.
func FindBrowser(configured string) (string, error) {
	if s := strings.TrimSpace(configured); s != "" {
		if !isExecutableFile(s) {
			return "", fmt.Errorf("launcher: config.browser_path %q — не исполняемый файл", s)
		}
		return s, nil
	}
	if s := strings.TrimSpace(os.Getenv(EnvBrowser)); s != "" {
		if !isExecutableFile(s) {
			return "", fmt.Errorf("launcher: $%s=%q — не исполняемый файл", EnvBrowser, s)
		}
		return s, nil
	}
	for _, name := range BrowserCandidates {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("launcher: браузер не найден: укажите config.browser_path или $%s "+
		"либо установите один из кандидатов: %s", EnvBrowser, strings.Join(BrowserCandidates, ", "))
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode().Perm()&0111 != 0
}

// NewProfileDir создаёт изолированный временный профиль браузера
// (os.MkdirTemp("", "siteforge-ui-*")); удаление — RemoveProfileDir.
func NewProfileDir() (string, error) {
	return os.MkdirTemp("", ProfilePrefix)
}

// RemoveProfileDir удаляет временный профиль. Идемпотентен: отсутствующий
// путь и пустая строка считаются успешным результатом (годен для defer).
func RemoveProfileDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	if err := os.RemoveAll(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("launcher: не удалось удалить профиль %s: %w", dir, err)
	}
	return nil
}

// BuildArgs собирает аргументы запуска браузера:
// --user-data-dir=<profileDir> --app=<appURL> + config.extra_flags.
// Флаг --ozone-platform не добавляется намеренно (SPEC_v3.md §1).
func BuildArgs(profileDir, appURL string, extraFlags []string) ([]string, error) {
	if strings.TrimSpace(profileDir) == "" {
		return nil, errors.New("launcher: не задан каталог временного профиля")
	}
	if strings.TrimSpace(appURL) == "" {
		return nil, errors.New("launcher: не задан URL приложения")
	}
	args := make([]string, 0, 2+len(extraFlags))
	args = append(args, "--user-data-dir="+profileDir, "--app="+appURL)
	for i, flag := range extraFlags {
		if strings.TrimSpace(flag) == "" {
			return nil, fmt.Errorf("launcher: extra_flags[%d] — пустой аргумент", i)
		}
		args = append(args, flag)
	}
	return args, nil
}

// Start запускает браузер с указанными аргументами и возвращает cmd
// для контроля завершения (cmd.Wait() на стороне вызывающего кода).
func Start(browserPath string, args []string) (*exec.Cmd, error) {
	cmd := exec.Command(browserPath, args...)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("launcher: не удалось запустить браузер %s: %w", browserPath, err)
	}
	return cmd, nil
}
