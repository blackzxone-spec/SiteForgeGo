package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Manager — точка доступа к хранилищу проектов. BaseDir — корневой каталог
// проектов (~/.local/share/siteforge/projects в desktop-режиме или
// ./data/projects в server-режиме, Шаг 03).
type Manager struct {
	BaseDir string

	mu    sync.Mutex               // мутирует locks (ленивая инициализация карты)
	locks map[string]*sync.RWMutex // пер-проектная сериализация Mutate/Undo/Redo (P1-5)
	// и координация чтений working/ (P2-8)
}

// NewManager создаёт менеджер хранилища: serverMode=true — ./data/projects
// (серверный/Docker-режим), serverMode=false — ~/.local/share/siteforge/projects.
func NewManager(serverMode bool) (*Manager, error) {
	if serverMode {
		return &Manager{BaseDir: filepath.Join(".", "data", "projects")}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("storage: не удалось определить домашний каталог: %w", err)
	}
	return &Manager{BaseDir: filepath.Join(home, ".local", "share", "siteforge", "projects")}, nil
}

// NewManagerAt создаёт менеджер с явно указанным корневым каталогом
// (тесты и нестандартные размещения данных).
func NewManagerAt(baseDir string) *Manager {
	return &Manager{BaseDir: baseDir}
}

// ProjectDir возвращает корень каталога проекта.
func (m *Manager) ProjectDir(id string) string {
	return filepath.Join(m.BaseDir, id)
}

// projectLock возвращает RWMutex проекта: Mutate/Undo/Redo одного проекта
// выполняются строго последовательно (P1-5: lost update ревизии, дубликаты
// rev в журнале и гонка snapshot check-then-act устранены сериализацией).
// ReadLock/ReadUnlock дают читателям working/ совместный доступ и ждут
// завершения мутаций (P2-8: окно rename working/ закрыто для читателей).
// Карта растёт с числом проектов и по размеру не ограничена сознательно
// (проекты конечны, один мьютекс на проект — пренебрежимо).
func (m *Manager) projectLock(id string) *sync.RWMutex {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = make(map[string]*sync.RWMutex)
	}
	lock, ok := m.locks[id]
	if !ok {
		lock = &sync.RWMutex{}
		m.locks[id] = lock
	}
	m.mu.Unlock()
	return lock
}

// ValidateProjectID проверяет идентификатор проекта на пригодность для
// использования в пути файловой системы (защита от path traversal).
func ValidateProjectID(id string) error {
	if id == "" || id == "." || id == ".." {
		return fmt.Errorf("storage: некорректный идентификатор проекта %q", id)
	}
	if strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return fmt.Errorf("storage: идентификатор проекта %q содержит запрещённые символы", id)
	}
	return nil
}

// Init создаёт проект: поддиректории donor/, working/, snapshots/, exports/,
// пустые документы project.json (rev=1), urlmap.json, assets.json, facts.json,
// журнал wal.jsonl и начальный снимок состояния rev_1.
func (m *Manager) Init(id, name, sourceURL string) (*ProjectMeta, error) {
	if err := ValidateProjectID(id); err != nil {
		return nil, err
	}
	dir := m.ProjectDir(id)
	metaPath := filepath.Join(dir, FileProjectMeta)
	if _, err := os.Stat(metaPath); err == nil {
		return nil, fmt.Errorf("storage: проект %q уже инициализирован (%s существует)", id, FileProjectMeta)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("storage: не удалось проверить проект %q: %w", id, err)
	}

	for _, sub := range []string{DirDonor, DirWorking, DirSnapshots, DirExports} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, fmt.Errorf("storage: не удалось создать %s/%s: %w", id, sub, err)
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	meta := &ProjectMeta{
		ID:        id,
		Name:      name,
		SourceURL: sourceURL,
		CreatedAt: now,
		UpdatedAt: now,
		Rev:       1,
	}
	docs := []any{
		meta,
		&URLMap{Pages: []URLPage{}},
		&AssetRegistry{Assets: []Asset{}},
		&FactRegistry{Facts: []Fact{}},
	}
	for i, doc := range docs {
		filename := []string{FileProjectMeta, FileURLMap, FileAssetRegistry, FileFactRegistry}[i]
		if err := WriteJSONAtomic(filepath.Join(dir, filename), doc, 0o644); err != nil {
			return nil, err
		}
	}
	if err := WriteAtomic(filepath.Join(dir, FileWAL), nil, 0o644); err != nil {
		return nil, err
	}
	if err := m.snapshot(id, meta.Rev); err != nil {
		return nil, fmt.Errorf("storage: не удалось создать начальный снимок: %w", err)
	}
	return meta, nil
}

