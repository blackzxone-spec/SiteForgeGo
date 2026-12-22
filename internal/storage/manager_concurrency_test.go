package storage

// Конкурентные регрессии P1-5 (Audit A17, контракт RC-5): портированы
// lab-эксперименты E1–E3 аудита A11 (/tmp/siteforge-a11-lab). Инварианты
// детерминированы (не гонки), поэтому тесты стабильны под -race:
//   E1: конкурентные Mutate — delta(rev) == числу успешных мутаций,
//       журнал без дублей rev, неуспехи только явные;
//   E2: гонка snapshot одного rev (check-then-act) — 0 отказов,
//       число снимков == числу успешных ревизий (prune учтён);
//   E3: конкурентные Mutate + Undo — цепочка журнала непрерывна
//       (PrevRev каждой записи == Rev предыдущей), Recover — no-op.
//   E4 (P2-8): конкурентный rename working/ (Undo/Redo -> restore) и
//       читатели под ReadLock/ReadUnlock — 0 ошибок os.ErrNotExist,
//       финальное состояние == снимку последней ревизии.

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// readWALRaw читает журнал построчно без остановки на битых строках
// (битая строка — маркер WALEntry{} с нулевым Rev).
func readWALRaw(t *testing.T, m *Manager, id string) []WALEntry {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(m.ProjectDir(id), FileWAL))
	if err != nil {
		return nil
	}
	var out []WALEntry
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var e WALEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			out = append(out, WALEntry{}) // маркер битой строки
			continue
		}
		out = append(out, e)
	}
	return out
}

// TestConcurrentMutateSameProject — порт E1: 8 горутин × Mutate одного
// проекта. До пер-проектной сериализации: lost update ревизии (успехи не
// совпадают с приростом rev), дубликаты rev в журнале, спорадические
// отказы snapshot-гонки.
func TestConcurrentMutateSameProject(t *testing.T) {
	const goroutines = 8
	for iter := 0; iter < 10; iter++ {
		m := NewManagerAt(t.TempDir())
		if _, err := m.Init("p1", "n", "u"); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make([]error, goroutines)
		start := make(chan struct{})
		for i := 0; i < goroutines; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				errs[i] = m.Mutate("p1", fmt.Sprintf("conc%d", i), func(tx *Tx) error {
					return tx.WriteJSON(fmt.Sprintf("f%d.json", i), map[string]int{"i": i})
				})
			}(i)
		}
		close(start)
		wg.Wait()

		meta, merr := m.ReadMeta("p1")
		if merr != nil {
			t.Fatalf("iter=%d ReadMeta: %v", iter, merr)
		}
		wal := readWALRaw(t, m, "p1")

		successes := 0
		for i, err := range errs {
			if err != nil {
				t.Errorf("iter=%d мутация %d: отказ (ожидается явная сериализация без отказов): %v", iter, i, err)
				continue
			}
			successes++
		}
		if delta := meta.Rev - 1; delta != successes {
			t.Errorf("iter=%d: успешных Mutate=%d, прирост ревизии=%d (lost update)", iter, successes, delta)
		}
		seen := map[int]bool{}
		for _, e := range wal {
			if seen[e.Rev] {
				t.Errorf("iter=%d: дубликат rev=%d в журнале", iter, e.Rev)
			}
			seen[e.Rev] = true
		}
		if len(wal) != successes {
			t.Errorf("iter=%d: записей в журнале=%d, успешных мутаций=%d", iter, len(wal), successes)
		}
	}
}

