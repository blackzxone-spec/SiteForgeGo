// Прямые детерминированные правки проекта без вызова LLM (Шаг 16,
// CRITICAL_REQUIREMENTS.md §5 «Детерминизм»): загрузка изображения
// пользователя с обновлением assets.json, прямая смена HEX-цвета блока,
// текст блока, скрытие/показ и перемещение секций, обслуживание записей
// facts.json. Все операции выполняются напрямую кодом Go; каждая — одна
// атомарная транзакция storage.Mutate с контролем base_rev
// (ErrRevisionConflict при устаревшем снимке) и снимком ревизии до правки
// (основа Undo). Валидация значений совпадает с AI-патчером: белый список
// CSS-свойств и запрещённые конструкции, маркеры <1>...</1> для текста.
package patcher

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image/gif"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/net/html"

	"siteforge/internal/indexer"
	"siteforge/internal/storage"
)

// DirectEditor — фасад прямых правок поверх менеджера хранилища.
type DirectEditor struct {
	Mgr *storage.Manager
}

// NewDirectEditor создаёт фасад прямых правок.
func NewDirectEditor(mgr *storage.Manager) *DirectEditor { return &DirectEditor{Mgr: mgr} }

const (
	// uploadsDirRel — каталог пользовательских загрузок внутри working/.
	uploadsDirRel = "assets/img"
	// maxUploadSize — потолок размера загружаемого изображения (8 MiB).
	maxUploadSize = 8 << 20
)

// hexColorRe — строгий формат HEX-цвета: #rgb, #rrggbb или #rrggbbaa.
var hexColorRe = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)

// uploadExts — белые списки типов загружаемых изображений и расширений имён
// файлов (загрузка фото пользователя, Шаг 16; WEBP добавлен Шагом 21a).
var uploadExts = map[string]string{
	"image/png":  ".png",
	"image/jpeg": ".jpg",
	"image/gif":  ".gif",
	"image/webp": ".webp",
}

// UploadImage копирует изображение с диска пользователя в working/assets/img/,
// подключает его к блоку blockID (атрибут src у <img> либо background-image у
// контейнера) и регистрирует файл в assets.json с origin=user_uploaded. Все
// изменения — одна транзакция storage.Mutate под контролем baseRev.
//
// Источник srcPath обязан быть файлом изображения PNG/JPEG/GIF/WEBP (проверка
// по сигнатуре; GIF — дополнительно декодером стандартной библиотеки), прочие
// типы (SVG, скрипты) отклоняются до каких-либо изменений хранилища. При
// любой ошибке ни файл, ни index.html, ни assets.json не изменяются.
// Возвращает относительный путь записи в реестре (working/assets/img/...).
func (d *DirectEditor) UploadImage(projectID string, baseRev int, blockID, srcPath string) (string, error) {
	if d == nil || d.Mgr == nil {
		return "", errors.New("патчер: не задан менеджер хранилища")
	}
	if baseRev < 1 {
		return "", fmt.Errorf("патчер: base_rev %d обязан быть >= 1", baseRev)
	}
	if !blockIDRe.MatchString(blockID) {
		return "", fmt.Errorf("патчер: некорректный ID блока %q (ожидался sf-blk-XXX)", blockID)
	}
	if strings.TrimSpace(srcPath) == "" {
		return "", errors.New("патчер: не задан путь к изображению пользователя")
	}
	data, mimeName, err := readUploadedImage(srcPath)
	if err != nil {
		return "", err
	}

	var relOut string
	if err := d.mutateEdit(projectID, baseRev, "upload_image", func(projDir string, tx *storage.Tx, root *html.Node) error {
		blocks, err := collectBlocks(root)
		if err != nil {
			return err
		}
		el := findBlockByID(blocks, blockID)
		if el == nil {
			return fmt.Errorf("%w: %s отсутствует в %s/index.html", ErrBlockNotFound, blockID, storage.DirWorking)
		}

		// Имя файла детерминировано: <blockID>-<sha256(8)>.<ext> — повторная
		// загрузка того же изображения в тот же блок не плодит дубликаты.
		sum := sha256.Sum256(data)
		fileName := fmt.Sprintf("%s-%s%s", blockID, hex.EncodeToString(sum[:])[:8], uploadExts[mimeName])
		relPath := filepath.Join(storage.DirWorking, uploadsDirRel, fileName)

		// Путь в HTML — относительный от working/index.html: assets/img/<file>.
		if err := attachImage(el, uploadsDirRel+"/"+fileName); err != nil {
			return err
		}
		if err := tx.WriteFile(relPath, data, 0o644); err != nil {
			return err
		}
		if err := upsertAssetRegistry(tx, relPath, mimeName, int64(len(data)), hex.EncodeToString(sum[:])); err != nil {
			return err
		}
		var buf bytes.Buffer
		if err := html.Render(&buf, root); err != nil {
			return fmt.Errorf("патчер: сериализация %s/index.html: %w", storage.DirWorking, err)
		}
		if err := tx.WriteFile(filepath.Join(storage.DirWorking, "index.html"), buf.Bytes(), 0o644); err != nil {
			return err
		}
		relOut = relPath
		return nil
	}); err != nil {
		return "", err
	}
	return relOut, nil
}

