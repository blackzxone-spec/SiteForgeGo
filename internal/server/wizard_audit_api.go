package server

// Wizard Audit API — HTTP-эндпоинты мастера профиля школы и панели аудита
// (Шаг 22a, steps/22_school_wizard_audit_ui.md): чтение/сохранение профиля
// школы (JSON и загрузка .md-профиля), запуск фоновой задачи «Обезличить и
// заполнить сайт» через jobs.Runner, сводка аудита (facts.json, ассеты
// donor_unverified, таблица внешних ссылок, живой индикатор готовности
// Deploy Gate) и мутации аудита под контролем base_rev: «Заменить на наше»
// и «Удалить блок» для фактов, одно-клик замена фото/логотипа (строгий
// magic-bytes контроль PNG/JPEG/WEBP/GIF, SVG отклоняется), замена/очистка
// внешней ссылки.
//
// Эндпоинты монтируются на тот же ServeMux, что и встроенный UI, и проходят
// через middleware APIServer: префикс /api/ обязателен для X-SF-Token
// (tokenGate) и проверки Host/Origin (validateOrigin) — дополнительных
// механизмов авторизации здесь нет (модель безопасности Шага 05).
//
// Мутации выполняются одной транзакцией storage.Manager.Mutate (атомарная
// запись facts.json/assets.json, снимок Undo, журнал wal.jsonl, рост
// ревизии) под контролем base_rev: несовпадение — 409 Conflict с текущей
// ревизией current_rev, состояние проекта не меняется. Индикатор Deploy Gate
// не хранится: считается «на лету» при каждом чтении сводки из актуальных
// facts.json/assets.json (счётчики блокеров: факты, ассеты, ссылки).
//
// Безопасность загрузки изображений (зеркало patcher/direct.go и Шага 21a):
// размер ограничен жёстко (maxImageUploadBytes), тип проверяется по сигнатуре
// (PNG/JPEG/GIF/WEBP; SVG и скрипты отклоняются — XSS в превью), итоговое
// имя файла генерирует сервер (wizard-<sha256>.<ext>), клиентское имя и путь
// в файловых операциях не используются (защита от path traversal); путь
// ассета из формы — только ключ поиска в реестре assets.json.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/gif"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"siteforge/internal/ai"
	"siteforge/internal/deploy"
	"siteforge/internal/jobs"
	"siteforge/internal/storage"
)

const (
	// wizardProfileFile — файл профиля школы в корне проекта (вне working/:
	// это данные мастера, а не контент сайта; снимки Undo его не трогают).
	wizardProfileFile = "school_profile.json"
	// jobKindAnonymize — тип фоновой задачи «Обезличить и заполнить сайт».
	jobKindAnonymize = "anonymize_fill"
	// wizardUploadsDirRel — каталог пользовательских загрузок в working/
	// (совпадает с patcher.uploadsDirRel: inspector и мастер пишут в один
	// каталог, различие имён — префикс wizard- против <blockID>-).
	wizardUploadsDirRel = "assets/img"
	// Лимиты полей профиля: защита от раздувания промпта обезличивателя.
	wizardProfileMaxFieldRunes = 2000
	wizardProfileMaxListItems  = 100
	wizardProfileMaxItemRunes  = 1000
	// wizardProfileMaxMDBytes — потолок тела .md-профиля (загрузка целиком).
	wizardProfileMaxMDBytes = 1 << 20
)

// Ошибки-сентинелы маппинга мутаций в HTTP-статусы.
var (
	// errWizardConflict — устаревший base_rev (конфликт ревизий → 409).
	errWizardConflict = errors.New("wizard: конфликт ревизий")
	// errWizardBadRequest — ошибка входных данных мутации (→ 400).
	errWizardBadRequest = errors.New("wizard: некорректный запрос")
	// errWizardFactNotFound — факт не найден в реестре (→ 404).
	errWizardFactNotFound = errors.New("wizard: факт не найден")
	// errWizardAssetNotFound — ассет не найден в реестре (→ 404).
	errWizardAssetNotFound = errors.New("wizard: ассет не найден")
)

// wizardProfile — профиль школы пользователя (глоссарий фактов для
// обезличивания). Надмножество ai.SchoolProfile: слоган, возраст, тарифы и
// юрлица нужны мастеру и таблице аудита, в промпт обезличивания уходит
// подмножество Name/Courses/Teachers/Contacts (контракт internal/ai).
type wizardProfile struct {
	Name     string   `json:"name"`
	Slogan   string   `json:"slogan,omitempty"`
	Courses  []string `json:"courses,omitempty"`
	Age      string   `json:"age,omitempty"`
	Pricing  []string `json:"pricing,omitempty"`
	Teachers []string `json:"teachers,omitempty"`
	Contacts []string `json:"contacts,omitempty"`
	Legal    string   `json:"legal,omitempty"`
}

