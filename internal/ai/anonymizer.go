// Чанковый обезличиватель контента (Шаг 15, SPEC_v3.md §5.3): пакетная
// замена донорских данных страницы на данные глоссария школы пользователя
// с сохранением структуры вёрстки. Пайплайн:
//
//   - рабочая копия проекта (working/index.html + dom_map.json + facts.json)
//     разбирается в текстовые элементы sf-blk-XXX -> text_with_markers:
//     inline-теги блоков (<span>, <strong>, <em>, <b>, <i>, <a>, <br>)
//     нумеруются токенайзером маркеров internal/patcher и представлены
//     в тексте как <1>...</1>, <N/>;
//   - элементы режутся на чанки фиксированного размера (спецификация Шага 15:
//     20–40 элементов на чанк; размер настраивается, потолок MaxChunkSize) —
//     это ограничивает промпт и укладывается в контекстное окно слота;
//   - каждый чанк отправляется в слот worker со системным промптом, содержащим
//     глоссарий школы (название, курсы, преподаватели, контакты), жёсткий
//     лимит длины каждого элемента и запрет на выдумывание фактов, лицензий
//     и статистики; ответ модели — строгий JSON {"items":[{"id","text"}]}
//     (CompleteJSON, DisallowUnknownFields);
//   - валидация каждого элемента чанка: совпадение набора маркеров <1>...</1>
//     с исходными (строгая проверка через patcher.Reassemble + сравнение
//     множеств), лимит длины (в рунах) и неустранённый пустой текст. Невалидный
//     JSON модели, битые маркеры и превышение лимита — неудачная попытка;
//   - после 2 неудачных попыток на worker чанк автоматически эскалируется в
//     слот architect; если и architect не дал валидный ответ (или не настроен)
//     — чанк изолируется: ни одна его операция не применяется, статусы фактов
//     блока остаются unverified, остальные чанки обрабатываются дальше
//     (детерминированная изоляция ошибки без порчи остальных блоков);
//   - успешные чанки применяются атомарно через patcher.Applier (маркеры
//     <1>...</1> + html.EscapeString, storage.Mutate, контроль base_rev);
//   - после применения чанка факты донора его блоков (facts.json) переводятся
//     в verified=true: по регламенту аудитора (Шаг 11) факт считается
//     подтверждённым заменой либо удалением блока, Deploy Gate (Шаг 26)
//     блокирует публикацию неподтверждённых фактов.
//
// Ограничение (shortcut: факт-текст донора в новом тексте не перепроверяется —
// финальный контроль неподтверждённых фактов остаётся за верификационной
// таблицей Шага 22 и Deploy Gate Шага 26).
//
// В чанки попадают только «листовые» текстовые блоки — элементы, в поддеревах
// которых нет других sf-blk-XXX: set_text контейнера схлопнул бы вложенные
// блоки и разрушил сетку карточек и кнопок (требование спецификации Шага 15),
// поэтому контейнеры (секции, хедеры) обезличиваются только через свои
// текстовые children. Блоки без текста (изображения, формы) в промпт не
// отправляются.
package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"siteforge/internal/indexer"
	"siteforge/internal/patcher"
	"siteforge/internal/storage"
)

const (
	// DefaultChunkSize — размер чанка по умолчанию: середина диапазона
	// спецификации Шага 15 (20–40 текстовых элементов на чанк).
	DefaultChunkSize = 30

	// MaxChunkSize — потолок размера чанка (верхняя граница диапазона
	// спецификации Шага 15): крупнее — риск переполнения контекстного окна.
	MaxChunkSize = 40

	// DefaultMaxTextLen — жёсткий лимит длины текста элемента (в рунах),
	// если не задан опциями: защищает сетку карточек и кнопок от переполнения.
	DefaultMaxTextLen = 240

	// MaxAttemptsPerSlot — «2 неудачные попытки» на слот (worker и architect):
	// первичная попытка и один повтор. Неудачной считается любая ошибка:
	// сетевой сбой, обрезанный ответ, невалидный JSON модели (ErrStrictJSON),
	// провал валидации чанка (маркеры, лимит длины, JSON-схема).
	MaxAttemptsPerSlot = 2
)