// SetBlockColor напрямую меняет цвет текста или фона блока (HEX #rgb/#rrggbb/
// #rrggbbaa) через custom_overrides.css — без вызова LLM. Значение проверяется
// строгим HEX-форматом; запись — через ту же механику upsertCSSRule, что и
// у AI-операции set_style (Шаг 14).
func (d *DirectEditor) SetBlockColor(projectID string, baseRev int, blockID, prop, value string) error {
	if d == nil || d.Mgr == nil {
		return errors.New("патчер: не задан менеджер хранилища")
	}
	if baseRev < 1 {
		return fmt.Errorf("патчер: base_rev %d обязан быть >= 1", baseRev)
	}
	if !blockIDRe.MatchString(blockID) {
		return fmt.Errorf("патчер: некорректный ID блока %q (ожидался sf-blk-XXX)", blockID)
	}
	if prop != "color" && prop != "background-color" {
		return fmt.Errorf("патчер: прямая смена цвета поддерживает только color и background-color, получено %q", prop)
	}
	if !hexColorRe.MatchString(value) {
		return fmt.Errorf("патчер: значение %q не является HEX-цветом (#rgb, #rrggbb или #rrggbbaa)", value)
	}
	return d.mutateEdit(projectID, baseRev, "set_color", func(projDir string, tx *storage.Tx, root *html.Node) error {
		blocks, err := collectBlocks(root)
		if err != nil {
			return err
		}
		if findBlockByID(blocks, blockID) == nil {
			return fmt.Errorf("%w: %s отсутствует в %s/index.html", ErrBlockNotFound, blockID, storage.DirWorking)
		}
		return writeOverridesCSS(tx, projDir, []styledOp{{blockID: blockID, prop: prop, value: value}})
	})
}

// SetBlockText напрямую заменяет текст блока (без LLM): текст проходит через
// тот же токенайзер маркеров <1>...</1> и html.EscapeString, что и AI-патч —
// сырой HTML от любого источника в DOM не попадает. Текстовый фрагмент карты
// блоков (dom_map.json) обновляется синхронно.
func (d *DirectEditor) SetBlockText(projectID string, baseRev int, blockID, text string) error {
	if d == nil || d.Mgr == nil {
		return errors.New("патчер: не задан менеджер хранилища")
	}
	if baseRev < 1 {
		return fmt.Errorf("патчер: base_rev %d обязан быть >= 1", baseRev)
	}
	if !blockIDRe.MatchString(blockID) {
		return fmt.Errorf("патчер: некорректный ID блока %q (ожидался sf-blk-XXX)", blockID)
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("патчер: пустой текст прямой правки")
	}
	return d.mutateEdit(projectID, baseRev, "set_text", func(projDir string, tx *storage.Tx, root *html.Node) error {
		blocks, err := collectBlocks(root)
		if err != nil {
			return err
		}
		el := findBlockByID(blocks, blockID)
		if el == nil {
			return fmt.Errorf("%w: %s отсутствует в %s/index.html", ErrBlockNotFound, blockID, storage.DirWorking)
		}
		safe, err := safeTextFor(el, text)
		if err != nil {
			return fmt.Errorf("патчер: set_text для %s: %w", blockID, err)
		}
		if err := replaceChildren(el, safe); err != nil {
			return fmt.Errorf("патчер: set_text для %s: %w", blockID, err)
		}
		var buf bytes.Buffer
		if err := html.Render(&buf, root); err != nil {
			return err
		}
		if err := tx.WriteFile(filepath.Join(storage.DirWorking, "index.html"), buf.Bytes(), 0o644); err != nil {
			return err
		}
		return updateBlockTextInMap(tx, blockID, textExcerpt(el, indexer.MaxBlockTextRunes))
	})
}

