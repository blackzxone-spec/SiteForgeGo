package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteAtomicSuccess(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "file.txt")

	if err := WriteAtomic(path, []byte("данные"), 0o644); err != nil {
		t.Fatalf("WriteAtomic: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "данные" {
		t.Errorf("содержимое = %q, хочу \"данные\"", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Errorf("права = %o, хочу 644", perm)
	}

	// Перезапись с другими правами.
	if err := WriteAtomic(path, []byte("обновлено"), 0o640); err != nil {
		t.Fatalf("перезапись WriteAtomic: %v", err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile после перезаписи: %v", err)
	}
	if string(data) != "обновлено" {
		t.Errorf("содержимое после перезаписи = %q", data)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatalf("Stat после перезаписи: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o640 {
		t.Errorf("права после перезаписи = %o, хочу 640", perm)
	}

	// Временных файлов в каталоге не осталось.
	entries, err := os.ReadDir(filepath.Join(dir, "sub"))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("в каталоге остался временный файл: %d записей", len(entries))
	}
}

func TestWriteAtomicFailureKeepsOriginal(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("исходник"), 0o644); err != nil {
		t.Fatalf("подготовка: %v", err)
	}

	// Файл в середине пути: каталог создать нельзя.
	err := WriteAtomic(filepath.Join(blocker, "child", "file.txt"), []byte("x"), 0o644)
	if err == nil {
		t.Fatal("ожидалась ошибка создания каталога")
	}
	data, err := os.ReadFile(blocker)
	if err != nil {
		t.Fatalf("исходный файл должен остаться читаемым: %v", err)
	}
	if string(data) != "исходник" {
		t.Errorf("исходный файл повреждён: %q", data)
	}
}

func TestInitProjectStructure(t *testing.T) {
	m := NewManagerAt(t.TempDir())

	meta, err := m.Init("school-1", "Школа №1", "https://tochka-school.ru/")
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if meta.Rev != 1 {
		t.Errorf("rev = %d, хочу 1", meta.Rev)
	}
	if meta.ID != "school-1" || meta.SourceURL != "https://tochka-school.ru/" {
		t.Errorf("метаданные: %+v", meta)
	}

	dir := m.ProjectDir("school-1")
	for _, sub := range []string{DirDonor, DirWorking, DirSnapshots, DirExports} {
		if !dirExists(filepath.Join(dir, sub)) {
			t.Errorf("отсутствует поддиректория %s", sub)
		}
	}
	for _, name := range []string{FileProjectMeta, FileURLMap, FileAssetRegistry, FileFactRegistry, FileWAL} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("отсутствует документ %s", name)
		}
	}

	// Реестры инициализированы пустыми (не null) массивами.
	var urlMap URLMap
	if err := ReadJSONFile(filepath.Join(dir, FileURLMap), &urlMap); err != nil {
		t.Fatalf("ReadJSONFile urlmap: %v", err)
	}
	if urlMap.Pages == nil || len(urlMap.Pages) != 0 {
		t.Errorf("urlmap.pages = %#v, хочу пустой массив", urlMap.Pages)
	}
	var assets AssetRegistry
	if err := ReadJSONFile(filepath.Join(dir, FileAssetRegistry), &assets); err != nil {
		t.Fatalf("ReadJSONFile assets: %v", err)
	}
	if assets.Assets == nil || len(assets.Assets) != 0 {
		t.Errorf("assets.assets = %#v, хочу пустой массив", assets.Assets)
	}
	var facts FactRegistry
	if err := ReadJSONFile(filepath.Join(dir, FileFactRegistry), &facts); err != nil {
		t.Fatalf("ReadJSONFile facts: %v", err)
	}
	if facts.Facts == nil || len(facts.Facts) != 0 {
		t.Errorf("facts.facts = %#v, хочу пустой массив", facts.Facts)
	}

	// Начальный снимок rev_1 создан.
	if !dirExists(filepath.Join(dir, DirSnapshots, "rev_1")) {
		t.Error("отсутствует начальный снимок rev_1")
	}

	// Повторная инициализация отклоняется.
	if _, err := m.Init("school-1", "другое имя", "https://example.com/"); err == nil {
		t.Fatal("повторная инициализация обязана отклоняться")
	}
}

func TestInitRejectsBadID(t *testing.T) {
	m := NewManagerAt(t.TempDir())
	for _, id := range []string{"", ".", "..", "a/b", `a\b`, "x..y"} {
		if _, err := m.Init(id, "имя", "https://example.com/"); err == nil {
			t.Errorf("идентификатор %q обязан отклоняться", id)
		}
	}
}

