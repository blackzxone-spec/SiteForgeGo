# Шаг 07: Браузерный движок на go-rod и выгрузка CSSOM

## Цель
Реализовать пакет `internal/scraper` для захвата отрендеренного DOM, сетевых ресурсов и динамических правил `document.styleSheets` (CSSOM).

## Целевые файлы
- `internal/scraper/browser.go`
- `internal/scraper/capture.go`
- `internal/scraper/api_dtos.go` (при необходимости типизированных коннекторов API)
- `internal/scraper/capture_test.go`

## Требования
- Использовать `github.com/go-rod/rod` с отключённым автоскачиванием браузера (`launcher.New().Bin(browserPath)`).
- Эмуляция вьюпорта `1440x900`, ожидание стабилизации сети (`WaitRequestIdle`), плавный скролл до низа страницы для триггера ленивой загрузки.
- Выгрузка всех правил из `document.styleSheets` (включая правила `CSSStyleRule` из CSS-in-JS, отсутствующие в исходном HTML) в отдельный синтетический файл `cssom_extracted.css`.
- Снятие контрольного скриншота оригинала `donor/screenshot_desktop.png` и `donor/screenshot_mobile.png` (`390x844`).
- **Регламент `REVERSE_ENGINEERING.md`:** если сайт грузит данные через закрытый JSON/REST API или сложную SPA-гидратацию, использовать `reverse-api-engineer` и MCP `rea` строго во внешней папке `/tmp/siteforge-rev/`, перенося в `internal/scraper/` только чистые Go-структуры и очищая `/tmp/siteforge-rev/har/*` до коммита.

## Тесты и приёмка
- Интеграционный тест на фикстурах `spa_cssom` и `api_hydrated`: подтвердить, что динамически вставленные стили и данные из API сохранены в `donor/`, а в `git status` нет `.har` или `.py`.
