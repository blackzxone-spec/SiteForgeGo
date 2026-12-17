# Шаг 29: Упаковка под Linux (CachyOS / Arch / Ubuntu) и документация GitHub

## Цель
Подготовить пакеты установки для целевых дистрибутивов Linux, Docker-сборку и чистовую документацию репозитория для публикации на GitHub.

## Целевые файлы
- `Makefile`
- `packaging/arch/PKGBUILD` + `packaging/arch/siteforge.desktop`
- `packaging/deb/build_deb.sh`
- `Dockerfile` + `docker-compose.yml`
- `README.md`

## Требования
- Сборка статических бинарников `dist/siteforge` и `dist/siteforge-formd` (`CGO_ENABLED=0`).
- `PKGBUILD` для CachyOS / Arch Linux с корректным `.desktop`-ярлыком (с учётом `StartupWMClass` для корректной работы правил окон в Hyprland / GNOME).
- Скрипт сборки `.deb` для Ubuntu / Debian.
- `Dockerfile` с запуском в режиме `--server` с обязательной авторизацией и без флага `--no-sandbox` по умолчанию.
- Подробный `README.md` на русском и английском с архитектурой, инструкцией запуска, руководством по деплою и ссылкой на регламент `REVERSE_ENGINEERING.md`.
- Проверка чистоты репозитория: в дереве проекта отсутствуют `.har`, Python-скрипты, `node_modules` и временные дампы.

## Тесты и приёмка
- Проверка `make build`, валидация синтаксиса `PKGBUILD` и успешная сборка Docker-образа.
