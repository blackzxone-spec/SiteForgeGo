package server

// Тесты HTTP-эндпоинтов панели инспектора (Шаг 21a). Zero-Mock: реальное
// хранилище storage.Manager в t.TempDir, реальные HTTP-соединения через
// APIServer с сессионным токеном и middleware Host/Origin, mock-LLM —
// локальный httptest-сервер (реальные HTTP-запросы OpenAI-совместимого
// контракта, никаких внешних запросов и заглушек-интерфейсов).

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"siteforge/internal/ai"
	"siteforge/internal/config"
	"siteforge/internal/indexer"
	"siteforge/internal/storage"
)

// --- Тестовый проект ----------------------------------------------------------

// inspectorHTML — рабочая копия с тремя блоками: sf-blk-001 (секция),
// sf-blk-002 (контейнер с <img> донора), sf-blk-003 (абзац без inline-тегов —
// цель для set_text без маркеров).
const inspectorHTML = `<!DOCTYPE html>
<html><head><title>Тест</title></head>
<body>
<section class="sf-blk-001"><h2>Заголовок</h2><p>Текст</p></section>
<div class="sf-blk-002"><img src="assets/img/donor.png" alt="Фото донора"></div>
<p class="sf-blk-003">Абзац</p>
</body></html>
`

// seedInspectorProject создаёт проект с рабочей копией, картой блоков,
// фактами (неподтверждённый факт sf-blk-001, подтверждённый sf-blk-002) и
// донорским ассетом без подтверждения, на который ссылается sf-blk-002.
func seedInspectorProject(t *testing.T, m *storage.Manager, id string) {
	t.Helper()
	if _, err := m.Init(id, "Тест инспектора", "https://donor.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	domMap := indexer.DOMMap{Blocks: []indexer.Block{
		{ID: "sf-blk-001", Type: indexer.TypeSection, Tag: "section", Path: "html[1]/body[1]/section[1]", Text: "Заголовок Текст"},
		{ID: "sf-blk-002", Type: indexer.TypeImage, Tag: "div", Path: "html[1]/body[1]/div[1]"},
		{ID: "sf-blk-003", Type: indexer.TypeText, Tag: "p", Path: "html[1]/body[1]/p[1]", Text: "Абзац"},
	}}
	facts := storage.FactRegistry{Facts: []storage.Fact{
		{ID: "sf-fact-001", BlockID: "sf-blk-001", Kind: storage.FactKindLicense, Text: "Лицензия №1234", Verified: false},
		{ID: "sf-fact-002", BlockID: "sf-blk-002", Kind: storage.FactKindLicense, Text: "Лицензия 5678", Verified: true},
	}}
	assets := storage.AssetRegistry{Assets: []storage.Asset{
		{Path: "working/assets/img/donor.png", Origin: storage.OriginDonorUnverified, MIMEType: "image/png"},
	}}
	err := m.Mutate(id, "build_working", func(tx *storage.Tx) error {
		if err := tx.WriteFile(filepath.Join(storage.DirWorking, "index.html"), []byte(inspectorHTML), 0o644); err != nil {
			return err
		}
		if err := tx.WriteJSON("dom_map.json", &domMap); err != nil {
			return err
		}
		if err := tx.WriteJSON(storage.FileFactRegistry, &facts); err != nil {
			return err
		}
		return tx.WriteJSON(storage.FileAssetRegistry, &assets)
	})
	if err != nil {
		t.Fatalf("Mutate(build_working): %v", err)
	}
}

// --- Тестовый стенд ------------------------------------------------------------

// inspectorStack — поднятый стенд Шага 21a: хранилище с проектом, APIServer
// на 127.0.0.1:0 и эндпоинты инспектора. llmReply != "" — подключён AI-
// редактор с mock-LLM на локальном httptest-сервере; "" — AI-редактор
// отсутствует (предпросмотр отвечает 503).
type inspectorStack struct {
	baseURL string
	token   string
	mgr     *storage.Manager
	project string
}

