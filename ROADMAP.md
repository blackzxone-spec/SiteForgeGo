# ROADMAP.md — План разработки SiteForge Go (30 шагов)

**Правило:** Веха №1 (Шаги 1–12) реализует полный сквозной цикл на одной странице. Переход к Шагу 13 запрещён до прохождения интеграционного теста на Шаге 12.

## Веха 1. Каркас, безопасность и одностраничный цикл (Шаги 1–12)
- [x] **Шаг 01:** Инициализация репозитория, фиксация версий (`go-rod/rod` v0.116.2, `goquery` v1.14.0, `go-openai` v1.44.0, `x/crypto` v0.62.0) в `go.mod`, `.gitignore` (`*.har`), `Makefile`. | Commit: `b857487` | Tests: `go mod verify` + `go vet ./...` + `go test -v -race ./...` — PASS (1 пакет, TestPinnedDependencies)
- [x] **Шаг 02:** Модуль конфигурации `internal/config` (слоты провайдеров без хардкода моделей, автодетект `/v1/models`, валидация запрета порта 8080). | Commit: `86d2920` | Tests: `go test -v -race ./...` — PASS (18 тестов: 17 config + 1 pinned deps)
- [x] **Шаг 03:** Схемы данных (`project.json`, `urlmap.json`, `assets.json`, `facts.json`, `patch.json`) и атомарное хранилище `internal/storage` со стеком `Undo/Redo` и журналом `wal.jsonl`. | Commit: `775a878` | Tests: `go test -v -race ./...` — PASS (32 теста в 3 пакетах, из них 14 storage)
- [x] **Шаг 04:** Точка входа `cmd/siteforge/main.go` (`//go:embed all:web` в корневом пакете `siteforge`, `--desktop` через `os.MkdirTemp` и `cmd.Wait()` + heartbeat-watchdog, `--server` с обязательной Basic Auth и запретом порта 8080). | Commit: `7ebcbca` | Tests: `go test -v -race ./...` — PASS (61 тест в 5 пакетах, из них 26 новых)
- [x] **Шаг 05:** Двухпортовый HTTP-сервер (`8787` API/UI с токеном `X-SF-Token` и проверкой `Host`/`Origin` + `8788` Preview со статикой `working/` и CSP `frame-ancestors`) и SSRF-безопасный `http.Transport` (`net.Dialer.Control`: IPv4/IPv6, DNS rebinding, редиректы, cloud metadata; allowlist для тестовых фикстур). | Commit: `496a423` | Tests: `go test -v -race ./...` — PASS (81 тест в 6 пакетах, из них 20 серверных)
- [x] **Шаг 06:** Локальные тестовые стенды-фикстуры в `testdata/` (статический макет, SPA с CSSOM, Tilda-подобный макет с `data-original` и `srcset`, закрытый JSON API `api_hydrated`). | Commit: `a448375` | Tests: 13 тестов пакета `internal/fixtures` (доступность 4 фикстур через тестовый сервер, цепочка ресурсов `lazy_media`, закрытый API `/api/courses` 401/200, явность разрешения тестового контура); всего 94 passed в 7 пакетах; gofmt/vet/race чисто. Хелпер — `internal/fixtures/` (отклонение от спецификации: `testdata/*.go` игнорируется тулчейн Go).
- [x] **Шаг 07:** Браузерный движок `internal/scraper/browser.go` на `go-rod/rod` (без автоскачивания Chromium, перехват сети, выгрузка `document.styleSheets` и регламент `REVERSE_ENGINEERING.md`). | Commit: `9a913ae` | Tests: 17 тестов пакета `internal/scraper` (11 unit: JS-скрипты/CSSOM-сборка/DTO/safeAPIFileName/WriteArtifacts/валидация; 2 интеграционных на фикстурах `spa_cssom`+`api_hydrated` через `FindBrowser` с `t.Skip`); всего 111 passed в 8 пакетах; gofmt/vet/race чисто; интеграционный прогон верифицирован на реальном Brave headless (скриншоты 1440x900/390x844, CSSOM+API в `donor/`, без `*.har`/`*.py`).
- [x] **Шаг 08:** Локализатор ассетов и CSS-токенайзер `internal/scraper/assets.go` (worker pool, лимит 15 МБ, резолв `url()`/`@import`, удаление SRI/CSP/`<base>`, учет в `assets.json`). | Commit: `2b80275` | Tests: 17 тестов (13 unit + 4 интеграционных: lazy_media полный цикл, лимит 15 МБ заглушки, SSRF-блокировка, идемпотентный мерж); всего 126 passed в 8 пакетах (128 с `$SITEFORGE_BROWSER`); gofmt/vet/race чисто; Zero-Mock чисто.
- [ ] **Шаг 09:** Санитайзер DOM и локальный `sf-runtime.js` (вырезание JS донора, работа бургер-меню, табов, аккордеонов и модалок в статике). | Commit: `-` | Tests: `-`
- [ ] **Шаг 10:** Стабильный индексатор блоков `internal/indexer/indexer.go` (постоянные классы `sf-blk-XXX` и типы секций). | Commit: `-` | Tests: `-`
- [ ] **Шаг 11:** Детектор фактов и внешних ссылок `internal/indexer/auditor.go` (сбор чисел, лицензий, ИНН, отзывов и ссылок в `facts.json`). | Commit: `-` | Tests: `-`
- [ ] **Шаг 12:** **Ворота Вехи №1:** сквозной автотест одной страницы (захват фикстуры -> локализация -> одна тестовая правка -> экспорт с сохранением стилей и 0 внешних запросов). | Commit: `-` | Tests: `-`

