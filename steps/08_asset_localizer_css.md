# Шаг 08: Локализатор медиа-ассетов и CSS-токенайзер

## Цель
Реализовать параллельную выкачку всех ресурсов страницы (CSS, шрифты, картинки, SVG) с корректным резолвом путей и заполнением реестра `assets.json`.

## Целевые файлы
- `internal/scraper/assets.go`
- `internal/scraper/css_rewriter.go`
- `internal/scraper/assets_test.go`

## Требования
- Обработка всех источников медиа: `img[src]`, `data-src`, `data-original`, `srcset`, `picture > source`, `video[poster]`, `svg > use[href]`, inline `style="background-image:..."`.
- **CSS-токенайзер (без хрупких regex):** разбор правил `@import` и `url(...)` с вычислением абсолютного URL относительно адреса самого CSS-файла, рекурсивная загрузка вложенных CSS и шрифтов (`.woff2`, `.ttf`, `.eot`).
- Если пути к медиа или шрифтам формируются динамически в JS-бандле, допускается исследование через MCP `rea` (`/tmp/siteforge-rev/`) по правилам `REVERSE_ENGINEERING.md` без сохранения дампов в проект.
- **Лимиты и защита:** загрузка через SSRF-защищённый клиент; лимит размера одного файла 15 МБ (тяжёлые видео не качаются, заменяются на локальную заглушку).
- Удаление атрибутов `integrity` (SRI), мета-тегов `Content-Security-Policy` и тега `<base>`.
- Регистрация каждого файла в `assets.json` со статусом `origin: "donor_unverified"`.

## Тесты и приёмка
- Тест на `testdata/fixtures/lazy_media/`: проверить локализацию вложенного `@import`, `url(../fonts/font.woff2)` и `srcset`, а также генерацию `assets.json`.