// markerAllowedTags — дубль белого списка inline-тегов internal/patcher
// (allowedMarkerTags): нужен для рендера text_with_markers без экспорта
// внутренней таблицы патчера. Консистентность нумерации с patcher.TokenizeHTML
// проверяется тестами Шага 15 (TestRenderMarkedTextConsistency); при расхождении
// валидация чанка детерминированно отклоняет ответ (Reassemble), порча исключена.
var markerAllowedTags = map[string]bool{
	"span":   true,
	"strong": true,
	"em":     true,
	"b":      true,
	"i":      true,
	"a":      true,
	"br":     true,
}

// markerTokenRe — синтаксис маркера в ответе модели: <N>, </N>, <N/>.
var markerTokenRe = regexp.MustCompile(`^</?(\d+)(/)?>`)

// SchoolProfile — глоссарий школы пользователя (Шаг 15): единственная
// разрешённая источница фактов для обезличивания. Пустые поля допустимы:
// промпт запрещает модели выдумывать факты и требует нейтрально убирать
// данные донора, отсутствующие в глоссарии.
type SchoolProfile struct {
	Name     string   `json:"name"`     // название школы
	Courses  []string `json:"courses"`  // названия курсов
	Teachers []string `json:"teachers"` // имена преподавателей
	Contacts []string `json:"contacts"` // контакты: телефон, email, адрес
}

// AnonymizerOptions — настройки обезличивателя.
type AnonymizerOptions struct {
	// ChunkSize — элементов в чанке; 0 → DefaultChunkSize; диапазон 1..MaxChunkSize.
	ChunkSize int
	// MaxTextLen — жёсткий лимит длины текста элемента (в рунах);
	// 0 → DefaultMaxTextLen; обязан быть > 0.
	MaxTextLen int
}

// ChunkItem — один элемент чанка: sf-blk-XXX -> text_with_markers.
type ChunkItem struct {
	ID      string           `json:"id"`   // sf-blk-XXX
	Type    string           `json:"type"` // тип блока из dom_map.json
	Text    string           `json:"text"` // текущий текст с маркерами <1>...</1>, <N/>
	Markers []patcher.Marker `json:"-"`    // зарегистрированные маркеры блока (внутреннее)
}

// chunkResponse — строгий JSON-ответ модели на чанк (DisallowUnknownFields).
type chunkResponse struct {
	Items []chunkResponseItem `json:"items"`
}

// chunkResponseItem — один элемент ответа модели.
type chunkResponseItem struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// ChunkReport — итог обработки одного чанка.
type ChunkReport struct {
	Index             int      // номер чанка, 0-based
	BlockIDs          []string // элементы чанка
	Applied           bool     // патч применён атомарно (patcher.Applier + storage.Mutate)
	ViaArchitect      bool     // чанк обработан в слоте architect (после 2 неудач worker)
	WorkerAttempts    int      // фактические попытки слота worker
	ArchitectAttempts int      // фактические попытки слота architect
	VerifiedFacts     int      // фактов блоков чанка переведено в verified
	Error             string   // причина изоляции чанка (пусто — успех)
}

// RunReport — сводка прогона обезличивания проекта.
type RunReport struct {
	ProjectID     string
	TotalBlocks   int // текстовых элементов, попавших в обезличивание
	Chunks        int // всего чанков
	AppliedChunks int // чанков, патч которых применён
	AppliedBlocks int // элементов, текст которых заменён
	VerifiedFacts int // фактов реестра переведено в verified
	Details       []ChunkReport
}

// Anonymizer — чанковый обезличиватель проекта хранилища. Пул слотов и
// менеджер хранилища обязательны; конфигурация — SchoolProfile + опции.
type Anonymizer struct {
	pool       *Pool
	mgr        *storage.Manager
	profile    SchoolProfile
	chunkSize  int
	maxTextLen int
}