func TestMutateIncrementsRevAndWritesWAL(t *testing.T) {
	m := NewManagerAt(t.TempDir())
	if _, err := m.Init("p", "P", "https://example.com/"); err != nil {
		t.Fatalf("Init: %v", err)
	}

	for want := 2; want <= 4; want++ {
		payload := fmt.Sprintf("rev %d", want)
		err := m.Mutate("p", "test", func(tx *Tx) error {
			return tx.WriteFile("working/probe.txt", []byte(payload), 0o644)
		})
		if err != nil {
			t.Fatalf("Mutate до rev %d: %v", want, err)
		}
	}

	meta, err := m.ReadMeta("p")
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	if meta.Rev != 4 {
		t.Errorf("rev = %d, хочу 4", meta.Rev)
	}

	entries, err := m.ReadWAL("p")
	if err != nil {
		t.Fatalf("ReadWAL: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("записей журнала = %d, хочу 3", len(entries))
	}
	last := entries[len(entries)-1]
	if last.Op != WALopMutate || last.Rev != 4 || last.PrevRev != 3 || last.Snapshot != "rev_3" {
		t.Errorf("последняя запись журнала: %+v", last)
	}

	// Снимки rev_1..rev_3 существуют (состояния до каждой мутации).
	for n := 1; n <= 3; n++ {
		if !dirExists(filepath.Join(m.ProjectDir("p"), DirSnapshots, fmt.Sprintf("rev_%d", n))) {
			t.Errorf("отсутствует снимок rev_%d", n)
		}
	}

	data, err := os.ReadFile(filepath.Join(m.ProjectDir("p"), DirWorking, "probe.txt"))
	if err != nil {
		t.Fatalf("чтение probe.txt: %v", err)
	}
	if string(data) != "rev 4" {
		t.Errorf("probe.txt = %q, хочу \"rev 4\"", data)
	}
}

func TestMutateFnErrorKeepsStateConsistent(t *testing.T) {
	m := NewManagerAt(t.TempDir())
	if _, err := m.Init("p", "P", "https://example.com/"); err != nil {
		t.Fatalf("Init: %v", err)
	}

	boom := errors.New("сбой внутри мутации")
	err := m.Mutate("p", "test", func(tx *Tx) error { return boom })
	if err == nil || !errors.Is(err, boom) {
		t.Fatalf("Mutate обязана вернуть ошибку fn: %v", err)
	}

	meta, err := m.ReadMeta("p")
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	if meta.Rev != 1 {
		t.Errorf("rev = %d, хочу 1 (ревизия не меняется при ошибке)", meta.Rev)
	}
	entries, err := m.ReadWAL("p")
	if err != nil {
		t.Fatalf("ReadWAL: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("журнал не должен пополняться при ошибке: %d записей", len(entries))
	}
}

func TestMutateRejectsBadArgs(t *testing.T) {
	m := NewManagerAt(t.TempDir())
	if _, err := m.Init("p", "P", "https://example.com/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := m.Mutate("p", "", func(tx *Tx) error { return nil }); err == nil {
		t.Error("пустой тип мутации обязан отклоняться")
	}
	if err := m.Mutate("p", "test", nil); err == nil {
		t.Error("мутация без функции обязана отклоняться")
	}
}

func TestTxRejectsPathEscape(t *testing.T) {
	m := NewManagerAt(t.TempDir())
	if _, err := m.Init("p", "P", "https://example.com/"); err != nil {
		t.Fatalf("Init: %v", err)
	}

	cases := []string{"../escape.txt", "/tmp/evil.txt"}
	for _, rel := range cases {
		err := m.Mutate("p", "test", func(tx *Tx) error {
			return tx.WriteFile(rel, []byte("x"), 0o644)
		})
		if err == nil {
			t.Errorf("путь %q вне проекта обязан отклоняться", rel)
		}
	}
}

func TestApplyUndoRedoCycle(t *testing.T) {
	m := NewManagerAt(t.TempDir())
	if _, err := m.Init("p", "P", "https://example.com/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	docPath := filepath.Join(m.ProjectDir("p"), DirWorking, "doc.txt")

	// Мутация: rev 1 -> 2, появляется doc.txt.
	if err := m.Mutate("p", "add-doc", func(tx *Tx) error {
		return tx.WriteFile("working/doc.txt", []byte("версия 2"), 0o644)
	}); err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	data, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("чтение doc.txt: %v", err)
	}
	if string(data) != "версия 2" {
		t.Errorf("doc.txt = %q", data)
	}

	// Undo: rev 2 -> 1, doc.txt исчезает (состояние rev_1).
	if err := m.Undo("p"); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	meta, err := m.ReadMeta("p")
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	if meta.Rev != 1 {
		t.Errorf("rev после Undo = %d, хочу 1", meta.Rev)
	}
	if _, err := os.Stat(docPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Undo не вернул состояние rev_1: doc.txt всё ещё существует (%v)", err)
	}

	// Undo на начальной ревизии отклоняется.
	if err := m.Undo("p"); err == nil {
		t.Fatal("Undo на ревизии 1 обязан отклоняться")
	}

	// Redo: rev 1 -> 2, doc.txt возвращается.
	if err := m.Redo("p"); err != nil {
		t.Fatalf("Redo: %v", err)
	}
	meta, err = m.ReadMeta("p")
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	if meta.Rev != 2 {
		t.Errorf("rev после Redo = %d, хочу 2", meta.Rev)
	}
	data, err = os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("чтение doc.txt после Redo: %v", err)
	}
	if string(data) != "версия 2" {
		t.Errorf("doc.txt после Redo = %q", data)
	}

	// Redo дальше некуда.
	if err := m.Redo("p"); err == nil {
		t.Fatal("Redo без снимка rev_3 обязан отклоняться")
	}
}

func TestUndoRedoMultipleMutations(t *testing.T) {
	m := NewManagerAt(t.TempDir())
	if _, err := m.Init("p", "P", "https://example.com/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	writeDoc := func(content string) func(*Tx) error {
		return func(tx *Tx) error {
			return tx.WriteFile("working/doc.txt", []byte(content), 0o644)
		}
	}
	docPath := filepath.Join(m.ProjectDir("p"), DirWorking, "doc.txt")
	readDoc := func(t *testing.T) (string, bool) {
		t.Helper()
		data, err := os.ReadFile(docPath)
		if errors.Is(err, os.ErrNotExist) {
			return "", false
		}
		if err != nil {
			t.Fatalf("чтение doc.txt: %v", err)
		}
		return string(data), true
	}

	if err := m.Mutate("p", "a", writeDoc("A")); err != nil {
		t.Fatalf("Mutate A: %v", err)
	}
	if err := m.Mutate("p", "b", writeDoc("B")); err != nil {
		t.Fatalf("Mutate B: %v", err)
	}

	// Откаты: B -> A -> (пусто).
	if err := m.Undo("p"); err != nil {
		t.Fatalf("Undo 1: %v", err)
	}
	if got, ok := readDoc(t); !ok || got != "A" {
		t.Errorf("после Undo 1: doc.txt = %q (существование %v), хочу \"A\"", got, ok)
	}
	if err := m.Undo("p"); err != nil {
		t.Fatalf("Undo 2: %v", err)
	}
	if _, ok := readDoc(t); ok {
		t.Error("после Undo 2 doc.txt обязан отсутствовать (состояние rev_1)")
	}

	// Повторы: A -> B.
	if err := m.Redo("p"); err != nil {
		t.Fatalf("Redo 1: %v", err)
	}
	if got, _ := readDoc(t); got != "A" {
		t.Errorf("после Redo 1: doc.txt = %q, хочу \"A\"", got)
	}
	if err := m.Redo("p"); err != nil {
		t.Fatalf("Redo 2: %v", err)
	}
	if got, _ := readDoc(t); got != "B" {
		t.Errorf("после Redo 2: doc.txt = %q, хочу \"B\"", got)
	}

	// Новая мутация после откатов обрезает ветку redo.
	if err := m.Undo("p"); err != nil {
		t.Fatalf("Undo 3: %v", err)
	}
	if err := m.Mutate("p", "c", writeDoc("C")); err != nil {
		t.Fatalf("Mutate C: %v", err)
	}
	// Снимок rev_3 (ветка B) должен быть удалён как устаревший.
	if dirExists(filepath.Join(m.ProjectDir("p"), DirSnapshots, "rev_3")) {
		t.Error("устаревший снимок rev_3 не удалён после новой мутации")
	}
	// Redo после усечения невозможен (нечего повторять).
	if err := m.Redo("p"); err == nil {
		t.Fatal("Redo после усечения ветки обязан отклоняться")
	}
}

func TestRecoverRepairsMetaFromWAL(t *testing.T) {
	m := NewManagerAt(t.TempDir())
	if _, err := m.Init("p", "P", "https://example.com/"); err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Симуляция аварии: операция завершена и записана в журнал,
	// но project.json не обновлён (rev остался 1, журнал говорит rev 7).
	walPath := filepath.Join(m.ProjectDir("p"), FileWAL)
	entry, err := json.Marshal(WALEntry{
		TS:       "2026-12-17T00:00:00Z",
		Op:       WALopMutate,
		Rev:      7,
		PrevRev:  1,
		Snapshot: "rev_1",
	})
	if err != nil {
		t.Fatalf("маршал записи: %v", err)
	}
	f, err := os.OpenFile(walPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("открытие журнала: %v", err)
	}
	if _, err := f.Write(append(entry, '\n')); err != nil {
		f.Close()
		t.Fatalf("запись журнала: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("закрытие журнала: %v", err)
	}

	meta, err := m.Recover("p")
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if meta.Rev != 7 {
		t.Errorf("rev после Recover = %d, хочу 7", meta.Rev)
	}
	// Проверка на диске.
	onDisk, err := m.ReadMeta("p")
	if err != nil {
		t.Fatalf("ReadMeta после Recover: %v", err)
	}
	if onDisk.Rev != 7 {
		t.Errorf("project.json на диске: rev = %d, хочу 7", onDisk.Rev)
	}
}

func TestRecoverAppendsGapEntry(t *testing.T) {
	m := NewManagerAt(t.TempDir())
	if _, err := m.Init("p", "P", "https://example.com/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := m.Mutate("p", "test", func(tx *Tx) error { return nil }); err != nil {
		t.Fatalf("Mutate: %v", err)
	}

	// Симуляция аварии между обновлением project.json и записью журнала:
	// на диске rev выше журнала (журнал знает rev 2, meta — rev 3).
	metaPath := filepath.Join(m.ProjectDir("p"), FileProjectMeta)
	var meta ProjectMeta
	if err := ReadJSONFile(metaPath, &meta); err != nil {
		t.Fatalf("чтение project.json: %v", err)
	}
	meta.Rev = 3
	if err := WriteJSONAtomic(metaPath, &meta, 0o644); err != nil {
		t.Fatalf("запись project.json: %v", err)
	}

	recovered, err := m.Recover("p")
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if recovered.Rev != 3 {
		t.Errorf("rev после Recover = %d, хочу 3", recovered.Rev)
	}
	entries, err := m.ReadWAL("p")
	if err != nil {
		t.Fatalf("ReadWAL: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("записей журнала = %d, хочу 2 (исходная + recover)", len(entries))
	}
	gap := entries[len(entries)-1]
	if gap.Op != WALopRecover || gap.Rev != 3 {
		t.Errorf("запись восстановления: %+v", gap)
	}
}

func TestReadWALSkipsMalformedTail(t *testing.T) {
	m := NewManagerAt(t.TempDir())
	if _, err := m.Init("p", "P", "https://example.com/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := m.Mutate("p", "test", func(tx *Tx) error { return nil }); err != nil {
			t.Fatalf("Mutate: %v", err)
		}
	}

	// Недописанная строка в конце журнала (авария во время записи).
	walPath := filepath.Join(m.ProjectDir("p"), FileWAL)
	f, err := os.OpenFile(walPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("открытие журнала: %v", err)
	}
	if _, err := f.WriteString(`{"ts":"2026-12-17T00:0`); err != nil {
		f.Close()
		t.Fatalf("запись обрывка: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("закрытие журнала: %v", err)
	}

	entries, err := m.ReadWAL("p")
	if err != nil {
		t.Fatalf("ReadWAL: %v", err)
	}
	if len(entries) != 2 {
		t.Errorf("корректных записей = %d, хочу 2 (обрывок отброшен)", len(entries))
	}
}

func TestNewManagerModes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	desktop, err := NewManager(false)
	if err != nil {
		t.Fatalf("NewManager(false): %v", err)
	}
	want := filepath.Join(home, ".local", "share", "siteforge", "projects")
	if desktop.BaseDir != want {
		t.Errorf("desktop BaseDir = %q, хочу %q", desktop.BaseDir, want)
	}

	t.Chdir(t.TempDir())
	server, err := NewManager(true)
	if err != nil {
		t.Fatalf("NewManager(true): %v", err)
	}
	if server.BaseDir != filepath.Join("data", "projects") {
		t.Errorf("server BaseDir = %q, хочу data/projects", server.BaseDir)
	}
}
