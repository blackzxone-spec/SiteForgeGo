package storage

// P3-7: потоковая атомарная запись (WriteAtomicStream): тело копируется
// через io.Copy (ограниченный буфер), атомарность и очистка временного
// файла на пути ошибки сохранены (контракт WriteAtomic, CRITICAL_REQUIREMENTS.md §6).

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// failReader — источник, всегда возвращающий ошибку чтения.
type failReader struct{}

func (failReader) Read([]byte) (int, error) { return 0, errors.New("сбой потока") }

func TestWriteAtomicStreamSuccess(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "file.bin")
	payload := bytes.Repeat([]byte("abc"), 1000)
	if err := WriteAtomicStream(path, bytes.NewReader(payload), 0o644); err != nil {
		t.Fatalf("WriteAtomicStream: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("чтение результата: %v", err)
	}
	if !bytes.Equal(data, payload) {
		t.Errorf("содержимое %d байт, ожидалось %d байт", len(data), len(payload))
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("чтение каталога: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("остаточные временные файлы: %d записей в каталоге", len(entries))
	}
}

func TestWriteAtomicStreamFailureKeepsOriginal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.bin")
	if err := os.WriteFile(path, []byte("исходник"), 0o644); err != nil {
		t.Fatalf("подготовка: %v", err)
	}
	if err := WriteAtomicStream(path, failReader{}, 0o644); err == nil {
		t.Fatal("сбой чтения источника обязан давать ошибку")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("чтение результата: %v", err)
	}
	if string(data) != "исходник" {
		t.Errorf("целевой файл повреждён: %q", data)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("чтение каталога: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("остаточные временные файлы: %d записей в каталоге", len(entries))
	}
}