// ReadMeta читает project.json проекта.
func (m *Manager) ReadMeta(id string) (*ProjectMeta, error) {
	if err := ValidateProjectID(id); err != nil {
		return nil, err
	}
	var meta ProjectMeta
	path := filepath.Join(m.ProjectDir(id), FileProjectMeta)
	if err := ReadJSONFile(path, &meta); err != nil {
		return nil, fmt.Errorf("storage: не удалось прочитать %s: %w", FileProjectMeta, err)
	}
	if meta.Rev < 1 {
		return nil, fmt.Errorf("storage: некорректная ревизия в %s: %d", FileProjectMeta, meta.Rev)
	}
	return &meta, nil
}

func (m *Manager) writeMeta(id string, meta *ProjectMeta) error {
	return WriteJSONAtomic(filepath.Join(m.ProjectDir(id), FileProjectMeta), meta, 0o644)
}

// Tx — контекст одной транзакции мутации: записи выполняются только внутри
// каталога проекта и только атомарно (WriteAtomic).
type Tx struct {
	mgr *Manager
	dir string
}

func (tx *Tx) resolve(rel string) (string, error) {
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("storage: путь транзакции %q обязан быть относительным", rel)
	}
	clean := filepath.Clean(rel)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("storage: путь транзакции %q выходит за пределы проекта", rel)
	}
	return filepath.Join(tx.dir, clean), nil
}

// WriteFile атомарно записывает файл относительно корня проекта.
func (tx *Tx) WriteFile(rel string, data []byte, perm os.FileMode) error {
	return tx.WriteFileStream(rel, bytes.NewReader(data), perm)
}

// WriteFileStream — потоковый вариант WriteFile (P3-7): источник читателя
// копируется через io.Copy во временный файл в каталоге проекта с той же
// атомарностью (WriteAtomicStream); тело целиком в памяти не удерживается.
func (tx *Tx) WriteFileStream(rel string, r io.Reader, perm os.FileMode) error {
	path, err := tx.resolve(rel)
	if err != nil {
		return err
	}
	return WriteAtomicStream(path, r, perm)
}

// WriteJSON атомарно записывает JSON-документ относительно корня проекта.
func (tx *Tx) WriteJSON(rel string, v any) error {
	path, err := tx.resolve(rel)
	if err != nil {
		return err
	}
	return WriteJSONAtomic(path, v, 0o644)
}

// ReadJSON читает JSON-документ относительно корня проекта.
func (tx *Tx) ReadJSON(rel string, v any) error {
	path, err := tx.resolve(rel)
	if err != nil {
		return err
	}
	return ReadJSONFile(path, v)
}

