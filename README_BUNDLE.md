# Что внутри `siteforge-go-complete-bundle-v2.zip`

Полный комплект проектной, архитектурной, UI/UX и пошаговой документации для разработки локальной платформы **SiteForge Go** в **OpenCode**.

- **Всего файлов в архиве:** `62`
- **Стек:** чистый Go `1.22+` (`go-rod/rod`, `goquery`, `go-openai`, `x/crypto`), встроенный UI (`//go:embed all:web`), без Python и Node.js внутри репозитория.

---

## 1. Корень репозитория (5 управляющих файлов)

| Файл | Назначение |
| :--- | :--- |
| `SPEC_v3.md` | Источник правды по архитектуре: разделение портов (`8787` API/UI, `8788` Preview), SSRF-защита (IPv4/IPv6 + DNS rebinding), изоляция `<iframe>` с `session_nonce`, безопасный парсер маркеров `<1>...</1>`, юридический контур 152-ФЗ и `siteforge-formd`. |
| `ROADMAP.md` | Трекер разработки из **30 атомарных шагов** (4 вехи) со статусами выполнения, хэшами коммитов и результатами тестов. |
| `AGENTS.md` | Протокол оркестрации для OpenCode: разделение ролей (`Worker: Qwen4-35B` → `QA: Qwen Max` → `Supreme Architect: GPT-4 Astra 6.3`), строгий цикл выполнения шага, правила реверс-инжиниринга и ворота качества. |
| `CRITICAL_REQUIREMENTS.md` | Обязательные требования к 100% работоспособности: политика **Zero-Mock**, транзакционность хранения (`temp + fsync + rename`, WAL, `Undo/Redo`) и многоуровневое тестирование. |
| `REVERSE_ENGINEERING.md` | Регламент использования внешних утилит (`reverse-api-engineer` и MCP `rea`) строго во временной папке `/tmp/siteforge-rev/` с очисткой `*.har` перед коммитом. |

---

## 2. `sdlc_stages/` (7 файлов — жизненный цикл разработки SDLC)

Разбор каждого из 7 этапов модели SDLC в контексте архитектуры и ограничений **SiteForge Go**:

- `01_planning.md` — **Planning:** границы продукта, Zero Runtime Bloat, стратегия «One-Page First» (Веха №1).
- `02_analysis_and_requirements.md` — **Analysis & Requirements Gathering:** Zero-Mock, модель угроз SSRF/XSS, 152-ФЗ.
- `03_design_and_prototyping.md` — **Design & Prototyping:** JSON-контракты данных, `Single-Screen Workspace` и карта переходов.
- `04_development.md` — **Development:** цикл Strict Loop в OpenCode, инварианты `sf-blk-XXX` и `sf-runtime.js`.
- `05_integration_and_testing.md` — **Integration & Testing:** ворота `go build && go vet && go test -race`, фикстуры `testdata/`, визуальная регрессия.
- `06_deployment.md` — **Deployment:** блокирующий **Deploy Gate**, упаковка (`PKGBUILD`, `.deb`, `Dockerfile`) и атомарный SSH-деплой.
- `07_maintenance_and_support.md` — **Maintenance & Support:** эксплуатация `siteforge-formd`, обезличенные уведомления (152-ФЗ), `Rollback` и `wal.jsonl`.

---

## 3. `steps/` (30 файлов — пошаговые ТЗ для OpenCode)

### Веха 1. Каркас, безопасность и одностраничный цикл (`01`–`12`)
- `01_init_repo.md` — инициализация Go-репозитория, `go.mod`, `.gitignore` (`*.har`), `Makefile`.
- `02_config_autodetect.md` — конфигурация провайдеров без хардкода моделей и авто-детект `/v1/models`.
- `03_storage_transactions.md` — JSON-схемы данных и транзакционное хранилище с `Undo/Redo` и `wal.jsonl`.
- `04_entrypoint_desktop.md` — `cmd/siteforge/main.go`, `//go:embed all:web`, изолированный режим `--desktop`.
- `05_http_servers_ssrf.md` — серверы `8787` / `8788` и SSRF-безопасный `http.Transport` (IPv4/IPv6 + DNS).
- `06_testdata_fixtures.md` — 4 локальные фикстуры (`static_school`, `spa_cssom`, `lazy_media`, `api_hydrated`).
- `07_scraper_browser_cssom.md` — браузерный движок на `go-rod/rod` и выгрузка `document.styleSheets` (CSSOM).
- `08_asset_localizer_css.md` — локализатор медиа-ассетов, CSS-токенайзер и реестр `assets.json`.
- `09_sanitizer_runtime.md` — санитайзер скриптов донора и безопасный локальный `sf-runtime.js`.
- `10_stable_indexer.md` — стабильная семантическая индексация блоков (`sf-blk-XXX`).
- `11_facts_links_auditor.md` — детектор чужих фактов, лицензий, ИНН и внешних ссылок (`facts.json`).
- `12_milestone1_e2e_test.md` — **ворота Вехи №1:** сквозной автотест одной страницы (`0` внешних запросов, `0` 404).

