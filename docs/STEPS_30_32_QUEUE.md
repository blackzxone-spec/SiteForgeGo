# SiteForge Go — Очередь подэтапов до v1.0.0 и после релиза

**Текущая точка:** `HEAD = 0b801ea` (закрыты Шаги 01–29 и Шаг 32 в `ROADMAP.md` коммитом `e9891d2`).
**Ограничения:**
- 4 посторонних untracked `.md` в корне (`SVP_v3_*`, `gemini-code-*`, `start_ai_*`) не трогать и не коммитить.
- Только явные пути в `git add`.
- Обёртка `rtk` перехватывает голый `go test` — везде использовать `/usr/bin/go`.
- Не трогать `:8090` (swift) и пользовательский Brave.

## 1. Шаг 30b — Закрытие Шага 30 в `ROADMAP.md`
- Перевести Шаг 30 в `[x]` с коммитом `0b801ea` (`internal/e2e/full_acceptance_test.go`, 587 строк).
- Явно зафиксировать: `go test -race -count=1 ./internal/e2e/...` зелёный через `/usr/bin/go`, live-часть спрятана за `SITEFORGE_ACCEPTANCE_LIVE=1` и отложена до поднятия `Basalt :8080` и запаса свободной ОЗУ.
- Закоммитить строго `git add ROADMAP.md`.

## 2. Шаг 30b-live (опционально)
- Только после освобождения ОЗУ и поднятия `Basalt :8080`.
- Запуск: `SITEFORGE_ACCEPTANCE_LIVE=1 SITEFORGE_BROWSER=/usr/bin/brave /usr/bin/go test -v -race -count=1 -p 1 -run TestFullAcceptanceTochkaSchool ./internal/e2e/... 2>&1 | tee /tmp/siteforge-step30-live.log`.

## 3. Шаг 31a — Пре-релизный аудит (read-only)
- Проверить `git ls-files` на отсутствие `*.zip`, `*.har`, `*.dump`, `*.pcap`, `*.py`, `*.ts`, `*.env`, `*.key`, `*.pem`, `node_modules` и секретов.
- Проверить наличие `README.md`, `LICENSE`, `Makefile`, `git status --short` и `git remote -v`.

## 4. Шаг 31b — Релизная сборка и публикация `v1.0.0` (после зелёного 31a)
- `/usr/bin/go vet ./...` и сборка статических бинарников (`make build` → `dist/siteforge`, `dist/siteforge-formd` с `-ldflags="-s -w"`).
- Создать публичный репозиторий `blackzxone-spec/siteforge-go`, настроить `origin`, запушить `main`.
- Поставить аннотированный тег `v1.0.0`, создать GitHub Release с notes из `README.md` и приложить оба бинарника.
- Обновить Шаг 31 в `ROADMAP.md` явным `git add ROADMAP.md`.

## 5. Шаг 32-rerun — Повторный чи[стый прогон]
<!-- ВНИМАНИЕ: исходное сообщение пользователя оборвано на «Повторный чи…»;
     разделы 5–6 восстановлены из контекста сессии. Переслать точный текст при желании. -->
- Повторный боевой прогон цикла 32 (32a-холостой → 32c-приёмка) на `https://tochka-school.ru/` после всех фиксов (включая правки gate_cleanup/regex из 30a).
- Итог — копия `docs/step32_report_template.md`, заполненная в `/tmp/siteforge-step32-rerun-report-<дата>.md`; сырые дампы только в `/tmp/siteforge-step32-*/`.
- При успехе — обновить строку Шага 32 в `ROADMAP.md` (явный `git add ROADMAP.md`).

## 6. Post-release Follow-up (после v1.0.0)
- Ответ блокеров Deploy Gate ~3 МБ (3371 элементов): пагинация/агрегация в 400-ответе + фильтрация substring-совпадений (кандидат из отчёта 32c: `/tmp/siteforge-step32-tochka/report.md`).
- Substring-шум brand-скана: токен «32c» матчится в CSS-селекторах и hex-цветах — уточнить токенизацию/фильтрацию.
- Оба пункта — отдельные минимальные фиксы с регрессионными тестами (Zero-Mock), по одному коммиту на пункт.