// Тесты прямых детерминированных правок (Шаг 16): загрузка изображения с
// обновлением assets.json (origin=user_uploaded), прямая смена HEX-цвета,
// текст блока через токенайзер маркеров, скрытие/показ, перемещение секций,
// подтверждение/удаление фактов. Zero-Mock: реальные файлы реального
// хранилища storage.Manager, без заглушек и моков; каждая проверка отката
// подтверждает неизменность состояния проекта при ошибке.
package patcher

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"siteforge/internal/indexer"
	"siteforge/internal/storage"
)

// directHTML — рабочая копия с четырьмя блоками: sf-blk-001 (секция с inline-тегами),
// sf-blk-002 (<img> с донорским src), sf-blk-003 (контейнер без img — цель для
// background-image), sf-blk-004 (абзац).
const directHTML = `<!DOCTYPE html>
<html><head><title>Тест</title></head>
<body>
<section class="sf-blk-001"><h2>Заголовок</h2><p>Текст <span class="hl">важный</span> и <strong>жирный</strong></p></section>
<div class="sf-blk-002"><img src="donor.jpg" alt="Фото донора"></div>
<div class="sf-blk-003" style="height:200px">Герой-блок</div>
<p class="sf-blk-004">Абзац</p>
</body></html>
`

// newDirectProject создаёт проект с directHTML и картой блоков на реальном
// хранилище; возвращает менеджер и ID проекта.
func newDirectProject(t *testing.T) (*storage.Manager, string) {
	t.Helper()
	m := storage.NewManagerAt(t.TempDir())
	const id = "proj"
	if _, err := m.Init(id, "Тест", "https://example.invalid/"); err != nil {
		t.Fatalf("Init: %v", err)
	}
	domMap := indexer.DOMMap{Blocks: []indexer.Block{
		{ID: "sf-blk-001", Type: indexer.TypeSection, Tag: "section", Path: "html[1]/body[1]/section[1]", Text: "Заголовок Текст важный и жирный"},
		{ID: "sf-blk-002", Type: indexer.TypeImage, Tag: "div", Path: "html[1]/body[1]/div[1]"},
		{ID: "sf-blk-003", Type: indexer.TypeHero, Tag: "div", Path: "html[1]/body[1]/div[2]"},
		{ID: "sf-blk-004", Type: indexer.TypeText, Tag: "p", Path: "html[1]/body[1]/p[1]", Text: "Абзац"},
	}}
	err := m.Mutate(id, "build_working", func(tx *storage.Tx) error {
		if err := tx.WriteFile(filepath.Join(storage.DirWorking, "index.html"), []byte(directHTML), 0o644); err != nil {
			return err
		}
		return tx.WriteJSON("dom_map.json", &domMap)
	})
	if err != nil {
		t.Fatalf("Mutate(build_working): %v", err)
	}
	return m, id
}

// writeTestImage пишет файл изображения указанного типа (PNG/GIF) и возвращает путь.
func writeTestImage(t *testing.T, kind string) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	var err error
	switch kind {
	case "png":
		err = png.Encode(&buf, img)
	case "gif":
		err = gif.Encode(&buf, img, &gif.Options{NumColors: 2})
	default:
		t.Fatalf("неизвестный тип изображения %q", kind)
	}
	if err != nil {
		t.Fatalf("кодирование тестового изображения: %v", err)
	}
	path := filepath.Join(t.TempDir(), "photo."+kind)
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("запись тестового изображения: %v", err)
	}
	return path
}

func readAssetRegistry(t *testing.T, m *storage.Manager, id string) storage.AssetRegistry {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(m.ProjectDir(id), storage.FileAssetRegistry))
	if err != nil {
		t.Fatalf("чтение assets.json: %v", err)
	}
	var reg storage.AssetRegistry
	if err := json.Unmarshal(data, &reg); err != nil {
		t.Fatalf("разбор assets.json: %v", err)
	}
	return reg
}

func readFactRegistry(t *testing.T, m *storage.Manager, id string) storage.FactRegistry {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(m.ProjectDir(id), storage.FileFactRegistry))
	if err != nil {
		t.Fatalf("чтение facts.json: %v", err)
	}
	var reg storage.FactRegistry
	if err := json.Unmarshal(data, &reg); err != nil {
		t.Fatalf("разбор facts.json: %v", err)
	}
	return reg
}

