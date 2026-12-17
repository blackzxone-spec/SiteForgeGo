// Тесты Шага 15 (SPEC_v3.md §5.3): чанковый обезличиватель — разбиение на
// чанки, отбор «листовых» текстовых блоков, text_with_markers, валидация
// чанка (маркеры <1>...</1>, лимит длины, JSON-схема), сквозной прогон с
// сохранением <strong>/<span>/<br>, эскалация в architect после 2 неудачных
// попыток worker, изоляция сбойного чанка без порчи остальных блоков и
// обновление статусов фактов в реестре.
//
// Zero-Mock и изоляция: LLM — только локальные httptest-серверы (реальные
// запросы на :8080 и в облако из тестов запрещены); хранилище — реальные
// файлы реального storage.Manager (как в тестах internal/patcher).
package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"siteforge/internal/config"
	"siteforge/internal/indexer"
	"siteforge/internal/patcher"
	"siteforge/internal/storage"
)

// --- Фикстуры страницы, карты блоков и реестра фактов -----------------------

// anonHTML — страница-фикстура: sf-blk-001 (секция-контейнер), sf-blk-002
// (заголовок), sf-blk-003 (абзац с inline-тегами span/strong/br — маркеры
// 1/2/3), sf-blk-004 (абзац), sf-blk-005 (изображение без текста),
// sf-blk-006 (кнопка).
const anonHTML = `<!DOCTYPE html>
<html><head><title>Донор</title></head>
<body>
<section class="sf-blk-001">
<h2 class="sf-blk-002">Школа «Вектор» — курсы математики</h2>
<p class="sf-blk-003">Звонок <span class="hl">+7 999 123-45-67</span> и <strong>лицензия Л035-001</strong><br>почта info@donor-school.ru</p>
<p class="sf-blk-004">Мы обучаем математике учеников 5–9 классов.</p>
<img class="sf-blk-005" src="assets/logo.png" alt="Логотип донора">
<button class="sf-blk-006" type="button">Записаться к донору</button>
</section>
</body></html>
`

// anonMultiHTML — страница с шестью листовыми текстовыми блоками (три чанка
// по 2 элемента): тест изоляции сбойного чанка без порчи остальных.
const anonMultiHTML = `<!DOCTYPE html>
<html><head><title>Донор</title></head>
<body>
<section class="sf-blk-001">
<p class="sf-blk-002">Звонок +7 111 111-11-11</p>
<p class="sf-blk-003">Донорский текст два</p>
<p class="sf-blk-004">Лицензия Л035-111</p>
<p class="sf-blk-005">Донорский текст четыре</p>
<p class="sf-blk-006">Почта mail@donor-school.ru</p>
<p class="sf-blk-007">Донорский текст шесть</p>
</section>
</body></html>
`

func anonDOMMap() indexer.DOMMap {
	return indexer.DOMMap{Blocks: []indexer.Block{
		{ID: "sf-blk-001", Type: indexer.TypeSection, Tag: "section", Path: "html[1]/body[1]/section[1]"},
		{ID: "sf-blk-002", Type: indexer.TypeHeading, Tag: "h2", Path: "html[1]/body[1]/section[1]/h2[1]", Text: "Школа «Вектор» — курсы математики"},
		{ID: "sf-blk-003", Type: indexer.TypeText, Tag: "p", Path: "html[1]/body[1]/section[1]/p[1]", Text: "Звонок +7 999 123-45-67 и лицензия Л035-001 почта info@donor-school.ru"},
		{ID: "sf-blk-004", Type: indexer.TypeText, Tag: "p", Path: "html[1]/body[1]/section[1]/p[2]", Text: "Мы обучаем математике учеников 5–9 классов."},
		{ID: "sf-blk-005", Type: indexer.TypeImage, Tag: "img", Path: "html[1]/body[1]/section[1]/img[1]"},
		{ID: "sf-blk-006", Type: indexer.TypeButton, Tag: "button", Path: "html[1]/body[1]/section[1]/button[1]", Text: "Записаться к донору"},
	}}
}

func anonMultiDOMMap() indexer.DOMMap {
	blocks := make([]indexer.Block, 0, 7)
	blocks = append(blocks, indexer.Block{ID: "sf-blk-001", Type: indexer.TypeSection, Tag: "section", Path: "html[1]/body[1]/section[1]"})
	for i := 2; i <= 7; i++ {
		blocks = append(blocks, indexer.Block{
			ID:   fmt.Sprintf("sf-blk-%03d", i),
			Type: indexer.TypeText, Tag: "p",
			Path: fmt.Sprintf("html[1]/body[1]/section[1]/p[%d]", i-1),
		})
	}
	return indexer.DOMMap{Blocks: blocks}
}

func anonFacts() storage.FactRegistry {
	return storage.FactRegistry{Facts: []storage.Fact{
		{ID: "sf-fact-001", BlockID: "sf-blk-003", Kind: storage.FactKindPhone, Text: "+7 999 123-45-67"},
		{ID: "sf-fact-002", BlockID: "sf-blk-003", Kind: storage.FactKindLicense, Text: "Л035-001"},
		{ID: "sf-fact-003", BlockID: "sf-blk-002", Kind: storage.FactKindLegal, Text: "Школа «Вектор»"},
	}}
}

func anonMultiFacts() storage.FactRegistry {
	return storage.FactRegistry{Facts: []storage.Fact{
		{ID: "sf-fact-001", BlockID: "sf-blk-002", Kind: storage.FactKindPhone, Text: "+7 111 111-11-11"},
		{ID: "sf-fact-002", BlockID: "sf-blk-004", Kind: storage.FactKindLicense, Text: "Л035-111"},
		{ID: "sf-fact-003", BlockID: "sf-blk-006", Kind: storage.FactKindEmail, Text: "mail@donor-school.ru"},
	}}
}