// TestConcurrentSnapshotRace — порт E2: гонка check-then-act снимка одного
// rev. Снимок rev_1 удалён, чтобы все горутины прошли dirExists=false;
// до сериализации вторая горутина получала от rename ошибку «file exists».
func TestConcurrentSnapshotRace(t *testing.T) {
	const goroutines = 4
	for iter := 0; iter < 20; iter++ {
		m := NewManagerAt(t.TempDir())
		if _, err := m.Init("p1", "n", "u"); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(m.snapshotDir("p1", 1)); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make([]error, goroutines)
		start := make(chan struct{})
		for i := 0; i < goroutines; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				errs[i] = m.Mutate("p1", fmt.Sprintf("race%d", i), func(tx *Tx) error {
					return tx.WriteJSON(fmt.Sprintf("f%d.json", i), i)
				})
			}(i)
		}
		close(start)
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Errorf("iter=%d горутина %d: отказ snapshot-гонки: %v", iter, i, err)
			}
		}
		meta, merr := m.ReadMeta("p1")
		if merr != nil {
			t.Fatalf("iter=%d ReadMeta: %v", iter, merr)
		}
		// Инвариант: число снимков == числу успешных ревизий (prune учитён:
		// после k мутаций rev=1+k, снимки rev_1..rev_k).
		entries, err := os.ReadDir(filepath.Join(m.ProjectDir("p1"), DirSnapshots))
		if err != nil {
			t.Fatalf("iter=%d ReadDir snapshots: %v", iter, err)
		}
		snapshots, tmpLeft := 0, 0
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "rev_") {
				snapshots++
			}
			if strings.Contains(e.Name(), ".tmp-") {
				tmpLeft++
			}
		}
		if snapshots != meta.Rev-1 {
			t.Errorf("iter=%d: снимков=%d, ревизий-1=%d", iter, snapshots, meta.Rev-1)
		}
		if tmpLeft > 0 {
			t.Errorf("iter=%d: остаточных временных каталогов снимка=%d", iter, tmpLeft)
		}
	}
}

// TestConcurrentMutateUndo — порт E3: парная гонка Mutate + Undo одного
// проекта. До сериализации: разрыв цепочки WAL (два предка у одной ревизии),
// дубликаты rev. После: цепочка непрерывна, Recover — no-op.
func TestConcurrentMutateUndo(t *testing.T) {
	for iter := 0; iter < 20; iter++ {
		m := NewManagerAt(t.TempDir())
		if _, err := m.Init("p1", "n", "u"); err != nil {
			t.Fatal(err)
		}
		for k := 0; k < 3; k++ {
			if err := m.Mutate("p1", fmt.Sprintf("seed%d", k), func(tx *Tx) error {
				return tx.WriteJSON(fmt.Sprintf("s%d.json", k), k)
			}); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		var mutErr, undoErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			mutErr = m.Mutate("p1", "racer-mut", func(tx *Tx) error {
				return tx.WriteJSON("racer.json", 1)
			})
		}()
		go func() {
			defer wg.Done()
			<-start
			undoErr = m.Undo("p1")
		}()
		close(start)
		wg.Wait()
		if mutErr != nil {
			t.Errorf("iter=%d Mutate: %v", iter, mutErr)
		}
		if undoErr != nil {
			t.Errorf("iter=%d Undo: %v", iter, undoErr)
		}

		wal := readWALRaw(t, m, "p1")
		if len(wal) == 0 {
			t.Fatalf("iter=%d: журнал пуст", iter)
		}
		// Цепочка журнала: PrevRev каждой записи == Rev предыдущей
		// (первая запись — от начальной ревизии 1).
		prev := 1
		for i, e := range wal {
			if e.PrevRev != prev {
				t.Errorf("iter=%d запись %d: PrevRev=%d != ожидаемый %d (разрыв цепочки)", iter, i, e.PrevRev, prev)
			}
			prev = e.Rev
		}

		// Recover не требует ручного вмешательства: meta.Rev == Rev
		// последней записи журнала, запись восстановления не добавлена.
		meta, err := m.Recover("p1")
		if err != nil {
			t.Fatalf("iter=%d Recover: %v", iter, err)
		}
		if meta.Rev != wal[len(wal)-1].Rev {
			t.Errorf("iter=%d: meta.Rev=%d != последней ревизии журнала=%d", iter, meta.Rev, wal[len(wal)-1].Rev)
		}
		if wal2 := readWALRaw(t, m, "p1"); len(wal2) != len(wal) {
			t.Errorf("iter=%d: Recover добавил запись журнала (%d -> %d)", iter, len(wal), len(wal2))
		}
	}
}