// seedFacts записывает тестовый facts.json в проект.
func seedFacts(t *testing.T, m *storage.Manager, id string, facts ...storage.Fact) {
	t.Helper()
	err := m.Mutate(id, "seed_facts", func(tx *storage.Tx) error {
		return tx.WriteJSON(storage.FileFactRegistry, &storage.FactRegistry{Facts: facts})
	})
	if err != nil {
		t.Fatalf("посев facts.json: %v", err)
	}
}

// --- Загрузка изображения ---------------------------------------------------

func TestUploadImagePNG(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)
	src := writeTestImage(t, "png")

	rel, err := d.UploadImage(id, rev, "sf-blk-002", src)
	if err != nil {
		t.Fatalf("UploadImage: %v", err)
	}
	if !strings.HasPrefix(rel, "working/assets/img/sf-blk-002-") || !strings.HasSuffix(rel, ".png") {
		t.Errorf("путь записи реестра = %q, ожидался working/assets/img/sf-blk-002-<hash>.png", rel)
	}
	// Файл на диске.
	onDisk, err := os.ReadFile(filepath.Join(m.ProjectDir(id), rel))
	if err != nil {
		t.Fatalf("файл изображения не записан: %v", err)
	}
	srcData, _ := os.ReadFile(src)
	if !bytes.Equal(onDisk, srcData) {
		t.Error("содержимое загруженного файла отличается от источника")
	}
	// src блока обновлён на относительный путь.
	html := string(readWorking(t, m, id, "index.html"))
	if !strings.Contains(html, `src="assets/img/sf-blk-002-`) || strings.Contains(html, "donor.jpg") {
		t.Errorf("src блока не обновлён: %s", html)
	}
	// Реестр assets.json: origin=user_uploaded, MIME, размер, SHA256.
	reg := readAssetRegistry(t, m, id)
	if len(reg.Assets) != 1 {
		t.Fatalf("записей в assets.json = %d, хочу 1: %+v", len(reg.Assets), reg.Assets)
	}
	a := reg.Assets[0]
	sum := sha256.Sum256(srcData)
	if a.Origin != storage.OriginUserUploaded || a.MIMEType != "image/png" ||
		a.Size != int64(len(srcData)) || a.SHA256 != hex.EncodeToString(sum[:]) || a.Path != rel {
		t.Errorf("запись реестра некорректна: %+v", a)
	}
	if currentRev(t, m, id) != rev+1 {
		t.Errorf("ревизия не инкрементирована: %d", currentRev(t, m, id))
	}
}

func TestUploadImageGIF(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)
	src := writeTestImage(t, "gif")

	rel, err := d.UploadImage(id, rev, "sf-blk-002", src)
	if err != nil {
		t.Fatalf("UploadImage(GIF): %v", err)
	}
	if !strings.HasSuffix(rel, ".gif") {
		t.Errorf("расширение = %q, хочу .gif", rel)
	}
	reg := readAssetRegistry(t, m, id)
	if len(reg.Assets) != 1 || reg.Assets[0].MIMEType != "image/gif" {
		t.Errorf("реестр некорректен: %+v", reg.Assets)
	}
}

func TestUploadImageBackground(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)
	src := writeTestImage(t, "png")

	if _, err := d.UploadImage(id, rev, "sf-blk-003", src); err != nil {
		t.Fatalf("UploadImage(фон): %v", err)
	}
	html := string(readWorking(t, m, id, "index.html"))
	if !strings.Contains(html, "background-image: url(assets/img/sf-blk-003-") {
		t.Errorf("background-image не добавлен: %s", html)
	}
	if !strings.Contains(html, "height:200px") {
		t.Error("существующий inline-стиль блока затерян")
	}
}

func TestUploadImageRejectsNonImage(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)
	// Файл с изображением в имени, но без сигнатуры PNG/JPEG/GIF.
	fake := filepath.Join(t.TempDir(), "photo.png")
	if err := os.WriteFile(fake, []byte("<script>alert(1)</script>"), 0o644); err != nil {
		t.Fatalf("запись фейкового файла: %v", err)
	}
	if _, err := d.UploadImage(id, rev, "sf-blk-002", fake); err == nil {
		t.Fatal("загрузка файла без сигнатуры изображения принята")
	}
	// Откат: состояние проекта не изменилось.
	if string(readWorking(t, m, id, "index.html")) != directHTML {
		t.Error("index.html изменён при отклонённой загрузке")
	}
	reg := readAssetRegistry(t, m, id)
	if len(reg.Assets) != 0 {
		t.Errorf("assets.json изменён при отклонённой загрузке: %+v", reg.Assets)
	}
	if currentRev(t, m, id) != rev {
		t.Error("ревизия изменена при отклонённой загрузке")
	}
}