// --- Ответы mock-LLM ---------------------------------------------------------

// anonValidResponse — валидный ответ обезличивания фикстуры anonHTML:
// маркеры sf-blk-003 сохранены полностью (1=span, 2=strong, 3=br).
const anonValidResponse = `{"items":[
 {"id":"sf-blk-002","text":"Онлайн-школа «Точка Роста» — курсы математики"},
 {"id":"sf-blk-003","text":"Звонок <1>+7 555 000-00-00</1> и <2>лицензия Л035-002</2><3/>почта info@tochka-school.ru"},
 {"id":"sf-blk-004","text":"Мы обучаем математике учеников 5–9 классов."},
 {"id":"sf-blk-006","text":"Записаться"}
]}`

// anonLongResponse — worker-ответ с превышением лимита длины (40 символов):
// предмет валидации «жёсткий лимит длины» спецификации Шага 15.
const anonLongResponse = `{"items":[
 {"id":"sf-blk-002","text":"Онлайн-школа «Точка Роста» — очень длинный заголовок курса по математике для школьников всех возрастов"},
 {"id":"sf-blk-003","text":"<1>+7 555</1> и <2>Л035</2><3/>школа"},
 {"id":"sf-blk-004","text":"Курсы математики"},
 {"id":"sf-blk-006","text":"Записаться"}
]}`

// anonShortResponse — architect-ответ, удовлетворяющий лимиту 40 символов.
const anonShortResponse = `{"items":[
 {"id":"sf-blk-002","text":"Школа «Точка»"},
 {"id":"sf-blk-003","text":"<1>+7 555</1> и <2>Л035</2><3/>школа"},
 {"id":"sf-blk-004","text":"Курсы математики"},
 {"id":"sf-blk-006","text":"Записаться"}
]}`

// anonBadMarkerResponse — ответ с несоответствием набора маркеров: у
// sf-blk-003 пропущен маркер <2> (использованы {1,3} при зарегистрированных {1,2,3}).
const anonBadMarkerResponse = `{"items":[
 {"id":"sf-blk-002","text":"Онлайн-школа «Точка Роста»"},
 {"id":"sf-blk-003","text":"Звонок <1>+7 555 000-00-00</1><3/>почта info@tochka-school.ru"},
 {"id":"sf-blk-004","text":"Мы обучаем математике"},
 {"id":"sf-blk-006","text":"Записаться"}
]}`

// anonExtraFieldResponse — нарушение JSON-схемы: постороннее поле (отклоняется
// строгим декодером CompleteJSON, DisallowUnknownFields).
const anonExtraFieldResponse = `{"extra":1,"items":[
 {"id":"sf-blk-002","text":"Онлайн-школа «Точка Роста»"},
 {"id":"sf-blk-003","text":"Звонок <1>+7 555 000-00-00</1> и <2>лицензия Л035-002</2><3/>почта info@tochka-school.ru"},
 {"id":"sf-blk-004","text":"Мы обучаем математике"},
 {"id":"sf-blk-006","text":"Записаться"}
]}`

// --- Тестовые хелперы --------------------------------------------------------

// llmMock — mock-LLM на локальном httptest-сервере: очередь ответов по
// запросам (после исчерпания повторяется последний), счётчик запросов,
// копия тела последнего запроса (проверка состава промпта).
type llmMock struct {
	mu       sync.Mutex
	srv      *httptest.Server
	replies  []string
	count    int
	lastBody []byte
}

func newLLMMock(t *testing.T, replies ...string) *llmMock {
	t.Helper()
	m := &llmMock{replies: replies}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("чтение тела запроса mock-LLM: %v", err)
		}
		m.mu.Lock()
		i := m.count
		m.count++
		m.lastBody = body
		m.mu.Unlock()
		content := m.replies[len(m.replies)-1]
		if i < len(m.replies) {
			content = m.replies[i]
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(completionBody(t, content, "stop")); err != nil {
			t.Errorf("запись ответа mock-LLM: %v", err)
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *llmMock) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.count
}

func (m *llmMock) lastRequest() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastBody
}

// newAnonPool создаёт пул слотов worker/architect, нацеленный на mock-LLM.
// architect == nil — слот architect не настроен (эскалация невозможна).
func newAnonPool(t *testing.T, worker, architect *llmMock) *Pool {
	t.Helper()
	cfg := config.Default()
	slot := cfg.Providers[config.DefaultWorkerSlot]
	slot.BaseURL = worker.srv.URL + "/v1"
	slot.ModelID = "worker-model"
	slot.TimeoutSec = 5
	cfg.Providers[config.DefaultWorkerSlot] = slot
	slot = cfg.Providers[config.DefaultArchitectSlot]
	slot.TimeoutSec = 5
	if architect != nil {
		slot.BaseURL = architect.srv.URL + "/v1"
		slot.ModelID = "architect-model"
	} else {
		slot.BaseURL = "" // слот не настроен — NewPool его пропустит
	}
	cfg.Providers[config.DefaultArchitectSlot] = slot
	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	return pool
}

// newAnonProject создаёт проект хранилища с рабочей копией, картой блоков
// и реестром фактов (одна мутация build_working, как в пайплайне Шага 12).
func newAnonProject(t *testing.T, src string, domMap indexer.DOMMap, facts storage.FactRegistry) (*storage.Manager, string) {
	t.Helper()
	m := storage.NewManagerAt(t.TempDir())
	const id = "anon-proj"
	if _, err := m.Init(id, "Тест обезличивания", "https://donor.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	err := m.Mutate(id, "build_working", func(tx *storage.Tx) error {
		if err := tx.WriteFile(filepath.Join(storage.DirWorking, "index.html"), []byte(src), 0o644); err != nil {
			return err
		}
		if err := tx.WriteJSON("dom_map.json", &domMap); err != nil {
			return err
		}
		return tx.WriteJSON(storage.FileFactRegistry, &facts)
	})
	if err != nil {
		t.Fatalf("Mutate(build_working): %v", err)
	}
	return m, id
}

