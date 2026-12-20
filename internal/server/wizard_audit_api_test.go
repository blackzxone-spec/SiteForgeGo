package server

// Тесты HTTP-эндпоинтов мастера профиля школы и панели аудита (Шаг 22a).
// Zero-Mock: реальное хранилище storage.Manager в t.TempDir, реальные
// HTTP-соединения через APIServer с сессионным токеном и middleware
// Host/Origin, mock-LLM — локальный httptest-сервер (реальные HTTP-запросы
// OpenAI-совместимого контракта для задачи обезличивания), реальный
// jobs.Runner с состоянием в t.TempDir.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	"siteforge/internal/jobs"
	"siteforge/internal/storage"
)

// --- Тестовый проект -----------------------------------------------------------

// wizardHTML — рабочая копия с одним текстовым блоком (без чисел и дат:
// ответ mock-LLM совпадает по набору маркеров).
const wizardHTML = `<!DOCTYPE html>
<html><head><title>Тест</title></head>
<body>
<p class="sf-blk-001">Мы обучаем детей</p>
</body></html>
`

// wizardChunkReply — ответ mock-LLM на чанк обезличивания: текст блока
// без изменений (в тексте нет фактов-маркеров).
const wizardChunkReply = `{"items":[{"id":"sf-blk-001","text":"Мы обучаем детей"}]}`

// seedWizardProject создаёт проект с рабочей копией, картой блоков, фактами
// (неподтверждённый факт и неподтверждённая внешняя ссылка в одном блоке) и
// ассетами (донорский PNG без подтверждения + пользовательский).
func seedWizardProject(t *testing.T, m *storage.Manager, id string) {
	t.Helper()
	if _, err := m.Init(id, "Тест мастера", "https://donor.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	domMap := indexer.DOMMap{Blocks: []indexer.Block{
		{ID: "sf-blk-001", Type: indexer.TypeText, Tag: "p", Path: "html[1]/body[1]/p[1]", Text: "Мы обучаем детей"},
	}}
	facts := storage.FactRegistry{Facts: []storage.Fact{
		{ID: "sf-fact-001", BlockID: "sf-blk-001", Kind: storage.FactKindNumber, Text: "12345", Verified: false},
		{ID: "sf-fact-002", BlockID: "sf-blk-001", Kind: storage.FactKindLink, Text: "https://t.me/donor", Verified: false},
	}}
	assets := storage.AssetRegistry{Assets: []storage.Asset{
		{Path: "working/assets/img/donor.png", Origin: storage.OriginDonorUnverified, MIMEType: "image/png"},
		{Path: "working/assets/img/ours.png", Origin: storage.OriginUserUploaded, MIMEType: "image/png"},
	}}
	err := m.Mutate(id, "build_working", func(tx *storage.Tx) error {
		if err := tx.WriteFile(filepath.Join(storage.DirWorking, "index.html"), []byte(wizardHTML), 0o644); err != nil {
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

// --- Тестовый стенд -------------------------------------------------------------

type wizardStack struct {
	baseURL string
	token   string
	mgr     *storage.Manager
	runner  *jobs.Runner
	project string
}

func startWizardStack(t *testing.T, withLLM bool) *wizardStack {
	t.Helper()
	m := storage.NewManagerAt(t.TempDir())
	const projectID = "wiz-proj"
	seedWizardProject(t, m, projectID)

	runner, err := jobs.NewRunner(filepath.Join(t.TempDir(), "job_state.json"))
	if err != nil {
		t.Fatalf("jobs.NewRunner: %v", err)
	}

	var pool *ai.Pool
	if withLLM {
		mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write(inspectorCompletionBody(t, wizardChunkReply))
		}))
		t.Cleanup(mock.Close)
		cfg := config.Default()
		slot := cfg.Providers[config.DefaultWorkerSlot]
		slot.BaseURL = mock.URL + "/v1"
		slot.ModelID = "test-model"
		slot.TimeoutSec = 5
		cfg.Providers[config.DefaultWorkerSlot] = slot
		pool, err = ai.NewPool(cfg)
		if err != nil {
			t.Fatalf("ai.NewPool: %v", err)
		}
	}

	mux := http.NewServeMux()
	NewWizardAPI(m, runner, pool).Register(mux)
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
	return &wizardStack{baseURL: "http://" + srv.Addr(), token: srv.Token(), mgr: m, runner: runner, project: projectID}
}