// HideBlock скрывает блок: добавляет display:none в custom_overrides.css
// (DOM не удаляется — операция обратима через Undo/Redo хранилища).
func (d *DirectEditor) HideBlock(projectID string, baseRev int, blockID string) error {
	return d.setBlockDisplay(projectID, baseRev, blockID, "none")
}

// ShowBlock возвращает блоку видимость: удаляет свойство display из правила
// блока в custom_overrides.css (пустое правило удаляется целиком).
func (d *DirectEditor) ShowBlock(projectID string, baseRev int, blockID string) error {
	return d.setBlockDisplay(projectID, baseRev, blockID, "")
}

func (d *DirectEditor) setBlockDisplay(projectID string, baseRev int, blockID, display string) error {
	if d == nil || d.Mgr == nil {
		return errors.New("патчер: не задан менеджер хранилища")
	}
	if baseRev < 1 {
		return fmt.Errorf("патчер: base_rev %d обязан быть >= 1", baseRev)
	}
	if !blockIDRe.MatchString(blockID) {
		return fmt.Errorf("патчер: некорректный ID блока %q (ожидался sf-blk-XXX)", blockID)
	}
	if display != "" && !safeDisplayValue(display) {
		return fmt.Errorf("патчер: недопустимое значение display %q", display)
	}
	return d.mutateEdit(projectID, baseRev, "set_display", func(projDir string, tx *storage.Tx, root *html.Node) error {
		blocks, err := collectBlocks(root)
		if err != nil {
			return err
		}
		if findBlockByID(blocks, blockID) == nil {
			return fmt.Errorf("%w: %s отсутствует в %s/index.html", ErrBlockNotFound, blockID, storage.DirWorking)
		}
		existing, err := os.ReadFile(filepath.Join(projDir, storage.DirWorking, overridesCSSRel))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("патчер: не удалось прочитать %s: %w", overridesCSSRel, err)
		}
		css := string(existing)
		if display == "" {
			css = removeCSSRuleProp(css, blockID, "display")
		} else {
			css = upsertCSSRule(css, styledOp{blockID: blockID, prop: "display", value: display})
		}
		return tx.WriteFile(filepath.Join(storage.DirWorking, overridesCSSRel), []byte(css), 0o644)
	})
}

// MoveSection перемещает секцию (блок sf-blk-XXX) вверх или вниз на offset
// позиций в порядке блоков рабочей копии (отрицательный offset — вверх).
// Выход за пределы диапазона блоков — ошибка без изменений состояния.
// Механика вставки переиспользует проверенную процедуру move_block Шага 14.
func (d *DirectEditor) MoveSection(projectID string, baseRev int, blockID string, offset int) error {
	if d == nil || d.Mgr == nil {
		return errors.New("патчер: не задан менеджер хранилища")
	}
	if baseRev < 1 {
		return fmt.Errorf("патчер: base_rev %d обязан быть >= 1", baseRev)
	}
	if !blockIDRe.MatchString(blockID) {
		return fmt.Errorf("патчер: некорректный ID блока %q (ожидался sf-blk-XXX)", blockID)
	}
	if offset == 0 {
		return errors.New("патчер: offset перемещения не может быть нулевым")
	}
	return d.mutateEdit(projectID, baseRev, "move_section", func(projDir string, tx *storage.Tx, root *html.Node) error {
		blocks, err := collectBlocks(root)
		if err != nil {
			return err
		}
		pos := indexOfBlock(blocks, blockID)
		if pos < 0 {
			return fmt.Errorf("%w: %s отсутствует в %s/index.html", ErrBlockNotFound, blockID, storage.DirWorking)
		}
		target := pos + offset
		if target < 0 || target > len(blocks)-1 {
			return fmt.Errorf("патчер: перемещение %s на offset %+d выводит за пределы диапазона 0..%d", blockID, offset, len(blocks)-1)
		}
		moving := blocks[pos]
		rest := append(blocks[:pos:pos], blocks[pos+1:]...)
		if moving.Parent != nil {
			moving.Parent.RemoveChild(moving)
		}
		if err := reinsertBlock(root, rest, moving, target); err != nil {
			return fmt.Errorf("патчер: move_section для %s: %w", blockID, err)
		}
		finalBlocks, err := collectBlocks(root)
		if err != nil {
			return err
		}
		var domMap indexer.DOMMap
		if err := tx.ReadJSON(domMapRel, &domMap); err != nil {
			return fmt.Errorf("патчер: не удалось прочитать %s: %w", domMapRel, err)
		}
		if err := writeDOMMap(tx, domMap, finalBlocks, nil); err != nil {
			return err
		}
		var buf bytes.Buffer
		if err := html.Render(&buf, root); err != nil {
			return err
		}
		return tx.WriteFile(filepath.Join(storage.DirWorking, "index.html"), buf.Bytes(), 0o644)
	})
}

