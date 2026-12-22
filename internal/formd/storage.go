// Package formd — приём заявок с продакшн-сайта по 152-ФЗ: заявка сначала
// атомарно сохраняется в локальный журнал на сервере в РФ и только затем
// ставится в очередь внешних уведомлений (по умолчанию обезличенных).
package formd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Submission — заявка с формы. Поля Name/Phone/Email/Message — персональные
// данные: хранятся только в локальном журнале и не покидают сервер, пока
// владелец явно не включит FullTransfer в NotifierConfig.
type Submission struct {
	ID         int       `json:"id"`
	CreatedAt  time.Time `json:"created_at"`
	IP         string    `json:"ip"`
	Name       string    `json:"name"`
	Phone      string    `json:"phone"`
	Email      string    `json:"email,omitempty"`
	Message    string    `json:"message,omitempty"`
	ConsentPD  bool      `json:"consent_pd"`
	ConsentAds bool      `json:"consent_ads"`
}

// Journal — локальный журнал заявок: по одному атомарному файлу на заявку
// (временный файл в том же каталоге + fsync + os.Rename, CRITICAL_REQUIREMENTS.md §6).
// Каталог 0700, файлы 0600; номера не переиспользуются после рестарта.
type Journal struct {
	Dir string

	mu sync.Mutex
	n  int // последний выданный номер
}

// NewJournal создаёт журнал в каталоге dir (создаёт его с правами 0700) и
// восстанавливает последний номер из файла счётчика либо сканом каталога.
func NewJournal(dir string) (*Journal, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("formd: не удалось создать каталог журнала %s: %w", dir, err)
	}
	// MkdirAll не меняет права уже существующего каталога — выставляем явно.
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("formd: не удалось выставить права 0700 на %s: %w", dir, err)
	}
	j := &Journal{Dir: dir}
	n, err := j.recoverNumber()
	if err != nil {
		return nil, err
	}
	if n < 0 {
		n = 0 // пустой журнал: первый выданный номер будет 1
	}
	j.n = n
	return j, nil
}

// recoverNumber определяет последний выданный номер как max(counter, скан
// каталога): best-effort запись counter могла упасть после успешной записи
// заявки, и доверие только counter привело бы к переиспользованию номера
// и затиранию существующей заявки при рестарте.
func (j *Journal) recoverNumber() (int, error) {
	max := -1
	if data, err := os.ReadFile(filepath.Join(j.Dir, "counter")); err == nil {
		if n, cerr := strconv.Atoi(strings.TrimSpace(string(data))); cerr == nil && n > max {
			max = n
		}
	}
	ents, err := os.ReadDir(j.Dir)
	if err != nil {
		return 0, fmt.Errorf("formd: не удалось прочитать каталог журнала %s: %w", j.Dir, err)
	}
	for _, e := range ents {
		name := e.Name()
		if !strings.HasPrefix(name, "application-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		base := strings.TrimSuffix(strings.TrimPrefix(name, "application-"), ".json")
		if n, cerr := strconv.Atoi(base); cerr == nil && n > max {
			max = n
		}
	}
	return max, nil
}

// Append атомарно сохраняет заявку и возвращает её номер.
func (j *Journal) Append(sub *Submission) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()

	sub.ID = j.n + 1
	// Страж от коллизии: если файл с таким номером уже существует (счётчик
	// мог устареть), идём к следующему свободному номеру.
	for attempts := 0; attempts < 10000; attempts++ {
		path := filepath.Join(j.Dir, fmt.Sprintf("application-%06d.json", sub.ID))
		if _, err := os.Stat(path); os.IsNotExist(err) {
			break
		}
		sub.ID++
	}
	data, err := json.Marshal(sub)
	if err != nil {
		return 0, fmt.Errorf("formd: не удалось сериализовать заявку: %w", err)
	}
	path := filepath.Join(j.Dir, fmt.Sprintf("application-%06d.json", sub.ID))
	if err := writeAtomicFile(path, data, 0o600); err != nil {
		return 0, err
	}
	// Счётчик персистим best-effort (A7/P2-9): при сбое записи номер не теряется —
	// recoverNumber при рестарте берёт max(counter, скан каталога), а страж
	// коллизий в Append не даёт переиспользовать занятый номер; регрессия —
	// TestStaleCounterRecoveredByScan в formd_test.go.
	_ = writeAtomicFile(filepath.Join(j.Dir, "counter"), []byte(strconv.Itoa(sub.ID)+"\n"), 0o600)
	j.n = sub.ID
	return sub.ID, nil
}

// writeAtomicFile пишет data в path через временный файл в том же каталоге
// с fsync и атомарным rename; читатель видит либо старое содержимое, либо
// новое целиком (защита от частичной записи).
func writeAtomicFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("formd: не удалось создать временный файл в %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	wrote := false
	defer func() {
		if !wrote {
			os.Remove(tmpName)
		}
	}()
	// os.CreateTemp создаёт файл с правами 0600; perm фиксируем явно на всякий случай.
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return fmt.Errorf("formd: не удалось установить права %o для %s: %w", perm, tmpName, err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("formd: не удалось записать %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("formd: не удалось выполнить fsync %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("formd: не удалось закрыть %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("formd: не удалось атомарно переместить %s в %s: %w", tmpName, path, err)
	}
	wrote = true
	// fsync каталога закрепляет rename (best-effort).
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}