func readWorkingHTML(t *testing.T, m *storage.Manager, id string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(m.ProjectDir(id), storage.DirWorking, "index.html"))
	if err != nil {
		t.Fatalf("чтение working/index.html: %v", err)
	}
	return string(data)
}

func readFacts(t *testing.T, m *storage.Manager, id string) storage.FactRegistry {
	t.Helper()
	var reg storage.FactRegistry
	if err := storage.ReadJSONFile(filepath.Join(m.ProjectDir(id), storage.FileFactRegistry), &reg); err != nil {
		t.Fatalf("чтение facts.json: %v", err)
	}
	return reg
}

func readDOMMapText(t *testing.T, m *storage.Manager, id, blockID string) string {
	t.Helper()
	var dm indexer.DOMMap
	if err := storage.ReadJSONFile(filepath.Join(m.ProjectDir(id), "dom_map.json"), &dm); err != nil {
		t.Fatalf("чтение dom_map.json: %v", err)
	}
	for _, b := range dm.Blocks {
		if b.ID == blockID {
			return b.Text
		}
	}
	t.Fatalf("блок %s отсутствует в dom_map.json", blockID)
	return ""
}

func testProfile() SchoolProfile {
	return SchoolProfile{
		Name:     "Онлайн-школа «Точка Роста»",
		Courses:  []string{"Математика 5–9"},
		Teachers: []string{"Иванова А.А."},
		Contacts: []string{"+7 555 000-00-00"},
	}
}

// --- Конструктор и валидация настроек ---------------------------------------

func TestNewAnonymizerValidation(t *testing.T) {
	pool := newAnonPool(t, newLLMMock(t, "{}"), nil)
	mgr := storage.NewManagerAt(t.TempDir())

	t.Run("отказ на nil-зависимостях", func(t *testing.T) {
		if _, err := NewAnonymizer(nil, mgr, testProfile(), AnonymizerOptions{}); err == nil {
			t.Error("ожидалась ошибка на nil-пул")
		}
		if _, err := NewAnonymizer(pool, nil, testProfile(), AnonymizerOptions{}); err == nil {
			t.Error("ожидалась ошибка на nil-менеджере")
		}
	})
	t.Run("размер чанка вне диапазона", func(t *testing.T) {
		if _, err := NewAnonymizer(pool, mgr, testProfile(), AnonymizerOptions{ChunkSize: MaxChunkSize + 1}); err == nil {
			t.Errorf("ожидалась ошибка на chunk size=%d", MaxChunkSize+1)
		}
		if _, err := NewAnonymizer(pool, mgr, testProfile(), AnonymizerOptions{ChunkSize: -1}); err == nil {
			t.Error("ожидалась ошибка на отрицательном chunk size")
		}
	})
	t.Run("отрицательный лимит длины", func(t *testing.T) {
		if _, err := NewAnonymizer(pool, mgr, testProfile(), AnonymizerOptions{MaxTextLen: -5}); err == nil {
			t.Error("ожидалась ошибка на отрицательном лимите длины")
		}
	})
	t.Run("значения по умолчанию", func(t *testing.T) {
		a, err := NewAnonymizer(pool, mgr, testProfile(), AnonymizerOptions{})
		if err != nil {
			t.Fatalf("NewAnonymizer: %v", err)
		}
		if a.chunkSize != DefaultChunkSize {
			t.Errorf("chunk size = %d, хочу %d", a.chunkSize, DefaultChunkSize)
		}
		if a.maxTextLen != DefaultMaxTextLen {
			t.Errorf("max text len = %d, хочу %d", a.maxTextLen, DefaultMaxTextLen)
		}
		if DefaultChunkSize < 20 || DefaultChunkSize > MaxChunkSize {
			t.Errorf("DefaultChunkSize=%d вне спецификационного диапазона 20..%d", DefaultChunkSize, MaxChunkSize)
		}
	})
}

// --- Разбиение на чанки -------------------------------------------------------

func TestSplitChunks(t *testing.T) {
	items := make([]ChunkItem, 45)
	for i := range items {
		items[i] = ChunkItem{ID: fmt.Sprintf("sf-blk-%03d", i)}
	}
	t.Run("45 элементов, размер 30 → 30+15", func(t *testing.T) {
		chunks := splitChunks(items, 30)
		if len(chunks) != 2 || len(chunks[0]) != 30 || len(chunks[1]) != 15 {
			t.Errorf("раскладка = %d чанков (%d,%d), хочу 2 (30,15)", len(chunks), len(chunks[0]), len(chunks[1]))
		}
	})
	t.Run("размер 40 → 40+5", func(t *testing.T) {
		chunks := splitChunks(items, 40)
		if len(chunks) != 2 || len(chunks[0]) != 40 || len(chunks[1]) != 5 {
			t.Errorf("раскладка = %d чанков (%d,%d), хочу 2 (40,5)", len(chunks), len(chunks[0]), len(chunks[1]))
		}
	})
	t.Run("ровное деление", func(t *testing.T) {
		chunks := splitChunks(items[:4], 2)
		if len(chunks) != 2 || len(chunks[0]) != 2 || len(chunks[1]) != 2 {
			t.Errorf("раскладка = %d чанков, хочу 2 по 2", len(chunks))
		}
	})
	t.Run("пустой список — ни одного чанка", func(t *testing.T) {
		if chunks := splitChunks(nil, 30); len(chunks) != 0 {
			t.Errorf("для пустого списка получено %d чанков", len(chunks))
		}
	})
}

// --- Отбор элементов и text_with_markers --------------------------------------