func startInspectorStack(t *testing.T, llmReply string) *inspectorStack {
	t.Helper()
	m := storage.NewManagerAt(t.TempDir())
	const projectID = "proj"
	seedInspectorProject(t, m, projectID)

	var editor *ai.Editor
	if llmReply != "" {
		mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write(inspectorCompletionBody(t, llmReply))
		}))
		t.Cleanup(mock.Close)
		cfg := config.Default()
		slot := cfg.Providers[config.DefaultWorkerSlot]
		slot.BaseURL = mock.URL + "/v1"
		slot.ModelID = "test-model"
		slot.TimeoutSec = 5
		cfg.Providers[config.DefaultWorkerSlot] = slot
		pool, err := ai.NewPool(cfg)
		if err != nil {
			t.Fatalf("ai.NewPool: %v", err)
		}
		ed, err := ai.NewEditor(pool, m)
		if err != nil {
			t.Fatalf("ai.NewEditor: %v", err)
		}
		editor = ed
	}

	mux := http.NewServeMux()
	NewInspectorAPI(m, editor).Register(mux)
	srv, err := NewAPIServer("127.0.0.1:0")
	if err != nil {
		t.Fatalf("NewAPIServer: %v", err)
	}
	if err := srv.Start(srv.Handler(mux)); err != nil {
		t.Fatalf("APIServer.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	})
	return &inspectorStack{baseURL: "http://" + srv.Addr(), token: srv.Token(), mgr: m, project: projectID}
}

// inspectorCompletionBody — тело ответа mock-LLM по схеме OpenAI chat.completion.
func inspectorCompletionBody(t *testing.T, content string) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"id": "chatcmpl-test", "object": "chat.completion", "created": 1700000000, "model": "test-model",
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": content},
		}},
		"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	})
	if err != nil {
		t.Fatalf("сборка ответа mock-LLM: %v", err)
	}
	return body
}

// request выполняет HTTP-запрос к стенду и разбирает JSON-ответ.
func (s *inspectorStack) request(t *testing.T, method, path, token, contentType string, body []byte) (*http.Response, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, s.baseURL+path, rdr)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("X-SF-Token", token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	// Тело вычитывается полностью (ReadAll до EOF): ранний Body.Close()
	// без вычитывания оставляет keep-alive соединение в полуоткрытом
	// состоянии, из-за чего TestServer.Shutdown не может закрыть его и
	// тестовые стенды ловят гонку завершения (проверено экспериментально).
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("чтение ответа %s %s: %v", method, path, err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("разбор JSON-ответа %s %s (статус %d, тело %q): %v", method, path, resp.StatusCode, string(data), err)
	}
	return resp, out
}

// rawRequest выполняет запрос без разбора тела: для проверок статус-кодов
// middleware-ответов (401/403 возвращаются как plain-text, не JSON).
func (s *inspectorStack) rawRequest(t *testing.T, method, path, token string, mutate func(*http.Request)) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, s.baseURL+path, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("X-SF-Token", token)
	}
	if mutate != nil {
		mutate(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	// Тело вычитывается полностью (см. комментарий в request): защита от
	// гонки полуоткрытых keep-alive соединений при Shutdown.
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

// doJSON выполняет запрос с JSON-телом.
func (s *inspectorStack) doJSON(t *testing.T, method, path, token string, body any) (*http.Response, map[string]any) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("сборка тела запроса: %v", err)
	}
	return s.request(t, method, path, token, "application/json", data)
}