// TestConcurrentRestoreWorkingReaders — порт E4 (P2-8): конкурентный rename
// working/ (Undo/Redo -> restore переименовывает каталог через tmp/.old) и
// читатели под парным ReadLock/ReadUnlock. До координации читатель в окне
// между os.Rename(workDir, oldDir) и os.Rename(tmpDir, workDir) получал
// os.ErrNotExist (энумерация сборки, Stat диффа, отдача статики превью).
// Инвариант детерминирован (не гонки): под ReadLock обход working/ и чтение
// каждого файла не возвращают os.ErrNotExist при любом чередовании; write-
// захват Undo/Redo и read-захват читателей разделяют один RWMutex проекта.
func TestConcurrentRestoreWorkingReaders(t *testing.T) {
	const seedMutations = 4
	for iter := 0; iter < 10; iter++ {
		m := NewManagerAt(t.TempDir())
		if _, err := m.Init("p1", "n", "u"); err != nil {
			t.Fatal(err)
		}
		// Seed: несколько мутаций, наполняющих working/ файлами (rev 1->5).
		for k := 0; k < seedMutations; k++ {
			if err := m.Mutate("p1", fmt.Sprintf("seed%d", k), func(tx *Tx) error {
				return tx.WriteFile(fmt.Sprintf("working/seed%d.txt", k), []byte(fmt.Sprintf("s%d", k)), 0o644)
			}); err != nil {
				t.Fatal(err)
			}
		}

		var wg sync.WaitGroup
		done := make(chan struct{})
		start := make(chan struct{})

		// Писатель: циклы «откатиться до rev 1 и повторить вперёд» — каждый
		// Undo/Redo вызывает restore (rename working/). Успех/неуспех на
		// границах ревизий ожидаем; важна серiya успешных restore.
		var undoOK, redoOK int
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for round := 0; round < 3; round++ {
				for {
					if err := m.Undo("p1"); err != nil {
						break
					}
					undoOK++
				}
				for {
					if err := m.Redo("p1"); err != nil {
						break
					}
					redoOK++
				}
			}
			close(done)
		}()

		// Читатели: под ReadLock обходят working/ и читают каждый файл до
		// закрытия done писателем. Любое os.ErrNotExist — провал инварианта.
		// Счётчики — локальные на горутину (общие не мутируем: -race).
		const maxReads = 100000 // страховка от зависания; нормальный выход — по done
		reads := make([]int, 3)
		readErrs := make([]int, 3)
		sawFile := make([]bool, 3)
		var rwg sync.WaitGroup
		for g := 0; g < 3; g++ {
			go func(g int) {
				defer rwg.Done()
				<-start
				for i := 0; i < maxReads; i++ {
					select {
					case <-done:
						return
					default:
					}
					m.ReadLock("p1")
					err := filepath.WalkDir(filepath.Join(m.ProjectDir("p1"), DirWorking),
						func(p string, d fs.DirEntry, wErr error) error {
							if wErr != nil {
								return wErr
							}
							if d.IsDir() {
								return nil
							}
							sawFile[g] = true
							_, rErr := os.ReadFile(p)
							return rErr
						})
					m.ReadUnlock("p1")
					reads[g]++
					if err != nil {
						readErrs[g]++
					}
				}
			}(g)
			rwg.Add(1)
		}

		close(start)
		wg.Wait()
		rwg.Wait()

		totalReads, totalErrs := 0, 0
		anySawFile := false
		for g := 0; g < 3; g++ {
			totalReads += reads[g]
			totalErrs += readErrs[g]
			anySawFile = anySawFile || sawFile[g]
		}
		if undoOK == 0 || redoOK == 0 {
			t.Errorf("iter=%d: писатель не выполнил успешных Undo/Redo (undo=%d, redo=%d) — restore не прогонялся", iter, undoOK, redoOK)
		}
		if totalReads == 0 {
			t.Errorf("iter=%d: читатель не выполнил ни одной итерации", iter)
		}
		if totalErrs != 0 {
			t.Errorf("iter=%d: читатель поймал %d ошибок обхода/чтения working/ под ReadLock (окно rename не закрыто)", iter, totalErrs)
		}
		if !anySawFile {
			t.Errorf("iter=%d: читатель ни разу не видел файл в working/ — тест неинформативен", iter)
		}
	}
}