// --- Хелперы запросов (зеркало стенда инспектора) ----------------------------------

func (s *wizardStack) request(t *testing.T, method, path, token, contentType string, body []byte) (*http.Response, map[string]any) {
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
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("чтение ответа %s %s: %v", method, path, err)
	}
	var out map[string]any
	if len(data) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("разбор JSON-ответа %s %s (статус %d, тело %q): %v", method, path, resp.StatusCode, string(data), err)
		}
	}
	return resp, out
}

func (s *wizardStack) rawRequest(t *testing.T, method, path, token string, mutate func(*http.Request)) *http.Response {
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
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

func (s *wizardStack) doJSON(t *testing.T, method, path, token string, body any) (*http.Response, map[string]any) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("сборка тела запроса: %v", err)
	}
	return s.request(t, method, path, token, "application/json", data)
}

func (s *wizardStack) postMultipart(t *testing.T, path, token string, fields map[string]string, fileField, fileName string, fileData []byte) (*http.Response, map[string]any) {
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

func (s *wizardStack) rev(t *testing.T) int {
	t.Helper()
	meta, err := s.mgr.ReadMeta(s.project)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	return meta.Rev
}

func (s *wizardStack) auditPath() string { return "/api/projects/" + s.project + "/audit" }

func (s *wizardStack) getAudit(t *testing.T) map[string]any {
	t.Helper()
	resp, body := s.request(t, http.MethodGet, s.auditPath(), s.token, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET audit: статус %d, тело %v", resp.StatusCode, body)
	}
	return body
}

// gateBlockers читает счётчики блокеров индикатора Deploy Gate из сводки.
func gateBlockersOf(t *testing.T, audit map[string]any) gateBlockers {
	t.Helper()
	g, ok := audit["gate"].(map[string]any)
	if !ok {
		t.Fatalf("в сводке нет поля gate: %v", audit["gate"])
	}
	b, ok := g["blockers"].(map[string]any)
	if !ok {
		t.Fatalf("в gate нет blockers: %v", g["blockers"])
	}
	num := func(key string) int {
		f, ok := b[key].(float64)
		if !ok {
			t.Fatalf("blockers.%s не число: %v", key, b[key])
		}
		return int(f)
	}
	return gateBlockers{Facts: num("facts"), Assets: num("assets"), Links: num("links")}
}

// waitJob ждёт терминального статуса задачи раннера (до 15 секунд).
func (s *wizardStack) waitJob(t *testing.T, id string) jobs.Job {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		j, ok := s.runner.Get(id)
		if ok && j.Status != jobs.StatusRunning {
			return j
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("задача %s не завершилась за 15 секунд", id)
	return jobs.Job{}
}

// --- Авторизация -------------------------------------------------------------------

func TestWizardAuthRequired(t *testing.T) {
	s := startWizardStack(t, false)
	// Без токена — 401 (plain-text от tokenGate).
	resp := s.rawRequest(t, http.MethodGet, s.auditPath(), "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("запрос без токена: ожидаем 401, получен %d", resp.StatusCode)
	}
	// Чужой Host (DNS rebinding) — 403.
	resp = s.rawRequest(t, http.MethodGet, s.auditPath(), s.token, func(r *http.Request) {
		r.Host = "evil.example"
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("запрос с чужим Host: ожидаем 403, получен %d", resp.StatusCode)
	}
	// Чужой Origin — 403.
	resp = s.rawRequest(t, http.MethodGet, s.auditPath(), s.token, func(r *http.Request) {
		r.Header.Set("Origin", "https://evil.example")
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("запрос с чужим Origin: ожидаем 403, получен %d", resp.StatusCode)
	}
	// Неизвестный проект — 404 (под валидным токеном).
	resp, body := s.request(t, http.MethodGet, "/api/projects/no-such-project/audit", s.token, "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("неизвестный проект: ожидаем 404, получен %d (тело %v)", resp.StatusCode, body)
	}
}

// --- Профиль школы: JSON и .md -------------------------------------------------------

func TestWizardProfileRoundTrip(t *testing.T) {
	s := startWizardStack(t, false)
	base := "/api/projects/" + s.project

	// Профиль ещё не заполнен: profile == null.
	resp, body := s.request(t, http.MethodGet, base+"/profile", s.token, "", nil)
	if resp.StatusCode != http.StatusOK || body["profile"] != nil {
		t.Fatalf("GET пустого профиля: статус %d, profile %v", resp.StatusCode, body["profile"])
	}

	// Сохранение JSON-профиля.
	prof := map[string]any{"name": "Школа «Знание»", "courses": []string{"Математика"}, "contacts": []string{"+7 900 000-00-00"}}
	resp, body = s.doJSON(t, http.MethodPut, base+"/profile", s.token, prof)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT профиля: статус %d, тело %v", resp.StatusCode, body)
	}
	if rev := int(body["rev"].(float64)); rev != 3 { // Init(1) + build_working(2) + профиль(3)
		t.Fatalf("PUT профиля: ревизия %v, ожидалось 3", body["rev"])
	}

	// Чтение-back совпадает.
	resp, body = s.request(t, http.MethodGet, base+"/profile", s.token, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET профиля: статус %d", resp.StatusCode)
	}
	got, _ := body["profile"].(map[string]any)
	if got["name"] != "Школа «Знание»" {
		t.Fatalf("GET профиля: name %v", got["name"])
	}

	// Пустое название — 400.
	resp, _ = s.doJSON(t, http.MethodPut, base+"/profile", s.token, map[string]any{"name": "  "})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT с пустым названием: ожидаем 400, получен %d", resp.StatusCode)
	}
	// Неизвестное поле — 400 (строгий контракт JSON).
	resp, _ = s.doJSON(t, http.MethodPut, base+"/profile", s.token, map[string]any{"name": "А", "surplus": 1})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT с неизвестным полем: ожидаем 400, получен %d", resp.StatusCode)
	}
	// Файл профиля лежит в корне проекта.
	if _, err := os.Stat(filepath.Join(s.mgr.ProjectDir(s.project), wizardProfileFile)); err != nil {
		t.Fatalf("файл профиля не создан: %v", err)
	}
}

func TestWizardProfileMd(t *testing.T) {
	s := startWizardStack(t, false)
	base := "/api/projects/" + s.project
	md := "# Школа «Знание»\nСлоган: Учим с любовью\n## Курсы\n- Математика\n- Робототехника\n## Педагоги\n- Мария Ивановна\n## Контакты\n- +7 900 000-00-00\n- info@school.example\n## Юрлица\nООО «Знание»\n"

	resp, body := s.postMultipart(t, base+"/profile/md", s.token, nil, "file", "profile.md", []byte(md))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST .md-профиля: статус %d, тело %v", resp.StatusCode, body)
	}
	got, _ := body["profile"].(map[string]any)
	if got["name"] != "Школа «Знание»" || got["slogan"] != "Учим с любовью" {
		t.Fatalf("разбор .md: name=%v slogan=%v", got["name"], got["slogan"])
	}
	if c, _ := got["courses"].([]any); len(c) != 2 || c[0] != "Математика" || c[1] != "Робототехника" {
		t.Fatalf("разбор .md: курсы %v", got["courses"])
	}
	if c, _ := got["teachers"].([]any); len(c) != 1 || c[0] != "Мария Ивановна" {
		t.Fatalf("разбор .md: педагоги %v", got["teachers"])
	}
	if c, _ := got["contacts"].([]any); len(c) != 2 {
		t.Fatalf("разбор .md: контакты %v", got["contacts"])
	}
	if got["legal"] != "ООО «Знание»" {
		t.Fatalf("разбор .md: юрлица %v", got["legal"])
	}

	// .md без названия школы — 400.
	resp, _ = s.postMultipart(t, base+"/profile/md", s.token, nil, "file", "bad.md", []byte("просто текст без структуры\n"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("неразборный .md: ожидаем 400, получен %d", resp.StatusCode)
	}
}

// --- Фоновая задача обезличивания ------------------------------------------------------

func TestWizardAnonymizeJob(t *testing.T) {
	s := startWizardStack(t, true)
	base := "/api/projects/" + s.project

	// Без профиля задача падает с понятной ошибкой (статус failed).
	resp, body := s.request(t, http.MethodPost, base+"/jobs/anonymize", s.token, "", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("запуск задачи: статус %d, тело %v", resp.StatusCode, body)
	}
	jobID := body["job_id"].(string)
	j := s.waitJob(t, jobID)
	if j.Status != jobs.StatusFailed || !strings.Contains(j.Error, "профиль") {
		t.Fatalf("задача без профиля: статус %s, ошибка %q", j.Status, j.Error)
	}

	// С профилем — успех; факты блока переводятся в verified.
	if resp, _ := s.doJSON(t, http.MethodPut, base+"/profile", s.token, map[string]any{"name": "Школа «Знание»"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("сохранение профиля: статус %d", resp.StatusCode)
	}
	resp, body = s.request(t, http.MethodPost, base+"/jobs/anonymize", s.token, "", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("повторный запуск: статус %d, тело %v", resp.StatusCode, body)
	}
	j = s.waitJob(t, body["job_id"].(string))
	if j.Status != jobs.StatusSucceeded {
		t.Fatalf("задача обезличивания: статус %s, ошибка %q", j.Status, j.Error)
	}
	// Отмена завершённой задачи — 409; задача, не запускавшаяся через мастер, — 404.
	if resp, _ := s.request(t, http.MethodPost, "/api/jobs/"+j.ID+"/cancel", s.token, "", nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("отмена завершённой задачи: статус %d", resp.StatusCode)
	}
	if resp, _ := s.request(t, http.MethodPost, "/api/jobs/job-9999/cancel", s.token, "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("отмена неизвестной задачи: статус %d", resp.StatusCode)
	}
	audit := s.getAudit(t)
	for _, f := range audit["facts"].([]any) {
		fact := f.(map[string]any)
		if fact["verified"] != true {
			t.Fatalf("факт %v после обезличивания не verified: %v", fact["id"], fact["verified"])
		}
	}
	// Обезличивание закрывает фактовые блокеры; донорский ассет остаётся
	// (ассеты заменяются отдельно) — gate ещё не готов.
	b := gateBlockersOf(t, audit)
	if b.Facts != 0 || b.Links != 0 || b.Assets != 1 {
		t.Fatalf("блокеры после обезличивания: %+v", b)
	}
}

func TestWizardAnonymizeNoLLM(t *testing.T) {
	s := startWizardStack(t, false) // без LLM-пула
	resp, body := s.request(t, http.MethodPost, "/api/projects/"+s.project+"/jobs/anonymize", s.token, "", nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("запуск без LLM: ожидаем 503, получен %d (тело %v)", resp.StatusCode, body)
	}
}

// --- Мутации фактов: замена/удаление под контролем base_rev --------------------------

func TestWizardFactMutations(t *testing.T) {
	s := startWizardStack(t, false)
	base := "/api/projects/" + s.project
	rev := s.rev(t) // 2 после seed

	// «Заменить на наше»: факт подтверждён replacement-текстом.
	resp, body := s.doJSON(t, http.MethodPost, base+"/facts/sf-fact-001/replace", s.token,
		map[string]any{"base_rev": rev, "text": "Наша лицензия №777"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("замена факта: статус %d, тело %v", resp.StatusCode, body)
	}
	if r := int(body["rev"].(float64)); r != rev+1 {
		t.Fatalf("замена факта: ревизия %v, ожидалось %d", body["rev"], rev+1)
	}
	audit := s.getAudit(t)
	facts := audit["facts"].([]any)
	if f := facts[0].(map[string]any); f["text"] != "Наша лицензия №777" || f["verified"] != true {
		t.Fatalf("замена факта: результат %v", f)
	}

	// Устаревший base_rev — 409 + current_rev.
	resp, body = s.doJSON(t, http.MethodPost, base+"/facts/sf-fact-002/replace", s.token,
		map[string]any{"base_rev": rev, "text": "https://school.example/tg"})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("устаревший base_rev: ожидаем 409, получен %d", resp.StatusCode)
	}
	if cr := int(body["current_rev"].(float64)); cr != rev+1 {
		t.Fatalf("409: current_rev %v, ожидалось %d", body["current_rev"], rev+1)
	}

	// Замена внешней ссылки валидным URL — успех.
	resp, _ = s.doJSON(t, http.MethodPost, base+"/facts/sf-fact-002/replace", s.token,
		map[string]any{"base_rev": rev + 1, "text": "https://school.example/tg"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("замена ссылки: статус %d", resp.StatusCode)
	}
	// Битый URL и javascript:-схема — 400 (белый список http/https для kind=link).
	for _, bad := range []string{"://сломанно", "javascript:alert(1)", "data:text/html,<script>"} {
		resp, _ = s.doJSON(t, http.MethodPost, base+"/facts/sf-fact-002/replace", s.token,
			map[string]any{"base_rev": rev + 2, "text": bad})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("схема %q: ожидаем 400, получен %d", bad, resp.StatusCode)
		}
	}
	// Пустой текст — 400; неизвестный факт — 404; base_rev=0 — 400.
	resp, _ = s.doJSON(t, http.MethodPost, base+"/facts/sf-fact-002/replace", s.token,
		map[string]any{"base_rev": rev + 2, "text": "  "})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("пустой текст: ожидаем 400, получен %d", resp.StatusCode)
	}
	resp, _ = s.doJSON(t, http.MethodPost, base+"/facts/sf-fact-999/replace", s.token,
		map[string]any{"base_rev": rev + 2, "text": "А"})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("неизвестный факт: ожидаем 404, получен %d", resp.StatusCode)
	}
	resp, _ = s.doJSON(t, http.MethodPost, base+"/facts/sf-fact-002/replace", s.token,
		map[string]any{"base_rev": 0, "text": "А"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("base_rev=0: ожидаем 400, получен %d", resp.StatusCode)
	}

	// «Удалить блок»: факт исчезает из реестра.
	resp, body = s.doJSON(t, http.MethodPost, base+"/facts/sf-fact-002/delete", s.token,
		map[string]any{"base_rev": rev + 2})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("удаление факта: статус %d, тело %v", resp.StatusCode, body)
	}
	audit = s.getAudit(t)
	for _, f := range audit["facts"].([]any) {
		if f.(map[string]any)["id"] == "sf-fact-002" {
			t.Fatal("sf-fact-002 не удалён из реестра")
		}
	}
	// Удаление неизвестного факта — 404.
	resp, _ = s.doJSON(t, http.MethodPost, base+"/facts/sf-fact-999/delete", s.token,
		map[string]any{"base_rev": rev + 3})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("удаление неизвестного факта: ожидаем 404, получен %d", resp.StatusCode)
	}
}

