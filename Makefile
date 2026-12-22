# SiteForge Go — сборка и проверка
# Ворота качества (AGENTS.md §3): build -> vet -> test

GO      ?= go
LDFLAGS  = -s -w

# CGO_ENABLED=0 применяется только к сборке статических бинарников;
# цель test использует CGO по умолчанию (детектор гонок требует cgo).

.PHONY: all build test vet fmt install install-user package deb clean

PKGVER ?= 1.0.0
PREFIX ?= /usr/local

all: build

## build: статическая сборка бинарников (CGO_ENABLED=0, -trimpath, -s -w)
## cmd/siteforge появляется на Шаге 04, cmd/formd — на Шаге 25;
## ещё не созданные входные точки пропускаются с явным сообщением.
build:
	@mkdir -p dist
	@for app in siteforge formd; do \
		if ls cmd/$$app/*.go >/dev/null 2>&1; then \
			echo "build: dist/$$app"; \
			CGO_ENABLED=0 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o "dist/$$app" "./cmd/$$app" || exit 1; \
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

## install: системная установка в $(PREFIX)/bin (поддерживает DESTDIR;
## install-user — пользовательский вариант в ~/.local/bin)
install: build
	install -d "$(DESTDIR)$(PREFIX)/bin"
	install -m 755 dist/siteforge "$(DESTDIR)$(PREFIX)/bin/siteforge"
	install -m 755 dist/formd "$(DESTDIR)$(PREFIX)/bin/formd"

## install-user: установка в ~/.local/bin
install-user: build
	install -d $(HOME)/.local/bin
	install -m 755 dist/siteforge $(HOME)/.local/bin/siteforge
	install -m 755 dist/formd $(HOME)/.local/bin/formd

## package: Arch-пакет (.pkg.tar.zst) через makepkg: tarball из git HEAD
## (дерево должно быть закоммичено) + PKGBUILD из корня; артефакты в .pkgbuild/
package:
	@rm -rf .pkgbuild && mkdir -p .pkgbuild
	@git archive --format=tar.gz --prefix="siteforge-$(PKGVER)/" -o ".pkgbuild/siteforge-$(PKGVER).tar.gz" HEAD
	@cp PKGBUILD .pkgbuild/
	@cd .pkgbuild && makepkg -f --noconfirm
	@echo "package: $$(ls .pkgbuild/*.pkg.tar.zst 2>/dev/null)"

## deb: .deb-пакет Ubuntu/Debian (scripts/build-deb.sh, артефакт в .debbuild/)
deb:
	@scripts/build-deb.sh $(PKGVER)

## clean: артефакты сборки
clean:
	rm -rf dist/