// toSchoolProfile сжимает профиль до глоссария обезличивателя internal/ai.
func (p wizardProfile) toSchoolProfile() ai.SchoolProfile {
	return ai.SchoolProfile{Name: p.Name, Courses: p.Courses, Teachers: p.Teachers, Contacts: p.Contacts}
}

// sweepGlossary сжимает профиль до заменяющих значений бренд-свипа
// internal/deploy: первое значение contacts с «@» — email, первое
// «не-email» — телефон (детерминированный свип всех страниц working/).
func (p wizardProfile) sweepGlossary() deploy.SweepGlossary {
	g := deploy.SweepGlossary{Name: strings.TrimSpace(p.Name)}
	for _, c := range p.Contacts {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if strings.Contains(c, "@") {
			if g.Email == "" {
				g.Email = c
			}
			continue
		}
		if g.Phone == "" {
			g.Phone = c
		}
	}
	return g
}

// validate проверяет непустое название и лимиты полей/списков.
func (p wizardProfile) validate() error {
	if strings.TrimSpace(p.Name) == "" {
		return errors.New("wizard: профиль: название школы обязательно")
	}
	check := func(field, s string, limit int) error {
		if utf8.RuneCountInString(s) > limit {
			return fmt.Errorf("wizard: профиль: поле %q превышает лимит %d символов", field, limit)
		}
		return nil
	}
	if err := check("name", p.Name, wizardProfileMaxFieldRunes); err != nil {
		return err
	}
	for _, f := range []struct {
		name string
		val  string
	}{{"slogan", p.Slogan}, {"age", p.Age}, {"legal", p.Legal}} {
		if err := check(f.name, f.val, wizardProfileMaxFieldRunes); err != nil {
			return err
		}
	}
	for _, l := range []struct {
		name string
		val  []string
	}{{"courses", p.Courses}, {"pricing", p.Pricing}, {"teachers", p.Teachers}, {"contacts", p.Contacts}} {
		if len(l.val) > wizardProfileMaxListItems {
			return fmt.Errorf("wizard: профиль: список %q превышает лимит %d элементов", l.name, wizardProfileMaxListItems)
		}
		for _, item := range l.val {
			if err := check(l.name, item, wizardProfileMaxItemRunes); err != nil {
				return err
			}
		}
	}
	return nil
}

// WizardAPI — привязка HTTP-обработчиков мастера и панели аудита к хранилищу,
// раннеру задач и пулу LLM-слотов. pool может быть nil (LLM недоступен):
// тогда запуск обезличивания отвечает 503, остальные эндпоинты работают.
type WizardAPI struct {
	mgr    *storage.Manager
	runner *jobs.Runner
	pool   *ai.Pool

	mu      sync.Mutex
	handles map[string]*jobs.Handle // живые задачи для отмены по HTTP
}

// NewWizardAPI создаёт API мастера/панели аудита. runner обязателен (запуск
// задач); pool допускается nil (запуск обезличивания вернёт 503).
func NewWizardAPI(mgr *storage.Manager, runner *jobs.Runner, pool *ai.Pool) *WizardAPI {
	return &WizardAPI{mgr: mgr, runner: runner, pool: pool, handles: make(map[string]*jobs.Handle)}
}

// Register монтирует эндпоинты мастера и аудита на маршрутизатор. Вызывать до
// Start: маршруты /api/* автоматически получают проверку X-SF-Token и
// Host/Origin от APIServer.Handler.
func (a *WizardAPI) Register(mux *http.ServeMux) {
	base := "/api/projects/{project}"
	mux.HandleFunc("GET "+base+"/profile", a.handleProfileGet)
	mux.HandleFunc("PUT "+base+"/profile", a.handleProfilePut)
	mux.HandleFunc("POST "+base+"/profile/md", a.handleProfileMd)
	mux.HandleFunc("POST "+base+"/jobs/anonymize", a.handleJobAnonymize)
	mux.HandleFunc("POST /api/jobs/{id}/cancel", a.handleJobCancel)
	mux.HandleFunc("GET "+base+"/audit", a.handleAudit)
	mux.HandleFunc("POST "+base+"/facts/{id}/replace", a.handleFactReplace)
	mux.HandleFunc("POST "+base+"/facts/{id}/delete", a.handleFactDelete)
	mux.HandleFunc("POST "+base+"/assets/replace", a.handleAssetReplace)
}

// --- DTO-контракты -------------------------------------------------------------

type profileResponse struct {
	Project string         `json:"project"`
	Rev     int            `json:"rev"`
	Profile *wizardProfile `json:"profile"` // null — профиль ещё не заполнен
}

type profileSaveResponse struct {
	Rev     int           `json:"rev"`
	Profile wizardProfile `json:"profile"`
}

type jobSubmitResponse struct {
	JobID string `json:"job_id"`
}

type jobCancelResponse struct {
	JobID    string `json:"job_id"`
	Canceled bool   `json:"canceled"`
}

