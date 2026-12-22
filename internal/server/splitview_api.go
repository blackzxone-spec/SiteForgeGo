package server

// SplitView API — эндпоинты сравнения «ДО / ПОСЛЕ» и визуальной регрессии
// (Шаг 23a, steps/23_splitview_visual_regression.md): конфигурация Split-View
// (контрольные ширины 1440/768/390, пути донора и рабочей копии) и запуск
// попиксельного сравнения контрольных скриншотов через internal/analyzer.
//
// Эндпоинты монтируются на тот же ServeMux, что и встроенный UI, и проходят
// через middleware APIServer: префикс /api/ обязателен для X-SF-Token
// (tokenGate) и проверки Host/Origin (validateOrigin) — дополнительных
// механизмов авторизации здесь нет (модель безопасности Шага 05).
//
// Съёмка скриншотов — через инжектируемый интерфейс Screenshotter (тесты —
// подставная реализация, Zero-Mock); дефолт — go-rod + launcher.FindBrowser
// (headless, вьюпорт по ширине, file:// URL каталогов donor/ и working/
// проекта). Браузер не найден — 503 Service Unavailable.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/go-rod/rod"
	rodlauncher "github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"

	"siteforge/internal/analyzer"
	"siteforge/internal/launcher"
	"siteforge/internal/storage"
)

const (
	// splitViewShotHeight — высота вьюпорта контрольной съёмки (px):
	// детерминированный размер кадра для визуальной сверки.
	splitViewShotHeight = 900
	// splitViewShotTimeout — предел одного цикла съёмки (браузер + загрузка).
	splitViewShotTimeout = 60 * time.Second
	// defaultSplitViewMaxDiffPercent — порог прохождения сравнения по умолчанию.
	defaultSplitViewMaxDiffPercent = 15.0
)

// splitViewWidths — контрольные ширины Split-View (единственно допустимые
// значения поля widths запроса visual-diff).
var splitViewWidths = []int{1440, 768, 390}

// errSplitViewNoBrowser — браузер для съёмки не найден (маппинг в 503).
var errSplitViewNoBrowser = errors.New("splitview: браузер не найден")

// Screenshotter — съёмка PNG-скриншота страницы по заданной ширине
// вьюпорта (интерфейс для подстановки в тестах; дефолт — rodScreenshotter).
type Screenshotter interface {
	Screenshot(ctx context.Context, pageURL string, width int) ([]byte, error)
}

// rodScreenshotter — дефолтная реализация: go-rod с готовым бинарником
// launcher.FindBrowser (автоскачивание rod отключено, Bin()).
type rodScreenshotter struct{}

func (rodScreenshotter) Screenshot(ctx context.Context, pageURL string, width int) ([]byte, error) {
	bin, err := launcher.FindBrowser("")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errSplitViewNoBrowser, err)
	}
	wsURL, err := rodlauncher.New().Bin(bin).HeadlessNew(true).Launch()
	if err != nil {
		return nil, fmt.Errorf("splitview: не удалось запустить браузер %s: %w", bin, err)
	}
	b := rod.New().ControlURL(wsURL).Context(ctx)
	if err := b.Connect(); err != nil {
		return nil, fmt.Errorf("splitview: подключение к CDP: %w", err)
	}
	defer b.Close()
	page, err := b.Page(proto.TargetCreateTarget{})
	if err != nil {
		return nil, fmt.Errorf("splitview: создание страницы: %w", err)
	}
	defer page.Close()
	if err := page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{
		Width: width, Height: splitViewShotHeight, DeviceScaleFactor: 1,
	}); err != nil {
		return nil, fmt.Errorf("splitview: вьюпорт %dpx: %w", width, err)
	}
	if err := page.Navigate(pageURL); err != nil {
		return nil, fmt.Errorf("splitview: навигация %s: %w", pageURL, err)
	}
	if err := page.WaitLoad(); err != nil {
		return nil, fmt.Errorf("splitview: ожидание загрузки %s: %w", pageURL, err)
	}
	shot, err := page.Screenshot(false, nil)
	if err != nil {
		return nil, fmt.Errorf("splitview: скриншот %s: %w", pageURL, err)
	}
	return shot, nil
}