## Веха 2. Безопасный AI-патчер и многостраничность (Шаги 13–18)
- [ ] **Шаг 13:** Универсальный LLM-клиент `internal/ai/client.go` (SSE-стриминг, `DisallowUnknownFields`, контроль `finish_reason == "stop"`, `reasoning_effort`). | Commit: `-` | Tests: `-`
- [ ] **Шаг 14:** Безопасный парсер маркеров `<1>...</1>` с `html.EscapeString` и атомарный JSON-патчер `internal/patcher/applier.go` (проверка `base_rev`, запись в `custom_overrides.css`). | Commit: `-` | Tests: `-`
- [ ] **Шаг 15:** Чанковый обезличиватель `internal/ai/anonymizer.go` (секции по 20–40 строк, глоссарий школы, лимит длины строк, 2 ретрая + эскалация в `architect`). | Commit: `-` | Tests: `-`
- [ ] **Шаг 16:** Обработчик гуманитарных промптов `internal/ai/editor.go` и прямые правки без ИИ `internal/patcher/direct.go` (загрузка фото с обновлением `assets.json`, цвета, порядок секций). | Commit: `-` | Tests: `-`
- [ ] **Шаг 17:** Многостраничный краулер и `urlmap.json` `internal/scraper/crawler.go` (обход внутренних страниц, нормализация URL, редиректы, якоря, лимит обхода, DTO-фильтры по `REVERSE_ENGINEERING.md`). | Commit: `-` | Tests: `-`
- [ ] **Шаг 18:** Возобновляемый планировщик фоновых задач `internal/jobs/runner.go` (чекпойнты, отмена, живой лог, учёт токенов). | Commit: `-` | Tests: `-`

## Веха 3. Минималистичный UX/UI и визуальный контроль (Шаги 19–24)
- [ ] **Шаг 19:** Каркас UI (`web/index.html`, `web/styles.css`): тёмная тема, верхний тулбар, переключатель страниц, Undo/Redo, живой лог, статус Deploy Gate. | Commit: `-` | Tests: `-`
- [ ] **Шаг 20:** Безопасный оверлей `web/injector.js` в окне Preview (`8788`): подсветка блоков `sf-blk-XXX` и передача выбора через `postMessage` (`event.source` + `session_nonce`). | Commit: `-` | Tests: `-`
- [ ] **Шаг 21:** Правая панель инспектора и окно Diff «Было / Стало» (принять / отклонить патч до записи в проект). | Commit: `-` | Tests: `-`
- [ ] **Шаг 22:** Мастер профиля онлайн-школы и таблица верификации `facts.json` / `assets.json` (замена или удаление чужих фактов/медиа). | Commit: `-` | Tests: `-`
- [ ] **Шаг 23:** Split-View «ДО / ПОСЛЕ» и тестирование мобильных состояний (1440px / 768px / 390px, открытое мобильное меню, табы, модалки). | Commit: `-` | Tests: `-`
- [ ] **Шаг 24:** Редактор URL/SEO (`slug`, `title`, `description`, `og:image`, `canonical`, удаление тегов верификации донора) и настройка слотов LLM. | Commit: `-` | Tests: `-`

## Веха 4. Приёмка форм, Deploy Gate и упаковка (Шаги 25–30)
- [ ] **Шаг 25:** Серверный обработчик форм `cmd/formd/main.go` (`siteforge-formd`: локальный сейв в РФ под 152-ФЗ, обезличенные уведомления Email/Telegram, honeypot, rate-limit, два чекбокса согласий). | Commit: `-` | Tests: `-`
- [ ] **Шаг 26:** Движок проверки Deploy Gate `internal/deploy/gate.go` (проверка `assets.json`, `facts.json`, внешних ссылок и 404). | Commit: `-` | Tests: `-`
- [ ] **Шаг 27:** Сборщик чистого продакшн-билда `internal/deploy/builder.go` (сохранение `sf-blk-XXX` и `custom_overrides.css`, генерация `sitemap.xml`, `robots.txt`, экспорт ZIP). | Commit: `-` | Tests: `-`
- [ ] **Шаг 28:** Безопасный SSH/SFTP-деплой `internal/deploy/ssh_deploy.go` (проверка `known_hosts`, релизы в `/releases/<ts>`, `nginx -t`, атомарный симлинк `current`, rollback, проверка DNS перед Certbot). | Commit: `-` | Tests: `-`
- [ ] **Шаг 29:** Сборка и упаковка (`Makefile`, `PKGBUILD` для CachyOS/Arch, `.deb` для Ubuntu, `Dockerfile`, `README.md` для GitHub, проверка чистоты от `.har`/дампов). | Commit: `-` | Tests: `-`
- [ ] **Шаг 30:** Финальный приёмочный прогон на `https://tochka-school.ru/` (3+ страницы -> локализация -> прохождение Deploy Gate -> проверка на 3 ширинах -> продакшн-сборка). | Commit: `-` | Tests: `-`
- [ ] **Шаг 31:** Публикация на GitHub: чистый репозиторий `blackzxone-spec/siteforge-go`, тег и релиз v1.0.0 со статическими бинарниками. | Commit: `-` | Tests: `-`
