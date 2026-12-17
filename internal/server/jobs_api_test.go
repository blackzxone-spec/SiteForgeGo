package server

// Тесты эндпоинтов управления задачами и SSE-потока (Шаг 19). Zero-Mock:
// реальный jobs.Runner с состоянием в t.TempDir, реальный APIServer с
// сессионным токеном и middleware Host/Origin, реальные HTTP-соединения.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"siteforge/internal/jobs"
)

// ---------------------------------------------------------------------------
// Вспомогательная инфраструктура
// ---------------------------------------------------------------------------

// jobsTestStack — поднятый связкой APIServer + JobsAPI стенд Шага 19.
type jobsTestStack struct {
	baseURL string
	token   string
	runner  *jobs.Runner
}

// startJobsStack поднимает APIServer на 127.0.0.1:0 с эндпоинтами задач.
func startJobsStack(t *testing.T) *jobsTestStack {
	t.Helper()
	r, err := jobs.NewRunner(filepath.Join(t.TempDir(), "job_state.json"))
	if err != nil {
		t.Fatalf("jobs.NewRunner: %v", err)
	}
	mux := http.NewServeMux()
	NewJobsAPI(r).Register(mux)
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
	return &jobsTestStack{baseURL: "http://" + srv.Addr(), token: srv.Token(), runner: r}
}

// apiGet выполняет GET с сессионным токеном (пустой token — без заголовка).
func (s *jobsTestStack) apiGet(t *testing.T, path, token string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, s.baseURL+path, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("X-SF-Token", token)
	}
	return http.DefaultClient.Do(req)
}

// demoJobSpec — спецификация демонстрационной задачи: steps шагов, в каждом
// checkpointsPerStep чекпойнтов с паузой pause (события видны подписчикам).
func demoJobSpec(label string, steps, checkpointsPerStep int, pause time.Duration) jobs.JobSpec {
	spec := jobs.JobSpec{Kind: "demo", Label: label}
	for i := range steps {
		n := i + 1
		spec.Steps = append(spec.Steps, jobs.Step{
			Name: fmt.Sprintf("шаг-%d", n),
			Run: func(_ context.Context, sc *jobs.StepContext) error {
				sc.Log("шаг %d: начало обработки", n)
				for c := 1; c <= checkpointsPerStep; c++ {
					time.Sleep(pause)
					if err := sc.Checkpoint(c, checkpointsPerStep); err != nil {
						return err
					}
				}
				sc.Log("шаг %d: завершение", n)
				return nil
			},
		})
	}
	return spec
}

// submitAndWait отправляет демо-задачу и ждёт её завершения (до deadline).
func (s *jobsTestStack) submitAndWait(t *testing.T, label string, steps, cps int, pause time.Duration, deadline time.Duration) *jobs.Handle {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	h, err := s.runner.Submit(ctx, demoJobSpec(label, steps, cps, pause))
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if err := h.Wait(); err != nil {
		t.Fatalf("задача %s завершилась ошибкой: %v", h.ID(), err)
	}
	return h
}

// sseFrame — разобранный SSE-кадр.
type sseFrame struct {
	Event string
	Data  string
}

// readSSEFrame читает один кадр до завершающей пустой строки.
func readSSEFrame(rd *bufio.Reader) (sseFrame, error) {
	var f sseFrame
	var data []string
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return f, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if f.Event == "" && data == nil {
				continue // пустые строки до первого кадра пропускаем
			}
			f.Data = strings.Join(data, "\n")
			return f, nil
		}
		switch {
		case strings.HasPrefix(line, "event: "):
			f.Event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = append(data, strings.TrimPrefix(line, "data: "))
		}
	}
}

// openSSE открывает SSE-поток с токеном и возвращает буферный ридер.
func (s *jobsTestStack) openSSE(t *testing.T, ctx context.Context) (*http.Response, *bufio.Reader) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+"/api/events", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("X-SF-Token", s.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("открытие SSE-потока: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("статус SSE = %d, хочу 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, хочу text/event-stream", ct)
	}
	return resp, bufio.NewReader(resp.Body)
}

// ---------------------------------------------------------------------------
// Авторизация и безопасность
// ---------------------------------------------------------------------------