// linkView — строка таблицы внешних ссылок (факты facts.json kind=link:
// текст факта — URL донора).
type linkView struct {
	ID       string `json:"id"`
	BlockID  string `json:"block_id,omitempty"`
	URL      string `json:"url"`
	Verified bool   `json:"verified"`
}

type gateBlockers struct {
	Facts  int `json:"facts"`  // неподтверждённые факты (кроме ссылок)
	Assets int `json:"assets"` // ассеты donor_unverified
	Links  int `json:"links"`  // неподтверждённые внешние ссылки
}

// gateView — живой индикатор готовности Deploy Gate (Шаг 26): ready ==
// (все счётчики блокеров == 0). Не хранится на диске — считается при чтении.
type gateView struct {
	Ready    bool         `json:"ready"`
	Blockers gateBlockers `json:"blockers"`
}

type auditResponse struct {
	Project string          `json:"project"`
	Rev     int             `json:"rev"`
	Facts   []storage.Fact  `json:"facts"`
	Assets  []storage.Asset `json:"assets"` // только donor_unverified (фильтр панели)
	Links   []linkView      `json:"links"`
	Gate    gateView        `json:"gate"`
}

type factReplaceRequest struct {
	BaseRev int    `json:"base_rev"`
	Text    string `json:"text"`
}

type factDeleteRequest struct {
	BaseRev int `json:"base_rev"`
}

type factMutationResponse struct {
	Rev int `json:"rev"`
}

type assetReplaceResponse struct {
	Rev  int    `json:"rev"`
	Path string `json:"path"` // новый относительный путь в working/
}

// --- Профиль школы --------------------------------------------------------------

func (a *WizardAPI) handleProfileGet(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	meta, ok := wizardRequireProject(a.mgr, w, project)
	if !ok {
		return
	}
	resp := profileResponse{Project: project, Rev: meta.Rev}
	if p, err := readWizardProfileFile(a.mgr, project); err == nil {
		resp.Profile = &p
	} else if !errors.Is(err, os.ErrNotExist) {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, resp)
}

func (a *WizardAPI) handleProfilePut(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	var p wizardProfile
	if err := decodeJSONBody(w, r, &p); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, ok := wizardRequireProject(a.mgr, w, project); !ok {
		return
	}
	if err := p.validate(); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	rev, err := a.saveProfile(project, p)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, profileSaveResponse{Rev: rev, Profile: p})
}

// handleProfileMd разбирает загруженный .md-профиль и сохраняет результат
// (multipart/form-data: файл в поле file). Исходный .md на диск не пишется —
// сохраняется только распознанный JSON-профиль.
func (a *WizardAPI) handleProfileMd(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	if _, ok := wizardRequireProject(a.mgr, w, project); !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, wizardProfileMaxMDBytes)
	if err := r.ParseMultipartForm(wizardProfileMaxMDBytes); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("размер запроса превышает допустимый лимит (%s)", humanBytes(wizardProfileMaxMDBytes)))
		} else {
			writeJSONError(w, http.StatusBadRequest, "не удалось разобрать multipart-запрос: "+err.Error())
		}
		return
	}
	fh, _, err := r.FormFile("file")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "поле file обязательно (.md-профиль): "+err.Error())
		return
	}
	defer fh.Close()
	data, err := io.ReadAll(io.LimitReader(fh, wizardProfileMaxMDBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "не удалось прочитать файл: "+err.Error())
		return
	}
	if int64(len(data)) > wizardProfileMaxMDBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("размер .md-профиля превышает допустимый лимит (%s)", humanBytes(wizardProfileMaxMDBytes)))
		return
	}
	p, err := parseSchoolProfileMD(data)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	rev, err := a.saveProfile(project, p)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, profileSaveResponse{Rev: rev, Profile: p})
}

// saveProfile атомарно сохраняет профиль в корень проекта одной транзакцией
// (+WAL, ревизия растёт: профиль — состояние проекта, контроль base_rev
// мутаций аудита учитывает и сохранение профиля).
func (a *WizardAPI) saveProfile(project string, p wizardProfile) (int, error) {
	if err := a.mgr.Mutate(project, "wizard_profile", func(tx *storage.Tx) error {
		return tx.WriteJSON(wizardProfileFile, &p)
	}); err != nil {
		return 0, err
	}
	meta, err := a.mgr.ReadMeta(project)
	if err != nil {
		return 0, err
	}
	return meta.Rev, nil
}

func readWizardProfileFile(mgr *storage.Manager, project string) (wizardProfile, error) {
	var p wizardProfile
	path := filepath.Join(mgr.ProjectDir(project), wizardProfileFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return wizardProfile{}, fmt.Errorf("wizard: некорректный %s: %w", wizardProfileFile, err)
	}
	return p, nil
}