// RemoveBlock удаляет блок sf-blk-XXX из рабочей копии (детерминированная
// операция Шага 21: панель правки блока): блок отсоединяется от родителя,
// карта блоков пересобирается (запись удалённого блока исчезает), index.html
// перезаписывается. Одна атомарная транзакция storage.Mutate под контролем
// baseRev (ErrRevisionConflict при устаревшем снимке); снимок ревизии до
// правки — основа Undo (восстанавливает блок целиком).
func (d *DirectEditor) RemoveBlock(projectID string, baseRev int, blockID string) error {
	if d == nil || d.Mgr == nil {
		return errors.New("патчер: не задан менеджер хранилища")
	}
	if baseRev < 1 {
		return fmt.Errorf("патчер: base_rev %d обязан быть >= 1", baseRev)
	}
	if !blockIDRe.MatchString(blockID) {
		return fmt.Errorf("патчер: некорректный ID блока %q (ожидался sf-blk-XXX)", blockID)
	}
	return d.mutateEdit(projectID, baseRev, "remove_block", func(projDir string, tx *storage.Tx, root *html.Node) error {
		blocks, err := collectBlocks(root)
		if err != nil {
			return err
		}
		el := findBlockByID(blocks, blockID)
		if el == nil {
			return fmt.Errorf("%w: %s отсутствует в %s/index.html", ErrBlockNotFound, blockID, storage.DirWorking)
		}
		if el.Parent == nil {
			return fmt.Errorf("патчер: remove_block для %s: блок не имеет родителя", blockID)
		}
		el.Parent.RemoveChild(el)
		finalBlocks, err := collectBlocks(root)
		if err != nil {
			return err
		}
		var domMap indexer.DOMMap
		if err := tx.ReadJSON(domMapRel, &domMap); err != nil {
			return fmt.Errorf("патчер: не удалось прочитать %s: %w", domMapRel, err)
		}
		if err := writeDOMMap(tx, domMap, finalBlocks, nil); err != nil {
			return err
		}
		var buf bytes.Buffer
		if err := html.Render(&buf, root); err != nil {
			return err
		}
		return tx.WriteFile(filepath.Join(storage.DirWorking, "index.html"), buf.Bytes(), 0o644)
	})
}

// ConfirmFact подтверждает факт в facts.json (verified=true): замена донорских
// данных считается подтверждением по регламенту аудитора Шагов 11/15; Deploy
// Gate Шага 26 блокирует публикацию неподтверждённых фактов.
func (d *DirectEditor) ConfirmFact(projectID string, baseRev int, factID string) error {
	return d.mutateFacts(projectID, baseRev, "confirm_fact", func(facts *storage.FactRegistry) error {
		for i := range facts.Facts {
			if facts.Facts[i].ID == factID {
				facts.Facts[i].Verified = true
				return nil
			}
		}
		return fmt.Errorf("патчер: факт %q отсутствует в %s", factID, storage.FileFactRegistry)
	})
}

// DeleteFact удаляет факт из facts.json (устаревшая лицензия, чужой отзыв и
// т.п., не подлежащие переносу).
func (d *DirectEditor) DeleteFact(projectID string, baseRev int, factID string) error {
	return d.mutateFacts(projectID, baseRev, "delete_fact", func(facts *storage.FactRegistry) error {
		for i := range facts.Facts {
			if facts.Facts[i].ID == factID {
				facts.Facts = append(facts.Facts[:i], facts.Facts[i+1:]...)
				return nil
			}
		}
		return fmt.Errorf("патчер: факт %q отсутствует в %s", factID, storage.FileFactRegistry)
	})
}

