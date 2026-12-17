# SiteForge Go — сборка и проверка
# Ворота качества (AGENTS.md §3): build -> vet -> test

GO      ?= go
LDFLAGS  = -s -w

# CGO_ENABLED=0 применяется только к сборке статических бинарников;
# цель test использует CGO по умолчанию (детектор гонок требует cgo).

.PHONY: all build test vet fmt install-user clean

all: build

## build: статическая сборка бинарников (CGO_ENABLED=0, -s -w)
## cmd/siteforge появляется на Шаге 04, cmd/formd — на Шаге 25;
## ещё не созданные входные точки пропускаются с явным сообщением.
build:
	@mkdir -p dist
	@for app in siteforge formd; do \
		if ls cmd/$$app/*.go >/dev/null 2>&1; then \
			echo "build: dist/$$app"; \
			CGO_ENABLED=0 $(GO) build -ldflags="$(LDFLAGS)" -o "dist/$$app" "./cmd/$$app" || exit 1; \
		else \
			echo "build: cmd/$$app — входная точка ещё не создана, пропуск"; \
		fi; \
	done

## test: ворота качества с детекцией гонок
test:
	$(GO) test -v -race ./...

## vet: статический анализ
vet:
	$(GO) vet ./...

## fmt: проверка форматирования (непустой gofmt -l = ошибка)
fmt:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt: не отформатированы файлы:"; echo "$$out"; exit 1; fi; echo "gofmt: ok"

## install-user: установка в ~/.local/bin
install-user: build
	install -d $(HOME)/.local/bin
	install -m 755 dist/siteforge $(HOME)/.local/bin/siteforge
	install -m 755 dist/formd $(HOME)/.local/bin/formd

## clean: артефакты сборки
clean:
	rm -rf dist/
