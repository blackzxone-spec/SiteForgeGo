# SiteForge Go

Инструмент клонирования сайтов с локализацией: захват донорского сайта (Brave/rod),
локализация ассетов, безопасный AI-патчер контента, аудит фактов донора,
Deploy Gate, продакшн-сборка и SSH/SFTP-деплой с атомарным симлинком и откатом.
Язык — Go; UI — без фреймворков и сборщиков (обычный браузерный JavaScript,
вшивалка `embed.FS`).

## Возможности

- Захват одностраничного и многостраничного сайта (same-origin обход, SSRF-безопасный транспорт).
- Локализация ассетов (worker pool, лимит 15 МБ, `url()`/`@import`, учёт в `assets.json`).
- Санитайзер DOM + локальный `sf-runtime.js` (бургер-меню, табы, аккордеоны, модалки в статике).
- Стабильная индексация блоков `sf-blk-XXX` и детектор чужих фактов (`facts.json`).
- Мастер профиля онлайн-школы, чанковый обезличиватель и AI-редактор блоков (строгий JSON-контракт).
- Split-View «ДО / ПОСЛЕ», инспектор с Diff «Было / Стало», редактор URL/SEO.
- Deploy Gate (категории блокеров: факты/ассеты/ссылки — внешние донора и битые внутренние
  (включая 404)/формы — контракт 152-ФЗ/бренд — остатки бренда донора) и продакшн-сборка
  (sitemap/robots/ZIP).
- SSH/SFTP-деплой: проверка `known_hosts`, релизы в `/releases/<ts>`, `nginx -t`,
  атомарный симлинк `current`, rollback, проверка DNS перед Certbot.
- `siteforge-formd` — приём форм с локальным сейвом в РФ (152-ФЗ), honeypot и rate-limit.

## Сборка из исходников

Требования: Go ≥ 1.26. Цепочка поиска браузера: `config.browser_path` → `$SITEFORGE_BROWSER`
(например `/usr/bin/brave`) → кандидаты PATH `chromium`/`chromium-browser`/`google-chrome-stable`;
браузерные тесты пропускаются, если браузер не найден ни в одном из источников.

```sh
make build        # dist/siteforge + dist/formd (CGO_ENABLED=0, -trimpath, -s -w)
make test         # go test -v -race ./...
make vet fmt      # статический анализ + gofmt
```

## Makefile: установка и упаковка

| Цель | Действие |
|---|---|
| `install` | системная установка в `$(PREFIX)/bin` (по умолчанию `/usr/local/bin`; поддерживает `DESTDIR`) |
| `install-user` | установка в `~/.local/bin` |
| `package` | Arch-пакет `.pkg.tar.zst` через `makepkg` (tarball из git HEAD, артефакты в `.pkgbuild/`) |
| `deb` | `.deb` для Ubuntu/Debian через `scripts/build-deb.sh` (артефакт в `.debbuild/`) |
| `clean` | удаление `dist/` |

### Arch / CachyOS

`PKGBUILD` в корне репозитория: `make package` (или `makepkg -f` в каталоге с
PKGBUILD и tarball'ом `siteforge-<ver>.tar.gz`), установка — `pacman -U siteforge-*.pkg.tar.zst`.

### Ubuntu / Debian

`scripts/build-deb.sh [версия]` собирает `siteforge_<ver>_amd64.deb`:
`/usr/bin/{siteforge,formd}` + `LICENSE` в `/usr/share/doc/siteforge/copyright`;
установка — `sudo dpkg -i siteforge_*_amd64.deb`.

### Docker

Multi-stage `Dockerfile`: builder `golang:1.26-alpine` (статические бинарники),
финальный образ — `scratch` + бинарники + CA-сертификаты + LICENSE, без секретов:

```sh
docker build -t siteforge .
docker run --rm siteforge --help
```

### Серверный режим (`--server` / Docker)

`siteforge --server --port <порт> --auth-user <имя> --auth-pass <пароль>` (серверный режим не
является режимом по умолчанию: режим по умолчанию — десктопный, а ENTRYPOINT Docker-образа не
содержит аргументов, режим передаётся флагами при `docker run` — см. отклонение 5 ниже) отдаёт
только встроенный UI: статику `web/` и эндпоинт `/heartbeat` под обязательной Basic Auth.
API-слой проектов (`/api/projects`, `jobs/capture`, Deploy Gate и т.д.,
в десктопном режиме — `:8787` c токеном `X-SF-Token`) и AI-слой в серверном режиме НЕ монтируются:
полный функционал (захват, мастер обезличивания, редактор блоков, аудит, SSH-деплой) доступен
в десктопном режиме (окно в системном браузере + локальный APIServer + превью `:8788` + пул LLM).
Фронтенд в серверном режиме деградирует честно: вкладки без API сообщают о его недоступности,
без сбоев и паник.

### Отклонения от ТЗ Шага 29 (упаковка/доки)

Нефункциональные отклонения от `steps/29_packaging_github_docs.md`, принятые осознанно
(аудит A6 §2, запись P2-6):

1. `PKGBUILD` лежит в корне репозитория, а не в `packaging/arch/` (конвенция makepkg:
   PKGBUILD рядом с тарболом).
2. Нет `.desktop`-файла с `StartupWMClass` (SiteForge — CLI/серверное приложение, не GUI-ярлык).
3. Deb-сборщик — `scripts/build-deb.sh`, а не `packaging/deb/build_deb.sh`.
4. Нет `docker-compose.yml` (одному контейнеру оркестрация не нужна).
5. В `ENTRYPOINT` Dockerfile нет флага `--server` (режим передаётся флагами при `docker run`).
6. `README.md` только на русском (ТЗ требовало русский и английский).

## Безопасность и настройка

- Конфигурация LLM — слоты в `config.json` (base_url/api_key/model_id/timeout_sec/reasoning_effort),
  имена моделей не захардкожены (автодетект через `GET {base_url}/models`); порт 8080 запрещён
  валидацией серверам приложения (`ui_addr`/`preview_addr`/`--port`), тогда как worker-слот по
  умолчанию указывает на локальный LLM `:8080`.
- API `:8787` — токен `X-SF-Token` (constant-time), проверки Host/Origin (DNS-rebinding),
  превью `:8788` — CSP `frame-ancestors`; все захваченные страницы изолированы sandbox-iframe.
- Захват — SSRF-безопасный `http.Transport` (приватные диапазоны, DNS rebinding, редиректы,
  cloud metadata — блокируются).
- Секреты (пути к ключам, токены) не логируются и не возвращаются в ответах API.
- Формы — только `siteforge-formd`: локальный сейв в РФ (152-ФЗ), обезличенные
  уведомления, honeypot, rate-limit, два чекбокса согласий.
- Deploy Gate блокирует публикацию при блокерах пяти категорий: чужие факты донора (`facts.json`),
  ассеты (`assets.json`), ссылки (внешние донора + битые внутренние, включая 404), формы
  (контракт 152-ФЗ), остатки бренда/домена донора (Brand Scan).

## Тесты и качество

Ворота (AGENTS.md §3, п. 4): `go build ./...` → `go vet ./...` → `go test -race ./...`
(обязательно перед коммитом); фактически сверху добавляются `gofmt -l .` и браузерные тесты с
`SITEFORGE_BROWSER=/usr/bin/brave`. Тесты — Zero-Mock
(реальные файлы реального хранилища, LLM — только локальные httptest-серверы).

## Лицензия

MIT — см. [LICENSE](LICENSE).