// parseSchoolProfileMD разбирает .md-профиль по простой схеме:
// «# Название» — название школы; строки «Ключ: значение» — слоган/возраст/
// юрлица; секции «## Курсы/Педагоги/Контакты/Тарифы» — списки элементов
// «- …»/«* …»; текст внутри секции юрлиц — юрлица. Распознавание ключевых
// слов регистронезависимо; нераспознанные секции игнорируются.
func parseSchoolProfileMD(data []byte) (wizardProfile, error) {
	var p wizardProfile
	section := "" // "" | courses | teachers | contacts | pricing | legal
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimRight(raw, "\r"))
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "## "):
			head := strings.TrimSpace(strings.TrimPrefix(line, "## "))
			name, inline := head, ""
			if idx := strings.Index(head, ":"); idx >= 0 {
				name, inline = strings.TrimSpace(head[:idx]), strings.TrimSpace(head[idx+1:])
			}
			lower := strings.ToLower(name)
			switch {
			case strings.Contains(lower, "курс"):
				section = "courses"
			case strings.Contains(lower, "педагог"), strings.Contains(lower, "преподавател"):
				section = "teachers"
			case strings.Contains(lower, "контакт"):
				section = "contacts"
			case strings.Contains(lower, "тариф"):
				section = "pricing"
			case strings.Contains(lower, "юрлиц"):
				section = "legal"
			case strings.Contains(lower, "слоган"):
				section = ""
				if inline != "" {
					p.Slogan = inline
				}
			case strings.Contains(lower, "возраст"):
				section = ""
				if inline != "" {
					p.Age = inline
				}
			default:
				section = ""
			}
			if inline != "" && (section == "legal") {
				p.Legal = inline
			}
		case strings.HasPrefix(line, "# "):
			if p.Name == "" {
				p.Name = strings.TrimSpace(strings.TrimPrefix(line, "# "))
			}
			section = ""
		case strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* "):
			item := strings.TrimSpace(line[2:])
			switch section {
			case "courses":
				p.Courses = append(p.Courses, item)
			case "teachers":
				p.Teachers = append(p.Teachers, item)
			case "contacts":
				p.Contacts = append(p.Contacts, item)
			case "pricing":
				p.Pricing = append(p.Pricing, item)
			case "legal":
				if p.Legal == "" {
					p.Legal = item
				} else {
					p.Legal += "; " + item
				}
			}
		default:
			// Строка «Ключ: значение» вне секций: название/слоган/возраст/юрлица.
			if idx := strings.Index(line, ":"); idx >= 0 {
				key := strings.ToLower(strings.TrimSpace(line[:idx]))
				val := strings.TrimSpace(line[idx+1:])
				switch {
				case key == "название":
					if p.Name == "" {
						p.Name = val
					}
				case strings.Contains(key, "слоган"):
					p.Slogan = val
				case strings.Contains(key, "возраст"):
					p.Age = val
				case strings.Contains(key, "юрлиц"):
					p.Legal = val
				}
			} else if section == "legal" {
				if p.Legal == "" {
					p.Legal = line
				} else {
					p.Legal += "; " + line
				}
			}
		}
	}
	if strings.TrimSpace(p.Name) == "" && p.Slogan == "" && len(p.Courses) == 0 &&
		len(p.Teachers) == 0 && len(p.Contacts) == 0 && len(p.Pricing) == 0 && p.Legal == "" && p.Age == "" {
		return wizardProfile{}, errors.New("wizard: не удалось распознать .md-профиль: ожидается название школы («# …» или «Название: …»)")
	}
	if err := p.validate(); err != nil {
		return wizardProfile{}, err
	}
	return p, nil
}

// --- Фоновая задача «Обезличить и заполнить сайт» ---------------------------------