// postMultipart отправляет multipart-запрос загрузки изображения.
func (s *inspectorStack) postMultipart(t *testing.T, path, token string, fields map[string]string, fileField, fileName string, fileData []byte) (*http.Response, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("запись поля %s: %v", k, err)
		}
	}
	if fileField != "" {
		fw, err := mw.CreateFormFile(fileField, fileName)
		if err != nil {
			t.Fatalf("создание части файла: %v", err)
		}
		if _, err := fw.Write(fileData); err != nil {
			t.Fatalf("запись данных файла: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("закрытие multipart: %v", err)
	}
	return s.request(t, http.MethodPost, path, token, mw.FormDataContentType(), buf.Bytes())
}

func (s *inspectorStack) rev(t *testing.T) int {
	t.Helper()
	meta, err := s.mgr.ReadMeta(s.project)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	return meta.Rev
}

func (s *inspectorStack) blockPath(blockID string) string {
	return "/api/projects/" + s.project + "/blocks/" + blockID
}

func testPNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("кодирование тестового PNG: %v", err)
	}
	return buf.Bytes()
}

// --- Авторизация ----------------------------------------------------------------

func TestInspectorAuthRequired(t *testing.T) {
	s := startInspectorStack(t, "")
	path := s.blockPath("sf-blk-001")

	// Без сессионного токена — 401.
	if resp := s.rawRequest(t, http.MethodGet, path, "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("статус без токена = %d, хочу 401", resp.StatusCode)
	}
	// С неверным токеном — 401.
	if resp := s.rawRequest(t, http.MethodGet, path, "wrong-token", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("статус с неверным токеном = %d, хочу 401", resp.StatusCode)
	}
	// Чужой Origin — 403 (блокировка межсайтовых запросов).
	resp := s.rawRequest(t, http.MethodGet, path, s.token, func(req *http.Request) {
		req.Header.Set("Origin", "http://evil.example.com")
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("статус с чужим Origin = %d, хочу 403", resp.StatusCode)
	}
	// Чужой Host — 403 (блокировка DNS rebinding).
	resp = s.rawRequest(t, http.MethodGet, path, s.token, func(req *http.Request) {
		req.Host = "evil.example.com"
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("статус с чужим Host = %d, хочу 403", resp.StatusCode)
	}
}

// --- Состояние блока ---------------------------------------------------------------

func TestInspectorBlockGet(t *testing.T) {
	s := startInspectorStack(t, "")

	// sf-blk-001: состояние + предупреждение о неподтверждённом факте.
	resp, out := s.doJSON(t, http.MethodGet, s.blockPath("sf-blk-001"), s.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус = %d, хочу 200; тело: %v", resp.StatusCode, out)
	}
	if out["rev"] != float64(2) || out["undo_available"] != true || out["redo_available"] != false {
		t.Errorf("ревизия/Undo/Redo некорректны: %v", out)
	}
	blk, _ := out["block"].(map[string]any)
	if blk == nil || blk["id"] != "sf-blk-001" || blk["tag"] != "section" || blk["type"] != "section" {
		t.Errorf("состояние блока некорректно: %v", out["block"])
	}
	if blk["text"] != "Заголовок Текст" || !strings.Contains(blk["text"].(string), "Заголовок") {
		t.Errorf("текст блока из dom_map некорректен: %v", blk["text"])
	}
	if !strings.Contains(blk["html"].(string), "<h2>Заголовок</h2>") {
		t.Errorf("HTML блока некорректен: %v", blk["html"])
	}
	warnings, _ := out["warnings"].([]any)
	if len(warnings) != 1 {
		t.Fatalf("предупреждений = %d, хочу 1: %v", len(warnings), out["warnings"])
	}
	warn, _ := warnings[0].(map[string]any)
	if warn["kind"] != "fact_unverified" || warn["id"] != "sf-fact-001" {
		t.Errorf("предупреждение о факте некорректно: %v", warn)
	}

	// sf-blk-002: предупреждение о донорском ассете без подтверждения;
	// подтверждённый факт sf-blk-002 предупреждением быть не должен.
	_, out = s.doJSON(t, http.MethodGet, s.blockPath("sf-blk-002"), s.token, nil)
	warnings, _ = out["warnings"].([]any)
	if len(warnings) != 1 {
		t.Fatalf("предупреждений sf-blk-002 = %d, хочу 1: %v", len(warnings), out["warnings"])
	}
	warn, _ = warnings[0].(map[string]any)
	if warn["kind"] != "asset_unverified" || warn["path"] != "working/assets/img/donor.png" {
		t.Errorf("предупреждение об ассете некорректно: %v", warn)
	}

	// sf-blk-003: предупреждений нет.
	_, out = s.doJSON(t, http.MethodGet, s.blockPath("sf-blk-003"), s.token, nil)
	if warnings, _ := out["warnings"].([]any); len(warnings) != 0 {
		t.Errorf("неожиданные предупреждения sf-blk-003: %v", out["warnings"])
	}

	// Некорректные проекты и блоки.
	resp, _ = s.doJSON(t, http.MethodGet, "/api/projects/unknown/blocks/sf-blk-001", s.token, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("статус неизвестного проекта = %d, хочу 404", resp.StatusCode)
	}
	resp, _ = s.doJSON(t, http.MethodGet, "/api/projects/..evil/blocks/sf-blk-001", s.token, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("статус проекта с path traversal = %d, хочу 400", resp.StatusCode)
	}
	resp, _ = s.doJSON(t, http.MethodGet, s.blockPath("sf-blk-9"), s.token, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("статус некорректного ID блока = %d, хочу 400", resp.StatusCode)
	}
	resp, _ = s.doJSON(t, http.MethodGet, s.blockPath("sf-blk-099"), s.token, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("статус отсутствующего блока = %d, хочу 404", resp.StatusCode)
	}
}

// --- Предпросмотр Diff и применение патча -------------------------------------------

func TestInspectorPreviewAndApply(t *testing.T) {
	s := startInspectorStack(t, `{"ops":[{"op":"set_text","text":"Новый абзац"}]}`)
	base := "/api/projects/" + s.project

	// Предпросмотр: состояние проекта НЕ меняется.
	resp, out := s.doJSON(t, http.MethodPost, s.blockPath("sf-blk-003")+"/preview", s.token,
		map[string]any{"request": "перепиши абзац дружелюбнее"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус предпросмотра = %d, хочу 200; тело: %v", resp.StatusCode, out)
	}
	if out["base_rev"] != float64(2) || out["block"] != "sf-blk-003" {
		t.Errorf("предпросмотр некорректен: %v", out)
	}
	if out["before"] != "Абзац" || out["after"] != "Новый абзац" {
		t.Errorf("границы Diff некорректны: before=%v after=%v", out["before"], out["after"])
	}
	ops, _ := out["ops"].([]any)
	if len(ops) != 1 {
		t.Fatalf("операций = %d, хочу 1: %v", len(ops), out["ops"])
	}
	op, _ := ops[0].(map[string]any)
	if op["op"] != "set_text" || op["id"] != "sf-blk-003" || op["text"] != "Новый абзац" {
		t.Errorf("операция предпросмотра некорректна: %v", op)
	}
	if s.rev(t) != 2 {
		t.Error("ревизия изменена на этапе предпросмотра")
	}

	// Применение принятого патча с актуальным base_rev.
	resp, out = s.doJSON(t, http.MethodPost, base+"/apply", s.token, map[string]any{
		"base_rev": 2,
		"ops":      []any{map[string]any{"id": "sf-blk-003", "op": "set_text", "text": "Новый абзац"}},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус применения = %d, хочу 200; тело: %v", resp.StatusCode, out)
	}
	if out["applied"] != true || out["rev"] != float64(3) {
		t.Errorf("ответ применения некорректен: %v", out)
	}
	htmlBytes, err := os.ReadFile(filepath.Join(s.mgr.ProjectDir(s.project), storage.DirWorking, "index.html"))
	if err != nil {
		t.Fatalf("чтение index.html: %v", err)
	}
	if !strings.Contains(string(htmlBytes), "Новый абзац") {
		t.Errorf("применённый текст не записан: %s", htmlBytes)
	}

	// Повторное применение того же патча: base_rev устарел — 409 Conflict.
	resp, out = s.doJSON(t, http.MethodPost, base+"/apply", s.token, map[string]any{
		"base_rev": 2,
		"ops":      []any{map[string]any{"id": "sf-blk-003", "op": "set_text", "text": "Новый абзац"}},
	})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("статус устаревшего применения = %d, хочу 409", resp.StatusCode)
	}
	if out["current_rev"] != float64(3) {
		t.Errorf("ответ 409 не содержит current_rev=3: %v", out)
	}

	// Негативные кейсы предпросмотра и применения.
	resp, _ = s.doJSON(t, http.MethodPost, s.blockPath("sf-blk-003")+"/preview", s.token,
		map[string]any{"request": "   "})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("статус пустого запроса = %d, хочу 400", resp.StatusCode)
	}
	resp, _ = s.doJSON(t, http.MethodPost, s.blockPath("sf-blk-099")+"/preview", s.token,
		map[string]any{"request": "поменяй"})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("статус предпросмотра отсутствующего блока = %d, хочу 404", resp.StatusCode)
	}
	resp, _ = s.request(t, http.MethodPost, base+"/apply", s.token, "application/json", []byte("{битый JSON"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("статус битого JSON = %d, хочу 400", resp.StatusCode)
	}
	resp, _ = s.doJSON(t, http.MethodPost, base+"/apply", s.token, map[string]any{
		"base_rev": 3,
		"ops":      []any{map[string]any{"id": "sf-blk-001", "op": "teleport"}},
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("статус неизвестной операции = %d, хочу 400", resp.StatusCode)
	}
}

// TestInspectorPreviewWithoutEditor — без настроенного AI-редактора
// предпросмотр отвечает 503; прямые правки при этом доступны (см. другие тесты).
func TestInspectorPreviewWithoutEditor(t *testing.T) {
	s := startInspectorStack(t, "")
	resp, _ := s.doJSON(t, http.MethodPost, s.blockPath("sf-blk-003")+"/preview", s.token,
		map[string]any{"request": "поменяй"})
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("статус предпросмотра без AI-редактора = %d, хочу 503", resp.StatusCode)
	}
}

// --- Прямые правки: цвет, перемещение, удаление ------------------------------------

func TestInspectorDirectColor(t *testing.T) {
	s := startInspectorStack(t, "")
	base := s.blockPath("sf-blk-002")

	resp, out := s.doJSON(t, http.MethodPost, base+"/color", s.token, map[string]any{
		"base_rev": 2, "prop": "background-color", "value": "#f97316",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус смены цвета = %d, хочу 200; тело: %v", resp.StatusCode, out)
	}
	if out["rev"] != float64(3) {
		t.Errorf("ревизия = %v, хочу 3", out["rev"])
	}
	css, err := os.ReadFile(filepath.Join(s.mgr.ProjectDir(s.project), storage.DirWorking, "assets/css/custom_overrides.css"))
	if err != nil {
		t.Fatalf("custom_overrides.css не создан: %v", err)
	}
	if !strings.Contains(string(css), ".sf-blk-002 {") || !strings.Contains(string(css), "background-color: #f97316;") {
		t.Errorf("правило цвета не записано: %s", css)
	}

	// Негативные кейсы.
	resp, _ = s.doJSON(t, http.MethodPost, base+"/color", s.token, map[string]any{
		"base_rev": 3, "prop": "color", "value": "red",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("статус не-HEX цвета = %d, хочу 400", resp.StatusCode)
	}
	resp, _ = s.doJSON(t, http.MethodPost, base+"/color", s.token, map[string]any{
		"base_rev": 3, "prop": "font-size", "value": "#fff",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("статус свойства вне списка = %d, хочу 400", resp.StatusCode)
	}
	resp, _ = s.doJSON(t, http.MethodPost, base+"/color", s.token, map[string]any{
		"base_rev": 1, "prop": "color", "value": "#fff",
	})
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("статус устаревшего base_rev = %d, хочу 409", resp.StatusCode)
	}
	resp, _ = s.doJSON(t, http.MethodPost, s.blockPath("sf-blk-099")+"/color", s.token, map[string]any{
		"base_rev": 3, "prop": "color", "value": "#fff",
	})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("статус цвета отсутствующего блока = %d, хочу 404", resp.StatusCode)
	}
}

func TestInspectorDirectMove(t *testing.T) {
	s := startInspectorStack(t, "")
	base := s.blockPath("sf-blk-001")

	resp, out := s.doJSON(t, http.MethodPost, base+"/move", s.token, map[string]any{"base_rev": 2, "offset": 1})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус перемещения = %d, хочу 200; тело: %v", resp.StatusCode, out)
	}
	if out["rev"] != float64(3) {
		t.Errorf("ревизия = %v, хочу 3", out["rev"])
	}
	var order []string
	var dm indexer.DOMMap
	data, err := os.ReadFile(filepath.Join(s.mgr.ProjectDir(s.project), "dom_map.json"))
	if err != nil {
		t.Fatalf("чтение dom_map.json: %v", err)
	}
	if err := json.Unmarshal(data, &dm); err != nil {
		t.Fatalf("разбор dom_map.json: %v", err)
	}
	for _, b := range dm.Blocks {
		order = append(order, b.ID)
	}
	if strings.Join(order, ",") != "sf-blk-002,sf-blk-001,sf-blk-003" {
		t.Errorf("порядок блоков = %v, хочу [002 001 003]", order)
	}

	// Нулевой и выходящий за диапазон offset — 400; устаревший base_rev — 409.
	resp, _ = s.doJSON(t, http.MethodPost, base+"/move", s.token, map[string]any{"base_rev": 3, "offset": 0})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("статус нулевого offset = %d, хочу 400", resp.StatusCode)
	}
	resp, _ = s.doJSON(t, http.MethodPost, base+"/move", s.token, map[string]any{"base_rev": 3, "offset": -5})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("статус offset вне диапазона = %d, хочу 400", resp.StatusCode)
	}
	resp, _ = s.doJSON(t, http.MethodPost, base+"/move", s.token, map[string]any{"base_rev": 1, "offset": 1})
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("статус устаревшего base_rev = %d, хочу 409", resp.StatusCode)
	}
}