// mutateEdit — общий каркас прямой DOM-правки: проверка base_rev до транзакции,
// чтение и парсинг working/index.html, вызов правки — всё внутри одной
// атомарной транзакции storage.Mutate (снимок ревизии + WAL). Ревизия
// перепроверяется и внутри транзакции (защита от гонки). При любой ошибке
// состояние проекта не меняется.
func (d *DirectEditor) mutateEdit(projectID string, baseRev int, kind string, fn func(projDir string, tx *storage.Tx, root *html.Node) error) error {
	if err := d.checkBaseRev(projectID, baseRev); err != nil {
		return err
	}
	return d.Mgr.Mutate(projectID, kind, func(tx *storage.Tx) error {
		if err := d.checkBaseRev(projectID, baseRev); err != nil {
			return err
		}
		root, projDir, err := readWorkingDOM(d.Mgr, projectID)
		if err != nil {
			return err
		}
		return fn(projDir, tx, root)
	})
}

// mutateFacts — общий каркас прямой правки facts.json под контролем base_rev.
func (d *DirectEditor) mutateFacts(projectID string, baseRev int, kind string, fn func(facts *storage.FactRegistry) error) error {
	if err := d.checkBaseRev(projectID, baseRev); err != nil {
		return err
	}
	return d.Mgr.Mutate(projectID, kind, func(tx *storage.Tx) error {
		if err := d.checkBaseRev(projectID, baseRev); err != nil {
			return err
		}
		var facts storage.FactRegistry
		if err := tx.ReadJSON(storage.FileFactRegistry, &facts); err != nil {
			return fmt.Errorf("патчер: не удалось прочитать %s: %w", storage.FileFactRegistry, err)
		}
		if err := fn(&facts); err != nil {
			return err
		}
		return tx.WriteJSON(storage.FileFactRegistry, &facts)
	})
}

func (d *DirectEditor) checkBaseRev(projectID string, baseRev int) error {
	meta, err := d.Mgr.ReadMeta(projectID)
	if err != nil {
		return err
	}
	if baseRev != meta.Rev {
		return fmt.Errorf("%w: правка base_rev=%d, текущая ревизия проекта=%d", ErrRevisionConflict, baseRev, meta.Rev)
	}
	return nil
}

// readUploadedImage читает файл пользователя и проверяет, что это изображение
// PNG/JPEG/GIF/WEBP (по сигнатуре; GIF — дополнительно декодером стандартной
// библиотеки). Прочие типы (SVG, скрипты и т.п.) отклоняются до каких-либо
// изменений хранилища: превью блока не должно исполнять чужой код (XSS).
func readUploadedImage(srcPath string) ([]byte, string, error) {
	info, err := os.Stat(srcPath)
	if err != nil {
		return nil, "", fmt.Errorf("патчер: файл изображения недоступен: %w", err)
	}
	if info.IsDir() {
		return nil, "", fmt.Errorf("патчер: %q — каталог, ожидался файл изображения", srcPath)
	}
	if info.Size() > maxUploadSize {
		return nil, "", fmt.Errorf("патчер: размер изображения %d байт превышает лимит %d", info.Size(), maxUploadSize)
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return nil, "", fmt.Errorf("патчер: чтение изображения: %w", err)
	}
	switch {
	case hasPNGSignature(data):
		return data, "image/png", nil
	case hasJPEGSignature(data):
		return data, "image/jpeg", nil
	case hasGIFFlag(data):
		if _, err := gif.DecodeConfig(bytes.NewReader(data)); err == nil {
			return data, "image/gif", nil
		}
	case hasWebPSignature(data):
		return data, "image/webp", nil
	}
	return nil, "", fmt.Errorf("патчер: файл %q не является изображением PNG/JPEG/GIF/WEBP", srcPath)
}

func hasPNGSignature(d []byte) bool {
	return len(d) >= 8 && string(d[:8]) == "\x89PNG\r\n\x1a\n"
}

func hasJPEGSignature(d []byte) bool {
	return len(d) >= 3 && d[0] == 0xFF && d[1] == 0xD8 && d[2] == 0xFF
}

func hasGIFFlag(d []byte) bool {
	return len(d) >= 6 && (string(d[:6]) == "GIF87a" || string(d[:6]) == "GIF89a")
}

// hasWebPSignature проверяет сигнатуру контейнера RIFF/WEBP: «RIFF» + размер
// + «WEBP» на смещении 8 (Шаг 21a: загрузка WEBP в панель инспектора).
func hasWebPSignature(d []byte) bool {
	return len(d) >= 12 && string(d[:4]) == "RIFF" && string(d[8:12]) == "WEBP"
}

