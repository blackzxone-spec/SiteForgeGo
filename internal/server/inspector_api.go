package server

// Inspector API — HTTP-эндпоинты панели правки блока (Шаг 21a,
// steps/21_inspector_diff_preview.md): состояние выбранного блока
// sf-blk-XXX, предпросмотр AI-патча (Diff «Было / Стало») и его применение
// с обязательной проверкой base_rev, прямые детерминированные правки
// (цвет, перемещение, удаление, загрузка изображения), Undo/Redo.
//
// Эндпоинты монтируются на тот же ServeMux, что и встроенный UI, и проходят
// через middleware APIServer: префикс /api/ обязателен для X-SF-Token
// (tokenGate) и проверки Host/Origin (validateOrigin) — дополнительных
// механизмов авторизации здесь нет (модель безопасности Шага 05).
//
// Конфликт ревизий (устаревший base_rev) — явный 409 Conflict: чужие
// изменения не перезаписываются. Загрузка изображения строго проверяет
// размер и magic bytes (PNG/JPEG/GIF/WEBP; SVG и скрипты отклоняются —
// защита от XSS в превью); итоговое имя файла генерируется сервером
// (<blockID>-<sha256>.<ext>), клиентское имя в путях не используется
// (защита от path traversal).

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"siteforge/internal/ai"
	"siteforge/internal/indexer"
	"siteforge/internal/patcher"
	"siteforge/internal/storage"
)

const (
	// maxImageUploadBytes — потолок размера загружаемого изображения
	// (совпадает с лимитом patcher.DirectEditor.UploadImage).
	maxImageUploadBytes = 8 << 20
	// maxImageRequestBytes — потолок тела multipart-запроса целиком
	// (изображение + 1 MiB на поля и границы частей).
	maxImageRequestBytes = maxImageUploadBytes + (1 << 20)
	// maxJSONBodyBytes — потолок тела JSON-запросов (патчи, правки).
	maxJSONBodyBytes = 1 << 20
	// domMapFile — имя карты блоков в корне проекта (зеркало patcher.domMapRel).
	domMapFile = "dom_map.json"
)

// blockIDInspectorRe — формат ID блока в URL-пути (зеркало patcher.blockIDRe:
// некорректный ID отклоняется до обращений к хранилищу).
var blockIDInspectorRe = regexp.MustCompile(`^sf-blk-\d{3}$`)

// InspectorAPI — привязка HTTP-обработчиков панели инспектора к хранилищу
// и AI-редактору блоков.
type InspectorAPI struct {
	mgr     *storage.Manager
	applier *patcher.Applier
	direct  *patcher.DirectEditor
	// editor может быть nil: тогда предпросмотр патчей отвечает 503,
	// остальные эндпоинты (прямые правки, Undo/Redo) работают штатно.
	editor *ai.Editor
}

// NewInspectorAPI создаёт API панели инспектора. Допускается editor == nil
// (AI-предпросмотр отключён; слот worker не настроен или недоступен).
func NewInspectorAPI(mgr *storage.Manager, editor *ai.Editor) *InspectorAPI {
	return &InspectorAPI{
		mgr:     mgr,
		applier: patcher.NewApplier(mgr),
		direct:  patcher.NewDirectEditor(mgr),
		editor:  editor,
	}
}

// Register монтирует эндпоинты инспектора на маршрутизатор. Вызывать до
// Start: маршруты /api/* автоматически получают проверку X-SF-Token и
// Host/Origin от APIServer.Handler.
func (a *InspectorAPI) Register(mux *http.ServeMux) {
	base := "/api/projects/{project}"
	mux.HandleFunc("GET "+base+"/blocks/{block}", a.handleBlockGet)
	mux.HandleFunc("POST "+base+"/blocks/{block}/preview", a.handlePreview)
	mux.HandleFunc("POST "+base+"/blocks/{block}/color", a.handleColor)
	mux.HandleFunc("POST "+base+"/blocks/{block}/move", a.handleMove)
	mux.HandleFunc("POST "+base+"/blocks/{block}/delete", a.handleDelete)
	mux.HandleFunc("POST "+base+"/blocks/{block}/image", a.handleImage)
	mux.HandleFunc("POST "+base+"/apply", a.handleApply)
	mux.HandleFunc("POST "+base+"/undo", a.handleUndo)
	mux.HandleFunc("POST "+base+"/redo", a.handleRedo)
}