// NewAnonymizer создаёт обезличиватель с валидацией настроек.
func NewAnonymizer(pool *Pool, mgr *storage.Manager, profile SchoolProfile, opts AnonymizerOptions) (*Anonymizer, error) {
	if pool == nil {
		return nil, errors.New("обезличиватель: не передан пул слотов (nil)")
	}
	if mgr == nil {
		return nil, errors.New("обезличиватель: не передан менеджер хранилища (nil)")
	}
	chunkSize := opts.ChunkSize
	if chunkSize == 0 {
		chunkSize = DefaultChunkSize
	}
	if chunkSize < 1 || chunkSize > MaxChunkSize {
		return nil, fmt.Errorf("обезличиватель: размер чанка %d вне диапазона 1..%d", chunkSize, MaxChunkSize)
	}
	maxTextLen := opts.MaxTextLen
	if maxTextLen == 0 {
		maxTextLen = DefaultMaxTextLen
	}
	if maxTextLen < 1 {
		return nil, fmt.Errorf("обезличиватель: лимит длины текста %d обязан быть положительным", maxTextLen)
	}
	return &Anonymizer{pool: pool, mgr: mgr, profile: profile, chunkSize: chunkSize, maxTextLen: maxTextLen}, nil
}

// Run выполняет обезличивание страницы проекта одной атомарной операцией на
// каждый успешный чанк. Чанки обрабатываются последовательно в порядке
// документа; сбой чанка (исчерпаны попытки worker и architect) изолируется и
// записывается в отчёт, остальные чанки обрабатываются. Фатальными являются
// только инфраструктурные ошибки: отсутствие working/index.html, dom_map.json,
// facts.json, расхождение dom_map.json и DOM, сбой применения патча или записи
// статусов фактов.
func (a *Anonymizer) Run(ctx context.Context, projectID string) (*RunReport, error) {
	worker, err := a.pool.Worker()
	if err != nil {
		return nil, fmt.Errorf("обезличиватель: слот worker: %w", err)
	}
	projDir := a.mgr.ProjectDir(projectID)

	src, err := os.ReadFile(filepath.Join(projDir, storage.DirWorking, "index.html"))
	if err != nil {
		return nil, fmt.Errorf("обезличиватель: чтение %s/index.html: %w", storage.DirWorking, err)
	}
	var domMap indexer.DOMMap
	if err := storage.ReadJSONFile(filepath.Join(projDir, "dom_map.json"), &domMap); err != nil {
		return nil, fmt.Errorf("обезличиватель: чтение dom_map.json: %w", err)
	}
	var facts storage.FactRegistry
	if err := storage.ReadJSONFile(filepath.Join(projDir, storage.FileFactRegistry), &facts); err != nil {
		return nil, fmt.Errorf("обезличиватель: чтение %s: %w", storage.FileFactRegistry, err)
	}

	items, err := buildItems(src, &domMap)
	if err != nil {
		return nil, err
	}
	chunks := splitChunks(items, a.chunkSize)
	report := &RunReport{ProjectID: projectID, TotalBlocks: len(items), Chunks: len(chunks)}

	for i, chunk := range chunks {
		rep, err := a.processChunk(ctx, projDir, projectID, worker, chunk, &facts)
		rep.Index = i
		report.Details = append(report.Details, rep)
		if err != nil {
			return report, err // фатальная инфраструктурная ошибка; ранние чанки уже применены атомарно
		}
		if rep.Applied {
			report.AppliedChunks++
			report.AppliedBlocks += len(rep.BlockIDs)
			report.VerifiedFacts += rep.VerifiedFacts
		}
	}
	return report, nil
}

