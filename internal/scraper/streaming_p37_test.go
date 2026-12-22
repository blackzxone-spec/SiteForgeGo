package scraper

// P3-7: потоковое копирование тел не-CSS ресурсов в локализаторе: тело не
// удерживается целиком в памяти (io.Copy во временный файл), временные файлы
// удаляются на всех путях (успех/переполнение лимита/ошибка), лимит 15 МБ
// и контракты ошибок (строка fa.err, заглушка safe_placeholder) сохранены.
// Детерминированные проверки: содержимое/размер/sha256, лимит, отсутствие
// утечек временных файлов; гонки и утечки горутин проверяются штатным прогоном
// go test -race -count=1 -p 1 ./... (worker pool синхронизирован WaitGroup).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"siteforge/internal/storage"
)

// streamPayload — детерминированный псевдослучайный набор байтов (LCG):
// стабилен между запусками и архитектурами (арифметика uint64 определена),
// отличен от нулей — хэш чувствителен к содержимому.
func streamPayload(n int) []byte {
	out := make([]byte, n)
	state := uint64(0x9E3779B97F4A7C15)
	for i := range out {
		state = state*6364136223846793005 + 1442695040888963407
		out[i] = byte(state >> 33)
	}
	return out
}

// tempAssetFiles — список временных файлов стриминга в каталоге TMPDIR
// (счётчик до/после операции — детерминированная проверка утечек; тесты
// пакета выполняются последовательно, t.Parallel в пакете не используется).
func tempAssetFiles(t *testing.T) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(os.TempDir(), "siteforge-asset-*"))
	if err != nil {
		t.Fatalf("glob временных файлов: %v", err)
	}
	return matches
}