func TestUploadImageRevisionConflict(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	src := writeTestImage(t, "png")
	rev := currentRev(t, m, id)
	if _, err := d.UploadImage(id, rev-1, "sf-blk-002", src); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("ожидался ErrRevisionConflict, получено: %v", err)
	}
	if string(readWorking(t, m, id, "index.html")) != directHTML {
		t.Error("index.html изменён при конфликте ревизий")
	}
}

func TestUploadImageBlockNotFound(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)
	src := writeTestImage(t, "png")
	if _, err := d.UploadImage(id, rev, "sf-blk-099", src); !errors.Is(err, ErrBlockNotFound) {
		t.Fatalf("ожидался ErrBlockNotFound, получено: %v", err)
	}
	if currentRev(t, m, id) != rev {
		t.Error("ревизия изменена при отсутствующем блоке")
	}
}

// --- Прямая смена цвета -----------------------------------------------------

func TestSetBlockColor(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)

	if err := d.SetBlockColor(id, rev, "sf-blk-002", "background-color", "#f97316"); err != nil {
		t.Fatalf("SetBlockColor: %v", err)
	}
	css := string(readWorking(t, m, id, "assets/css/custom_overrides.css"))
	if !strings.Contains(css, ".sf-blk-002 {") || !strings.Contains(css, "background-color: #f97316;") {
		t.Errorf("правило цвета не записано: %s", css)
	}
	if currentRev(t, m, id) != rev+1 {
		t.Error("ревизия не инкрементирована")
	}
	// Повторная правка того же свойства обновляет правило, не дублируя его.
	if err := d.SetBlockColor(id, rev+1, "sf-blk-002", "background-color", "#000000"); err != nil {
		t.Fatalf("SetBlockColor(повтор): %v", err)
	}
	css = string(readWorking(t, m, id, "assets/css/custom_overrides.css"))
	if strings.Count(css, ".sf-blk-002 {") != 1 || !strings.Contains(css, "background-color: #000000;") {
		t.Errorf("повторная правка продублировала правило: %s", css)
	}
}

func TestSetBlockColorRejects(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)

	cases := []struct{ prop, value string }{
		{"color", "red"},                         // не HEX
		{"color", "#12345"},                      // неверная длина
		{"color", "#fff url(x.png)"},             // конструкция вне HEX
		{"position", "#ffffff"},                  // свойство вне белого списка
		{"background-color", "#f97316;behavior"}, // запрещённая конструкция
	}
	for _, c := range cases {
		if err := d.SetBlockColor(id, rev, "sf-blk-002", c.prop, c.value); err == nil {
			t.Errorf("принята невалидная пара %s=%q", c.prop, c.value)
		}
	}
	if _, err := os.Stat(filepath.Join(m.ProjectDir(id), storage.DirWorking, "assets/css/custom_overrides.css")); !errors.Is(err, os.ErrNotExist) {
		t.Error("custom_overrides.css создан несмотря на отказ валидации")
	}
	if currentRev(t, m, id) != rev {
		t.Error("ревизия изменена при невалидных правках")
	}
}

// --- Прямая замена текста ---------------------------------------------------

func TestSetBlockTextDirect(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)

	if err := d.SetBlockText(id, rev, "sf-blk-001", "Новый <1>важный</1> и <2>жирный</2>"); err != nil {
		t.Fatalf("SetBlockText: %v", err)
	}
	html := string(readWorking(t, m, id, "index.html"))
	if !strings.Contains(html, "Новый <span") || !strings.Contains(html, "</strong>") {
		t.Errorf("маркеры не восстановлены в HTML: %s", html)
	}
	dm := readDOMMap(t, m, id)
	for _, b := range dm.Blocks {
		if b.ID == "sf-blk-001" && !strings.Contains(b.Text, "Новый важный и жирный") {
			t.Errorf("dom_map не обновлён: %q", b.Text)
		}
	}
}

func TestSetBlockTextBrokenMarkersRollback(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)

	before := readWorking(t, m, id, "index.html")
	if err := d.SetBlockText(id, rev, "sf-blk-001", "Текст с <9>незарегистрированным</9> маркером"); err == nil {
		t.Fatal("битый маркер принят прямой правкой")
	}
	if !bytes.Equal(before, readWorking(t, m, id, "index.html")) {
		t.Error("index.html изменён при отклонённой правке — частичная порча")
	}
	if currentRev(t, m, id) != rev {
		t.Error("ревизия изменена при отклонённой правке")
	}
}

// --- Скрытие / показ ---------------------------------------------------------

