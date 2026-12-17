package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// numGoroutines — число живых горутин процесса (для проверки отсутствия утечек).
func numGoroutines() int { return runtime.NumGoroutine() }

// testRunnerPath возвращает путь файла состояния в отдельном временном
// каталоге (каждый тест изолирован).
func testRunnerPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "job_state.json")
}

// waitForEvent читает события из канала, пока не найдёт подходящее или не
// истечёт таймаут (несоответствующие события отбрасываются).
func waitForEvent(t *testing.T, ch <-chan Event, timeout time.Duration, pred func(Event) bool) Event {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-ch:
			if pred(ev) {
				return ev
			}
		case <-deadline:
			t.Fatal("таймаут ожидания события")
		}
	}
}

// readUntilTerminal читает события до терминального (succeeded/failed/canceled).
func readUntilTerminal(t *testing.T, ch <-chan Event, timeout time.Duration) []Event {
	t.Helper()
	deadline := time.After(timeout)
	var out []Event
	for {
		select {
		case ev := <-ch:
			out = append(out, ev)
			switch ev.Type {
			case EventJobSucceeded, EventJobFailed, EventJobCanceled:
				return out
			}
		case <-deadline:
			t.Fatalf("таймаут ожидания терминального события, получено %d событий", len(out))
		}
	}
}

// --- Успешный жизненный цикл и доставка событий ---------------------------

func TestSubmitRunsAllStepsAndEmitsEvents(t *testing.T) {
	r, err := NewRunner(testRunnerPath(t))
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	evs, unsub := r.Subscribe()
	defer unsub()

	var order []string
	var mu sync.Mutex
	step := func(name string, units int) Step {
		return Step{Name: name, Run: func(ctx context.Context, sc *StepContext) error {
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
			sc.Log("шаг %s начался", name)
			for i := 1; i <= units; i++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := sc.Checkpoint(i, units); err != nil {
					return err
				}
			}
			return nil
		}}
	}
	spec := JobSpec{Kind: "test", Label: "полный прогон", Steps: []Step{
		step("alpha", 3),
		step("beta", 2),
	}}

	h, err := r.Submit(context.Background(), spec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if err := h.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	mu.Lock()
	if len(order) != 2 || order[0] != "alpha" || order[1] != "beta" {
		t.Errorf("порядок шагов = %v, хочу [alpha beta]", order)
	}
	mu.Unlock()

	j, ok := r.Get(h.ID())
	if !ok {
		t.Fatal("задача не найдена в ранере")
	}
	if j.Status != StatusSucceeded {
		t.Errorf("статус = %s, хочу %s", j.Status, StatusSucceeded)
	}
	if j.StepIndex != 2 {
		t.Errorf("StepIndex = %d, хочу 2", j.StepIndex)
	}

	terminal := readUntilTerminal(t, evs, 2*time.Second)
	var types []EventType
	for _, ev := range terminal {
		types = append(types, ev.Type)
	}
	// Ожидаем: started, log, progress×3, step_done(alpha), progress×2,
	// step_done(beta), log, succeeded.
	wantPrefix := []EventType{EventJobStarted, EventJobLog, EventJobProgress, EventJobProgress, EventJobProgress, EventJobStepDone}
	for i, want := range wantPrefix {
		if types[i] != want {
			t.Errorf("событие %d = %s, хочу %s", i, types[i], want)
		}
	}
	if types[len(types)-1] != EventJobSucceeded {
		t.Errorf("последнее событие = %s, хочу %s", types[len(types)-1], EventJobSucceeded)
	}
	// Прогресс шага alpha нёс Done/Total и живой лог.
	prog := terminal[2]
	if prog.Done != 1 || prog.Total != 3 || prog.Step != "alpha" {
		t.Errorf("первый прогресс = %d/%d шаг %q, хочу 1/3 alpha", prog.Done, prog.Total, prog.Step)
	}
}

// --- Отмена на середине и возобновление с чекпойнта -----------------------