// handleJobAnonymize запускает фоновую задачу обезличивания проекта через
// jobs.Runner: профиль школы читается шагом задачи (отсутствие профиля —
// ошибка задачи, не отказ запуска). Возврат — job_id (202 Accepted); статус
// и ошибки наблюдаются через GET /api/jobs/{id} и SSE /api/events. Параллельный
// запуск того же типа для любого проекта отклоняется (409): storage рассчитан
// на последовательные мутации одного проекта.
func (a *WizardAPI) handleJobAnonymize(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	if _, ok := wizardRequireProject(a.mgr, w, project); !ok {
		return
	}
	if a.pool == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "ИИ недоступен: не настроена модель. Откройте «SEO и URL» → «Настройки слотов ИИ», укажите адрес и API-ключ, сохраните.")
		return
	}
	mgr, pool := a.mgr, a.pool
	spec := jobs.JobSpec{
		Kind:  jobKindAnonymize,
		Label: "Обезличить и заполнить сайт",
		Steps: []jobs.Step{{Name: "anonymize", Run: func(ctx context.Context, sc *jobs.StepContext) error {
			profile, err := readWizardProfileFile(mgr, project)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return errors.New("wizard: профиль школы не найден: заполните профиль перед запуском обезличивания")
				}
				return err
			}
			sc.Log("профиль загружен: %s", profile.Name)
			anon, err := ai.NewAnonymizer(pool, mgr, profile.toSchoolProfile(), ai.AnonymizerOptions{})
			if err != nil {
				return err
			}
			report, err := anon.Run(ctx, project)
			if err != nil {
				return err
			}
			sc.Log("итог: блоков %d, чанков %d, заменено %d, фактов подтверждено %d",
				report.TotalBlocks, report.Chunks, report.AppliedBlocks, report.VerifiedFacts)
			// Детерминированный бренд-свип всех страниц working/ (закрытие разрыва
			// «обезличивание index-only ↔ Brand Scan всех страниц»): LLM-патч
			// покрывает только index.html, а Brand Scan и группа ссылок Gate
			// проверяют все страницы — остатки донора на подстраницах
			// нейтрализуются до Deploy Gate.
			sweep, err := deploy.SweepBrandResidue(mgr.ProjectDir(project), deploy.SweepOptions{
				Glossary: profile.sweepGlossary(),
			})
			if err != nil {
				return err
			}
			sc.Log("бренд-свип: страниц %d, изменено %d, замен %d",
				sweep.Pages, sweep.ChangedFiles, sweep.Replacements)
			return sc.Checkpoint(1, 1)
		}}},
	}
	// Проверка «уже выполняется» и Submit атомарны под общим мьютексом: два
	// конкурентных POST не запустят две задачи обезличивания. Заодно карта
	// handles подрезается от задач, вышедших из статуса running (безграничный
	// рост карты сессии исключён).
	// Контекст задачи — фоновый: задача не привязана к жизни HTTP-запроса;
	// отмена доступна через POST /api/jobs/{id}/cancel.
	a.mu.Lock()
	for id := range a.handles {
		if j, ok := a.runner.Get(id); !ok || j.Status != jobs.StatusRunning {
			delete(a.handles, id)
		}
	}
	conflictID := ""
	for _, j := range a.runner.Jobs() {
		if j.Kind == jobKindAnonymize && j.Status == jobs.StatusRunning {
			conflictID = j.ID
			break
		}
	}
	var handle *jobs.Handle
	var submitErr error
	if conflictID == "" {
		handle, submitErr = a.runner.Submit(context.Background(), spec)
		if submitErr == nil {
			a.handles[handle.ID()] = handle
		}
	}
	a.mu.Unlock()
	switch {
	case conflictID != "":
		writeJSONErrorExtra(w, http.StatusConflict, fmt.Sprintf("задача обезличивания уже выполняется: %s", conflictID), 0)
	case submitErr != nil:
		writeJSONError(w, http.StatusInternalServerError, submitErr.Error())
	default:
		writeJSONStatus(w, http.StatusAccepted, jobSubmitResponse{JobID: handle.ID()})
	}
}

// handleJobCancel отменяет запущенную через этот API задачу (контекст
// jobs.Handle.Cancel): шаг обязан прекратить работу, чекпойнт сохранён,
// статус — canceled (возобновление — контракт internal/jobs).
func (a *WizardAPI) handleJobCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	a.mu.Lock()
	h, ok := a.handles[id]
	a.mu.Unlock()
	if !ok {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("задача %q не найдена среди запущенных через мастер", id))
		return
	}
	// Уже завершённая задача не отменяется: Handle.Cancel после завершения —
	// no-op, но сообщать «canceled» о завершённой задаче было бы неправдой.
	if j, known := a.runner.Get(id); known && j.Status != jobs.StatusRunning {
		writeJSONError(w, http.StatusConflict, fmt.Sprintf("задача %s уже завершена (статус: %s), отмена невозможна", id, goStatusRU(j.Status)))
		return
	}
	h.Cancel()
	writeJSON(w, jobCancelResponse{JobID: id, Canceled: true})
}

// --- Сводка аудита и индикатор Deploy Gate ---------------------------------------

func (a *WizardAPI) handleAudit(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	meta, ok := wizardRequireProject(a.mgr, w, project)
	if !ok {
		return
	}
	facts, assets, err := a.readRegistries(project)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	donorAssets := make([]storage.Asset, 0, len(assets.Assets))
	links := make([]linkView, 0, len(facts.Facts))
	for _, as := range assets.Assets {
		if as.Origin == storage.OriginDonorUnverified {
			donorAssets = append(donorAssets, as)
		}
	}
	for _, f := range facts.Facts {
		if f.Kind == storage.FactKindLink {
			links = append(links, linkView{ID: f.ID, BlockID: f.BlockID, URL: f.Text, Verified: f.Verified})
		}
	}
	if facts.Facts == nil {
		facts.Facts = []storage.Fact{}
	}
	writeJSON(w, auditResponse{
		Project: project,
		Rev:     meta.Rev,
		Facts:   facts.Facts,
		Assets:  donorAssets,
		Links:   links,
		Gate:    computeGate(facts, donorAssets),
	})
}

