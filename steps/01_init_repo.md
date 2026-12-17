# Шаг 01: Инициализация репозитория и фиксация зависимостей

## Цель
Создать каркас Go-репозитория `SiteForge Go`, зафиксировать проверенные версии библиотек в `go.mod` и подготовить базовую инфраструктуру сборки.

## Создаваемые файлы и директории
- `go.mod`, `go.sum`
- `cmd/siteforge/`, `cmd/formd/`
- `internal/{config,storage,server,scraper,indexer,ai,patcher,jobs,deploy}/`
- `web/{components}/`, `testdata/`
- `.gitignore`, `Makefile`, `LICENSE`

## Требования (SPEC_v3.md, CRITICAL_REQUIREMENTS.md & REVERSE_ENGINEERING.md)
- Версия Go: `1.22+`.
- Зафиксировать в `go.mod` точные версии:
  - `github.com/go-rod/rod`
  - `github.com/PuerkitoBio/goquery`
  - `github.com/sashabaranov/go-openai`
  - `golang.org/x/crypto`
- В `Makefile` предусмотреть цели: `build` (`CGO_ENABLED=0 go build -ldflags="-s -w"`), `test` (`go test -v -race ./...`), `vet` (`go vet ./...`), `install-user`.
- В `.gitignore` обязательно исключить бинарники, `dist/`, временные файлы, локальные пользовательские данные и сетевые дампы (`*.har`).

## Критерии приёмки
1. Команды `go mod verify`, `go vet ./...` проходят без ошибок.
2. Отсутствуют любые зависимости от Python или Node.js внутри репозитория.