func TestBuildItems(t *testing.T) {
	t.Run("порядок документа, только листовые текстовые блоки", func(t *testing.T) {
		items, err := buildItems([]byte(anonHTML), anonDOMMapPtr())
		if err != nil {
			t.Fatalf("buildItems: %v", err)
		}
		var ids []string
		for _, it := range items {
			ids = append(ids, it.ID)
		}
		want := []string{"sf-blk-002", "sf-blk-003", "sf-blk-004", "sf-blk-006"}
		if strings.Join(ids, ",") != strings.Join(want, ",") {
			t.Fatalf("состав = %v, хочу %v (секция-контейнер и изображение без текста исключены)", ids, want)
		}
		// sf-blk-003: inline-теги span/strong/br → маркеры 1/2/3.
		item3 := items[1]
		if item3.Type != string(indexer.TypeText) {
			t.Errorf("type sf-blk-003 = %q, хочу %q", item3.Type, indexer.TypeText)
		}
		wantText := "Звонок <1>+7 999 123-45-67</1> и <2>лицензия Л035-001</2><3/>почта info@donor-school.ru"
		if item3.Text != wantText {
			t.Errorf("text_with_markers = %q, хочу %q", item3.Text, wantText)
		}
		if len(item3.Markers) != 3 || item3.Markers[0].Tag != "span" || item3.Markers[1].Tag != "strong" || !item3.Markers[2].SelfClosing {
			t.Errorf("маркеры sf-blk-003 = %+v, хочу span/strong/br(self-closing)", item3.Markers)
		}
	})
	t.Run("блок dom_map отсутствует в DOM — ошибка", func(t *testing.T) {
		dm := anonDOMMapPtr()
		dm.Blocks = append(dm.Blocks, indexer.Block{ID: "sf-blk-999", Type: indexer.TypeText, Tag: "p"})
		if _, err := buildItems([]byte(anonHTML), dm); err == nil {
			t.Error("ожидалась ошибка расхождения dom_map.json и DOM")
		}
	})
	t.Run("пустой вход — ошибка", func(t *testing.T) {
		if _, err := buildItems([]byte("   "), anonDOMMapPtr()); err == nil {
			t.Error("ожидалась ошибка на пустом index.html")
		}
	})
}

func anonDOMMapPtr() *indexer.DOMMap {
	dm := anonDOMMap()
	return &dm
}

// TestRenderMarkedTextConsistency — нумерация renderMarkedText совпадает с
// patcher.TokenizeHTML (единый источник маркеров; защита от расхождения
// белого списка тегов, дублированного в обезличивателе).
func TestRenderMarkedTextConsistency(t *testing.T) {
	cases := []struct {
		name  string
		inner string
		want  string
	}{
		{
			name:  "вложенные теги и односторонний br",
			inner: `<span class="a">текст <strong>жирный</strong></span><br>хвост`,
			want:  `<1>текст <2>жирный</2></1><3/>хвост`,
		},
		{
			name:  " неразрешённый тег: содержимое остаётся, тег не маркируется",
			inner: `<div>обёртка <em>акцент</em></div>`,
			want:  `обёртка <1>акцент</1>`,
		},
		{
			name:  "нет разрешённых тегов",
			inner: `просто текст`,
			want:  `просто текст`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			markers, err := patcher.TokenizeHTML([]byte(tc.inner))
			if err != nil {
				t.Fatalf("TokenizeHTML: %v", err)
			}
			text, err := renderMarkedText([]byte(tc.inner), markers)
			if err != nil {
				t.Fatalf("renderMarkedText: %v", err)
			}
			if text != tc.want {
				t.Errorf("text = %q, хочу %q", text, tc.want)
			}
			for i, mk := range markers {
				if mk.N != i+1 {
					t.Errorf("маркер #%d имеет N=%d, ожидался порядок 1..N", i, mk.N)
				}
			}
		})
	}
}

// --- Валидация чанка ----------------------------------------------------------

func TestScanUsedMarkers(t *testing.T) {
	used, err := scanUsedMarkers(`<1>текст</1> и <2/>хвост`)
	if err != nil || len(used) != 2 || !used[1] || !used[2] {
		t.Errorf("scan = %v, err = %v, хочу {1,2}", used, err)
	}
	used, err = scanUsedMarkers(`a < b и 5 < 6`)
	if err != nil || len(used) != 0 {
		t.Errorf("литеральные '<' должны игнорироваться: %v, err = %v", used, err)
	}
	if _, err := scanUsedMarkers(`<1>текст</1><script>alert(1)</script>`); err == nil || !strings.Contains(err.Error(), "посторонний тег") {
		t.Errorf("ожидался запрет постороннего тега, получено: %v", err)
	}
	if _, err := scanUsedMarkers(`<2`); err == nil || !strings.Contains(err.Error(), "битый маркер") {
		t.Errorf("ожидалась ошибка битого маркера, получено: %v", err)
	}
}