func TestInspectorDirectDelete(t *testing.T) {
	s := startInspectorStack(t, "")
	base := s.blockPath("sf-blk-002")

	resp, out := s.doJSON(t, http.MethodPost, base+"/delete", s.token, map[string]any{"base_rev": 2})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус удаления = %d, хочу 200; тело: %v", resp.StatusCode, out)
	}
	if out["rev"] != float64(3) {
		t.Errorf("ревизия = %v, хочу 3", out["rev"])
	}
	htmlBytes, err := os.ReadFile(filepath.Join(s.mgr.ProjectDir(s.project), storage.DirWorking, "index.html"))
	if err != nil {
		t.Fatalf("чтение index.html: %v", err)
	}
	if strings.Contains(string(htmlBytes), "sf-blk-002") {
		t.Errorf("удалённый блок остался в index.html: %s", htmlBytes)
	}
	// Удалённый блок больше не отдаётся панелью.
	resp, _ = s.doJSON(t, http.MethodGet, base, s.token, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("статус удалённого блока = %d, хочу 404", resp.StatusCode)
	}
	// Undo восстанавливает блок; устаревший base_rev после отката — 409.
	resp, out = s.doJSON(t, http.MethodPost, "/api/projects/"+s.project+"/undo", s.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус undo = %d, хочу 200; тело: %v", resp.StatusCode, out)
	}
	if out["rev"] != float64(2) {
		t.Errorf("ревизия после undo = %v, хочу 2", out["rev"])
	}
	htmlBytes, _ = os.ReadFile(filepath.Join(s.mgr.ProjectDir(s.project), storage.DirWorking, "index.html"))
	if !strings.Contains(string(htmlBytes), "sf-blk-002") {
		t.Error("undo не восстановил удалённый блок")
	}
	resp, _ = s.doJSON(t, http.MethodPost, base+"/delete", s.token, map[string]any{"base_rev": 1})
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("статус устаревшего удаления = %d, хочу 409", resp.StatusCode)
	}
}