// --- DTO-контракты ответов ---------------------------------------------------

// blockView — состояние блока для панели правки.
type blockView struct {
	ID   string `json:"id"`
	Tag  string `json:"tag"`
	Type string `json:"type"` // тип из dom_map.json (пусто, если карта отсутствует)
	Text string `json:"text"` // текстовый фрагмент из dom_map.json
	HTML string `json:"html"` // текущее innerHTML блока
}

// warningView — предупреждение, связанное с блоком (facts.json / assets.json).
type warningView struct {
	Kind string `json:"kind"`           // fact_unverified | asset_unverified
	ID   string `json:"id,omitempty"`   // ID факта (kind=fact_unverified)
	Text string `json:"text,omitempty"` // текст факта (kind=fact_unverified)
	Path string `json:"path,omitempty"` // путь ассета (kind=asset_unverified)
}

type blockResponse struct {
	Project       string        `json:"project"`
	Block         blockView     `json:"block"`
	Rev           int           `json:"rev"`
	UndoAvailable bool          `json:"undo_available"`
	RedoAvailable bool          `json:"redo_available"`
	Warnings      []warningView `json:"warnings"`
}

type previewResponse struct {
	Project string            `json:"project"`
	Block   string            `json:"block"`
	BaseRev int               `json:"base_rev"`
	Ops     []storage.PatchOp `json:"ops"`
	Before  string            `json:"before"`
	After   string            `json:"after"`
}

type applyResponse struct {
	Applied bool `json:"applied"`
	BaseRev int  `json:"base_rev"`
	Rev     int  `json:"rev"`
}

type mutationResponse struct {
	Rev int `json:"rev"`
}

type imageResponse struct {
	Rev  int    `json:"rev"`
	Path string `json:"path"` // относительный путь записи в реестре (working/assets/img/...)
}

// --- Обработчики --------------------------------------------------------------