func TestValidateChunk(t *testing.T) {
	markers, err := patcher.TokenizeHTML([]byte(`<span>а</span> и <strong>б</strong><br>в`))
	if err != nil {
		t.Fatalf("TokenizeHTML: %v", err)
	}
	item := ChunkItem{ID: "sf-blk-003", Type: "text", Markers: markers}
	validText := "<1>а</1> и <2>б</2><3/>в"

	t.Run("валидный ответ", func(t *testing.T) {
		resp := chunkResponse{Items: []chunkResponseItem{{ID: item.ID, Text: validText}}}
		if err := validateChunk([]ChunkItem{item}, resp, 100); err != nil {
			t.Errorf("валидный ответ отклонён: %v", err)
		}
	})
	t.Run("неверное число элементов", func(t *testing.T) {
		resp := chunkResponse{Items: []chunkResponseItem{}}
		if err := validateChunk([]ChunkItem{item}, resp, 100); err == nil {
			t.Error("ожидалась ошибка несовпадения числа элементов")
		}
	})
	t.Run("дубликат id", func(t *testing.T) {
		resp := chunkResponse{Items: []chunkResponseItem{
			{ID: item.ID, Text: validText}, {ID: item.ID, Text: validText},
		}}
		if err := validateChunk([]ChunkItem{item, {ID: "sf-blk-004"}}, resp, 100); err == nil {
			t.Error("ожидалась ошибка дубликата id")
		}
	})
	t.Run("отсутствующий id", func(t *testing.T) {
		resp := chunkResponse{Items: []chunkResponseItem{{ID: "sf-blk-999", Text: validText}}}
		if err := validateChunk([]ChunkItem{item}, resp, 100); err == nil {
			t.Error("ожидалась ошибка отсутствующего элемента")
		}
	})
	t.Run("пустой текст", func(t *testing.T) {
		resp := chunkResponse{Items: []chunkResponseItem{{ID: item.ID, Text: "   "}}}
		if err := validateChunk([]ChunkItem{item}, resp, 100); err == nil {
			t.Error("ожидалась ошибка пустого текста")
		}
	})
	t.Run("превышение лимита длины", func(t *testing.T) {
		resp := chunkResponse{Items: []chunkResponseItem{{ID: item.ID, Text: validText}}}
		err := validateChunk([]ChunkItem{item}, resp, 5)
		if err == nil || !strings.Contains(err.Error(), "лимит") {
			t.Errorf("ожидалась ошибка лимита длины, получено: %v", err)
		}
	})
	t.Run("пропуск маркера (несовпадение набора)", func(t *testing.T) {
		resp := chunkResponse{Items: []chunkResponseItem{{ID: item.ID, Text: "<1>а</1> и в"}}}
		err := validateChunk([]ChunkItem{item}, resp, 100)
		if err == nil || !strings.Contains(err.Error(), "набор маркеров не совпал") {
			t.Errorf("ожидалась ошибка набора маркеров, получено: %v", err)
		}
	})
	t.Run("лишний маркер", func(t *testing.T) {
		solo, err := patcher.TokenizeHTML([]byte(`<span>а</span>`))
		if err != nil {
			t.Fatalf("TokenizeHTML: %v", err)
		}
		resp := chunkResponse{Items: []chunkResponseItem{{ID: item.ID, Text: "<1>а</1><2>б</2>"}}}
		err = validateChunk([]ChunkItem{{ID: item.ID, Markers: solo}}, resp, 100)
		if err == nil || !strings.Contains(err.Error(), "набор маркеров не совпал") {
			t.Errorf("ожидалась ошибка лишнего маркера, получено: %v", err)
		}
	})
	t.Run("посторонний HTML-тег", func(t *testing.T) {
		resp := chunkResponse{Items: []chunkResponseItem{{ID: item.ID, Text: validText + " <b>жирный</b>"}}}
		if err := validateChunk([]ChunkItem{item}, resp, 100); err == nil {
			t.Error("ожидался запрет постороннего тега")
		}
	})
	t.Run("самозакрывающаяся форма парного маркера", func(t *testing.T) {
		resp := chunkResponse{Items: []chunkResponseItem{{ID: item.ID, Text: "<1/> и <2>б</2><3/>в"}}}
		if err := validateChunk([]ChunkItem{item}, resp, 100); err == nil {
			t.Error("ожидался отказ Reassemble на самозакрывающуюся форму парного маркера")
		}
	})
}

// --- Сквозной прогон обезличивания -------------------------------------------