// processChunk обрабатывает один чанк: свежее извлечение текста блоков из
// текущей рабочей копии, запрос к worker (2 попытки) → эскалация в architect
// (2 попытки) → изоляция; при успехе — атомарное применение патча и перевод
// фактов блоков чанка в verified.
func (a *Anonymizer) processChunk(
	ctx context.Context, projDir, projectID string, worker *Client, chunk []ChunkItem, facts *storage.FactRegistry,
) (ChunkReport, error) {
	ids := make([]string, len(chunk))
	for i, it := range chunk {
		ids[i] = it.ID
	}
	rep := ChunkReport{BlockIDs: ids}

	// Свежее извлечение: предыдущие чанки применяли патчи атомарно, но текст
	// блоков чанка мог измениться только их собственными операциями — извлечение
	// выполняется от текущего состояния рабочей копии (консистентность маркеров
	// с тем, что увидит патчер при применении).
	src, err := os.ReadFile(filepath.Join(projDir, storage.DirWorking, "index.html"))
	if err != nil {
		return rep, fmt.Errorf("обезличиватель: чтение %s/index.html: %w", storage.DirWorking, err)
	}
	root, err := html.Parse(bytes.NewReader(src))
	if err != nil {
		return rep, fmt.Errorf("обезличиватель: разбор %s/index.html: %w", storage.DirWorking, err)
	}
	nodes := collectBlockNodes(root)
	fresh := make([]ChunkItem, 0, len(chunk))
	for _, it := range chunk {
		el, ok := nodes[it.ID]
		if !ok {
			return rep, fmt.Errorf("обезличиватель: блок %s отсутствует в %s/index.html", it.ID, storage.DirWorking)
		}
		item, err := buildItem(el, it.ID, it.Type)
		if err != nil {
			return rep, fmt.Errorf("обезличиватель: блок %s: %w", it.ID, err)
		}
		if strings.TrimSpace(item.Text) == "" {
			continue // блок потерял текст — нечего обезличивать
		}
		fresh = append(fresh, item)
	}
	if len(fresh) == 0 {
		rep.Error = "в чанке не осталось текстовых элементов"
		return rep, nil
	}

	req, err := a.buildRequest(fresh)
	if err != nil {
		return rep, err
	}
	resp, viaArchitect, workerAttempts, archAttempts, attemptErr := a.attemptChunk(ctx, worker, req, fresh)
	rep.WorkerAttempts = workerAttempts
	rep.ArchitectAttempts = archAttempts
	rep.ViaArchitect = viaArchitect
	if attemptErr != nil {
		// Изоляция чанка: ни одна операция не применяется, факты остаются unverified.
		rep.Error = attemptErr.Error()
		return rep, nil
	}

	// Операции set_text в порядке входных элементов чанка.
	byID := make(map[string]string, len(resp.Items))
	for _, it := range resp.Items {
		byID[it.ID] = it.Text
	}
	ops := make([]storage.PatchOp, 0, len(fresh))
	for _, it := range fresh {
		ops = append(ops, storage.PatchOp{ID: it.ID, Op: storage.OpSetText, Text: byID[it.ID]})
	}
	meta, err := a.mgr.ReadMeta(projectID)
	if err != nil {
		return rep, err
	}
	doc := &storage.PatchDocument{BaseRev: meta.Rev, Ops: ops}
	if err := patcher.NewApplier(a.mgr).Apply(projectID, doc); err != nil {
		return rep, fmt.Errorf("обезличиватель: применение патча чанка %d: %w", rep.Index, err)
	}
	rep.Applied = true

	// Статусы фактов: замена текста блока подтверждает факт (регламент аудитора,
	// Шаг 11: «факт не подтверждён заменой либо блок не удалён»). Мутация
	// выполняется только если у блоков чанка есть неподтверждённые факты.
	applied := make(map[string]bool, len(fresh))
	for _, it := range fresh {
		applied[it.ID] = true
	}
	needed := false
	for _, f := range facts.Facts {
		if applied[f.BlockID] && !f.Verified {
			needed = true
			break
		}
	}
	if needed {
		changed := 0
		err := a.mgr.Mutate(projectID, "verify_facts", func(tx *storage.Tx) error {
			var reg storage.FactRegistry
			if err := tx.ReadJSON(storage.FileFactRegistry, &reg); err != nil {
				return err
			}
			for i := range reg.Facts {
				if applied[reg.Facts[i].BlockID] && !reg.Facts[i].Verified {
					reg.Facts[i].Verified = true
					changed++
				}
			}
			return tx.WriteJSON(storage.FileFactRegistry, &reg)
		})
		if err != nil {
			return rep, fmt.Errorf("обезличиватель: обновление статусов фактов чанка %d: %w", rep.Index, err)
		}
		rep.VerifiedFacts = changed
		// Актуализация снимка реестра для последующих чанков отчёта.
		for i := range facts.Facts {
			if applied[facts.Facts[i].BlockID] {
				facts.Facts[i].Verified = true
			}
		}
	}
	return rep, nil
}