// readRegistries читает facts.json и assets.json проекта; отсутствующие
// документы считаются пустыми реестрами (проект мог быть инициализирован до
// аудита Шага 11).
func (a *WizardAPI) readRegistries(project string) (storage.FactRegistry, storage.AssetRegistry, error) {
	dir := a.mgr.ProjectDir(project)
	var facts storage.FactRegistry
	var assets storage.AssetRegistry
	if err := storage.ReadJSONFile(filepath.Join(dir, storage.FileFactRegistry), &facts); err != nil && !errors.Is(err, os.ErrNotExist) {
		return facts, assets, fmt.Errorf("wizard: чтение %s: %w", storage.FileFactRegistry, err)
	}
	if err := storage.ReadJSONFile(filepath.Join(dir, storage.FileAssetRegistry), &assets); err != nil && !errors.Is(err, os.ErrNotExist) {
		return facts, assets, fmt.Errorf("wizard: чтение %s: %w", storage.FileAssetRegistry, err)
	}
	return facts, assets, nil
}

// computeGate живой индикатор готовности Deploy Gate: блокеры —
// неподтверждённые факты (кроме ссылок), ассеты donor_unverified и
// неподтверждённые внешние ссылки.
func computeGate(facts storage.FactRegistry, donorAssets []storage.Asset) gateView {
	var b gateBlockers
	for _, f := range facts.Facts {
		if f.Verified {
			continue
		}
		if f.Kind == storage.FactKindLink {
			b.Links++
		} else {
			b.Facts++
		}
	}
	b.Assets = len(donorAssets)
	return gateView{Ready: b.Facts == 0 && b.Assets == 0 && b.Links == 0, Blockers: b}
}

// --- Мутации фактов («Заменить на наше» / «Удалить блок») --------------------------

func (a *WizardAPI) handleFactReplace(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	factID := r.PathValue("id")
	var req factReplaceRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, ok := wizardRequireProject(a.mgr, w, project); !ok {
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		writeJSONError(w, http.StatusBadRequest, "wizard: замена факта: текст обязателен")
		return
	}
	if utf8.RuneCountInString(text) > wizardProfileMaxFieldRunes {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("wizard: замена факта: текст превышает лимит %d символов", wizardProfileMaxFieldRunes))
		return
	}
	// Замена факта-ссылки (kind=link) проверяется строго: абсолютный http/https
	// URL. Данные ссылки уходят в таблицу ссылок UI и будущую сборку, поэтому
	// javascript:/data: и прочие схемы отклоняются (XSS). Для фактов других
	// типов текст — свободный (не URL).
	if a.factKind(project, factID) == storage.FactKindLink {
		u, err := url.Parse(text)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			writeJSONError(w, http.StatusBadRequest, "wizard: замена факта-ссылки: требуется абсолютный URL http/https")
			return
		}
	}
	err := a.mutateBaseRev(project, req.BaseRev, "wizard_fact_replace", func(tx *storage.Tx) error {
		var reg storage.FactRegistry
		if err := tx.ReadJSON(storage.FileFactRegistry, &reg); err != nil {
			return err
		}
		for i := range reg.Facts {
			if reg.Facts[i].ID == factID {
				reg.Facts[i].Text = text
				reg.Facts[i].Verified = true // регламент Шага 11: факт подтверждён заменой
				return tx.WriteJSON(storage.FileFactRegistry, &reg)
			}
		}
		return fmt.Errorf("%w: %s", errWizardFactNotFound, factID)
	})
	a.writeWizardMutation(w, project, req.BaseRev, err, func() any { return factMutationResponse{} })
}

func (a *WizardAPI) handleFactDelete(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	factID := r.PathValue("id")
	var req factDeleteRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, ok := wizardRequireProject(a.mgr, w, project); !ok {
		return
	}
	err := a.mutateBaseRev(project, req.BaseRev, "wizard_fact_delete", func(tx *storage.Tx) error {
		var reg storage.FactRegistry
		if err := tx.ReadJSON(storage.FileFactRegistry, &reg); err != nil {
			return err
		}
		for i := range reg.Facts {
			if reg.Facts[i].ID == factID {
				reg.Facts = append(reg.Facts[:i], reg.Facts[i+1:]...)
				return tx.WriteJSON(storage.FileFactRegistry, &reg)
			}
		}
		return fmt.Errorf("%w: %s", errWizardFactNotFound, factID)
	})
	a.writeWizardMutation(w, project, req.BaseRev, err, func() any { return factMutationResponse{} })
}

// --- Мутация ассетов (одно-клик замена фото/логотипа) --------------------------------