func TestHideShowBlock(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)

	if err := d.HideBlock(id, rev, "sf-blk-004"); err != nil {
		t.Fatalf("HideBlock: %v", err)
	}
	css := string(readWorking(t, m, id, "assets/css/custom_overrides.css"))
	if !strings.Contains(css, ".sf-blk-004 {") || !strings.Contains(css, "display: none;") {
		t.Errorf("display:none не записан: %s", css)
	}
	if err := d.ShowBlock(id, rev+1, "sf-blk-004"); err != nil {
		t.Fatalf("ShowBlock: %v", err)
	}
	css = string(readWorking(t, m, id, "assets/css/custom_overrides.css"))
	if strings.Contains(css, "display:") || strings.Contains(css, ".sf-blk-004 {") {
		t.Errorf("пустое правило не удалено после показа: %s", css)
	}
}

// --- Перемещение секций ------------------------------------------------------

func TestMoveSection(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)

	// sf-blk-004 (последний) на позицию вверх: порядок ... 004, 001...
	if err := d.MoveSection(id, rev, "sf-blk-004", -3); err != nil {
		t.Fatalf("MoveSection(-3): %v", err)
	}
	dm := readDOMMap(t, m, id)
	var order []string
	for _, b := range dm.Blocks {
		order = append(order, b.ID)
	}
	want := []string{"sf-blk-004", "sf-blk-001", "sf-blk-002", "sf-blk-003"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Errorf("порядок блоков = %v, хочу %v", order, want)
	}
	html := string(readWorking(t, m, id, "index.html"))
	if !strings.Contains(html, `<p class="sf-blk-004">`) {
		t.Errorf("HTML не содержит перемещённый блок: %s", html)
	}
}

func TestMoveSectionOutOfRangeRollback(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)

	before := readWorking(t, m, id, "index.html")
	if err := d.MoveSection(id, rev, "sf-blk-001", -1); err == nil {
		t.Fatal("перемещение за пределы диапазона принято")
	}
	if err := d.MoveSection(id, rev, "sf-blk-001", 0); err == nil {
		t.Fatal("нулевой offset принят")
	}
	if !bytes.Equal(before, readWorking(t, m, id, "index.html")) {
		t.Error("index.html изменён при отклонённом перемещении")
	}
	if currentRev(t, m, id) != rev {
		t.Error("ревизия изменена при отклонённом перемещении")
	}
}

// --- Факты -------------------------------------------------------------------

func TestConfirmAndDeleteFact(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	seedFacts(t, m, id,
		storage.Fact{ID: "sf-fact-001", Kind: storage.FactKindLicense, Text: "Лицензия 1234", BlockID: "sf-blk-001"},
		storage.Fact{ID: "sf-fact-002", Kind: storage.FactKindPhone, Text: "+7 000 000-00-00"},
	)
	rev := currentRev(t, m, id)

	if err := d.ConfirmFact(id, rev, "sf-fact-001"); err != nil {
		t.Fatalf("ConfirmFact: %v", err)
	}
	reg := readFactRegistry(t, m, id)
	if !reg.Facts[0].Verified {
		t.Error("факт не подтверждён")
	}
	if err := d.DeleteFact(id, rev+1, "sf-fact-002"); err != nil {
		t.Fatalf("DeleteFact: %v", err)
	}
	reg = readFactRegistry(t, m, id)
	if len(reg.Facts) != 1 || reg.Facts[0].ID != "sf-fact-001" {
		t.Errorf("факт не удалён: %+v", reg.Facts)
	}
}

func TestFactErrorsRollback(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	seedFacts(t, m, id, storage.Fact{ID: "sf-fact-001", Kind: storage.FactKindPhone, Text: "+7 000 000-00-00"})
	rev := currentRev(t, m, id)

	before, _ := os.ReadFile(filepath.Join(m.ProjectDir(id), storage.FileFactRegistry))
	if err := d.ConfirmFact(id, rev, "sf-fact-999"); err == nil {
		t.Error("подтверждение отсутствующего факта принято")
	}
	if err := d.DeleteFact(id, rev, "sf-fact-999"); err == nil {
		t.Error("удаление отсутствующего факта принято")
	}
	if err := d.ConfirmFact(id, rev-1, "sf-fact-001"); !errors.Is(err, ErrRevisionConflict) {
		t.Errorf("ожидался ErrRevisionConflict, получено: %v", err)
	}
	after, _ := os.ReadFile(filepath.Join(m.ProjectDir(id), storage.FileFactRegistry))
	if !bytes.Equal(before, after) {
		t.Error("facts.json изменён при отклонённых операциях")
	}
	if currentRev(t, m, id) != rev {
		t.Error("ревизия изменена при отклонённых операциях")
	}
}