// SplitViewAPI — привязка HTTP-обработчиков Split-View к хранилищу проектов.
type SplitViewAPI struct {
	mgr  *storage.Manager
	shot Screenshotter // nil → rodScreenshotter (реальный браузер)
}

// NewSplitViewAPI создаёт API Split-View для хранилища проектов.
func NewSplitViewAPI(mgr *storage.Manager) *SplitViewAPI {
	return &SplitViewAPI{mgr: mgr}
}

// SetScreenshotter подставляет реализацию съёмки (тесты); nil игнорируется.
func (a *SplitViewAPI) SetScreenshotter(s Screenshotter) {
	if s != nil {
		a.shot = s
	}
}

func (a *SplitViewAPI) screenshotter() Screenshotter {
	if a.shot != nil {
		return a.shot
	}
	return rodScreenshotter{}
}

// Register монтирует эндпоинты Split-View на маршрутизатор (до Start:
// маршруты /api/* наследуют X-SF-Token и Host/Origin от APIServer).
func (a *SplitViewAPI) Register(mux *http.ServeMux) {
	base := "/api/projects/{project}"
	mux.HandleFunc("GET "+base+"/splitview", a.handleSplitView)
	mux.HandleFunc("POST "+base+"/visual-diff", a.handleVisualDiff)
}

// --- DTO-контракты -----------------------------------------------------------

type splitViewResponse struct {
	Project        string `json:"project"`
	Widths         []int  `json:"widths"`
	DonorPath      string `json:"donor_path"`
	WorkingPath    string `json:"working_path"`
	DonorAvailable bool   `json:"donor_available"`
}

type visualDiffRequest struct {
	Widths         []int    `json:"widths"`
	MaxDiffPercent *float64 `json:"max_diff_percent"`
}

type viewportDiff struct {
	Width       int                    `json:"width"`
	DiffPercent float64                `json:"diff_percent"`
	Passed      bool                   `json:"passed"`
	DonorSize   analyzer.Size          `json:"donor_size"`
	WorkingSize analyzer.Size          `json:"working_size"`
	Sections    []analyzer.SectionDiff `json:"sections"`
}

type visualDiffResponse struct {
	Project        string         `json:"project"`
	Passed         bool           `json:"passed"`
	MaxDiffPercent float64        `json:"max_diff_percent"`
	Viewports      []viewportDiff `json:"viewports"`
}

// --- Обработчики --------------------------------------------------------------

// requireProject проверяет идентификатор проекта и его существование
// (зеркало InspectorAPI.requireProject: 400 — некорректный ID, 404 — нет).
func (a *SplitViewAPI) requireProject(w http.ResponseWriter, project string) (*storage.ProjectMeta, bool) {
	if err := storage.ValidateProjectID(project); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	metaPath := filepath.Join(a.mgr.ProjectDir(project), storage.FileProjectMeta)
	if _, err := os.Stat(metaPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("проект %q не найден", project))
		} else {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("не удалось проверить проект %q: %v", project, err))
		}
		return nil, false
	}
	meta, err := a.mgr.ReadMeta(project)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	return meta, true
}

func (a *SplitViewAPI) handleSplitView(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	if _, ok := a.requireProject(w, project); !ok {
		return
	}
	donorDir := filepath.Join(a.mgr.ProjectDir(project), storage.DirDonor)
	available := false
	if entries, err := os.ReadDir(donorDir); err == nil && len(entries) > 0 {
		available = true
	}
	writeJSON(w, splitViewResponse{
		Project:        project,
		Widths:         splitViewWidths,
		DonorPath:      DonorPath + "/",
		WorkingPath:    "/",
		DonorAvailable: available,
	})
}