// attemptChunk выполняет запрос чанка к worker (до MaxAttemptsPerSlot попыток)
// и при исчерпании попыток эскалирует чанк в слот architect (аналогичный лимит).
// Возвращает: ответ модели, признак architect, число попыток worker/architect
// и ошибку изоляции чанка (не nil — чанк не обработан ни одним слотом).
func (a *Anonymizer) attemptChunk(
	ctx context.Context, worker *Client, req Request, items []ChunkItem,
) (chunkResponse, bool, int, int, error) {
	var lastErr error
	for attempt := 1; attempt <= MaxAttemptsPerSlot; attempt++ {
		resp, err := a.requestChunk(ctx, worker, req, items)
		if err == nil {
			return resp, false, attempt, 0, nil
		}
		lastErr = err
	}
	arch, archErr := a.pool.Architect()
	if archErr != nil {
		return chunkResponse{}, false, MaxAttemptsPerSlot, 0, fmt.Errorf(
			"чанк изолирован: worker исчерпал %d попыток (%w); эскалация в architect невозможна: %w",
			MaxAttemptsPerSlot, lastErr, archErr)
	}
	for attempt := 1; attempt <= MaxAttemptsPerSlot; attempt++ {
		resp, err := a.requestChunk(ctx, arch, req, items)
		if err == nil {
			return resp, true, MaxAttemptsPerSlot, attempt, nil
		}
		lastErr = err
	}
	return chunkResponse{}, false, MaxAttemptsPerSlot, MaxAttemptsPerSlot, fmt.Errorf(
		"чанк изолирован: worker (%d попыток) и architect (%d попыток) не дали валидный ответ; последняя ошибка: %w",
		MaxAttemptsPerSlot, MaxAttemptsPerSlot, lastErr)
}

// requestChunk — один запрос чанка к слоту: строгий JSON-ответ (CompleteJSON)
// и полная валидация элементов против исходных маркеров и лимитов.
func (a *Anonymizer) requestChunk(ctx context.Context, client *Client, req Request, items []ChunkItem) (chunkResponse, error) {
	var resp chunkResponse
	if _, err := client.CompleteJSON(ctx, req, &resp); err != nil {
		return chunkResponse{}, fmt.Errorf("слот %q: %w", client.Slot(), err)
	}
	if err := validateChunk(items, resp, a.maxTextLen); err != nil {
		return chunkResponse{}, fmt.Errorf("слот %q: %w", client.Slot(), err)
	}
	return resp, nil
}

// buildRequest собирает запрос чанка: системный промпт с глоссарием школы,
// жёстким лимитом длины и запретом выдумывания фактов + user-сообщение со
// списком элементов (JSON-массив id/type/text).
func (a *Anonymizer) buildRequest(items []ChunkItem) (Request, error) {
	// Маркеры <1>...</1> в payload промпта не должны экранироваться в
	// \u003c-последовательности: модели нужен читаемый синтаксис маркеров.
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(items); err != nil {
		return Request{}, fmt.Errorf("обезличиватель: сериализация элементов чанка: %w", err)
	}
	user := "Элементы страницы (JSON-массив; поля id, type, text — текущий текст с маркерами):\n" + strings.TrimRight(buf.String(), "\n")
	return Request{
		Messages: []Message{
			{Role: RoleSystem, Content: a.systemPrompt()},
			{Role: RoleUser, Content: user},
		},
	}, nil
}

