# Шаг 31: Публикация SiteForge Go на GitHub (релиз v1.0.0)

## Цель
Опубликовать чистый репозиторий SiteForge Go и первый релиз **v1.0.0** на GitHub
под аккаунтом `blackzxone-spec`.

## 1. Пре-релизная проверка чистоты
Перед созданием репозитория убедиться, что в отслеживаемых файлах отсутствуют:
```bash
git ls-files | grep -E '\.(zip|har|py|ts)$'   # дампы, архивы, чужие рантаймы — пусто
git ls-files | grep -i '_old_archives'        # архивные копии — пусто
git ls-files | grep -Ei 'secret|api[_-]?key|token|credential|\.env'  — пусто
git ls-files | grep -E 'config\.json$'        # локальные пользовательские конфиги — пусто
git status --short                            # рабочее дерево чистое
```
Отдельно проверить историю (`git log --all -p | grep -i 'api_key.*:.*[A-Za-z0-9]'`
или gitleaks/trufflehog при наличии): секреты не должны присутствовать даже в
прошлых коммитах. `*.zip` и `_old_archives/` игнорируются `.gitignore` — в
репозиторий не попадают; `dist/` (бинарники) также вне git и прикладывается
только к релизу.

## 2. Создание репозитория на GitHub
```bash
gh repo create siteforge-go --public --source=. --remote=origin \
  --description "SiteForge Go — локальная платформа захвата, локализации и безопасного AI-редактирования сайтов"
```
Либо вручную: создать публичный репозиторий `siteforge-go` на github.com
под аккаунтом `blackzxone-spec`, затем привязать remote:
```bash
git remote add origin git@github.com:blackzxone-spec/siteforge-go.git
```

## 3. Пуш основной ветки и тега
```bash
git tag -a v1.0.0 -m "SiteForge Go v1.0.0 — первый релиз (Вехи 1–4 закрыты)"
git push -u origin main && git push origin v1.0.0
```

## 4. GitHub Release v1.0.0
Собрать статические бинарники и создать релиз с кратким описанием из README.md:
```bash
make build   # dist/siteforge, dist/formd — CGO_ENABLED=0, -ldflags="-s -w"
# переименовать formd в siteforge-formd для единообразия имён релиза:
cp dist/formd dist/siteforge-formd
gh release create v1.0.0 dist/siteforge dist/siteforge-formd \
  --title "SiteForge Go v1.0.0" \
  --notes-file <краткое описание из README.md>
```

## Критерии приёмки
1. Репозиторий `blackzxone-spec/siteforge-go` открывается на GitHub (публичный).
2. `README.md` и `LICENSE` отображаются корректно (рендерятся GitHub'ом).
3. В релизе v1.0.0 доступны для скачивания бинарники `siteforge` и
   `siteforge-formd` (статические, `CGO_ENABLED=0`).
4. В дереве репозитория нет мусора: `*.zip`, `*.har`, `_old_archives/`,
   секретов, локальных конфигов и дампов — не обнаружено.