// --- Удаление блока (Шаг 21a) ------------------------------------------------

func TestRemoveBlock(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)

	if err := d.RemoveBlock(id, rev, "sf-blk-002"); err != nil {
		t.Fatalf("RemoveBlock: %v", err)
	}
	html := string(readWorking(t, m, id, "index.html"))
	if strings.Contains(html, "sf-blk-002") {
		t.Errorf("удалённый блок остался в index.html: %s", html)
	}
	if !strings.Contains(html, "sf-blk-001") || !strings.Contains(html, "sf-blk-004") {
		t.Errorf("соседние блоки затронуты удалением: %s", html)
	}
	dm := readDOMMap(t, m, id)
	for _, b := range dm.Blocks {
		if b.ID == "sf-blk-002" {
			t.Error("запись удалённого блока осталась в dom_map.json")
		}
	}
	if currentRev(t, m, id) != rev+1 {
		t.Errorf("ревизия = %d, хочу %d", currentRev(t, m, id), rev+1)
	}
	// Undo восстанавливает блок целиком (снимок до правки).
	if err := m.Undo(id); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if !strings.Contains(string(readWorking(t, m, id, "index.html")), "sf-blk-002") {
		t.Error("Undo не восстановил удалённый блок")
	}
}

func TestRemoveBlockErrors(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)

	before := readWorking(t, m, id, "index.html")
	if err := d.RemoveBlock(id, rev-1, "sf-blk-001"); !errors.Is(err, ErrRevisionConflict) {
		t.Errorf("ожидался ErrRevisionConflict, получено: %v", err)
	}
	if err := d.RemoveBlock(id, rev, "sf-blk-099"); !errors.Is(err, ErrBlockNotFound) {
		t.Errorf("ожидался ErrBlockNotFound, получено: %v", err)
	}
	if err := d.RemoveBlock(id, rev, "sf-blk-9"); err == nil {
		t.Error("принят некорректный ID блока")
	}
	if !bytes.Equal(before, readWorking(t, m, id, "index.html")) {
		t.Error("index.html изменён при отклонённых операциях")
	}
	if currentRev(t, m, id) != rev {
		t.Error("ревизия изменена при отклонённых операциях")
	}
}

// --- Загрузка WEBP и отказ SVG (Шаг 21a) -------------------------------------

func TestUploadImageWebP(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)
	// Синтетический WEBP: контейнер RIFF + «WEBP» (достаточно сигнатуры).
	src := filepath.Join(t.TempDir(), "photo.webp")
	webp := append([]byte("RIFF"), make([]byte, 4)...)
	webp = append(webp, []byte("WEBPVP8 ")...)
	webp = append(webp, make([]byte, 16)...)
	if err := os.WriteFile(src, webp, 0o644); err != nil {
		t.Fatalf("запись тестового WEBP: %v", err)
	}
	rel, err := d.UploadImage(id, rev, "sf-blk-002", src)
	if err != nil {
		t.Fatalf("UploadImage(webp): %v", err)
	}
	if !strings.HasSuffix(rel, ".webp") {
		t.Errorf("путь %q не имеет расширения .webp", rel)
	}
	reg := readAssetRegistry(t, m, id)
	if len(reg.Assets) != 1 || reg.Assets[0].MIMEType != "image/webp" || reg.Assets[0].Origin != storage.OriginUserUploaded {
		t.Errorf("реестр ассетов некорректен: %+v", reg.Assets)
	}
}

func TestUploadImageRejectsSVG(t *testing.T) {
	m, id := newDirectProject(t)
	d := NewDirectEditor(m)
	rev := currentRev(t, m, id)
	// SVG со скриптом: XSS-вектор в превью обязан отклоняться по magic bytes.
	src := filepath.Join(t.TempDir(), "evil.svg")
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"><script>alert(2)</script></svg>`)
	if err := os.WriteFile(src, svg, 0o644); err != nil {
		t.Fatalf("запись тестового SVG: %v", err)
	}
	if _, err := d.UploadImage(id, rev, "sf-blk-002", src); err == nil {
		t.Fatal("SVG-файл принят как изображение")
	}
	if string(readWorking(t, m, id, "index.html")) != directHTML {
		t.Error("index.html изменён при отклонённой загрузке SVG")
	}
	if currentRev(t, m, id) != rev {
		t.Error("ревизия изменена при отклонённой загрузке SVG")
	}
}