// handleBlockGet отдаёт состояние выбранного блока: тег/тип/текст/HTML,
// актуальную ревизию проекта, доступность Undo/Redo и связанные
// предупреждения (неподтверждённые факты блока; донорские ассеты без
// подтверждения, на которые ссылается блок).
func (a *InspectorAPI) handleBlockGet(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	blockID := r.PathValue("block")
	meta, ok := a.requireProject(w, project)
	if !ok {
		return
	}
	if !blockIDInspectorRe.MatchString(blockID) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("некорректный ID блока %q (ожидался sf-blk-XXX)", blockID))
		return
	}
	ctx, err := patcher.ReadBlockContext(a.mgr, project, blockID)
	if err != nil {
		if errors.Is(err, patcher.ErrBlockNotFound) {
			writeJSONError(w, http.StatusNotFound, err.Error())
		} else {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	// Карта блоков (dom_map.json): тип и текстовый фрагмент. Проект без
	// карты — не ошибка: тип и текст остаются пустыми.
	var blockType, blockText string
	var dm indexer.DOMMap
	if err := storage.ReadJSONFile(filepath.Join(a.mgr.ProjectDir(project), domMapFile), &dm); err == nil {
		for _, b := range dm.Blocks {
			if b.ID == blockID {
				blockType, blockText = string(b.Type), b.Text
				break
			}
		}
	}

	warnings := a.blockWarnings(project, blockID, ctx.InnerHTML)

	// Undo возможен при ревизии > 1; Redo — при наличии снимка rev_<rev+1>
	// (ветка redo возникает мутациями и откатами хранилища).
	redoAvailable := false
	redoDir := filepath.Join(a.mgr.ProjectDir(project), storage.DirSnapshots, fmt.Sprintf("rev_%d", meta.Rev+1))
	if info, err := os.Stat(redoDir); err == nil && info.IsDir() {
		redoAvailable = true
	}

	writeJSON(w, blockResponse{
		Project:       project,
		Block:         blockView{ID: blockID, Tag: ctx.Tag, Type: blockType, Text: blockText, HTML: ctx.InnerHTML},
		Rev:           meta.Rev,
		UndoAvailable: meta.Rev > 1,
		RedoAvailable: redoAvailable,
		Warnings:      warnings,
	})
}

// blockWarnings собирает предупреждения по блоку: факты facts.json с
// block_id блока и verified=false; ассеты assets.json с origin=
// donor_unverified, на которые ссылается innerHTML блока (сравнение по
// относительному пути от working/).
func (a *InspectorAPI) blockWarnings(project, blockID, innerHTML string) []warningView {
	warnings := []warningView{}
	var facts storage.FactRegistry
	if err := storage.ReadJSONFile(filepath.Join(a.mgr.ProjectDir(project), storage.FileFactRegistry), &facts); err == nil {
		for _, f := range facts.Facts {
			if f.BlockID == blockID && !f.Verified {
				warnings = append(warnings, warningView{Kind: "fact_unverified", ID: f.ID, Text: f.Text})
			}
		}
	}
	var assets storage.AssetRegistry
	if err := storage.ReadJSONFile(filepath.Join(a.mgr.ProjectDir(project), storage.FileAssetRegistry), &assets); err == nil {
		for _, as := range assets.Assets {
			if as.Origin != storage.OriginDonorUnverified {
				continue
			}
			rel := strings.TrimPrefix(as.Path, storage.DirWorking+"/")
			if strings.Contains(innerHTML, rel) || strings.Contains(innerHTML, as.Path) {
				warnings = append(warnings, warningView{Kind: "asset_unverified", Path: as.Path})
			}
		}
	}
	return warnings
}

// handlePreview генерирует предпросмотр правки блока через AI-редактор
// (internal/ai/editor.go): состояние проекта НЕ меняется, запись на диск
// происходит только явным применением патча (handleApply).
func (a *InspectorAPI) handlePreview(w http.ResponseWriter, r *http.Request) {
	if a.editor == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "ИИ-редактор недоступен: не настроена модель. Откройте «SEO и URL» → «Настройки слотов ИИ», укажите адрес и API-ключ, сохраните.")
		return
	}
	project := r.PathValue("project")
	blockID := r.PathValue("block")
	if !blockIDInspectorRe.MatchString(blockID) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("некорректный ID блока %q (ожидался sf-blk-XXX)", blockID))
		return
	}
	var req struct {
		Request string `json:"request"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Request) == "" {
		writeJSONError(w, http.StatusBadRequest, "пустой запрос пользователя")
		return
	}
	if _, ok := a.requireProject(w, project); !ok {
		return
	}
	preview, err := a.editor.Propose(r.Context(), project, blockID, req.Request)
	if err != nil {
		switch {
		case errors.Is(err, patcher.ErrBlockNotFound):
			writeJSONError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, ai.ErrSlotNotConfigured):
			writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, ai.ErrEndpointUnavailable):
			writeJSONError(w, http.StatusBadGateway, err.Error())
		default:
			// Ответ модели не соответствует строгому контракту или патч
			// не прошёл валидацию патчера: состояние проекта не изменено.
			writeJSONError(w, http.StatusUnprocessableEntity, err.Error())
		}
		return
	}
	writeJSON(w, previewResponse{
		Project: preview.ProjectID,
		Block:   preview.BlockID,
		BaseRev: preview.BaseRev,
		Ops:     preview.Ops,
		Before:  preview.Before,
		After:   preview.After,
	})
}

// handleApply применяет принятый пользователем патч (документ
// {"base_rev":N,"ops":[...]}) через internal/patcher: строгий разбор,
// полная повторная валидация операций и контроль base_rev внутри
// транзакции. Устаревший base_rev — 409 Conflict с текущей ревизией;
// состояние проекта не меняется.
func (a *InspectorAPI) handleApply(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	if _, ok := a.requireProject(w, project); !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "не удалось прочитать тело запроса: "+err.Error())
		return
	}
	doc, err := patcher.ParsePatch(data)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.applier.Apply(project, doc); err != nil {
		a.writePatcherError(w, project, err)
		return
	}
	a.writeMutationResponse(w, project, func(rev int) any {
		return applyResponse{Applied: true, BaseRev: doc.BaseRev, Rev: rev}
	})
}

// handleColor — прямая детерминированная смена HEX-цвета блока
// (prop: color | background-color) через custom_overrides.css.
func (a *InspectorAPI) handleColor(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	blockID := r.PathValue("block")
	var req struct {
		BaseRev int    `json:"base_rev"`
		Prop    string `json:"prop"`
		Value   string `json:"value"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, ok := a.requireProject(w, project); !ok {
		return
	}
	if !blockIDInspectorRe.MatchString(blockID) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("некорректный ID блока %q (ожидался sf-blk-XXX)", blockID))
		return
	}
	if err := a.direct.SetBlockColor(project, req.BaseRev, blockID, req.Prop, req.Value); err != nil {
		a.writePatcherError(w, project, err)
		return
	}
	a.writeMutationResponse(w, project, func(rev int) any { return mutationResponse{Rev: rev} })
}