func TestAnonymizerEndToEnd(t *testing.T) {
	worker := newLLMMock(t, anonValidResponse)
	pool := newAnonPool(t, worker, nil)
	mgr, id := newAnonProject(t, anonHTML, anonDOMMap(), anonFacts())
	a, err := NewAnonymizer(pool, mgr, testProfile(), AnonymizerOptions{})
	if err != nil {
		t.Fatalf("NewAnonymizer: %v", err)
	}

	report, err := a.Run(context.Background(), id)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.TotalBlocks != 4 || report.Chunks != 1 || report.AppliedChunks != 1 || report.AppliedBlocks != 4 {
		t.Errorf("сводка = %+v, хочу 4 элемента/1 чанк/применён", report)
	}
	if report.VerifiedFacts != 3 {
		t.Errorf("VerifiedFacts = %d, хочу 3", report.VerifiedFacts)
	}
	if !report.Details[0].Applied || report.Details[0].Error != "" || report.Details[0].ViaArchitect {
		t.Errorf("итог чанка = %+v, хочу applied без ошибок", report.Details[0])
	}
	if report.Details[0].WorkerAttempts != 1 {
		t.Errorf("WorkerAttempts = %d, хочу 1", report.Details[0].WorkerAttempts)
	}
	if worker.calls() != 1 {
		t.Errorf("запросов к worker = %d, хочу 1", worker.calls())
	}

	// Сохранение структуры: <strong> и <span class="hl"> восстановлены из
	// маркеров, <br> (односторонний маркер) на месте, донорские данные удалены.
	page := readWorkingHTML(t, mgr, id)
	for _, want := range []string{
		"<span class=\"hl\">+7 555 000-00-00</span>",
		"<strong>лицензия Л035-002</strong>",
		"<br/>",
		"Онлайн-школа «Точка Роста» — курсы математики",
		"Записаться",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("в рабочей копии нет %q; страница:\n%s", want, page)
		}
	}
	for _, forbidden := range []string{"999 123-45-67", "info@donor-school.ru", "Школа «Вектор»", "Л035-001"} {
		if strings.Contains(page, forbidden) {
			t.Errorf("донорские данные %q не удалены из рабочей копии", forbidden)
		}
	}

	// Реестр фактов: факты заменённых блоков подтверждены заменой (Шаг 11).
	facts := readFacts(t, mgr, id)
	for _, f := range facts.Facts {
		if !f.Verified {
			t.Errorf("факт %s (блок %s) не переведён в verified после замены", f.ID, f.BlockID)
		}
	}

	// Карта блоков: текст sf-blk-003 обновлён патчером.
	if txt := readDOMMapText(t, mgr, id, "sf-blk-003"); !strings.Contains(txt, "555 000-00-00") {
		t.Errorf("dom_map.json: текст sf-blk-003 = %q, хочу новый текст", txt)
	}

	// Ревизии: Init(1) + build_working(2) + apply_patch(3) + verify_facts(4).
	meta, err := mgr.ReadMeta(id)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	if meta.Rev != 4 {
		t.Errorf("ревизия = %d, хочу 4 (apply_patch + verify_facts)", meta.Rev)
	}
	wal, err := mgr.ReadWAL(id)
	if err != nil {
		t.Fatalf("ReadWAL: %v", err)
	}
	if len(wal) != 3 {
		t.Fatalf("записей журнала = %d, хочу 3 (build_working + apply_patch + verify_facts)", len(wal))
	}
	for _, e := range wal {
		if e.Op != storage.WALopMutate {
			t.Errorf("тип записи журнала = %q, хочу %q", e.Op, storage.WALopMutate)
		}
	}
	if wal[2].Rev != meta.Rev {
		t.Errorf("ревизия последней записи журнала = %d, хочу %d", wal[2].Rev, meta.Rev)
	}

	// Состав промпта: глоссарий школы, запрет выдумывания фактов, лимит
	// длины, правила маркеров; пользовательское сообщение — элементы чанка.
	var body struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(worker.lastRequest(), &body); err != nil {
		t.Fatalf("разбор тела запроса worker: %v", err)
	}
	if len(body.Messages) != 2 || body.Messages[0].Role != RoleSystem || body.Messages[1].Role != RoleUser {
		t.Fatalf("сообщения запроса = %+v, хочу system+user", body.Messages)
	}
	system := body.Messages[0].Content
	for _, want := range []string{
		"Глоссарий школы",
		"Онлайн-школа «Точка Роста»",
		"Математика 5–9",
		"Иванова А.А.",
		"ЗАПРЕЩЕНО выдумывать факты",
		"не более 240 символов",
		"Маркеры <1>...</1>",
	} {
		if !strings.Contains(system, want) {
			t.Errorf("в системном промпте нет %q", want)
		}
	}
	user := body.Messages[1].Content
	if !strings.Contains(user, "sf-blk-003") || !strings.Contains(user, "<1>+7 999 123-45-67</1>") {
		t.Errorf("в промпте пользователя нет элементов чанка с маркерами:\n%s", user)
	}
}

// TestAnonymizerEscalation — приёмка Шага 15: после 2 неудачных попыток
// worker (превышение лимита длины) чанк автоматически эскалируется в
// architect, который даёт валидный ответ; лимит длины соблюдается.
func TestAnonymizerEscalation(t *testing.T) {
	worker := newLLMMock(t, anonLongResponse, anonLongResponse)
	architect := newLLMMock(t, anonShortResponse)
	pool := newAnonPool(t, worker, architect)
	mgr, id := newAnonProject(t, anonHTML, anonDOMMap(), anonFacts())
	a, err := NewAnonymizer(pool, mgr, testProfile(), AnonymizerOptions{MaxTextLen: 40})
	if err != nil {
		t.Fatalf("NewAnonymizer: %v", err)
	}

	report, err := a.Run(context.Background(), id)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	details := report.Details[0]
	if !details.Applied || !details.ViaArchitect || details.Error != "" {
		t.Fatalf("итог чанка = %+v, хочу applied через architect", details)
	}
	if details.WorkerAttempts != MaxAttemptsPerSlot || details.ArchitectAttempts != 1 {
		t.Errorf("попытки: worker=%d architect=%d, хочу %d и 1",
			details.WorkerAttempts, details.ArchitectAttempts, MaxAttemptsPerSlot)
	}
	if worker.calls() != 2 || architect.calls() != 1 {
		t.Errorf("запросы: worker=%d architect=%d, хочу 2 и 1", worker.calls(), architect.calls())
	}

	// Лимит длины соблюдён: финальные тексты короче лимита, донорских данных нет.
	page := readWorkingHTML(t, mgr, id)
	if !strings.Contains(page, "Школа «Точка»") || !strings.Contains(page, "<strong>Л035</strong>") {
		t.Errorf("архитекторский ответ не применён; страница:\n%s", page)
	}
	if strings.Contains(page, "очень длинный заголовок") || strings.Contains(page, "999 123-45-67") {
		t.Errorf("в рабочей копии остались длинные/донорские тексты:\n%s", page)
	}
	if report.VerifiedFacts != 3 {
		t.Errorf("VerifiedFacts = %d, хочу 3", report.VerifiedFacts)
	}
}

