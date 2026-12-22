package deploy

// exporter_test.go — unit-тесты нормализации имён записей архива (RC-6):
// ветки отказа safeZipName (zip-slip: обратные слэши, ..-сегменты, пустое
// имя) и приём корректных slash-путей с откатом абсолютных путей.

import "testing"

func TestSafeZipNameRejects(t *testing.T) {
	for _, name := range []string{
		"",          // пустое имя
		".",         // корень архива
		"..",        // выход на уровень вверх
		"/",         // корень после откатывающего слэша
		"../escape", // zip-slip: относительный побег
		"a/../../b", // Clean → ../b — побег после схлопывания
		"a/..",      // Clean → . — схлопывание в корень
		`..\win`,    // обратный слэш: zip-slip при распаковке на Windows
		`a\b.txt`,   // обратный слэш внутри пути
		"./..",      // Clean → .. — схлопывание в корень через ./-сегмент
		"../",       // Clean → .. — побег со слэшем на конце
		"//abs",     // двойной ведущий слэш: TrimPrefix даёт /abs — побег
		"a//..",     // Clean → . — схлопывание в корень через двойной слэш
	} {
		if got, ok := safeZipName(name); ok {
			t.Errorf("safeZipName(%q) = (%q, true), ожидался отказ", name, got)
		}
	}
}

func TestSafeZipNameAccepts(t *testing.T) {
	cases := []struct{ name, want string }{
		{"index.html", "index.html"},
		{"assets/a.css", "assets/a.css"},
		{"./a/b.html", "a/b.html"},        // Clean схлопывает ./-сегмент
		{"/abs/b.html", "abs/b.html"},     // откат абсолютного пути (ведущий слэш)
		{"dir//file.txt", "dir/file.txt"}, // Clean схлопвает двойной слэш
		{"dir/", "dir"},                   // хвостовой слэш отброшен Clean'ом
		{"a/./b", "a/b"},                  // ./-сегмент схлопнут в середине
		{"a/../b", "b"},                   // побег схлопнут Clean'ом в безопасное имя
		{"..hidden", "..hidden"},          // «..» как часть имени — легитимно
		{"a/..b", "a/..b"},                // «..b» — обычный сегмент, не побег
		{"под/папка/отчёт.txt", "под/папка/отчёт.txt"}, // unicode-имена без изменений
		{"a/b/c/d/e/f.txt", "a/b/c/d/e/f.txt"},         // глубокая вложенность
	}
	for _, tc := range cases {
		got, ok := safeZipName(tc.name)
		if !ok || got != tc.want {
			t.Errorf("safeZipName(%q) = (%q, %v), ожидалось (%q, true)", tc.name, got, ok, tc.want)
		}
	}
}