func (a *SplitViewAPI) handleVisualDiff(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	if _, ok := a.requireProject(w, project); !ok {
		return
	}
	var req visualDiffRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	widths := req.Widths
	if len(widths) == 0 {
		widths = splitViewWidths
	}
	for _, width := range widths {
		if !containsInt(splitViewWidths, width) {
			writeJSONError(w, http.StatusBadRequest,
				fmt.Sprintf("недопустимая ширина %d: разрешены только 1440, 768, 390", width))
			return
		}
	}
	maxPct := defaultSplitViewMaxDiffPercent
	if req.MaxDiffPercent != nil {
		if *req.MaxDiffPercent <= 0 || *req.MaxDiffPercent > 100 {
			writeJSONError(w, http.StatusBadRequest, "max_diff_percent должен быть в диапазоне (0, 100]")
			return
		}
		maxPct = *req.MaxDiffPercent
	}

	// P2-8: прокси-чтения working/ (Stat-препроверка + file:// съёмка браузера)
	// сериализуются с Undo/Redo (restore переименовывает каталог): без RLock
	// съёмка могла бы поймать окно переименования ошибкой file:// вместо
	// честного 409. Цена — Undo/Redo ждут завершения съёмки (секунды, не часы:
	// предел одного цикла задаёт splitViewShotTimeout).
	a.mgr.ReadLock(project)
	defer a.mgr.ReadUnlock(project)

	// Fail-closed без 502: снапшот донора (donor/index.html — пишется краулером
	// при обходе, P1-2, и пост-обработкой боевого захвата, finding 409) и
	// рабочая копия обязаны существовать до съёмки; отсутствие — 409 (захват
	// не выполнялся или не завершён), а не ошибка съёмки (32b, прогон 32a).
	donorFile := filepath.Join(a.mgr.ProjectDir(project), storage.DirDonor, "index.html")
	workingFile := filepath.Join(a.mgr.ProjectDir(project), storage.DirWorking, "index.html")
	if _, err := os.Stat(donorFile); err != nil {
		// WR-07: без префикса пакета и пути к файлу — с причиной и действием.
		writeJSONError(w, http.StatusConflict,
			"Донорская копия сайта недоступна: захват не выполнялся или не завершён. Повторите захват сайта — сравнение «ДО / ПОСЛЕ» станет доступно.")
		return
	}
	if _, err := os.Stat(workingFile); err != nil {
		// WR-07: честный 409 именно про working/ (donor-снапшот на месте):
		// причина (нет working/index.html) + действие (базовая копия
		// создаётся пост-обработкой захвата, finding 409).
		writeJSONError(w, http.StatusConflict,
			"Рабочая копия сайта отсутствует (нет working/index.html): выполните захват сайта — базовая копия для сравнения создаётся автоматически при захвате.")
		return
	}
	donorURL := fileURL(donorFile)
	workingURL := fileURL(workingFile)
	shot := a.screenshotter()

	resp := visualDiffResponse{Project: project, MaxDiffPercent: maxPct, Passed: true}
	resp.Viewports = make([]viewportDiff, 0, len(widths))
	for _, width := range widths {
		ctx, cancel := context.WithTimeout(r.Context(), splitViewShotTimeout)
		donorPNG, err := shot.Screenshot(ctx, donorURL, width)
		if err == nil {
			var workingPNG []byte
			workingPNG, err = shot.Screenshot(ctx, workingURL, width)
			if err == nil {
				var res analyzer.DiffResult
				res, err = analyzer.ComparePNG(donorPNG, workingPNG, analyzer.DiffOptions{MaxDiffPercent: maxPct})
				if err == nil {
					resp.Viewports = append(resp.Viewports, viewportDiff{
						Width: width, DiffPercent: res.DiffPercent, Passed: res.Passed,
						DonorSize: res.DonorSize, WorkingSize: res.WorkingSize, Sections: res.Sections,
					})
					if !res.Passed {
						resp.Passed = false
					}
				}
			}
		}
		cancel()
		if err != nil {
			if errors.Is(err, errSplitViewNoBrowser) {
				writeJSONError(w, http.StatusServiceUnavailable, err.Error())
			} else {
				writeJSONError(w, http.StatusBadGateway, "сравнение не выполнено: "+err.Error())
			}
			return
		}
	}
	writeJSON(w, resp)
}

// fileURL формирует file:// URL абсолютного пути (пути проектов состоят
// только из допустимых символов после ValidateProjectID).
func fileURL(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	return (&url.URL{Scheme: "file", Path: abs}).String()
}

func containsInt(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