// TestAnonymizerIsolatesBadChunk — изоляция сбойного чанка: три чанка,
// средний проваливает и worker (2 попытки), и architect (2 попытки). Блоки
// остальных чанков обезличены и подтверждены, блоки сбойного чанка не
// тронуты, факты сбойного чанка остаются unverified.
func TestAnonymizerIsolatesBadChunk(t *testing.T) {
	worker := newLLMMock(t,
		`{"items":[
 {"id":"sf-blk-002","text":"Звонок +7 555 000-00-00"},
 {"id":"sf-blk-003","text":"Новый текст два"}
]}`,
		`{"items":[{"id":"sf-blk-004","text":"ok"}]}`,
		`{"items":[{"id":"sf-blk-004","text":"ok"}]}`,
		`{"items":[
 {"id":"sf-blk-006","text":"Почта info@tochka-school.ru"},
 {"id":"sf-blk-007","text":"Новый текст шесть"}
]}`,
	)
	architect := newLLMMock(t, `{"items":[{"id":"sf-blk-004","text":"ok"}]}`)
	pool := newAnonPool(t, worker, architect)
	mgr, id := newAnonProject(t, anonMultiHTML, anonMultiDOMMap(), anonMultiFacts())
	a, err := NewAnonymizer(pool, mgr, testProfile(), AnonymizerOptions{ChunkSize: 2})
	if err != nil {
		t.Fatalf("NewAnonymizer: %v", err)
	}

	report, err := a.Run(context.Background(), id)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.Chunks != 3 || report.AppliedChunks != 2 || report.AppliedBlocks != 4 {
		t.Errorf("сводка = %+v, хочу 3 чанка/2 применено/4 блока", report)
	}
	bad := report.Details[1]
	if bad.Applied || bad.Error == "" || !strings.Contains(bad.Error, "изолирован") {
		t.Errorf("итог сбойного чанка = %+v, хочу изоляцию с причиной", bad)
	}
	if bad.WorkerAttempts != MaxAttemptsPerSlot || bad.ArchitectAttempts != MaxAttemptsPerSlot {
		t.Errorf("попытки сбойного чанка: worker=%d architect=%d, хочу по %d",
			bad.WorkerAttempts, bad.ArchitectAttempts, MaxAttemptsPerSlot)
	}
	if report.VerifiedFacts != 2 {
		t.Errorf("VerifiedFacts = %d, хочу 2 (факты сбойного чанка не подтверждены)", report.VerifiedFacts)
	}

	page := readWorkingHTML(t, mgr, id)
	for _, want := range []string{"+7 555 000-00-00", "Новый текст два", "Новый текст шесть", "info@tochka-school.ru"} {
		if !strings.Contains(page, want) {
			t.Errorf("применённые чанки не отражены в странице (нет %q):\n%s", want, page)
		}
	}
	if !strings.Contains(page, "Лицензия Л035-111") {
		t.Errorf("блоки сбойного чанка должны остаться нетронутыми:\n%s", page)
	}
	for _, forbidden := range []string{"+7 111 111-11-11", "mail@donor-school.ru"} {
		if strings.Contains(page, forbidden) {
			t.Errorf("донорские данные %q не удалены", forbidden)
		}
	}

	facts := readFacts(t, mgr, id)
	byID := map[string]storage.Fact{}
	for _, f := range facts.Facts {
		byID[f.ID] = f
	}
	if !byID["sf-fact-001"].Verified || byID["sf-fact-002"].Verified || !byID["sf-fact-003"].Verified {
		t.Errorf("статусы фактов: %+v, хочу verified/unverified/verified", byID)
	}

	// Ревизии: Init(1)+build_working(2)+chunk1 apply(3)+verify(4)+chunk3 apply(5)+verify(6).
	meta, err := mgr.ReadMeta(id)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	if meta.Rev != 6 {
		t.Errorf("ревизия = %d, хочу 6", meta.Rev)
	}
}

// TestAnonymizerMarkerMismatchIsolated — несоответствие набора маркеров
// (пропущен <2>) отклоняется обеими попытками worker; architect не настроен —
// чанк изолирован, страница не изменена, факты unverified.
func TestAnonymizerMarkerMismatchIsolated(t *testing.T) {
	worker := newLLMMock(t, anonBadMarkerResponse, anonBadMarkerResponse)
	pool := newAnonPool(t, worker, nil)
	mgr, id := newAnonProject(t, anonHTML, anonDOMMap(), anonFacts())
	a, err := NewAnonymizer(pool, mgr, testProfile(), AnonymizerOptions{})
	if err != nil {
		t.Fatalf("NewAnonymizer: %v", err)
	}

	report, err := a.Run(context.Background(), id)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	details := report.Details[0]
	if details.Applied || !strings.Contains(details.Error, "набор маркеров не совпал") {
		t.Fatalf("итог = %+v, хочу изоляцию с причиной набора маркеров", details)
	}
	if details.WorkerAttempts != MaxAttemptsPerSlot || details.ArchitectAttempts != 0 {
		t.Errorf("попытки: worker=%d architect=%d, хочу %d и 0 (architect не настроен)",
			details.WorkerAttempts, details.ArchitectAttempts, MaxAttemptsPerSlot)
	}
	if !strings.Contains(details.Error, "эскалация") {
		t.Errorf("в причине изоляции нет указания на невозможность эскалации: %q", details.Error)
	}
	page := readWorkingHTML(t, mgr, id)
	if !strings.Contains(page, "999 123-45-67") || strings.Contains(page, "555 000-00-00") {
		t.Errorf("страница не должна была измениться:\n%s", page)
	}
	for _, f := range readFacts(t, mgr, id).Facts {
		if f.Verified {
			t.Errorf("факт %s подтверждён без применения патча", f.ID)
		}
	}
	meta, err := mgr.ReadMeta(id)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	if meta.Rev != 2 {
		t.Errorf("ревизия = %d, хочу 2 (мутаций обезличивания нет)", meta.Rev)
	}
}

// TestAnonymizerStrictJSONRejected — невалидная JSON-схема ответа (постороннее
// поле) отклоняется строгим декодером: 2 попытки worker, затем изоляция.
func TestAnonymizerStrictJSONRejected(t *testing.T) {
	worker := newLLMMock(t, anonExtraFieldResponse, anonExtraFieldResponse)
	pool := newAnonPool(t, worker, nil)
	mgr, id := newAnonProject(t, anonHTML, anonDOMMap(), anonFacts())
	a, err := NewAnonymizer(pool, mgr, testProfile(), AnonymizerOptions{})
	if err != nil {
		t.Fatalf("NewAnonymizer: %v", err)
	}

	report, err := a.Run(context.Background(), id)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	details := report.Details[0]
	if details.Applied || !strings.Contains(details.Error, "JSON-контракту") {
		t.Fatalf("итог = %+v, хочу изоляцию с ошибкой строгого JSON-контракта", details)
	}
	if worker.calls() != 2 {
		t.Errorf("запросов к worker = %d, хочу 2", worker.calls())
	}
	if strings.Contains(readWorkingHTML(t, mgr, id), "555 000-00-00") {
		t.Error("страница не должна была измениться")
	}
}