// attachImage подключает изображение к блоку: у <img> (включая сам блок)
// обновляет src, у контейнера — задаёт/обновляет background-image в inline-стиле.
func attachImage(el *html.Node, relURL string) error {
	if img := findImg(el); img != nil {
		setAttrVal(img, "src", relURL)
		return nil
	}
	style := getAttrVal(el, "style")
	decl := "background-image: url(" + relURL + ")"
	if style == "" {
		setAttrVal(el, "style", decl)
		return nil
	}
	if idx := strings.Index(style, "background-image"); idx >= 0 {
		end := strings.Index(style[idx:], ";")
		if end < 0 {
			end = len(style)
		} else {
			end += idx + 1
		}
		setAttrVal(el, "style", strings.TrimSpace(style[:idx]+decl+";"+strings.TrimSpace(style[end:])))
		return nil
	}
	setAttrVal(el, "style", strings.TrimSpace(style)+"; "+decl)
	return nil
}

func findImg(el *html.Node) *html.Node {
	if strings.EqualFold(el.Data, "img") {
		return el
	}
	var found *html.Node
	var walk func(*html.Node) bool
	walk = func(n *html.Node) bool {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode {
				continue
			}
			if strings.EqualFold(c.Data, "img") {
				found = c
				return true
			}
			if walk(c) {
				return true
			}
		}
		return false
	}
	walk(el)
	return found
}

func getAttrVal(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// upsertAssetRegistry добавляет/обновляет запись файла в assets.json:
// origin=user_uploaded, MIME, размер и SHA256. Деплой-гейт Шага 26 блокирует
// публикацию только donor_unverified; пользовательские загрузки в него не попадают.
func upsertAssetRegistry(tx *storage.Tx, relPath, mimeName string, size int64, sha string) error {
	var reg storage.AssetRegistry
	if err := tx.ReadJSON(storage.FileAssetRegistry, &reg); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("патчер: чтение %s: %w", storage.FileAssetRegistry, err)
	}
	entry := storage.Asset{Path: relPath, Origin: storage.OriginUserUploaded, MIMEType: mimeName, Size: size, SHA256: sha}
	for i := range reg.Assets {
		if reg.Assets[i].Path == relPath {
			reg.Assets[i] = entry
			return tx.WriteJSON(storage.FileAssetRegistry, &reg)
		}
	}
	reg.Assets = append(reg.Assets, entry)
	return tx.WriteJSON(storage.FileAssetRegistry, &reg)
}

// updateBlockTextInMap обновляет текстовый фрагмент блока в dom_map.json
// (порядок блоков прямой правкой текста не меняется).
func updateBlockTextInMap(tx *storage.Tx, blockID, text string) error {
	var dm indexer.DOMMap
	if err := tx.ReadJSON(domMapRel, &dm); err != nil {
		return fmt.Errorf("патчер: не удалось прочитать %s: %w", domMapRel, err)
	}
	for i := range dm.Blocks {
		if dm.Blocks[i].ID == blockID {
			dm.Blocks[i].Text = text
			break
		}
	}
	return tx.WriteJSON(domMapRel, &dm)
}

// removeCSSRuleProp удаляет свойство из правила блока custom_overrides.css;
// если правило становится пустым — удаляет его целиком.
func removeCSSRuleProp(css, blockID, prop string) string {
	sel := "." + blockID
	ruleRe := regexp.MustCompile(`(?s)` + regexp.QuoteMeta(sel) + `\s*\{[^}]*\}`)
	loc := ruleRe.FindStringIndex(css)
	if loc == nil {
		return css
	}
	rule := css[loc[0]:loc[1]]
	open := strings.Index(rule, "{")
	body := rule[open+1 : len(rule)-1]
	var lines []string
	for _, ln := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), prop+":") {
			continue
		}
		lines = append(lines, ln)
	}
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		// Правило пустое: удаляем его вместе с окружающими пробельными символами.
		start, end := loc[0], loc[1]
		for start > 0 && isCSSSpace(css[start-1]) {
			start--
		}
		for end < len(css) && isCSSSpace(css[end]) {
			end++
		}
		return css[:start] + css[end:]
	}
	newRule := sel + " {\n" + strings.Join(lines, "\n") + "\n}"
	return css[:loc[0]] + newRule + css[loc[1]:]
}

func isCSSSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func safeDisplayValue(v string) bool {
	switch v {
	case "none", "block", "inline", "inline-block", "flex", "grid":
		return true
	}
	return false
}
