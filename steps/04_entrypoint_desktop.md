# Шаг 04: Точка входа, embed-фронтенд и изолированный режим --desktop

## Цель
Реализовать `cmd/siteforge/main.go` с вшитым через `//go:embed` интерфейсом и безопасным запуском десктопного окна в Linux (Hyprland / GNOME).

## Целевые файлы
- `cmd/siteforge/main.go`
- `internal/launcher/browser.go`
- `internal/launcher/browser_test.go`
- `web/index.html` (минимальный стартовый каркас для проверки embed)

## Требования
- Вшивание папки `web/` через `//go:embed all:web`.
- Поддержка флагов:
  - `--desktop` (по умолчанию): запуск серверов на `8787` и `8788`, поиск браузера (`config.browser_path` -> `$SITEFORGE_BROWSER` -> `chromium`, `chromium-browser`, `google-chrome-stable` в `PATH`).
  - Создание временного профиля через `os.MkdirTemp("", "siteforge-ui-*")` и его удаление при выходе.
  - Запуск браузера с `--user-data-dir=<tempDir> --app=http://127.0.0.1:8787` + `config.extra_flags`.
  - Корректное завершение сервера при закрытии окна (`cmd.Wait()` + контроль heartbeat от фронтенда).
  - `--server --port 8787 --auth-user ... --auth-pass ...`: серверный/Docker режим с обязательной Basic Auth.

## Тесты и приёмка
- Unit-тесты поиска исполняемого файла браузера, очистки временного профиля и валидации флагов CLI.