// handleMove — прямое перемещение секции вверх/вниз (offset: отрицательный —
// вверх) через patcher.DirectEditor.MoveSection.
func (a *InspectorAPI) handleMove(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	blockID := r.PathValue("block")
	var req struct {
		BaseRev int `json:"base_rev"`
		Offset  int `json:"offset"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, ok := a.requireProject(w, project); !ok {
		return
	}
	if !blockIDInspectorRe.MatchString(blockID) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("некорректный ID блока %q (ожидался sf-blk-XXX)", blockID))
		return
	}
	if err := a.direct.MoveSection(project, req.BaseRev, blockID, req.Offset); err != nil {
		a.writePatcherError(w, project, err)
		return
	}
	a.writeMutationResponse(w, project, func(rev int) any { return mutationResponse{Rev: rev} })
}

// handleDelete — прямое удаление блока из рабочей копии
// (patcher.DirectEditor.RemoveBlock): блок исчезает из index.html и
// dom_map.json; откат — через Undo.
func (a *InspectorAPI) handleDelete(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	blockID := r.PathValue("block")
	var req struct {
		BaseRev int `json:"base_rev"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, ok := a.requireProject(w, project); !ok {
		return
	}
	if !blockIDInspectorRe.MatchString(blockID) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("некорректный ID блока %q (ожидался sf-blk-XXX)", blockID))
		return
	}
	if err := a.direct.RemoveBlock(project, req.BaseRev, blockID); err != nil {
		a.writePatcherError(w, project, err)
		return
	}
	a.writeMutationResponse(w, project, func(rev int) any { return mutationResponse{Rev: rev} })
}

// handleImage — загрузка изображения с диска пользователя для блока
// (multipart/form-data: файл в поле file, ревизия в поле base_rev).
// Файл строго проверяется (размер, magic bytes PNG/JPEG/GIF/WEBP) в
// patcher.DirectEditor.UploadImage; staging-файл создаётся с серверным
// именем в временном каталоге, клиентское имя файла в путях не используется.
func (a *InspectorAPI) handleImage(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	blockID := r.PathValue("block")
	if _, ok := a.requireProject(w, project); !ok {
		return
	}
	if !blockIDInspectorRe.MatchString(blockID) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("некорректный ID блока %q (ожидался sf-blk-XXX)", blockID))
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxImageRequestBytes)
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		if strings.Contains(err.Error(), "too large") {
			writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("размер запроса превышает допустимый лимит (%s)", humanBytes(maxImageRequestBytes)))
		} else {
			writeJSONError(w, http.StatusBadRequest, "не удалось разобрать multipart-запрос: "+err.Error())
		}
		return
	}
	baseRev, err := strconv.Atoi(strings.TrimSpace(r.FormValue("base_rev")))
	if err != nil || baseRev < 1 {
		writeJSONError(w, http.StatusBadRequest, "поле base_rev (ревизия проекта) обязательно: целое >= 1")
		return
	}
	fh, _, err := r.FormFile("file")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "поле file обязательно (изображение): "+err.Error())
		return
	}
	defer fh.Close()

	// Staging в временный файл с серверным именем; размер ограничен
	// жёстко (LimitReader) — завышенный клиентский Size заголовка части
	// не даёт записать файл больше лимита.
	tmp, err := os.CreateTemp("", "siteforge-inspector-upload-*")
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

	rel, err := a.direct.UploadImage(project, baseRev, blockID, tmpName)
	if err != nil {
		a.writePatcherError(w, project, err)
		return
	}
	a.writeMutationResponse(w, project, func(rev int) any { return imageResponse{Rev: rev, Path: rel} })
}

// handleUndo откатывает проект к предыдущей ревизии (storage.Manager.Undo);
// достигнута начальная ревизия 1 — 409 Conflict.
func (a *InspectorAPI) handleUndo(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	meta, ok := a.requireProject(w, project)
	if !ok {
		return
	}
	if meta.Rev <= 1 {
		writeJSONErrorExtra(w, http.StatusConflict, "откат невозможен: достигнута начальная ревизия 1", meta.Rev)
		return
	}
	if err := a.mgr.Undo(project); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.writeMutationResponse(w, project, func(rev int) any { return mutationResponse{Rev: rev} })
}

