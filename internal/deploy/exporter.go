package deploy

// exporter.go — упаковка собранного сайта в ZIP-архив (Шаг 27): сайт +
// бинарник/конфиг siteforge-formd; при черновике — явная пометка
// DRAFT_DO_NOT_PUBLISH. Безопасная нормализация имён внутри архива (zip-slip).

import (
	"archive/zip"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ExportOptions — параметры экспорта.
type ExportOptions struct {
	// FormdBinary — путь к бинарнику siteforge-formd (пусто — не включать).
	FormdBinary string
	// FormdConfig — путь к конфигу formd (пусто — не включать).
	FormdConfig string
	// Draft — черновик: в архив гарантированно добавляется пометка
	// DRAFT_DO_NOT_PUBLISH (даже если файл не попал из сборки).
	Draft bool
}

// safeZipName — нормализация имени записи внутри архива: slash-пути, откат
// абсолютных путей и ..-сегментов (защита от zip-slip при распаковке).
func safeZipName(rel string) (string, bool) {
	if strings.Contains(rel, "\\") {
		return "", false // обратный слэш: zip-slip-вектор при распаковке на Windows
	}
	v := strings.TrimPrefix(filepath.ToSlash(rel), "/")
	v = filepath.Clean(v)
	if v == "" || v == "." || v == ".." || strings.HasPrefix(v, "../") || strings.HasPrefix(v, "/") {
		return "", false
	}
	for _, seg := range strings.Split(v, "/") {
		if seg == ".." || seg == "" {
			return "", false
		}
	}
	return v, true
}

// ExportZIP упаковывает siteDir в zipPath: все обычные файлы (симлинки
// пропускаются), опционально formd-бинарник/конфиг и пометка черновика.
func ExportZIP(siteDir, zipPath string, opts ExportOptions) error {
	if err := os.MkdirAll(filepath.Dir(zipPath), 0o755); err != nil {
		return fmt.Errorf("deploy: каталог архива: %w", err)
	}
	tmpPath := zipPath + ".tmp"
	f, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("deploy: создание архива: %w", err)
	}
	finished := false
	defer func() {
		f.Close()
		if !finished {
			os.Remove(tmpPath)
		}
	}()
	zw := zip.NewWriter(f)

	addFile := func(name, path string) error {
		safe, ok := safeZipName(name)
		if !ok {
			return fmt.Errorf("deploy: небезопасное имя в архиве: %q", name)
		}
		w, err := zw.Create(safe)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}

	err = filepath.WalkDir(siteDir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		rel, rErr := filepath.Rel(siteDir, p)
		if rErr != nil {
			return rErr
		}
		return addFile(rel, p)
	})
	if err != nil {
		return fmt.Errorf("deploy: обход сборки: %w", err)
	}

	if opts.FormdBinary != "" {
		if err := addFile("formd/siteforge-formd", opts.FormdBinary); err != nil {
			return err
		}
	}
	if opts.FormdConfig != "" {
		if err := addFile("formd/"+filepath.Base(opts.FormdConfig), opts.FormdConfig); err != nil {
			return err
		}
	}
	if opts.Draft {
		safe, ok := safeZipName(DraftMarker)
		if !ok {
			return fmt.Errorf("deploy: имя пометки черновика: %q", DraftMarker)
		}
		// Если пометка уже пришла из сборки (файл в siteDir) — не дублируем.
		if _, statErr := os.Stat(filepath.Join(siteDir, DraftMarker)); statErr != nil {
			w, err := zw.Create(safe)
			if err != nil {
				return err
			}
			if _, err := w.Write([]byte("черновик: не публиковать\n")); err != nil {
				return err
			}
		}
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("deploy: закрытие архива: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("deploy: закрытие файла архива: %w", err)
	}
	finished = true
	if err := os.Rename(tmpPath, zipPath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("deploy: перемещение архива: %w", err)
	}
	return nil
}