// TestAnonymizerRequiresWorker — без настроенного слота worker прогон
// невозможен: ошибка ErrSlotNotConfigured до каких-либо мутаций.
func TestAnonymizerRequiresWorker(t *testing.T) {
	worker := newLLMMock(t, anonValidResponse)
	cfg := config.Default()
	slot := cfg.Providers[config.DefaultWorkerSlot]
	slot.BaseURL = "" // worker не настроен
	slot.ModelID = ""
	cfg.Providers[config.DefaultWorkerSlot] = slot
	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	mgr, id := newAnonProject(t, anonHTML, anonDOMMap(), anonFacts())
	a, err := NewAnonymizer(pool, mgr, testProfile(), AnonymizerOptions{})
	if err != nil {
		t.Fatalf("NewAnonymizer: %v", err)
	}
	if _, err := a.Run(context.Background(), id); !errors.Is(err, ErrSlotNotConfigured) {
		t.Errorf("ожидалась ErrSlotNotConfigured, получено: %v", err)
	}
	if worker.calls() != 0 {
		t.Errorf("запросов к mock-серверу = %d, хочу 0", worker.calls())
	}
}

// TestAnonymizerNoFactsNoVerifyMutation — при пустом реестре фактов мутация
// verify_facts не выполняется (ревизия не расходуется зря).
func TestAnonymizerNoFactsNoVerifyMutation(t *testing.T) {
	worker := newLLMMock(t, anonValidResponse)
	pool := newAnonPool(t, worker, nil)
	mgr, id := newAnonProject(t, anonHTML, anonDOMMap(), storage.FactRegistry{Facts: []storage.Fact{}})
	a, err := NewAnonymizer(pool, mgr, testProfile(), AnonymizerOptions{})
	if err != nil {
		t.Fatalf("NewAnonymizer: %v", err)
	}

	report, err := a.Run(context.Background(), id)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.VerifiedFacts != 0 || !report.Details[0].Applied {
		t.Errorf("сводка = %+v, хочу applied без верификации фактов", report)
	}
	meta, err := mgr.ReadMeta(id)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	if meta.Rev != 3 {
		t.Errorf("ревизия = %d, хочу 3 (Init + build_working + apply_patch, без verify_facts)", meta.Rev)
	}
	wal, err := mgr.ReadWAL(id)
	if err != nil {
		t.Fatalf("ReadWAL: %v", err)
	}
	if len(wal) != 2 {
		t.Errorf("записей журнала = %d, хочу 2 (build_working + apply_patch, без verify_facts)", len(wal))
	}
}

// TestAnonymizerNoTextBlocks — страница без текстовых блоков: прогон не
// создаёт чанков и мутаций.
func TestAnonymizerNoTextBlocks(t *testing.T) {
	worker := newLLMMock(t, "{}")
	pool := newAnonPool(t, worker, nil)
	src := `<!DOCTYPE html>
<html><head><title>Пустая</title></head>
<body><section class="sf-blk-001"><img class="sf-blk-002" src="a.png" alt="Картинка"></section></body></html>
`
	dm := indexer.DOMMap{Blocks: []indexer.Block{
		{ID: "sf-blk-001", Type: indexer.TypeSection, Tag: "section", Path: "html[1]/body[1]/section[1]"},
		{ID: "sf-blk-002", Type: indexer.TypeImage, Tag: "img", Path: "html[1]/body[1]/section[1]/img[1]"},
	}}
	mgr, id := newAnonProject(t, src, dm, storage.FactRegistry{Facts: []storage.Fact{}})
	a, err := NewAnonymizer(pool, mgr, testProfile(), AnonymizerOptions{})
	if err != nil {
		t.Fatalf("NewAnonymizer: %v", err)
	}

	report, err := a.Run(context.Background(), id)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.TotalBlocks != 0 || report.Chunks != 0 || report.AppliedChunks != 0 {
		t.Errorf("сводка = %+v, хочу нулевую", report)
	}
	if worker.calls() != 0 {
		t.Errorf("LLM не должна вызываться без текстовых блоков, запросов: %d", worker.calls())
	}
	meta, err := mgr.ReadMeta(id)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	if meta.Rev != 2 {
		t.Errorf("ревизия = %d, хочу 2 (мутаций обезличивания нет)", meta.Rev)
	}
}

// TestAnonymizerMissingIndex — отсутствие рабочей копии — фатальная
// инфраструктурная ошибка до обращений к LLM.
func TestAnonymizerMissingIndex(t *testing.T) {
	worker := newLLMMock(t, "{}")
	pool := newAnonPool(t, worker, nil)
	mgr := storage.NewManagerAt(t.TempDir())
	if _, err := mgr.Init("no-index", "Тест", "https://donor.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	a, err := NewAnonymizer(pool, mgr, testProfile(), AnonymizerOptions{})
	if err != nil {
		t.Fatalf("NewAnonymizer: %v", err)
	}
	if _, err := a.Run(context.Background(), "no-index"); err == nil {
		t.Error("ожидалась ошибка отсутствия dom_map.json/index.html")
	}
	if worker.calls() != 0 {
		t.Errorf("LLM не должна вызываться при отсутствии рабочей копии, запросов: %d", worker.calls())
	}
}