// --- Загрузка изображения -------------------------------------------------------------

func TestInspectorImageUpload(t *testing.T) {
	s := startInspectorStack(t, "")
	base := s.blockPath("sf-blk-002")
	pngData := testPNGBytes(t)

	// Позитивный кейс: клиентское имя файла злонамеренное (path traversal) —
	// итоговое имя генерируется сервером, запись — только в working/assets/img/.
	resp, out := s.postMultipart(t, base+"/image", s.token,
		map[string]string{"base_rev": "2"}, "file", "../../../evil.png", pngData)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус загрузки = %d, хочу 200; тело: %v", resp.StatusCode, out)
	}
	if out["rev"] != float64(3) {
		t.Errorf("ревизия = %v, хочу 3", out["rev"])
	}
	rel, _ := out["path"].(string)
	if !strings.HasPrefix(rel, "working/assets/img/sf-blk-002-") || !strings.HasSuffix(rel, ".png") {
		t.Errorf("путь записи некорректен: %q", rel)
	}
	if strings.Contains(rel, "..") {
		t.Errorf("путь записи содержит path traversal: %q", rel)
	}
	if _, err := os.Stat(filepath.Join(s.mgr.ProjectDir(s.project), rel)); err != nil {
		t.Errorf("файл изображения не записан: %v", err)
	}
	// Зловещий файл из клиентского имени в проекте не появился.
	filepath.WalkDir(s.mgr.ProjectDir(s.project), func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == "evil.png" {
			t.Errorf("файл с клиентским именем появился в проекте: %s", path)
		}
		return nil
	})
	// Реестр ассетов и подключение к блоку.
	var reg storage.AssetRegistry
	regData, err := os.ReadFile(filepath.Join(s.mgr.ProjectDir(s.project), storage.FileAssetRegistry))
	if err != nil {
		t.Fatalf("чтение assets.json: %v", err)
	}
	if err := json.Unmarshal(regData, &reg); err != nil {
		t.Fatalf("разбор assets.json: %v", err)
	}
	if len(reg.Assets) != 2 {
		t.Fatalf("ассетов = %d, хочу 2 (донорский + загруженный): %+v", len(reg.Assets), reg.Assets)
	}
	uploaded := reg.Assets[1]
	if uploaded.Origin != storage.OriginUserUploaded || uploaded.MIMEType != "image/png" || uploaded.Path != rel {
		t.Errorf("запись загруженного ассета некорректна: %+v", uploaded)
	}
	htmlBytes, _ := os.ReadFile(filepath.Join(s.mgr.ProjectDir(s.project), storage.DirWorking, "index.html"))
	if !strings.Contains(string(htmlBytes), "assets/img/sf-blk-002-") {
		t.Errorf("src блока не обновлён: %s", htmlBytes)
	}

	// Негативные кейсы.
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"><script>alert(2)</script></svg>`)
	resp, _ = s.postMultipart(t, base+"/image", s.token, map[string]string{"base_rev": "3"}, "file", "evil.svg", svg)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("статус загрузки SVG = %d, хочу 400", resp.StatusCode)
	}
	if s.rev(t) != 3 {
		t.Error("ревизия изменена при отклонённой загрузке SVG")
	}
	// Превышение размера: файл с сигнатурой PNG больше 8 MiB.
	big := make([]byte, (8<<20)+1)
	copy(big, "\x89PNG\r\n\x1a\n")
	resp, _ = s.postMultipart(t, base+"/image", s.token, map[string]string{"base_rev": "3"}, "file", "big.png", big)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("статус превышения размера = %d, хочу 413", resp.StatusCode)
	}
	// Без поля file — 400; устаревший base_rev — 409.
	resp, _ = s.postMultipart(t, base+"/image", s.token, map[string]string{"base_rev": "3"}, "", "", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("статус загрузки без файла = %d, хочу 400", resp.StatusCode)
	}
	resp, _ = s.postMultipart(t, base+"/image", s.token, map[string]string{"base_rev": "1"}, "file", "photo.png", pngData)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("статус устаревшего base_rev = %d, хочу 409", resp.StatusCode)
	}
}