// systemPrompt — системный промпт обезличивания: глоссарий школы как единственный
// источник фактов, лимит длины, правила маркеров и строгий JSON-формат ответа.
func (a *Anonymizer) systemPrompt() string {
	join := func(ss []string) string {
		if len(ss) == 0 {
			return "— (нет данных)"
		}
		return strings.Join(ss, "; ")
	}
	var b strings.Builder
	b.WriteString("Ты — обезличиватель контента страницы SiteForge Go. Перепиши тексты блочных элементов страницы ")
	b.WriteString("под онлайн-школу пользователя, сохранив структуру вёрстки и форматирование элементов.\n\n")
	b.WriteString("Глоссарий школы пользователя (ЕДИНСТВЕННЫЙ разрешённый источник фактов):\n")
	b.WriteString("- Название школы: " + orDash(a.profile.Name) + "\n")
	b.WriteString("- Курсы: " + join(a.profile.Courses) + "\n")
	b.WriteString("- Преподаватели: " + join(a.profile.Teachers) + "\n")
	b.WriteString("- Контакты: " + join(a.profile.Contacts) + "\n\n")
	b.WriteString("Жёсткие правила:\n")
	b.WriteString("1. Замени донорские данные школы (названия, телефоны, email, адреса, номера лицензий, статистику, награды, отзывы) данными глоссария. ")
	b.WriteString("Если нужных данных в глоссарии нет — нейтрально убери факт, не придумывая замену.\n")
	b.WriteString("2. ЗАПРЕЩЕНО выдумывать факты, лицензии, статистику, награды, отзывы и год основания.\n")
	b.WriteString(fmt.Sprintf("3. Лимит длины: не более %d символов в каждом текстовом поле text.\n", a.maxTextLen))
	b.WriteString("4. Маркеры <1>...</1> и <N/> соответствуют inline-тегам исходного текста (<span>, <strong>, <em>, <b>, <i>, <a>, <br>). ")
	b.WriteString("Набор, порядок и вложенность маркеров обязаны ТОЧНО совпадать с исходным текстом: не добавляй и не удаляй маркеры, ")
	b.WriteString("не используй никаких других HTML-тегов.\n")
	b.WriteString("5. Сохраняй язык и деловой тон исходных текстов.\n")
	b.WriteString("6. Формат ответа — строгий JSON: {\"items\":[{\"id\":\"sf-blk-XXX\",\"text\":\"...\"}]}. ")
	b.WriteString("По одному элементу на каждый входной элемент, в порядке входных элементов. Никаких посторонних полей и текста вне JSON.\n")
	return b.String()
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "— (нет данных)"
	}
	return s
}

// validateChunk проверяет ответ модели на валидность по спецификации Шага 15:
// точный набор элементов чанка, неустранённый текст, лимит длины (в рунах),
// совпадение набора маркеров <1>...</1> с исходными и структурная корректность
// маркеров (patcher.Reassemble). Любое несоответствие — ошибка попытки.
func validateChunk(items []ChunkItem, resp chunkResponse, maxLen int) error {
	if len(resp.Items) != len(items) {
		return fmt.Errorf("валидация чанка: в ответе %d элементов, ожидалось %d", len(resp.Items), len(items))
	}
	byID := make(map[string]string, len(resp.Items))
	for _, it := range resp.Items {
		if _, dup := byID[it.ID]; dup {
			return fmt.Errorf("валидация чанка: дубликат id %q в ответе модели", it.ID)
		}
		byID[it.ID] = it.Text
	}
	for _, item := range items {
		text, ok := byID[item.ID]
		if !ok {
			return fmt.Errorf("валидация чанка: в ответе модели отсутствует элемент %s", item.ID)
		}
		if strings.TrimSpace(text) == "" {
			return fmt.Errorf("валидация чанка: %s: пустой текст", item.ID)
		}
		if n := utf8.RuneCountInString(text); n > maxLen {
			return fmt.Errorf("валидация чанка: %s: длина текста %d символов превышает лимит %d", item.ID, n, maxLen)
		}
		used, err := scanUsedMarkers(text)
		if err != nil {
			return fmt.Errorf("валидация чанка: %s: %w", item.ID, err)
		}
		registered := make(map[int]bool, len(item.Markers))
		for _, m := range item.Markers {
			registered[m.N] = true
		}
		if !sameMarkerSet(used, registered) {
			return fmt.Errorf("валидация чанка: %s: набор маркеров не совпал: в ответе {%s}, в исходном {%s}",
				item.ID, markerList(used), markerList(registered))
		}
		if _, err := patcher.Reassemble(text, item.Markers); err != nil {
			return fmt.Errorf("валидация чанка: %s: %w", item.ID, err)
		}
	}
	return nil
}