// Mutate выполняет одну транзакцию мутации:
//  1. снимает текущее состояние working/ в snapshots/rev_<rev>/ (состояние
//     до изменения — основа Undo);
//  2. вызывает fn (все записи — только через Tx, атомарно);
//  3. увеличивает ревизию в project.json;
//  4. очищает устаревшие снимки ветки redo (rev >= новой ревизии);
//  5. фиксирует операцию в wal.jsonl.
//
// При ошибке fn ревизия и журнал не меняются (состояние остаётся
// согласованным: снимок rev_<текущая> совпадает с working/).
func (m *Manager) Mutate(id, kind string, fn func(tx *Tx) error) error {
	if err := ValidateProjectID(id); err != nil {
		return err
	}
	if strings.TrimSpace(kind) == "" {
		return fmt.Errorf("storage: не задан тип мутации")
	}
	if fn == nil {
		return fmt.Errorf("storage: мутация %q: не передана функция", kind)
	}

	lock := m.projectLock(id)
	lock.Lock()
	defer lock.Unlock()

	meta, err := m.ReadMeta(id)
	if err != nil {
		return err
	}
	if err := m.snapshot(id, meta.Rev); err != nil {
		return fmt.Errorf("storage: снимок перед мутацией %q: %w", kind, err)
	}

	tx := &Tx{mgr: m, dir: m.ProjectDir(id)}
	if err := fn(tx); err != nil {
		return fmt.Errorf("storage: мутация %q: %w", kind, err)
	}

	prevRev := meta.Rev
	meta.Rev++
	meta.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := m.writeMeta(id, meta); err != nil {
		return err
	}
	if err := m.pruneSnapshots(id, meta.Rev); err != nil {
		return err
	}
	return m.appendWAL(id, WALEntry{
		TS:       time.Now().UTC().Format(time.RFC3339),
		Op:       WALopMutate,
		Rev:      meta.Rev,
		PrevRev:  prevRev,
		Snapshot: fmt.Sprintf("rev_%d", prevRev),
	})
}

// Undo откатывает проект к предыдущей ревизии: текущее состояние сохраняется
// в снимок (основа Redo), working/ восстанавливается из snapshots/rev_<N-1>/,
// ревизия уменьшается, операция фиксируется в wal.jsonl.
func (m *Manager) Undo(id string) error {
	lock := m.projectLock(id)
	lock.Lock()
	defer lock.Unlock()

	meta, err := m.ReadMeta(id)
	if err != nil {
		return err
	}
	if meta.Rev <= 1 {
		return fmt.Errorf("storage: откат невозможен: достигнута начальная ревизия 1")
	}
	if err := m.snapshot(id, meta.Rev); err != nil {
		return fmt.Errorf("storage: снимок перед откатом: %w", err)
	}
	prevRev := meta.Rev
	if err := m.restore(id, prevRev-1); err != nil {
		return err
	}
	meta.Rev--
	meta.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := m.writeMeta(id, meta); err != nil {
		return err
	}
	return m.appendWAL(id, WALEntry{
		TS:       time.Now().UTC().Format(time.RFC3339),
		Op:       WALopUndo,
		Rev:      meta.Rev,
		PrevRev:  prevRev,
		Snapshot: fmt.Sprintf("rev_%d", prevRev-1),
	})
}

// Redo повторяет отменённую операцию: восстанавливает working/ из
// snapshots/rev_<N+1>/ и увеличивает ревизию.
func (m *Manager) Redo(id string) error {
	lock := m.projectLock(id)
	lock.Lock()
	defer lock.Unlock()

	meta, err := m.ReadMeta(id)
	if err != nil {
		return err
	}
	nextRev := meta.Rev + 1
	snapDir := m.snapshotDir(id, nextRev)
	if !dirExists(snapDir) {
		return fmt.Errorf("storage: нечего повторять: снимок %s отсутствует", filepath.Base(snapDir))
	}
	prevRev := meta.Rev
	if err := m.restore(id, nextRev); err != nil {
		return err
	}
	meta.Rev = nextRev
	meta.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := m.writeMeta(id, meta); err != nil {
		return err
	}
	return m.appendWAL(id, WALEntry{
		TS:       time.Now().UTC().Format(time.RFC3339),
		Op:       WALopRedo,
		Rev:      meta.Rev,
		PrevRev:  prevRev,
		Snapshot: fmt.Sprintf("rev_%d", prevRev),
	})
}

