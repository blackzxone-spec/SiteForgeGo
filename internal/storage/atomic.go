package storage

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// WriteAtomic атомарно записывает data в path: временный файл в той же
// директории + Chmod + Sync + os.Rename (CRITICAL_REQUIREMENTS.md §6).
// Гарантия: читатель видит либо старое содержимое, либо новое целиком;
// на пути ошибки целевой файл не повреждается, временный файл удаляется.
func WriteAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("storage: не удалось создать каталог %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("storage: не удалось создать временный файл в %s: %w", dir, err)
	}
	tmpName := tmp.Name()

	wrote := false
	defer func() {
		if !wrote {
			// Best-effort очистка на пути ошибки; ошибка очистки не
			// маскирует основную и не должна препятствовать возврату.
			os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return fmt.Errorf("storage: не удалось установить права %o для %s: %w", perm, tmpName, err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("storage: не удалось записать %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("storage: не удалось выполнить fsync %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("storage: не удалось закрыть %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("storage: не удалось атомарно переместить %s в %s: %w", tmpName, path, err)
	}
	wrote = true
	return nil
}

// WriteJSONAtomic сериализует v в отформатированный JSON (с завершающим
// переводом строки) и записывает его через WriteAtomic.
func WriteJSONAtomic(path string, v any, perm os.FileMode) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("storage: не удалось сериализовать %s: %w", path, err)
	}
	data = append(data, '\n')
	return WriteAtomic(path, data, perm)
}

// ReadJSONFile читает и декодирует JSON-файл в v.
func ReadJSONFile(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("чтение %s: %w", path, err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("разбор %s: %w", path, err)
	}
	return nil
}