### Веха 2. Безопасный AI-патчер и многостраничность (`13`–`18`)
- `13_llm_client.md` — универсальный LLM-клиент (SSE, `DisallowUnknownFields`, `finish_reason == "stop"`).
- `14_safe_patcher_markers.md` — безопасный токенайзер маркеров `<1>...</1>` с `html.EscapeString` и атомарный JSON-патчер.
- `15_chunked_anonymizer.md` — чанковый обезличиватель (20–40 строк) с эскалацией в слот `architect`.
- `16_human_editor_direct.md` — гуманитарный AI-редактор блоков и детерминированные правки без LLM.
- `17_multipage_crawler.md` — многостраничный краулер и карта маршрутов `urlmap.json`.
- `18_resumable_jobs.md` — возобновляемый планировщик фоновых задач с чекпойнтами и SSE-логами.

### Веха 3. UX/UI интерфейс и визуальный контроль (`19`–`24`)
- `19_ui_shell_logs.md` — каркас тёмного интерфейса (`web/index.html`, `web/styles.css`, `web/app.js`).
- `20_preview_injector_postmessage.md` — оверлей `injector.js` в Preview (`8788`) и мост `postMessage` с `session_nonce`.
- `21_inspector_diff_preview.md` — правая панель инспектора и окно подтверждения Diff «Было / Стало».
- `22_school_wizard_audit_ui.md` — мастер профиля онлайн-школы и панель аудита `facts.json` / `assets.json`.
- `23_splitview_visual_regression.md` — режим Split-View «ДО / ПОСЛЕ» и модуль визуальной регрессии `visual_diff.go`.
- `24_seo_url_ai_settings.md` — редактор URL/SEO (`slug`, метатеги) и настройки слотов ИИ.

### Веха 4. Приёмка форм, Deploy Gate и публикация (`25`–`30`)
- `25_formd_152fz.md` — отдельный бинарник `siteforge-formd` (локальный сейв в РФ по 152-ФЗ, обезличенные уведомления, два чекбокса).
- `26_deploy_gate.md` — движок блокирующих проверок **Deploy Gate**.
- `27_production_builder.md` — сборщик чистого продакшн-билда, `sitemap.xml`, `robots.txt` и экспорт ZIP.
- `28_atomic_ssh_deploy.md` — безопасный SSH/SFTP-деплой (`known_hosts`, `nginx -t`, симлинк `current`, `Rollback`, Certbot).
- `29_packaging_github_docs.md` — упаковка (`PKGBUILD`, `.deb`, `Dockerfile`), `Makefile` и `README.md`.
- `30_final_e2e_tochka_school.md` — финальный приёмочный прогон на эталоне `https://tochka-school.ru/`.

---

## 4. `ui_specs/` (6 файлов — спецификации интерфейса и переходов)

- `01_main_workspace_overview.md` — сетка `100vw × 100vh`, сценарии выбора блоков и DOM Breadcrumbs.
- `02_top_toolbar_and_canvas.md` — верхний тулбар, переключатели разрешений, `Инспектор | ДО / ПОСЛЕ` и тест состояний `sf-runtime.js`.
- `03_right_inspector_and_diff.md` — вкладки правой панели, AI-промпт, быстрые контролы и всплывающий Diff «Было / Стало».
- `04_flow_1_new_clone_wizard.md` — **Переход №1:** модальный мастер клонирования URL с SSRF-проверкой.
- `05_flow_2_school_wizard_and_audit.md` — **Переход №2:** мастер профиля школы и аудит `facts.json` / `assets.json`.
- `06_flow_3_ai_settings_and_deploy.md` — **Переход №3:** настройки слотов ИИ и мастер публикации / `siteforge-formd`.

---

## 5. `mockups/` (7 текстовых описаний + 7 изображений — визуальные макеты и схема)

Текстовые .md-описания (источник правды для вёрстки Вехи 3, Шаги 19–24; архив
`siteforge_mockups_md_descriptions.zip` — вне git по правилу `*.zip`):

- `01_ui_draft_initial.md` — архивный драфт первичного концепта главного окна.
- `02_screen_01_main_workspace.md` — **основной эталон** главного окна (`web/index.html`, `web/styles.css`, Шаги 19–21).
- `03_screen_02_clone_wizard_modal.md` — модальный мастер клонирования нового сайта (Переход №1).
- `04_screen_03_split_view_before_after.md` — Split-View «ДО / ПОСЛЕ» и тест мобильного меню (Шаг 23).
- `05_screen_04_school_wizard_and_audit.md` — мастер профиля школы и панель аудита фактов/ассетов (Шаг 22).
- `06_screen_05_ai_settings_and_deploy_gate.md` — настройки ИИ-агентов, 152-ФЗ и Deploy Gate (Шаги 24–28).
- `07_user_flow_wireframe_map_bw.md` — карта переходов и вайрфреймов (`User Flow & Wireframe Map`).

Изображения (в репозитории, имена сохранены как при выгрузке — сопоставление
«изображение ↔ описание» подтверждается на визуальной сверке Шага 19):
`Code_Generated_Image*.jpeg` (7 файлов) — визуальные макеты экранов.

---

## 6. `archives/` (7 исходных архивов по батчам)

- `siteforge-go-bootstrap.zip`
- `siteforge_rev_update.zip`
- `siteforge_sdlc_7_stages.zip`
- `siteforge_ui_specs_6files.zip`
- `steps_01_10.zip`
- `steps_11_20.zip`
- `steps_21_30.zip`

---

## Быстрый старт в Linux

```bash
mkdir -p ~/Projects/siteforge-go && cd ~/Projects/siteforge-go
git init
unzip -o ~/Downloads/siteforge-go-complete-bundle-v2.zip
```