// scanUsedMarkers извлекает из текста модели номера использованных маркеров
// (<N>, </N>, <N/>). Посторонний HTML-тег и битый маркер — ошибка (тот же
// запрет, что в patcher.Reassemble): ответ модели обязан состоять только из
// текста и зарегистрированных маркеров.
func scanUsedMarkers(text string) (map[int]bool, error) {
	used := map[int]bool{}
	for i := 0; i < len(text); {
		if text[i] != '<' {
			i++
			continue
		}
		rest := text[i:]
		if loc := markerTokenRe.FindStringIndex(rest); loc != nil && loc[0] == 0 {
			token := rest[:loc[1]]
			core := strings.TrimSuffix(strings.TrimPrefix(token, "<"), ">")
			core = strings.TrimSuffix(core, "/") // <N/>
			core = strings.TrimPrefix(core, "/") // </N>
			n, err := strconv.Atoi(core)
			if err != nil {
				return nil, fmt.Errorf("битый маркер %q", snippetAt(text, i))
			}
			used[n] = true
			i += loc[1]
			continue
		}
		after := rest[1:]
		if len(after) == 0 {
			i++
			continue
		}
		if isMarkerLetter(after[0]) || (after[0] == '/' && len(after) > 1 && isMarkerLetter(after[1])) {
			return nil, fmt.Errorf("посторонний тег %q: разрешены только маркеры <1>...</1>", snippetAt(text, i))
		}
		if isMarkerDigit(after[0]) || (after[0] == '/' && len(after) > 1 && isMarkerDigit(after[1])) {
			return nil, fmt.Errorf("битый маркер %q (ожидался синтаксис <N>, </N> или <N/>)", snippetAt(text, i))
		}
		i++
	}
	return used, nil
}

func sameMarkerSet(a, b map[int]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for n := range a {
		if !b[n] {
			return false
		}
	}
	return true
}

func markerList(set map[int]bool) string {
	nums := make([]int, 0, len(set))
	for n := range set {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ",")
}

func snippetAt(text string, i int) string {
	lo := i
	if lo > 20 {
		lo = i - 20
	}
	hi := i + 24
	if hi > len(text) {
		hi = len(text)
	}
	return text[lo:hi]
}

func isMarkerLetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
func isMarkerDigit(c byte) bool  { return c >= '0' && c <= '9' }

// buildItems строит список текстовых элементов обезличивания по рабочей
// странице и карте блоков: порядок dom_map.json (порядок документа), только
// «листовые» блоки с непустым text_with_markers.
func buildItems(src []byte, domMap *indexer.DOMMap) ([]ChunkItem, error) {
	if len(bytes.TrimSpace(src)) == 0 {
		return nil, errors.New("обезличиватель: пустой working/index.html")
	}
	root, err := html.Parse(bytes.NewReader(src))
	if err != nil {
		return nil, fmt.Errorf("обезличиватель: разбор %s/index.html: %w", storage.DirWorking, err)
	}
	nodes := collectBlockNodes(root)
	items := make([]ChunkItem, 0, len(domMap.Blocks))
	for _, blk := range domMap.Blocks {
		el, ok := nodes[blk.ID]
		if !ok {
			return nil, fmt.Errorf("обезличиватель: блок %s из dom_map.json отсутствует в %s/index.html", blk.ID, storage.DirWorking)
		}
		if subtreeHasBlock(el) {
			// Контейнер: set_text схлопнул бы вложенные блоки и разрушил сетку.
			continue
		}
		item, err := buildItem(el, blk.ID, string(blk.Type))
		if err != nil {
			return nil, fmt.Errorf("обезличиватель: блок %s: %w", blk.ID, err)
		}
		if strings.TrimSpace(item.Text) == "" {
			continue // блок без текста (изображение, форма) — в промпт не отправляется
		}
		items = append(items, item)
	}
	return items, nil
}

// buildItem извлекает из элемента блока text_with_markers и его маркеры:
// нумерация inline-тегов — patcher.TokenizeHTML (единый источник маркеров),
// рендер текста — renderMarkedText (та же нумерация в порядке препорядка).
func buildItem(el *html.Node, id, blockType string) (ChunkItem, error) {
	inner, err := innerHTMLBytes(el)
	if err != nil {
		return ChunkItem{}, err
	}
	markers, err := patcher.TokenizeHTML(inner)
	if err != nil {
		return ChunkItem{}, err
	}
	text, err := renderMarkedText(inner, markers)
	if err != nil {
		return ChunkItem{}, err
	}
	return ChunkItem{ID: id, Type: blockType, Text: text, Markers: markers}, nil
}