// --- Замена фото/логотипа: magic bytes, SVG, лимит, path traversal ----------------------

func TestWizardAssetReplace(t *testing.T) {
	s := startWizardStack(t, false)
	base := "/api/projects/" + s.project
	rev := s.rev(t)

	// Одно-клик замена донорского PNG.
	png := testPNGBytes(t)
	resp, body := s.postMultipart(t, base+"/assets/replace", s.token,
		map[string]string{"base_rev": fmt.Sprint(rev), "path": "working/assets/img/donor.png"},
		"file", "my-photo.png", png)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("замена ассета: статус %d, тело %v", resp.StatusCode, body)
	}
	newPath, _ := body["path"].(string)
	if !strings.HasPrefix(newPath, "working/assets/img/wizard-") || !strings.HasSuffix(newPath, ".png") {
		t.Fatalf("имя файла сгенерировано неверно: %q", newPath)
	}
	if _, err := os.Stat(filepath.Join(s.mgr.ProjectDir(s.project), newPath)); err != nil {
		t.Fatalf("файл не записан на диск: %v", err)
	}
	// Реестр: запись переведена в user_uploaded, донорский фильтр пуст.
	var reg storage.AssetRegistry
	if err := storage.ReadJSONFile(filepath.Join(s.mgr.ProjectDir(s.project), storage.FileAssetRegistry), &reg); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range reg.Assets {
		if a.Path == "working/assets/img/donor.png" {
			t.Fatalf("донорская запись не заменена: %+v", a)
		}
		if a.Path == newPath {
			found = true
			if a.Origin != storage.OriginUserUploaded || a.SHA256 == "" {
				t.Fatalf("запись не user_uploaded: %+v", a)
			}
		}
	}
	if !found {
		t.Fatal("новая запись ассета отсутствует в реестре")
	}
	if assets := s.getAudit(t)["assets"].([]any); len(assets) != 0 {
		t.Fatalf("после замены донорских ассетов не осталось: %v", assets)
	}

	// SVG отклоняется (защита от XSS в превью).
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><script>alert(1)</script></svg>`)
	resp, _ = s.postMultipart(t, base+"/assets/replace", s.token,
		map[string]string{"base_rev": fmt.Sprint(rev + 1), "path": "working/assets/img/ours.png"},
		"file", "logo.svg", svg)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("SVG: ожидаем 400, получен %d", resp.StatusCode)
	}

	// Превышение лимита размера — 413.
	big := make([]byte, maxImageUploadBytes+1)
	copy(big, png)
	resp, _ = s.postMultipart(t, base+"/assets/replace", s.token,
		map[string]string{"base_rev": fmt.Sprint(rev + 1), "path": "working/assets/img/ours.png"},
		"file", "big.png", big)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize: ожидаем 413, получен %d", resp.StatusCode)
	}

	// Path traversal и неизвестный путь — 404 (ключ поиска в реестре).
	for _, bad := range []string{"../../etc/passwd", "/absolute.png", "working/assets/img/nope.png"} {
		resp, _ = s.postMultipart(t, base+"/assets/replace", s.token,
			map[string]string{"base_rev": fmt.Sprint(rev + 1), "path": bad},
			"file", "x.png", png)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("путь %q: ожидаем 404, получен %d", bad, resp.StatusCode)
		}
	}

	// Устаревший base_rev — 409.
	resp, _ = s.postMultipart(t, base+"/assets/replace", s.token,
		map[string]string{"base_rev": "1", "path": "working/assets/img/ours.png"},
		"file", "x.png", png)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("устаревший base_rev у ассета: ожидаем 409, получен %d", resp.StatusCode)
	}
}

// --- Живой пересчёт индикатора Deploy Gate ----------------------------------------------

func TestWizardGateRecompute(t *testing.T) {
	s := startWizardStack(t, false)
	base := "/api/projects/" + s.project

	audit := s.getAudit(t)
	b := gateBlockersOf(t, audit)
	if b.Facts != 1 || b.Assets != 1 || b.Links != 1 {
		t.Fatalf("стартовые блокеры: facts=%d assets=%d links=%d", b.Facts, b.Assets, b.Links)
	}
	if g := audit["gate"].(map[string]any); g["ready"] != false {
		t.Fatal("gate не должен быть готов со стартовыми блокерами")
	}
	// Таблица внешних ссылок: URL донора из facts kind=link.
	links := audit["links"].([]any)
	if len(links) != 1 {
		t.Fatalf("таблица ссылок: %v", links)
	}
	if l := links[0].(map[string]any); l["url"] != "https://t.me/donor" || l["verified"] != false {
		t.Fatalf("строка ссылки: %v", l)
	}

	rev := s.rev(t)
	// Убираем блокёр «факт».
	if resp, _ := s.doJSON(t, http.MethodPost, base+"/facts/sf-fact-001/replace", s.token,
		map[string]any{"base_rev": rev, "text": "Наше число"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("замена факта: статус %d", resp.StatusCode)
	}
	b = gateBlockersOf(t, s.getAudit(t))
	if b.Facts != 0 || b.Assets != 1 || b.Links != 1 {
		t.Fatalf("после замены факта: facts=%d assets=%d links=%d", b.Facts, b.Assets, b.Links)
	}
	// Убираем блокёр «ссылка» (очистка = удаление факта).
	if resp, _ := s.doJSON(t, http.MethodPost, base+"/facts/sf-fact-002/delete", s.token,
		map[string]any{"base_rev": rev + 1}); resp.StatusCode != http.StatusOK {
		t.Fatalf("удаление ссылки: статус %d", resp.StatusCode)
	}
	b = gateBlockersOf(t, s.getAudit(t))
	if b.Links != 0 || b.Assets != 1 {
		t.Fatalf("после удаления ссылки: assets=%d links=%d", b.Assets, b.Links)
	}
	// Убираем блокёр «ассет» — gate готов.
	if resp, _ := s.postMultipart(t, base+"/assets/replace", s.token,
		map[string]string{"base_rev": fmt.Sprint(rev + 2), "path": "working/assets/img/donor.png"},
		"file", "ours.png", testPNGBytes(t)); resp.StatusCode != http.StatusOK {
		t.Fatalf("замена ассета: статус %d", resp.StatusCode)
	}
	audit = s.getAudit(t)
	if g := audit["gate"].(map[string]any); g["ready"] != true {
		t.Fatalf("gate не готов после закрытия всех блокеров: %v", audit["gate"])
	}
	if b := gateBlockersOf(t, audit); b.Facts != 0 || b.Assets != 0 || b.Links != 0 {
		t.Fatalf("блокеры не обнулены: %+v", b)
	}
}
