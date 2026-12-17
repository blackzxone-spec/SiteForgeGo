# Шаг 03: JSON-схемы данных и транзакционное хранилище с Undo/Redo

## Цель
Реализовать пакет `internal/storage` с жёсткими схемами данных проекта и атомарной записью файлов с поддержкой отката изменений.

## Целевые файлы
- `internal/storage/schemas.go` (`ProjectMeta`, `URLMap`, `AssetRegistry`, `FactRegistry`, `PatchDocument`)
- `internal/storage/atomic.go`
- `internal/storage/manager.go`
- `internal/storage/manager_test.go`

## Требования
- Рабочая директория проектов: `~/.local/share/siteforge/projects/<project_id>/` (или `./data/projects/` в server-режиме).
- Поддиректории проекта: `donor/`, `working/`, `snapshots/`, `exports/`.
- **Атомарная запись:** любая запись файла выполняется исключительно через временный файл в той же директории + `Sync()` + `os.Rename()`.
- **Контроль ревизий:** поле `rev` в `project.json` монотонно увеличивается при каждой мутации.
- **Undo / Redo и WAL:** перед каждым изменением сохраняется снимок в `snapshots/rev_<N>/`, а операция фиксируется в `wal.jsonl` для восстановления после аварийного завершения.

## Тесты и приёмка
- Unit-тесты: проверка атомарности записи, инкремента `rev`, полного цикла `Apply -> Undo -> Redo` и восстановления состояния из `wal.jsonl`.