// handleAssetReplace заменяет донорский ассет загруженным изображением
// пользователя (multipart/form-data: file — изображение, path — путь ассета
// из assets.json, base_rev). Загруженный файл сохраняется под серверным именем
// в working/assets/img/, запись реестра переходит в origin=user_uploaded
// (подтверждённый ассет: Deploy Gate больше не блокирует публикацию).
// Старый донорский файл на диске остаётся (реестр на него больше не ссылается).
func (a *WizardAPI) handleAssetReplace(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	if _, ok := wizardRequireProject(a.mgr, w, project); !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxImageRequestBytes)
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("размер запроса превышает допустимый лимит (%s)", humanBytes(maxImageRequestBytes)))
		} else {
			writeJSONError(w, http.StatusBadRequest, "не удалось разобрать multipart-запрос: "+err.Error())
		}
		return
	}
	baseRev, err := strconv.Atoi(strings.TrimSpace(r.FormValue("base_rev")))
	if err != nil || baseRev < 1 {
		writeJSONError(w, http.StatusBadRequest, "поле base_rev обязательно (целое >= 1)")
		return
	}
	assetPath := strings.TrimSpace(r.FormValue("path"))
	if assetPath == "" {
		writeJSONError(w, http.StatusBadRequest, "поле path обязательно (путь ассета из assets.json)")
		return
	}
	fh, _, err := r.FormFile("file")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "поле file обязательно (изображение): "+err.Error())
		return
	}
	defer fh.Close()

	// Staging в временный файл с серверным именем; размер ограничен жёстко
	// (зеркало handleImage инспектора): завышенный Size заголовка части не
	// даёт записать файл больше лимита.
	tmp, err := os.CreateTemp("", "siteforge-wizard-upload-*")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "не удалось создать временный файл загрузки: "+err.Error())
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	written, err := io.Copy(tmp, io.LimitReader(fh, maxImageUploadBytes+1))
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "не удалось прочитать загруженный файл: "+err.Error())
		return
	}
	if written > maxImageUploadBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("размер изображения (%s) превышает допустимый лимит (%s)", humanBytes(written), humanBytes(maxImageUploadBytes)))
		return
	}
	data, mimeName, err := readWizardImage(tmpName)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	sum := sha256.Sum256(data)
	ext := wizardUploadExts[mimeName]
	fileName := fmt.Sprintf("wizard-%s%s", hex.EncodeToString(sum[:])[:8], ext)
	relPath := filepath.Join(storage.DirWorking, wizardUploadsDirRel, fileName)

	err = a.mutateBaseRev(project, baseRev, "wizard_asset_replace", func(tx *storage.Tx) error {
		var reg storage.AssetRegistry
		if err := tx.ReadJSON(storage.FileAssetRegistry, &reg); err != nil {
			return err
		}
		found := false
		for i := range reg.Assets {
			if reg.Assets[i].Path == assetPath {
				found = true
				// Запись переходит в user_uploaded: одно-клик замена донорского
				// фото/логотипа подтверждает ассет для Deploy Gate.
				reg.Assets[i] = storage.Asset{
					Path: relPath, Origin: storage.OriginUserUploaded,
					MIMEType: mimeName, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]),
				}
				break
			}
		}
		if !found {
			return fmt.Errorf("%w: %s", errWizardAssetNotFound, assetPath)
		}
		if err := tx.WriteFile(relPath, data, 0o644); err != nil {
			return err
		}
		return tx.WriteJSON(storage.FileAssetRegistry, &reg)
	})
	a.writeWizardMutation(w, project, baseRev, err, func() any {
		return assetReplaceResponse{Path: relPath}
	})
}

// --- Контроль base_rev и маппинг ошибок -------------------------------------------------

// mutateBaseRev выполняет мутацию проекта одной транзакцией storage.Mutate
// под контролем base_rev: проверка до мутации и повторная проверка внутри
// транзакции (ревизия в project.json читается тем же Tx). Несовпадение —
// errWizardConflict (409 + current_rev на уровне HTTP). Важно: двойная проверка
// сужает окно гонки и детектирует конфликт, но НЕ заменяет глобальную
// сериализацию — полный контроль параллельных мутаций проекта относится к
// контракту пакета storage («последовательное выполнение операций»), общий
// для инспектора, мастера и фоновых задач.
func (a *WizardAPI) mutateBaseRev(project string, baseRev int, kind string, fn func(tx *storage.Tx) error) error {
	if baseRev < 1 {
		return fmt.Errorf("%w: base_rev %d обязан быть >= 1", errWizardBadRequest, baseRev)
	}
	meta, err := a.mgr.ReadMeta(project)
	if err != nil {
		return err
	}
	if meta.Rev != baseRev {
		return fmt.Errorf("%w: base_rev=%d, текущая ревизия=%d", errWizardConflict, baseRev, meta.Rev)
	}
	return a.mgr.Mutate(project, kind, func(tx *storage.Tx) error {
		var cur storage.ProjectMeta
		if err := tx.ReadJSON(storage.FileProjectMeta, &cur); err != nil {
			return err
		}
		if cur.Rev != baseRev {
			return fmt.Errorf("%w: base_rev=%d, текущая ревизия=%d", errWizardConflict, baseRev, cur.Rev)
		}
		return fn(tx)
	})
}

