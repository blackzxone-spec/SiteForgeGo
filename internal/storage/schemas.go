// Package storage — транзакционное хранилище проектов SiteForge Go:
// строгие JSON-схемы данных, атомарная запись (temp + Sync + Rename),
// монотонные ревизии, снимки Undo/Redo и журнал операций wal.jsonl
// (Шаг 03, CRITICAL_REQUIREMENTS.md §6, SPEC_v3.md §4–5).
//
// Пакет рассчитан на последовательное выполнение операций: параллельное
// мутирование одного проекта не предусмотрено (планировщик Шага 18
// сериализует фоновые задачи).
package storage

// Имена поддиректорий проекта (SPEC_v3.md §1, Шаг 03).
const (
	DirDonor     = "donor"     // неизменяемый эталон донора
	DirWorking   = "working"   // рабочая копия проекта
	DirSnapshots = "snapshots" // снимки ревизий rev_<N>/
	DirExports   = "exports"   // продакшн-сборки
)

// Имена JSON-документов проекта.
const (
	FileProjectMeta   = "project.json"
	FileURLMap        = "urlmap.json"
	FileAssetRegistry = "assets.json"
	FileFactRegistry  = "facts.json"
	FileWAL           = "wal.jsonl"
)

// Типы записей журнала операций (wal.jsonl).
const (
	WALopMutate  = "mutate"
	WALopUndo    = "undo"
	WALopRedo    = "redo"
	WALopRecover = "recover"
)

// Происхождение ассета в реестре assets.json (SPEC_v3.md §4.2).
// Deploy Gate (Шаг 26) блокирует публикацию при наличии donor_unverified.
const (
	OriginDonorUnverified = "donor_unverified"
	OriginUserUploaded    = "user_uploaded"
	OriginSafePlaceholder = "safe_placeholder"
)

// Типы фактов в реестре facts.json (SPEC_v3.md §5.3). Базовый набор заполняет
// сканер Шага 11; контактные данные, внешние ссылки и чужие формы добавлены
// тем же аудитом (internal/indexer/auditor.go).
const (
	FactKindNumber  = "number"
	FactKindStat    = "stat"
	FactKindLicense = "license"
	FactKindINN     = "inn"
	FactKindOGRN    = "ogrn"
	FactKindAward   = "award"
	FactKindReview  = "review"

	FactKindPhone   = "phone"
	FactKindEmail   = "email"
	FactKindAddress = "address"
	FactKindLink    = "link"
	FactKindForm    = "form"
	FactKindLegal   = "legal" // юридическая форма с названием (ООО/ИП/АНО, Шаг 11)
)

// Разрешённые операции AI-патча (SPEC_v3.md §5.2). Белые списки полей
// проверяются патчером на Шаге 14.
const (
	OpSetText     = "set_text"
	OpSetStyle    = "set_style"
	OpSetAttr     = "set_attr"
	OpRemoveBlock = "remove_block"
	OpMoveBlock   = "move_block"
)

// ProjectMeta — project.json: метаданные проекта и текущая ревизия.
type ProjectMeta struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	SourceURL string `json:"source_url"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	// Rev — монотонно растущий номер ревизии; патч отклоняется при
	// несовпадении base_rev (SPEC_v3.md §5.1).
	Rev int `json:"rev"`
}

// URLMap — urlmap.json: карта страниц проекта (Заполняется краулером Шага 17).
type URLMap struct {
	Pages []URLPage `json:"pages"`
}

// Статусы страниц urlmap.json (Шаг 17). Deploy Gate (Шаг 26) использует
// skipped_limit/external для проверки полноты автономной сборки.
const (
	URLStatusCaptured     = "captured"      // страница обойдена и скопирована в working/
	URLStatusSkippedLimit = "skipped_limit" // внутренняя страница вне лимита обхода (страницы/глубина)
	URLStatusExternal     = "external"      // ссылка на сторонний origin (не клонируется)
)

// URLPage — одна страница карты маршрутов (Шаг 17).
type URLPage struct {
	// OriginalURL — нормализованный URL донора (после редиректов;
	// UTM-метки отброшены, якорь страницы удалён — якоря живут в ссылках).
	OriginalURL string `json:"original_url"`
	// LocalFile — путь проекта (от корня проекта): файл рабочей копии
	// (например, "working/about.html"); пусто для external/skipped_limit.
	LocalFile string `json:"local_file,omitempty"`
	// SEOSlug — человекочитаемый слаг страницы (Шаг 24: редактируемый URL);
	// пуст для external/skipped_limit.
	SEOSlug string `json:"seo_slug,omitempty"`
	// Status — captured | skipped_limit | external.
	Status string `json:"status"`
	// Title — <title> захваченной страницы.
	Title string `json:"title,omitempty"`
}

// AssetRegistry — assets.json: реестр локализованных ресурсов (SPEC_v3.md §4.2).
type AssetRegistry struct {
	Assets []Asset `json:"assets"`
}

// Asset — один локализованный ресурс.
type Asset struct {
	Path     string `json:"path"` // относительный путь в проекте
	Origin   string `json:"origin"`
	URL      string `json:"url,omitempty"`       // исходный URL донора
	MIMEType string `json:"mime_type,omitempty"` //
	Size     int64  `json:"size,omitempty"`      // байты
	SHA256   string `json:"sha256,omitempty"`    // контрольная сумма
}

// FactRegistry — facts.json: реестр фактов донора (SPEC_v3.md §5.3).
// Deploy Gate (Шаг 26) блокирует публикацию при неподтверждённых фактах.
type FactRegistry struct {
	Facts []Fact `json:"facts"`
}

// Fact — один факт/лицензия/отзыв, выявленный сканером Шага 11.
type Fact struct {
	ID       string `json:"id"` // sf-fact-001
	BlockID  string `json:"block_id,omitempty"`
	Kind     string `json:"kind"`
	Text     string `json:"text"`
	Verified bool   `json:"verified"`
}

// PatchDocument — patch.json: документ AI-патча (SPEC_v3.md §5.1).
// Модель возвращает только JSON-операции; сырой HTML запрещён.
type PatchDocument struct {
	BaseRev int       `json:"base_rev"`
	Ops     []PatchOp `json:"ops"`
}

// PatchOp — одна операция патча над блоком sf-blk-XXX.
type PatchOp struct {
	ID    string `json:"id"` // sf-blk-XXX
	Op    string `json:"op"`
	Text  string `json:"text,omitempty"`  // set_text
	Prop  string `json:"prop,omitempty"`  // set_style
	Value string `json:"value,omitempty"` // set_style / set_attr
	Index *int   `json:"index,omitempty"` // move_block
}

// WALEntry — запись журнала операций wal.jsonl (одна JSON-строка на операцию).
type WALEntry struct {
	TS       string `json:"ts"`
	Op       string `json:"op"`
	Rev      int    `json:"rev"` // ревизия после операции
	PrevRev  int    `json:"prev_rev,omitempty"`
	Snapshot string `json:"snapshot,omitempty"` // rev_<N>, предшествующий состоянию
	Note     string `json:"note,omitempty"`
}