// handleRedo повторяет отменённую операцию (storage.Manager.Redo);
// ветка redo пуста — 409 Conflict.
func (a *InspectorAPI) handleRedo(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	meta, ok := a.requireProject(w, project)
	if !ok {
		return
	}
	redoDir := filepath.Join(a.mgr.ProjectDir(project), storage.DirSnapshots, fmt.Sprintf("rev_%d", meta.Rev+1))
	if info, err := os.Stat(redoDir); err != nil || !info.IsDir() {
		writeJSONErrorExtra(w, http.StatusConflict, fmt.Sprintf("нечего повторять: снимок rev_%d отсутствует", meta.Rev+1), meta.Rev)
		return
	}
	if err := a.mgr.Redo(project); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.writeMutationResponse(w, project, func(rev int) any { return mutationResponse{Rev: rev} })
}

// --- Служебные функции ---------------------------------------------------------

// requireProject проверяет идентификатор проекта и его наличие в хранилище;
// при успехе возвращает метаданные проекта (актуальная ревизия). Ошибки:
// 400 (некорректный идентификатор), 404 (проект не найден), 500 (чтение
// project.json). В случае ошибки пишет ответ и возвращает ok=false.
func (a *InspectorAPI) requireProject(w http.ResponseWriter, project string) (*storage.ProjectMeta, bool) {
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

// writePatcherError маппит ошибку патчера/прямой правки в HTTP-статус:
// конфликт ревизий — 409 (с текущей ревизией проекта current_rev), блок не
// найден — 404, остальное (валидация входных данных) — 400.
func (a *InspectorAPI) writePatcherError(w http.ResponseWriter, project string, err error) {
	switch {
	case errors.Is(err, patcher.ErrRevisionConflict):
		current := 0
		if meta, mErr := a.mgr.ReadMeta(project); mErr == nil {
			current = meta.Rev
		}
		// WR-01/WR-02: вместо внутреннего «патчер: конфликт ревизий base_rev» —
		// человеческий итог с актуальной ревизией и указанием повторить действие.
		writeJSONErrorExtra(
			w, http.StatusConflict,
			fmt.Sprintf("Проект уже изменён (ревизия %d). Повторите действие.", current),
			current,
		)
	case errors.Is(err, patcher.ErrBlockNotFound):
		writeJSONError(w, http.StatusNotFound, err.Error())
	default:
		writeJSONError(w, http.StatusBadRequest, err.Error())
	}
}

// writeMutationResponse отвечает 200 после успешной мутации: build
// формирует тело ответа из новой ревизии проекта (единая точка чтения
// ревизии для всех успешных мутаций).
func (a *InspectorAPI) writeMutationResponse(w http.ResponseWriter, project string, build func(rev int) any) {
	meta, err := a.mgr.ReadMeta(project)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, build(meta.Rev))
}

// decodeJSONBody читает тело запроса (лимит maxJSONBodyBytes) и строго
// декодирует JSON в v: неизвестные поля и данные после основного значения
// отклоняются (та же политика, что у patcher.ParsePatch).
func decodeJSONBody(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("не удалось прочитать запрос: %w", err)
	}
	if dec.More() {
		return errors.New("в теле запроса есть данные после основного значения")
	}
	return nil
}

// writeJSONError пишет JSON-ошибку {"error": "..."} с указанным статусом.
func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSONErrorExtra(w, status, msg, 0)
}

// writeJSONErrorExtra пишет JSON-ошибку с дополнительным полем current_rev
// (текущая ревизия проекта для 409 Conflict). Сообщение санитизируется на
// границе API (WR-01): служебные префиксы пакетов («патчер:», «storage:» и
// т.п.) в UI не утекают; сами sentinel-ошибки (errors.Is) не меняются.
func writeJSONErrorExtra(w http.ResponseWriter, status int, msg string, currentRev int) {
	payload := map[string]any{"error": sanitizeUserMessage(msg)}
	if currentRev > 0 {
		payload["current_rev"] = currentRev
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	if err := enc.Encode(payload); err != nil {
		// Ответ уже пишется; ошибка кодировки литералов не влияет на статус.
		_ = err
	}
}