// Recover восстанавливает согласованность проекта после аварийного завершения:
// читает журнал wal.jsonl (недописанная последняя строка отбрасывается) и
// синхронизирует ревизию project.json с журналом.
func (m *Manager) Recover(id string) (*ProjectMeta, error) {
	meta, err := m.ReadMeta(id)
	if err != nil {
		return nil, err
	}
	entries, err := m.ReadWAL(id)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return meta, nil
	}
	last := entries[len(entries)-1]

	switch {
	case meta.Rev == last.Rev:
		return meta, nil
	case meta.Rev < last.Rev:
		// Операция завершена (снимок + файлы + журнал), но project.json
		// не обновлён — догоняем ревизию по журналу.
		meta.Rev = last.Rev
		if err := m.writeMeta(id, meta); err != nil {
			return nil, err
		}
		return meta, nil
	default:
		// Авария между обновлением project.json и записью журнала —
		// дополняем журнал записью восстановления.
		if err := m.appendWAL(id, WALEntry{
			TS:      time.Now().UTC().Format(time.RFC3339),
			Op:      WALopRecover,
			Rev:     meta.Rev,
			PrevRev: last.Rev,
			Note:    "устранён разрыв журнала операций",
		}); err != nil {
			return nil, err
		}
		return meta, nil
	}
}