func streamSHAHex(t *testing.T, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// TestFetchStreamsNonCSSBody проверяет P3-7 на уровне fetch: тело не-CSS
// ресурса НЕ удерживается в памяти (fa.body пуст), потоково скопировано в
// временный файл, размер/sha256 вычислены при копировании; содержимое
// временного файла побайтово совпадает с ответом сервера.
func TestFetchStreamsNonCSSBody(t *testing.T) {
	payload := streamPayload(1 << 20) // 1 МиБ — детерминированный набор
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(payload)
	}))
	t.Cleanup(srv.Close)

	mgr := newTestManager(t, "stream-fetch", srv.URL+"/")
	localizer, err := NewLocalizer(testClient(t), mgr, "stream-fetch")
	if err != nil {
		t.Fatalf("NewLocalizer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	before := tempAssetFiles(t)
	fa := localizer.fetch(ctx, srv.URL+"/img.png")
	if fa.err != "" {
		t.Fatalf("fetch: %s", fa.err)
	}
	if fa.body != nil {
		t.Errorf("тело не-CSS ресурса удержано в памяти: %d байт", len(fa.body))
	}
	if fa.streamPath == "" {
		t.Fatal("отсутствует временный файл потокового тела")
	}
	t.Cleanup(func() { os.Remove(fa.streamPath) })
	if fa.size != int64(len(payload)) {
		t.Errorf("size = %d, ожидалось %d", fa.size, len(payload))
	}
	if fa.sum != streamSHAHex(t, payload) {
		t.Errorf("sha256 потокового тела не совпадает с хэшем ответа сервера")
	}
	data, err := os.ReadFile(fa.streamPath)
	if err != nil {
		t.Fatalf("чтение временного файла: %v", err)
	}
	if !bytes.Equal(data, payload) {
		t.Errorf("содержимое временного файла (%d байт) не совпадает с ответом (%d байт)", len(data), len(payload))
	}
	after := tempAssetFiles(t)
	if len(after) != len(before)+1 {
		t.Errorf("число временных файлов: было %d, стало %d (ожидалось +1)", len(before), len(after))
	}
}

// TestFetchStreamLimitCleansUp проверяет лимит 15 МБ на потоковом пути:
// chunked-стрим сверх лимита → заглушка (tooLarge) без ошибки скачивания,
// временный файл переполнения УДАЛЁН (очистка при переполнении/ошибке).
func TestFetchStreamLimitCleansUp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		// Chunked-стрим без Content-Length: переполнение детектируется LimitReader.
		io.Copy(w, io.LimitReader(zeroReader{}, int64(MaxAssetSize)+1))
	}))
	t.Cleanup(srv.Close)

	mgr := newTestManager(t, "stream-limit", srv.URL+"/")
	localizer, err := NewLocalizer(testClient(t), mgr, "stream-limit")
	if err != nil {
		t.Fatalf("NewLocalizer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	before := tempAssetFiles(t)
	fa := localizer.fetch(ctx, srv.URL+"/big.png")
	if fa.err != "" {
		t.Fatalf("fetch сверх лимита обязан давать заглушку без ошибки, получено %q", fa.err)
	}
	if !fa.tooLarge {
		t.Error("ресурс сверх лимита не помечен tooLarge")
	}
	if fa.streamPath != "" {
		t.Errorf("временный файл сверхлимитного ресурса не удалён: %s", fa.streamPath)
		os.Remove(fa.streamPath)
	}
	after := tempAssetFiles(t)
	if len(after) != len(before) {
		t.Errorf("утечка временных файлов после переполнения: было %d, стало %d", len(before), len(after))
	}
}

// TestLocalizeStreamedAssetsNoLeaks проверяет P3-7 сквозным прогоном:
// несколько не-CSS ресурсов (видео 2 МиБ + изображение) потоково скачиваются,
// реестр (size/sha256) и файлы на диске совпадают с ответами сервера, CSS
// переписан, после Localize временных файлов siteforge-asset-* не осталось
// (отсутствие утечек на пути успеха). Прогон под -race проверяет гонки
// worker pool и мьютексов downloadState.
func TestLocalizeStreamedAssetsNoLeaks(t *testing.T) {
	clip := streamPayload(2 << 20) // 2 МиБ — «тяжёлый» ресурс
	photo := streamPayload(4096)
	mux := http.NewServeMux()
	mux.HandleFunc("/media/clip.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Write(clip)
	})
	mux.HandleFunc("/img/photo.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(photo)
	})
	mux.HandleFunc("/styles/main.css", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Write([]byte("@import url(extra.css);\n.a{background:url(../img/photo.png)}\n"))
	})
	mux.HandleFunc("/styles/extra.css", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Write([]byte(".b{color:red}\n"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mgr := newTestManager(t, "stream-noleak", srv.URL+"/")
	localizer, err := NewLocalizer(testClient(t), mgr, "stream-noleak")
	if err != nil {
		t.Fatalf("NewLocalizer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pageHTML := []byte(`<html><head><link rel="stylesheet" href="styles/main.css"></head>` +
		`<body><video src="media/clip.mp4"></video></body></html>`)
	before := tempAssetFiles(t)
	result, err := localizer.Localize(ctx, LocalizeOptions{HTML: pageHTML, PageURL: srv.URL + "/"})
	if err != nil {
		t.Fatalf("Localize: %v", err)
	}
	if len(result.Failures) != 0 {
		t.Errorf("ошибки локализации: %+v", result.Failures)
	}
	if len(result.Stubs) != 0 {
		t.Errorf("неожиданные заглушки: %v", result.Stubs)
	}

	byURL := map[string]storage.Asset{}
	for _, a := range result.Registry.Assets {
		byURL[a.URL] = a
	}
	projDir := mgr.ProjectDir("stream-noleak")

	// Не-CSS: размер/sha256 из стриминга совпадают с телом ответа, файл на
	// диске побайтово равен ответу сервера.
	for _, tc := range []struct {
		url     string
		payload []byte
	}{
		{srv.URL + "/media/clip.mp4", clip},
		{srv.URL + "/img/photo.png", photo},
	} {
		a, ok := byURL[tc.url]
		if !ok {
			t.Errorf("ресурс не локализован: %s", tc.url)
			continue
		}
		if a.Origin != storage.OriginDonorUnverified {
			t.Errorf("%s: origin %q", tc.url, a.Origin)
		}
		if a.Size != int64(len(tc.payload)) {
			t.Errorf("%s: размер %d, ожидалось %d", tc.url, a.Size, len(tc.payload))
		}
		if a.SHA256 != streamSHAHex(t, tc.payload) {
			t.Errorf("%s: sha256 не совпадает с хэшем тела ответа", tc.url)
		}
		data, err := os.ReadFile(filepath.Join(projDir, filepath.FromSlash(a.Path)))
		if err != nil {
			t.Errorf("%s: файл не записан: %v", tc.url, err)
			continue
		}
		if !bytes.Equal(data, tc.payload) {
			t.Errorf("%s: файл на диске не совпадает с телом ответа", tc.url)
		}
	}

	// CSS переписан: каждая ссылка разрешается в реально существующий файл
	// проекта (проверка идентична TestLocalizeLazyMedia: донорские и локальные
	// пути могут совпадать, поэтому сравнивается разрешимость, а не строка).
	cssPath := "working/assets/styles/main.css"
	cssData, err := os.ReadFile(filepath.Join(projDir, filepath.FromSlash(cssPath)))
	if err != nil {
		t.Fatalf("чтение main.css: %v", err)
	}
	refs := CSSRefs(string(cssData))
	if len(refs) == 0 {
		t.Errorf("в переписанном CSS нет ссылок: %s", cssData)
	}
	for _, ref := range refs {
		if strings.HasPrefix(strings.ToLower(ref), "http") {
			t.Errorf("донорская ссылка не локализована: %s", ref)
			continue
		}
		resolved := path.Clean(path.Join(path.Dir(cssPath), ref))
		if _, err := os.Stat(filepath.Join(projDir, filepath.FromSlash(resolved))); err != nil {
			t.Errorf("ссылка %s → %s не существует на диске", ref, resolved)
		}
	}

	after := tempAssetFiles(t)
	if len(after) != len(before) {
		t.Errorf("утечка временных файлов после Localize: было %d, стало %d (%v)", len(before), len(after), after)
	}
}