func TestJobsAPIRequiresToken(t *testing.T) {
	s := startJobsStack(t)
	for _, path := range []string{"/api/jobs", "/api/jobs/job-0001", "/api/events"} {
		resp, err := s.apiGet(t, path, "") // без токена
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s без токена: статус = %d, хочу 401", path, resp.StatusCode)
		}
	}
	// С токеном эндпоинты доступны.
	resp, err := s.apiGet(t, "/api/jobs", s.token)
	if err != nil {
		t.Fatalf("GET /api/jobs: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/api/jobs с токеном: статус = %d, хочу 200", resp.StatusCode)
	}
}

func TestJobsAPIOriginBlocked(t *testing.T) {
	s := startJobsStack(t)
	// Чужой Origin блокируется middleware validateOrigin (модель Шага 05):
	// эндпоинты задач наследуют защиту, отдельной проверки у них нет.
	req, err := http.NewRequest(http.MethodGet, s.baseURL+"/api/jobs", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("X-SF-Token", s.token)
	req.Header.Set("Origin", "https://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/jobs: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("чужой Origin: статус = %d, хочу 403", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// Список и снимок задачи
// ---------------------------------------------------------------------------

func TestJobsAPIListAndGet(t *testing.T) {
	s := startJobsStack(t)
	h := s.submitAndWait(t, "Тест списка", 2, 2, 5*time.Millisecond, 15*time.Second)

	// Список содержит задачу с итоговым статусом.
	resp, err := s.apiGet(t, "/api/jobs", s.token)
	if err != nil {
		t.Fatalf("GET /api/jobs: %v", err)
	}
	var list struct {
		Jobs []jobs.Job `json:"jobs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatalf("декодирование списка: %v", err)
	}
	resp.Body.Close()
	if len(list.Jobs) != 1 {
		t.Fatalf("в списке %d задач, хочу 1", len(list.Jobs))
	}
	got := list.Jobs[0]
	if got.ID != h.ID() || got.Status != jobs.StatusSucceeded || got.Label != "Тест списка" {
		t.Errorf("задача в списке рассогласована: %+v", got)
	}

	// Снимок по идентификатору.
	resp, err = s.apiGet(t, "/api/jobs/"+h.ID(), s.token)
	if err != nil {
		t.Fatalf("GET /api/jobs/{id}: %v", err)
	}
	var single jobs.Job
	if err := json.NewDecoder(resp.Body).Decode(&single); err != nil {
		t.Fatalf("декодирование снимка: %v", err)
	}
	resp.Body.Close()
	// Итоговое состояние: все шаги пройдены (StepIndex = len(Steps));
	// UnitsDone/UnitsTotal обнуляются раннером после каждого шага (контракт
	// Шага 18: чекпойнт относится к текущему шагу).
	if single.ID != h.ID() || single.Status != jobs.StatusSucceeded ||
		single.StepIndex != len(single.Steps) || single.UnitsDone != 0 || single.UnitsTotal != 0 {
		t.Errorf("снимок задачи рассогласован: %+v", single)
	}

	// Неизвестная задача — 404.
	resp, err = s.apiGet(t, "/api/jobs/job-9999", s.token)
	if err != nil {
		t.Fatalf("GET неизвестной задачи: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("неизвестная задача: статус = %d, хочу 404", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// SSE: порядок кадров, живые события, состояние после завершения
// ---------------------------------------------------------------------------

func TestSSESnapshotFirstThenLiveEvents(t *testing.T) {
	s := startJobsStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	resp, rd := s.openSSE(t, ctx)
	defer resp.Body.Close()

	// Кадр 1 — снимок состояния (список задач, ещё пустых).
	first, err := readSSEFrame(rd)
	if err != nil {
		t.Fatalf("чтение снимка: %v", err)
	}
	if first.Event != "snapshot" {
		t.Fatalf("первый кадр = %q, хочу snapshot", first.Event)
	}
	var snap struct {
		Jobs []jobs.Job `json:"jobs"`
	}
	if err := json.Unmarshal([]byte(first.Data), &snap); err != nil {
		t.Fatalf("снимок не является JSON: %v", err)
	}

	// Задача отправляется после подключения: живой поток обязан донести
	// полный жизненный цикл в правильном порядке.
	go func() {
		h, err := s.runner.Submit(ctx, demoJobSpec("Живой поток", 2, 2, 10*time.Millisecond))
		if err != nil {
			t.Errorf("Submit: %v", err)
			return
		}
		if err := h.Wait(); err != nil {
			t.Errorf("задача завершилась ошибкой: %v", err)
		}
	}()

	// Читаем кадры до терминального job.succeeded, контролируя порядок.
	var order []string
	deadline := time.After(15 * time.Second)
	for {
		select {
		case <-deadline:
			t.Fatalf("ожидание job.succeeded истекло; порядок: %v", order)
		default:
		}
		frame, err := readSSEFrame(rd)
		if err != nil {
			t.Fatalf("чтение кадра: %v (порядок: %v)", err, order)
		}
		order = append(order, frame.Event)
		if frame.Event == "job.succeeded" {
			break
		}
	}

	// Порядок: started раньше любого progress/log, progress/log раньше
	// step_done, step_done раньше succeeded; снимок — первый кадр.
	idx := func(name string) int {
		for i, e := range order {
			if e == name {
				return i
			}
		}
		return -1
	}
	for _, name := range []string{"job.started", "job.log", "job.progress", "job.step_done", "job.succeeded"} {
		if idx(name) < 0 {
			t.Errorf("в потоке нет кадра %s; порядок: %v", name, order)
		}
	}
	if idx("job.started") > idx("job.progress") || idx("job.progress") > idx("job.step_done") ||
		idx("job.step_done") > idx("job.succeeded") {
		t.Errorf("нарушен порядок жизненного цикла: %v", order)
	}
}

func TestSSESnapshotReflectsCompletedJob(t *testing.T) {
	s := startJobsStack(t)
	// Задача завершена ДО подключения: снимок обязан показать итоговый
	// статус — UI не должен «зависать» на running.
	h := s.submitAndWait(t, "Состояние после завершения", 1, 2, 5*time.Millisecond, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, rd := s.openSSE(t, ctx)
	defer resp.Body.Close()

	first, err := readSSEFrame(rd)
	if err != nil {
		t.Fatalf("чтение снимка: %v", err)
	}
	if first.Event != "snapshot" {
		t.Fatalf("первый кадр = %q, хочу snapshot", first.Event)
	}
	var snap struct {
		Jobs []jobs.Job `json:"jobs"`
	}
	if err := json.Unmarshal([]byte(first.Data), &snap); err != nil {
		t.Fatalf("снимок не является JSON: %v", err)
	}
	if len(snap.Jobs) != 1 {
		t.Fatalf("в снимке %d задач, хочу 1", len(snap.Jobs))
	}
	if snap.Jobs[0].ID != h.ID() || snap.Jobs[0].Status != jobs.StatusSucceeded {
		t.Errorf("снимок после завершения: %+v, хочу status=succeeded", snap.Jobs[0])
	}
}

// ---------------------------------------------------------------------------
// Отписка при разрыве соединения
// ---------------------------------------------------------------------------

func TestSSEHandlerReturnsOnContextCancel(t *testing.T) {
	s := startJobsStack(t)
	returned := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		defer close(returned)
		NewJobsAPI(s.runner).handleEvents(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/events", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("открытие SSE-потока: %v", err)
	}
	rd := bufio.NewReader(resp.Body)
	// Дожидаемся снимка (обработчик точно в рабочем цикле), затем рвём
	// соединение: обработчик обязан выйти по r.Context().Done().
	if _, err := readSSEFrame(rd); err != nil {
		t.Fatalf("чтение снимка: %v", err)
	}
	cancel()
	resp.Body.Close()

	select {
	case <-returned:
		// Обработчик вышел: defer отписал подписку.
	case <-time.After(5 * time.Second):
		t.Fatal("обработчик SSE не вышел после отмены контекста запроса")
	}
}

func TestSSEUnsubscribeStopsGoroutines(t *testing.T) {
	s := startJobsStack(t)
	// Базовый уровень горутин после прогрева.
	time.Sleep(100 * time.Millisecond)
	runtime.GC()
	base := runtime.NumGoroutine()

	const conns = 5
	for i := range conns {
		ctx := context.Background()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+"/api/events", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("X-SF-Token", s.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("соединение %d: %v", i, err)
		}
		rd := bufio.NewReader(resp.Body)
		if _, err := readSSEFrame(rd); err != nil {
			t.Fatalf("соединение %d: чтение снимка: %v", i, err)
		}
		resp.Body.Close() // разрыв соединения клиентом
	}

	// После разрывов все обработчики обязаны выйти (отписка по
	// r.Context().Done()); число горутин возвращается к базовому.
	deadline := time.Now().Add(5 * time.Second)
	var cur int
	for time.Now().Before(deadline) {
		runtime.GC()
		cur = runtime.NumGoroutine()
		if cur <= base+2 {
			return // допуск +2: фоновые горутинки раннера/сервера
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Errorf("после %d разрывов горутин = %d (база %d): обработчики SSE не вышли", conns, cur, base)
}