// ReadWAL читает журнал операций. Недописанная (повреждённая) строка в конце
// файла означает аварию во время записи и означает остановку разбора:
// остальные записи считаются некорректными только если журнал повреждён
// в середине, что для append-only журнала невозможно без внешнего вмешательства.
func (m *Manager) ReadWAL(id string) ([]WALEntry, error) {
	data, err := os.ReadFile(filepath.Join(m.ProjectDir(id), FileWAL))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("storage: не удалось прочитать %s: %w", FileWAL, err)
	}
	var entries []WALEntry
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry WALEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			// Обрыв на записи — журнал обрывается здесь, остаток не читаем.
			break
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func (m *Manager) appendWAL(id string, entry WALEntry) error {
	data, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("storage: не удалось сериализовать запись журнала: %w", err)
	}
	data = append(data, '\n')

	path := filepath.Join(m.ProjectDir(id), FileWAL)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("storage: не удалось открыть %s: %w", FileWAL, err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("storage: не удалось записать %s: %w", FileWAL, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("storage: не удалось выполнить fsync %s: %w", FileWAL, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("storage: не удалось закрыть %s: %w", FileWAL, err)
	}
	return nil
}

// ReadLock/ReadUnlock — парная координация чтений working/ с мутациями
// проекта (P2-8): единственные операции, переименовывающие working/,
// — restore внутри Undo/Redo (под записью Lock); читатель, удерживающий
// RLock, никогда не застанет working/ отсутствующим или частично
// переименованным. Вызывать строго парой (обычно defer ReadUnlock сразу
// после ReadLock); код читателя не должен вызывать Mutate/Undo/Redo того
// же проекта (повторный захват того же мьютекса запрещён).
func (m *Manager) ReadLock(id string) { m.projectLock(id).RLock() }

// ReadUnlock освобождает захват ReadLock (парный вызов).
func (m *Manager) ReadUnlock(id string) { m.projectLock(id).RUnlock() }

func (m *Manager) snapshotDir(id string, rev int) string {
	return filepath.Join(m.ProjectDir(id), DirSnapshots, fmt.Sprintf("rev_%d", rev))
}

// snapshot копирует текущее working/ в snapshots/rev_<rev>/ (если снимок ещё
// не создан). Копия создаётся в темповый каталог и перемещается атомарным
// os.Rename — читатель снимка никогда не видит частичное состояние.
func (m *Manager) snapshot(id string, rev int) error {
	if rev < 1 {
		return fmt.Errorf("storage: некорректная ревизия снимка: %d", rev)
	}
	snapDir := m.snapshotDir(id, rev)
	if dirExists(snapDir) {
		return nil // состояние уже зафиксировано
	}
	tmpDir := fmt.Sprintf("%s.tmp-%d", snapDir, time.Now().UnixNano())
	if err := copyDir(filepath.Join(m.ProjectDir(id), DirWorking), tmpDir); err != nil {
		os.RemoveAll(tmpDir)
		return fmt.Errorf("storage: не удалось скопировать состояние в снимок rev_%d: %w", rev, err)
	}
	if err := os.Rename(tmpDir, snapDir); err != nil {
		os.RemoveAll(tmpDir)
		return fmt.Errorf("storage: не удалось завершить снимок rev_%d: %w", rev, err)
	}
	return nil
}

// restore заменяет working/ содержимым снимка rev_<rev> через два атомарных
// переименования (tmp -> working, старый working -> удаление) с откатом при
// сбое второго переименования.
func (m *Manager) restore(id string, rev int) error {
	snapDir := m.snapshotDir(id, rev)
	if !dirExists(snapDir) {
		return fmt.Errorf("storage: снимок rev_%d отсутствует", rev)
	}
	stamp := time.Now().UnixNano()
	workDir := filepath.Join(m.ProjectDir(id), DirWorking)
	tmpDir := fmt.Sprintf("%s.restore-%d", workDir, stamp)
	oldDir := fmt.Sprintf("%s.old-%d", workDir, stamp)

	if err := copyDir(snapDir, tmpDir); err != nil {
		os.RemoveAll(tmpDir)
		return fmt.Errorf("storage: не удалось восстановить снимок rev_%d: %w", rev, err)
	}
	if err := os.Rename(workDir, oldDir); err != nil {
		os.RemoveAll(tmpDir)
		return fmt.Errorf("storage: не удалось освободить working/ для восстановления rev_%d: %w", rev, err)
	}
	if err := os.Rename(tmpDir, workDir); err != nil {
		// Откат: возвращаем прежнее рабочее состояние.
		if rbErr := os.Rename(oldDir, workDir); rbErr != nil {
			return fmt.Errorf("storage: сбой восстановления rev_%d и отката (%s): %w; прежнее состояние сохранено в %s",
				rev, rbErr, err, oldDir)
		}
		return fmt.Errorf("storage: сбой восстановления rev_%d: %w", rev, err)
	}
	if err := os.RemoveAll(oldDir); err != nil {
		return fmt.Errorf("storage: восстановление rev_%d выполнено, но старая копия %s не удалена: %w", rev, oldDir, err)
	}
	return nil
}

// pruneSnapshots удаляет снимки rev_<N> с N >= keepBelowRev — устаревшую
// ветку redo после новой мутации (классическое усечение стека отмены).
func (m *Manager) pruneSnapshots(id string, keepBelowRev int) error {
	snapRoot := filepath.Join(m.ProjectDir(id), DirSnapshots)
	entries, err := os.ReadDir(snapRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("storage: не удалось прочитать каталог снимков: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "rev_") {
			continue
		}
		n, err := strconv.Atoi(strings.TrimPrefix(entry.Name(), "rev_"))
		if err != nil {
			continue // не каталог чистого rev_<N> (например, временная копия)
		}
		if n >= keepBelowRev {
			if err := os.RemoveAll(filepath.Join(snapRoot, entry.Name())); err != nil {
				return fmt.Errorf("storage: не удалось удалить устаревший снимок %s: %w", entry.Name(), err)
			}
		}
	}
	return nil
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// copyDir рекурсивно копирует каталог src в dst (файлы — через WriteAtomic,
// права сохраняются). Встреченный не-обычный файл (симлинк, сокет) — ошибка:
// в donor/working/ проекта ожидаются только обычные файлы.
func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("копирование %s: неожиданный тип файла %s", path, d.Type())
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("чтение %s: %w", path, err)
		}
		return WriteAtomic(target, data, info.Mode().Perm())
	})
}

// LocalFileFor возвращает путь проекта рабочей копии для слага страницы:
// корень → «working/index.html», прочие → «working/<slug>.html».
// Хелпер общий для scraper и patcher; лежит в storage, чтобы не было цикла импортов.
func LocalFileFor(slug string) string {
	name := slug + ".html"
	if slug == "index" {
		name = "index.html"
	}
	return strings.Join([]string{DirWorking, name}, "/")
}