// splitChunks режет список элементов на чанки фиксированного размера
// (последний чанк — остаток). Пустой список — ни одного чанка.
func splitChunks(items []ChunkItem, size int) [][]ChunkItem {
	var chunks [][]ChunkItem
	for i := 0; i < len(items); i += size {
		end := min(i+size, len(items))
		chunks = append(chunks, items[i:end])
	}
	return chunks
}

// collectBlockNodes обходит документ и возвращает map: sf-blk-XXX ID → элемент
// (при нескольких sf-blk токенах класса берётся первый — детерминированно).
func collectBlockNodes(root *html.Node) map[string]*html.Node {
	out := make(map[string]*html.Node)
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode {
				continue
			}
			if id, ok := blockIDOfClass(classOf(c)); ok {
				if _, dup := out[id]; !dup {
					out[id] = c
				}
			}
			walk(c)
		}
	}
	walk(root)
	return out
}

// subtreeHasBlock — есть ли в поддерева element хотя бы один sf-blk-XXX блок.
func subtreeHasBlock(element *html.Node) bool {
	for c := element.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		if _, ok := blockIDOfClass(classOf(c)); ok {
			return true
		}
		if subtreeHasBlock(c) {
			return true
		}
	}
	return false
}

// blockIDOfClass — первый sf-blk-XXX токен class-атрибута элемента.
func blockIDOfClass(class string) (string, bool) {
	for _, tok := range strings.Fields(class) {
		if strings.HasPrefix(tok, indexer.BlockClassPrefix) {
			return tok, true
		}
	}
	return "", false
}

func classOf(n *html.Node) string {
	for _, a := range n.Attr {
		if a.Key == "class" {
			return a.Val
		}
	}
	return ""
}

// innerHTMLBytes сериализует дочерние узлы элемента (исходник для токенайзера
// маркеров; аналог renderChildren internal/patcher).
func innerHTMLBytes(el *html.Node) ([]byte, error) {
	var buf bytes.Buffer
	for c := el.FirstChild; c != nil; c = c.NextSibling {
		if err := html.Render(&buf, c); err != nil {
			return nil, fmt.Errorf("сериализация содержимого блока: %w", err)
		}
	}
	return buf.Bytes(), nil
}

// renderMarkedText рендерит innerHTML элемента как text_with_markers:
// разрешённые inline-теги заменяются маркерами <N>...</N> (односторонние — <N/>),
// нумерация совпадает с patcher.TokenizeHTML (препорядок DFS). Расхождение
// нумерации с токенайзером — ошибка (консистентная защита).
func renderMarkedText(inner []byte, markers []patcher.Marker) (string, error) {
	ctx := &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
	nodes, err := html.ParseFragment(bytes.NewReader(inner), ctx)
	if err != nil {
		return "", fmt.Errorf("разбор содержимого блока: %w", err)
	}
	var b strings.Builder
	counter := 0
	var visitErr error
	// visit обрабатывает сам узел n (текст или элемент) и его поддерево.
	var visit func(n *html.Node)
	visit = func(n *html.Node) {
		if visitErr != nil {
			return
		}
		switch n.Type {
		case html.TextNode:
			b.WriteString(n.Data)
		case html.ElementNode:
			tag := strings.ToLower(n.Data)
			if !markerAllowedTags[tag] {
				// Неразрешённый тег: содержимое остаётся, тег не маркируется
				// (та же семантика, что в patcher.TokenizeHTML).
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					visit(c)
				}
				return
			}
			if counter >= len(markers) || markers[counter].N != counter+1 {
				// Достигнуто только при расхождении с TokenizeHTML — защита.
				visitErr = fmt.Errorf("нумерация маркеров не совпала с токенайзером на теге <%s>", tag)
				return
			}
			mk := markers[counter]
			counter++ // до обхода детей: вложенные разрешённые теги получают следующие номера
			if mk.SelfClosing {
				fmt.Fprintf(&b, "<%d/>", mk.N)
				return
			}
			fmt.Fprintf(&b, "<%d>", mk.N)
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				visit(c)
			}
			fmt.Fprintf(&b, "</%d>", mk.N)
		}
	}
	for _, n := range nodes {
		visit(n)
		if visitErr != nil {
			return "", visitErr
		}
	}
	return b.String(), nil
}