// writeWizardMutation отвечает на успешную мутацию (200: тело из build + новая
// ревизия baseRev+1 — Mutate на успехе увеличивает ревизию ровно на 1) либо
// маппит ошибку в статус: конфликт ревизий — 409 с current_rev, «не найдено» —
// 404, ошибка входа (base_rev<1) — 400, прочие (сбой хранилища/диска) — 500.
func (a *WizardAPI) writeWizardMutation(w http.ResponseWriter, project string, baseRev int, err error, build func() any) {
	if err != nil {
		switch {
		case errors.Is(err, errWizardConflict):
			current := 0
			if meta, mErr := a.mgr.ReadMeta(project); mErr == nil {
				current = meta.Rev
			}
			writeJSONErrorExtra(w, http.StatusConflict, err.Error(), current)
		case errors.Is(err, errWizardFactNotFound), errors.Is(err, errWizardAssetNotFound):
			writeJSONError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, errWizardBadRequest):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	body := build()
	newRev := baseRev + 1
	switch v := body.(type) {
	case factMutationResponse:
		v.Rev = newRev
		body = v
	case assetReplaceResponse:
		v.Rev = newRev
		body = v
	}
	writeJSON(w, body)
}

// factKind читает тип факта из реестра (read-only, вне транзакции); если факт
// не найден или реестр не читается — пустая строка (тогда мутация вернёт 404).
func (a *WizardAPI) factKind(project, factID string) string {
	facts, _, err := a.readRegistries(project)
	if err != nil {
		return ""
	}
	for _, f := range facts.Facts {
		if f.ID == factID {
			return f.Kind
		}
	}
	return ""
}

// --- Служебные функции ---------------------------------------------------------------

// wizardRequireProject проверяет идентификатор проекта и его наличие в
// хранилище (зеркало InspectorAPI.requireProject): 400 — некорректный
// идентификатор, 404 — проект не найден, 500 — чтение project.json.
func wizardRequireProject(mgr *storage.Manager, w http.ResponseWriter, project string) (*storage.ProjectMeta, bool) {
	if err := storage.ValidateProjectID(project); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	metaPath := filepath.Join(mgr.ProjectDir(project), storage.FileProjectMeta)
	if _, err := os.Stat(metaPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("проект %q не найден", project))
		} else {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("не удалось проверить проект %q: %v", project, err))
		}
		return nil, false
	}
	meta, err := mgr.ReadMeta(project)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	return meta, true
}

// writeJSONStatus пишет JSON-ответ с явным статус-кодом (202 Accepted для
// запуска фоновой задачи).
func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		http.Error(w, "server: не удалось сериализовать ответ", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(append(data, '\n'))
}

// wizardUploadExts — белые списки типов загружаемых изображений и расширений
// имён файлов (паритет patcher.uploadExts; бинарь patcher неэкспортирует
// сигнатуры, поэтому проверки зеркалируются локально).
var wizardUploadExts = map[string]string{
	"image/png":  ".png",
	"image/jpeg": ".jpg",
	"image/gif":  ".gif",
	"image/webp": ".webp",
}

// readWizardImage читает файл пользователя и проверяет, что это изображение
// PNG/JPEG/GIF/WEBP (по сигнатуре; GIF — дополнительно декодером
// стандартной библиотеки). SVG, скрипты и прочие типы отклоняются до каких-
// либо изменений хранилища (защита от XSS в превью, паритет Шага 21a).
func readWizardImage(srcPath string) ([]byte, string, error) {
	info, err := os.Stat(srcPath)
	if err != nil {
		return nil, "", fmt.Errorf("wizard: файл изображения недоступен: %w", err)
	}
	if info.IsDir() {
		return nil, "", fmt.Errorf("wizard: %q — каталог, ожидался файл изображения", srcPath)
	}
	if info.Size() > maxImageUploadBytes {
		return nil, "", fmt.Errorf("wizard: размер изображения %d байт превышает лимит %d", info.Size(), maxImageUploadBytes)
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return nil, "", fmt.Errorf("wizard: чтение изображения: %w", err)
	}
	switch {
	case hasPNGSig(data):
		return data, "image/png", nil
	case hasJPEGSig(data):
		return data, "image/jpeg", nil
	case hasGIFFlag(data):
		if _, err := gif.DecodeConfig(bytes.NewReader(data)); err == nil {
			return data, "image/gif", nil
		}
	case hasWebPSig(data):
		return data, "image/webp", nil
	}
	return nil, "", errors.New("wizard: файл не является изображением PNG/JPEG/GIF/WEBP (SVG и скрипты запрещены)")
}

func hasPNGSig(d []byte) bool  { return len(d) >= 8 && string(d[:8]) == "\x89PNG\r\n\x1a\n" }
func hasJPEGSig(d []byte) bool { return len(d) >= 3 && d[0] == 0xFF && d[1] == 0xD8 && d[2] == 0xFF }
func hasGIFFlag(d []byte) bool {
	return len(d) >= 6 && (string(d[:6]) == "GIF87a" || string(d[:6]) == "GIF89a")
}
func hasWebPSig(d []byte) bool {
	return len(d) >= 12 && string(d[:4]) == "RIFF" && string(d[8:12]) == "WEBP"
}