func TestCancelMidStepAndResumeFromCheckpoint(t *testing.T) {
	path := testRunnerPath(t)
	r, err := NewRunner(path)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	const total = 5
	const pauseAt = 1 // пауза после чекпойнта юнита 1 (UnitsDone=2)

	var mu sync.Mutex
	var processed []int
	var resumeFroms []int

	// proceed в нормальном сценарии закрыл бы шаг для продолжения; в тесте
	// отмены он не закрывается — шаг удерживается на воротах до отмены.ctx.
	proceed := make(chan struct{})

	// Шаг-processing юнитов: чекпойнт после каждого, детерминированная пауза
	// на pauseAt только в первом запуске (при возобновлении ResumeFrom >
	// pauseAt, поэтому пауза не повторяется). Отмена разблокирует ворота
	// через ctx.Done().
	makeStep := func() Step {
		return Step{Name: "process", Run: func(ctx context.Context, sc *StepContext) error {
			mu.Lock()
			resumeFroms = append(resumeFroms, sc.ResumeFrom)
			mu.Unlock()
			for i := sc.ResumeFrom; i < total; i++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := sc.Checkpoint(i+1, total); err != nil {
					return err
				}
				if err := sc.AddTokens("worker", 10, 5); err != nil {
					return err
				}
				mu.Lock()
				processed = append(processed, i)
				mu.Unlock()
				if i == pauseAt {
					// Блокирующая «ворота»: ждём либо продолжения, либо отмены.
					select {
					case <-proceed:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
			}
			return nil
		}}
	}
	spec := JobSpec{Kind: "test", Label: "отмена и возобновление", Steps: []Step{makeStep()}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	evs, unsub := r.Subscribe()
	defer unsub()

	h, err := r.Submit(ctx, spec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	// Ждём чекпойнт юнита 1 (Done=2) — к этому моменту шаг дошёл до ворот.
	waitForEvent(t, evs, 2*time.Second, func(ev Event) bool {
		return ev.Type == EventJobProgress && ev.Done == pauseAt+1
	})

	// Отменяем задачу на середине.
	cancel()
	if err := h.Wait(); !errors.Is(err, ErrCanceled) {
		t.Fatalf("Wait после отмены = %v, хочу ErrCanceled", err)
	}

	j, _ := r.Get(h.ID())
	if j.Status != StatusCanceled {
		t.Errorf("статус после отмены = %s, хочу %s", j.Status, StatusCanceled)
	}
	if j.UnitsDone != pauseAt+1 || j.UnitsTotal != total {
		t.Errorf("чекпойнт после отмены = %d/%d, хочу %d/%d", j.UnitsDone, j.UnitsTotal, pauseAt+1, total)
	}
	// Токены учтены только за выполненные юниты (pauseAt+1 штук).
	wantPrompt := (pauseAt + 1) * 10
	if got := j.Tokens["worker"].Prompt; got != wantPrompt {
		t.Errorf("токены worker.prompt после отмены = %d, хочу %d", got, wantPrompt)
	}

	// Проверяем, что чекпойнт сохранён на диске и перезапуск ранера видит его.
	r2, err := NewRunner(path)
	if err != nil {
		t.Fatalf("NewRunner (перечитывание состояния): %v", err)
	}
	j2, ok := r2.Get(h.ID())
	if !ok {
		t.Fatal("задача не найдена после перечитывания состояния")
	}
	if j2.Status != StatusCanceled {
		t.Errorf("статус из файла = %s, хочу %s", j2.Status, StatusCanceled)
	}
	if j2.UnitsDone != pauseAt+1 {
		t.Errorf("UnitsDone из файла = %d, хочу %d", j2.UnitsDone, pauseAt+1)
	}

	// Возобновляем на втором ранере (имитация перезапуска процесса).
	evs2, unsub2 := r2.Subscribe()
	defer unsub2()
	h2, err := r2.Resume(context.Background(), h.ID(), spec)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := h2.Wait(); err != nil {
		t.Fatalf("Wait после возобновления: %v", err)
	}

	// Возобновлённый шаг получил ResumeFrom = сохранённый чекпойнт; первый
	// запуск стартовал с 0.
	mu.Lock()
	if len(resumeFroms) != 2 || resumeFroms[0] != 0 || resumeFroms[1] != pauseAt+1 {
		t.Errorf("ResumeFrom по запускам = %v, хочу [0 %d]", resumeFroms, pauseAt+1)
	}
	mu.Unlock()

	j3, _ := r2.Get(h.ID())
	if j3.Status != StatusSucceeded {
		t.Errorf("статус после возобновления = %s, хочу %s", j3.Status, StatusSucceeded)
	}

	// Все юниты обработаны ровно один раз, без повторов готовых этапов.
	mu.Lock()
	seen := make(map[int]int, len(processed))
	for _, u := range processed {
		seen[u]++
	}
	mu.Unlock()
	for u := 0; u < total; u++ {
		if seen[u] != 1 {
			t.Errorf("юнит %d обработан %d раз(а), хочу ровно 1", u, seen[u])
		}
	}
	// Токены накоплены за все юниты (не сброшены при возобновлении).
	if got := j3.Tokens["worker"].Prompt; got != total*10 {
		t.Errorf("итоговые токены worker.prompt = %d, хочу %d", got, total*10)
	}
	if got := j3.Tokens["worker"].Completion; got != total*5 {
		t.Errorf("итоговые токены worker.completion = %d, хочу %d", got, total*5)
	}

	// События возобновления: resumed с ResumeFrom, затем прогресс и успех.
	resumed := waitForEvent(t, evs2, 2*time.Second, func(ev Event) bool { return ev.Type == EventJobResumed })
	if resumed.Done != pauseAt+1 {
		t.Errorf("событие resumed.Done = %d, хочу %d", resumed.Done, pauseAt+1)
	}
	readUntilTerminal(t, evs2, 2*time.Second)
}

// --- Возобновление после аварийного завершения (interrupted) ---------------

func TestResumeAfterCrashInterrupted(t *testing.T) {
	path := testRunnerPath(t)

	// Имитация падения процесса: в файле состояния задача осталась «running»
	// с чекпойнтом. Раннер при загрузке должен перевести её в interrupted.
	now := time.Now().UTC()
	state := stateFile{Version: stateVersion, Jobs: []Job{{
		ID: "job-0001", Kind: "test", Label: "аварийная", Status: StatusRunning,
		Steps: []string{"process"}, StepIndex: 0, UnitsDone: 3, UnitsTotal: 5,
		Tokens:    map[string]SlotTokens{"worker": {Prompt: 30, Completion: 15}},
		CreatedAt: now, UpdatedAt: now,
	}}}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		t.Fatalf("маршалинг состояния: %v", err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		t.Fatalf("запись состояния: %v", err)
	}

	r, err := NewRunner(path)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	j, ok := r.Get("job-0001")
	if !ok {
		t.Fatal("задача не загружена")
	}
	if j.Status != StatusInterrupted {
		t.Errorf("статус при загрузке = %s, хочу %s", j.Status, StatusInterrupted)
	}

	var resumeFrom int
	spec := JobSpec{Kind: "test", Label: "аварийная", Steps: []Step{{
		Name: "process",
		Run: func(ctx context.Context, sc *StepContext) error {
			resumeFrom = sc.ResumeFrom
			for i := sc.ResumeFrom; i < 5; i++ {
				if err := sc.Checkpoint(i+1, 5); err != nil {
					return err
				}
			}
			return nil
		},
	}}}
	h, err := r.Resume(context.Background(), "job-0001", spec)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := h.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if resumeFrom != 3 {
		t.Errorf("ResumeFrom = %d, хочу 3 (продолжение с чекпойнта)", resumeFrom)
	}
	jf, _ := r.Get("job-0001")
	if jf.Status != StatusSucceeded {
		t.Errorf("статус после возобновления = %s, хочу %s", jf.Status, StatusSucceeded)
	}
	// Токены: 3 юнита до падения (30/15) + остаток. В этом тесте шаг не
	// добавляет токены, поэтому итог остаётся 30/15 (не сброшен).
	if jf.Tokens["worker"].Prompt != 30 {
		t.Errorf("токены worker.prompt = %d, хочу 30 (сохранены, не сброшены)", jf.Tokens["worker"].Prompt)
	}
}

// --- Ошибка шага ----------------------------------------------------------

func TestStepErrorMarksJobFailed(t *testing.T) {
	r, err := NewRunner(testRunnerPath(t))
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	evs, unsub := r.Subscribe()
	defer unsub()

	boom := errors.New("контрольная ошибка шага")
	spec := JobSpec{Kind: "test", Label: "сбой", Steps: []Step{
		{Name: "first", Run: func(ctx context.Context, sc *StepContext) error {
			if err := sc.AddTokens("architect", 7, 3); err != nil {
				return err
			}
			return sc.Checkpoint(1, 1)
		}},
		{Name: "boom", Run: func(ctx context.Context, sc *StepContext) error {
			return boom
		}},
	}}
	h, err := r.Submit(context.Background(), spec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	err = h.Wait()
	if !errors.Is(err, boom) {
		t.Fatalf("Wait = %v, хочу ошибку шага", err)
	}
	j, _ := r.Get(h.ID())
	if j.Status != StatusFailed {
		t.Errorf("статус = %s, хочу %s", j.Status, StatusFailed)
	}
	if j.Error != boom.Error() {
		t.Errorf("Error = %q, хочу %q", j.Error, boom.Error())
	}
	// Токены, учтённые до сбоя, сохранены.
	if j.Tokens["architect"].Prompt != 7 {
		t.Errorf("токены architect.prompt = %d, хочу 7", j.Tokens["architect"].Prompt)
	}
	terminal := readUntilTerminal(t, evs, 2*time.Second)
	if terminal[len(terminal)-1].Type != EventJobFailed {
		t.Errorf("терминальное событие = %s, хочу %s", terminal[len(terminal)-1].Type, EventJobFailed)
	}
}

// --- Учёт токенов по слотам и валидация -----------------------------------

func TestAddTokensAccumulatesAndValidates(t *testing.T) {
	r, err := NewRunner(testRunnerPath(t))
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	spec := JobSpec{Kind: "test", Label: "токены", Steps: []Step{{
		Name: "count",
		Run: func(ctx context.Context, sctx *StepContext) error {
			if err := sctx.AddTokens("worker", 10, 4); err != nil {
				return err
			}
			if err := sctx.AddTokens("worker", 5, 1); err != nil {
				return err
			}
			if err := sctx.AddTokens("architect", 100, 50); err != nil {
				return err
			}
			// Неверные вызовы должны возвращать ошибку, не паникуя.
			if err := sctx.AddTokens("", 1, 1); err == nil {
				t.Errorf("ожидалась ошибка для пустого слота")
			}
			if err := sctx.AddTokens("worker", -1, 0); err == nil {
				t.Errorf("ожидалась ошибка для отрицательных токенов")
			}
			return nil
		},
	}}}
	h, err := r.Submit(context.Background(), spec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if err := h.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	j, _ := r.Get(h.ID())
	if j.Tokens["worker"].Prompt != 15 || j.Tokens["worker"].Completion != 5 {
		t.Errorf("worker токены = %+v, хочу {15 5}", j.Tokens["worker"])
	}
	if j.Tokens["architect"].Prompt != 100 || j.Tokens["architect"].Completion != 50 {
		t.Errorf("architect токены = %+v, хочу {100 50}", j.Tokens["architect"])
	}
}

func TestCheckpointValidation(t *testing.T) {
	r, err := NewRunner(testRunnerPath(t))
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	var captured error
	spec := JobSpec{Kind: "test", Label: "валидация чекпойнта", Steps: []Step{{
		Name: "check",
		Run: func(ctx context.Context, sc *StepContext) error {
			captured = sc.Checkpoint(6, 5) // done > total
			if captured == nil {
				t.Errorf("ожидалась ошибка для done > total")
			}
			captured = sc.Checkpoint(-1, 5)
			if captured == nil {
				t.Errorf("ожидалась ошибка для отрицательного done")
			}
			return sc.Checkpoint(0, 0) // валидный нулевой чекпойнт
		},
	}}}
	h, err := r.Submit(context.Background(), spec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if err := h.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
}

// --- Валидация спецификации и Resume --------------------------------------

func TestSubmitValidatesSpec(t *testing.T) {
	r, err := NewRunner(testRunnerPath(t))
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	noop := func(ctx context.Context, sc *StepContext) error { return nil }

	cases := []struct {
		name string
		spec JobSpec
	}{
		{"пустые шаги", JobSpec{Kind: "t", Steps: nil}},
		{"пустое имя шага", JobSpec{Kind: "t", Steps: []Step{{Name: "  ", Run: noop}}}},
		{"nil Run", JobSpec{Kind: "t", Steps: []Step{{Name: "a"}}}},
		{"дубликат имени", JobSpec{Kind: "t", Steps: []Step{{Name: "a", Run: noop}, {Name: "a", Run: noop}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := r.Submit(context.Background(), tc.spec); err == nil {
				t.Errorf("ожидалась ошибка валидации")
			}
		})
	}
	if _, err := r.Submit(nil, JobSpec{Kind: "t", Steps: []Step{{Name: "a", Run: noop}}}); err == nil {
		t.Errorf("ожидалась ошибка для nil контекста")
	}
}

func TestResumeValidation(t *testing.T) {
	path := testRunnerPath(t)
	r, err := NewRunner(path)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	noop := func(ctx context.Context, sc *StepContext) error { return nil }
	spec := JobSpec{Kind: "t", Label: "l", Steps: []Step{{Name: "a", Run: noop}}}

	// Возобновление неизвестной задачи.
	if _, err := r.Resume(context.Background(), "job-9999", spec); err == nil {
		t.Errorf("ожидалась ошибка для неизвестной задачи")
	}

	// Успешная задача не подлежит возобновлению.
	h, err := r.Submit(context.Background(), spec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if err := h.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if _, err := r.Resume(context.Background(), h.ID(), spec); err == nil {
		t.Errorf("ожидалась ошибка для завершённой задачи")
	}

	// Отменённая задача с несовпадающим составом шагов. Шаг удерживается
	// до отмены (select по ctx.Done с запасным таймаутом), поэтому задача
	// гарантированно находится в состоянии running и корректно отменяется.
	ctx, cancel := context.WithCancel(context.Background())
	blocking := JobSpec{Kind: "t", Label: "l2", Steps: []Step{{
		Name: "x",
		Run: func(ctx context.Context, sc *StepContext) error {
			select {
			case <-time.After(2 * time.Second): // запасной страховка от зависания
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		},
	}, {
		Name: "y",
		Run:  noop,
	}}}
	h2, err := r.Submit(ctx, blocking)
	if err != nil {
		t.Fatalf("Submit2: %v", err)
	}
	cancel()
	if err := h2.Wait(); !errors.Is(err, ErrCanceled) {
		t.Errorf("Wait после отмены = %v, хочу ErrCanceled", err)
	}
	mismatch := JobSpec{Kind: "t", Label: "l2", Steps: []Step{{Name: "x", Run: noop}}}
	if _, err := r.Resume(context.Background(), h2.ID(), mismatch); err == nil {
		t.Errorf("ожидалась ошибка при несовпадении состава шагов")
	}
}

// --- NewRunner валидирует состояние ---------------------------------------

func TestNewRunnerRejectsBadState(t *testing.T) {
	dir := t.TempDir()

	t.Run("битый JSON", func(t *testing.T) {
		p := filepath.Join(dir, "broken.json")
		if err := os.WriteFile(p, []byte("{не json"), 0o644); err != nil {
			t.Fatalf("запись: %v", err)
		}
		if _, err := NewRunner(p); err == nil {
			t.Errorf("ожидалась ошибка для битого JSON")
		}
	})

	t.Run("чужая версия", func(t *testing.T) {
		p := filepath.Join(dir, "version.json")
		body := `{"version":99,"jobs":[]}` + "\n"
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("запись: %v", err)
		}
		if _, err := NewRunner(p); err == nil {
			t.Errorf("ожидалась ошибка для чужой версии")
		}
	})

	t.Run("некорректный чекпойнт", func(t *testing.T) {
		p := filepath.Join(dir, "checkpoint.json")
		state := stateFile{Version: stateVersion, Jobs: []Job{{
			ID: "job-0001", Status: StatusCanceled, Steps: []string{"a"},
			UnitsDone: 9, UnitsTotal: 5,
		}}}
		data, _ := json.Marshal(state)
		if err := os.WriteFile(p, append(data, '\n'), 0o644); err != nil {
			t.Fatalf("запись: %v", err)
		}
		if _, err := NewRunner(p); err == nil {
			t.Errorf("ожидалась ошибка для некорректного чекпойнта")
		}
	})

	t.Run("пустой путь", func(t *testing.T) {
		if _, err := NewRunner("   "); err == nil {
			t.Errorf("ожидалась ошибка для пустого пути")
		}
	})
}

// --- SSE-формат и подписка -------------------------------------------------

func TestFormatSSEEvent(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Millisecond)
	ev := Event{JobID: "job-0001", Type: EventJobProgress, Step: "crawl", Done: 2, Total: 5,
		Tokens: map[string]SlotTokens{"worker": {Prompt: 10, Completion: 5}}, At: at}
	frame, err := FormatSSEEvent(ev)
	if err != nil {
		t.Fatalf("FormatSSEEvent: %v", err)
	}
	s := string(frame)
	if !strings.HasPrefix(s, "event: job.progress\n") {
		t.Errorf("кадр без корректного заголовка event: %q", s)
	}
	if !strings.HasSuffix(s, "\n\n") {
		t.Errorf("кадр без завершающей пустой строки: %q", s)
	}
	if !strings.Contains(s, "\ndata: ") {
		t.Errorf("кадр без поля data: %q", s)
	}
	// data должен быть валидным JSON с исходными полями.
	dataLine := strings.TrimPrefix(strings.Split(s, "\n")[1], "data: ")
	var back Event
	if err := json.Unmarshal([]byte(dataLine), &back); err != nil {
		t.Fatalf("data не является JSON: %v", err)
	}
	if back.JobID != ev.JobID || back.Type != ev.Type || back.Done != ev.Done || back.Total != ev.Total {
		t.Errorf("round-trip события рассогласован: %+v", back)
	}
}

func TestSubscribeUnsubscribeClosesChannel(t *testing.T) {
	r, err := NewRunner(testRunnerPath(t))
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	ch, unsub := r.Subscribe()
	unsub()
	// После отписки канал закрыт: чтение возвращает zero-value и ok=false.
	if _, ok := <-ch; ok {
		t.Errorf("ожидалось закрытие канала после отписки")
	}
	// Повторная отписка — идемпотентна (не паникует).
	unsub()
}

func TestPublishDoesNotBlockOnFullSubscriber(t *testing.T) {
	r, err := NewRunner(testRunnerPath(t))
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	// Подписчик без чтения: буфер переполняется, но публикация не блокируется.
	_, unsub := r.Subscribe()
	defer unsub()
	done := make(chan struct{})
	go func() {
		spec := JobSpec{Kind: "t", Label: "overflow", Steps: []Step{{
			Name: "flood",
			Run: func(ctx context.Context, sc *StepContext) error {
				for i := 0; i < subBuffer*3; i++ {
					sc.Log("сообщение %d", i)
				}
				return nil
			},
		}}}
		h, err := r.Submit(context.Background(), spec)
		if err != nil {
			t.Errorf("Submit: %v", err)
		} else if err := h.Wait(); err != nil {
			t.Errorf("Wait: %v", err)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("публикация заблокировалась на переполненном подписчике")
	}
	// Канал закрывается только отпиской (defer unsub выше); публикация при
	// переполнении буфера события отбрасывает, но не блокируется и не паникует.
}

// --- Отсутствие утечек горутин --------------------------------------------

func TestNoGoroutineLeakAfterJobs(t *testing.T) {
	r, err := NewRunner(testRunnerPath(t))
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	noop := func(ctx context.Context, sc *StepContext) error { return nil }
	spec := JobSpec{Kind: "t", Label: "leak", Steps: []Step{{Name: "a", Run: noop}}}

	before := numGoroutines()
	for i := 0; i < 20; i++ {
		h, err := r.Submit(context.Background(), spec)
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		if err := h.Wait(); err != nil {
			t.Fatalf("Wait: %v", err)
		}
	}
	// Даём раннеру время завершить фоновые горутины (их быть не должно).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if numGoroutines() <= before {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("горутины не вернулись к базовому уровню: было %d, стало %d", before, numGoroutines())
}