// --- Undo / Redo ------------------------------------------------------------------------

func TestInspectorUndoRedo(t *testing.T) {
	s := startInspectorStack(t, "")
	base := "/api/projects/" + s.project

	// Мутация: rev 2 -> 3.
	resp, out := s.doJSON(t, http.MethodPost, s.blockPath("sf-blk-003")+"/color", s.token,
		map[string]any{"base_rev": 2, "prop": "color", "value": "#ff0000"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус мутации = %d, хочу 200; тело: %v", resp.StatusCode, out)
	}
	cssPath := filepath.Join(s.mgr.ProjectDir(s.project), storage.DirWorking, "assets/css/custom_overrides.css")

	// Undo: rev 3 -> 2, custom_overrides.css исчезает (восстановлен снимок rev_2).
	resp, out = s.doJSON(t, http.MethodPost, base+"/undo", s.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус undo = %d, хочу 200; тело: %v", resp.StatusCode, out)
	}
	if out["rev"] != float64(2) {
		t.Errorf("ревизия после undo = %v, хочу 2", out["rev"])
	}
	if _, err := os.Stat(cssPath); !os.IsNotExist(err) {
		t.Error("undo не откатил custom_overrides.css")
	}
	// После undo доступен Redo.
	_, out = s.doJSON(t, http.MethodGet, s.blockPath("sf-blk-003"), s.token, nil)
	if out["undo_available"] != true || out["redo_available"] != true {
		t.Errorf("Undo/Redo после отката некорректны: %v", out)
	}
	resp, out = s.doJSON(t, http.MethodPost, base+"/redo", s.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("статус redo = %d, хочу 200; тело: %v", resp.StatusCode, out)
	}
	if out["rev"] != float64(3) {
		t.Errorf("ревизия после redo = %v, хочу 3", out["rev"])
	}
	if _, err := os.Stat(cssPath); err != nil {
		t.Errorf("redo не восстановил custom_overrides.css: %v", err)
	}
	// Повторный redo: ветка пуста — 409.
	resp, _ = s.doJSON(t, http.MethodPost, base+"/redo", s.token, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("статус повторного redo = %d, хочу 409", resp.StatusCode)
	}
	// Откаты до начальной ревизии: rev 3 -> 2 -> 1, дальше 409.
	for _, wantRev := range []int{2, 1} {
		resp, out = s.doJSON(t, http.MethodPost, base+"/undo", s.token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("статус undo = %d, хочу 200; тело: %v", resp.StatusCode, out)
		}
		if out["rev"] != float64(wantRev) {
			t.Errorf("ревизия = %v, хочу %d", out["rev"], wantRev)
		}
	}
	resp, out = s.doJSON(t, http.MethodPost, base+"/undo", s.token, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("статус undo на ревизии 1 = %d, хочу 409; тело: %v", resp.StatusCode, out)
	}
	if out["current_rev"] != float64(1) {
		t.Errorf("ответ 409 не содержит current_rev=1: %v", out)
	}
}

// TestInspectorProjectNotFound — эндпоинты незнакомых проектов отвечают 404
// (каталог проектов может отсутствовать: хранилище не создаётся на старте).
func TestInspectorProjectNotFound(t *testing.T) {
	s := startInspectorStack(t, "")
	cases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/projects/ghost/blocks/sf-blk-001"},
		{http.MethodPost, "/api/projects/ghost/apply"},
		{http.MethodPost, "/api/projects/ghost/undo"},
		{http.MethodPost, "/api/projects/ghost/redo"},
	}
	for _, c := range cases {
		resp, _ := s.request(t, c.method, c.path, s.token, "application/json", []byte("{}"))
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("статус %s %s = %d, хочу 404", c.method, c.path, resp.StatusCode)
		}
	}
}
