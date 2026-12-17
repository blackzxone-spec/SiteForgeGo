package scraper

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"

	"siteforge/internal/storage"
)

// DefaultCaptureTimeout — общий предел полного цикла захвата
// (браузер + загрузка + стабилизация + скролл + скриншоты + запись).
const DefaultCaptureTimeout = 120 * time.Second

// CaptureOptions — параметры полного цикла захвата донора.
type CaptureOptions struct {
	// URL — адрес сайта-донора (только http/https).
	URL string

	// OutDir — корень проекта; артефакты пишутся в <OutDir>/donor/.
	OutDir string

	// Browser — параметры запуска браузера.
	Browser BrowserOptions

	// Viewport — вьюпорт desktop-прохода; нулевой → DesktopViewport.
	// Mobile-прогон всегда выполняет MobileViewport (390x844).
	Viewport Viewport

	// Timeout — общий предел цикла; 0 → DefaultCaptureTimeout.
	Timeout time.Duration
}

// SheetDump — выгрузка одной таблицы стилей: document.styleSheets или
// document.adoptedStyleSheets (constructable stylesheets, CSS-in-JS).
type SheetDump struct {
	// Href — href таблицы стилей; пусто для inline/adopted.
	Href string `json:"href"`

	// Source — источник: document или adopted.
	Source string `json:"source"`

	// Rules — cssText правил верхнего уровня (cssText групповых правил
	// @media/@supports уже включает вложенные — дублей нет).
	Rules []string `json:"rules"`

	// Error — ошибка доступа (cross-origin CSSOM и т.п.); правила не читались.
	Error string `json:"error,omitempty"`
}

// CaptureResult — артефакты захвата донора.
type CaptureResult struct {
	// FinalHTML — отрендеренный DOM (document.documentElement.outerHTML)
	// после стабилизации сети и прогона скролла.
	FinalHTML string

	// Sheets — выгрузка всех таблиц стилей (документ + adopted).
	Sheets []SheetDump

	// CSSOM — содержимое синтетического файла cssom_extracted.css.
	CSSOM string

	// APIResponses — перехваченные fetch/XHR ответы (закрытые JSON API).
	APIResponses []CapturedResponse

	// ScreenshotDesktop / ScreenshotMobile — PNG контрольных скриншотов
	// вровень с вьюпортом: desktop 1440x900, mobile 390x844 (детерминированный
	// размер для визуальной сверки; полный DOM сохранён в page.html).
	ScreenshotDesktop []byte
	ScreenshotMobile  []byte

	// WrittenPaths — относительные пути записанных артефактов (от OutDir);
	// заполняется Capture после WriteArtifacts.
	WrittenPaths []string

	// Warnings — некритичные сбои фаз очистки (закрытие браузера, снятие
	// инъекции API): артефакты при этом сохранены, но вызывающий код обязан
	// показать предупреждения пользователю.
	Warnings []string
}

// scrollScript — JS плавной прокрутки до низа страницы для триггера ленивой
// загрузки (IntersectionObserver, data-src). Ограничение итераций защищает от
// бесконечного роста document.body.scrollHeight при ленивой подгрузке.
const scrollScript = `async () => {
  const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
  const viewportHeight = window.innerHeight || 800;
  const step = Math.max(Math.floor(viewportHeight * 0.75), 200);
  const maxScroll = () => Math.max(document.body.scrollHeight - viewportHeight, 0);
  let y = 0;
  for (let i = 0; i < 60 && y < maxScroll(); i++) {
    y += step;
    window.scrollTo(0, y);
    await sleep(150);
  }
  window.scrollTo(0, maxScroll());
  await sleep(400);
  window.scrollTo(0, 0);
  await sleep(200);
  return true;
}`

// cssomScript — JS выгрузки всех правил document.styleSheets и
// document.adoptedStyleSheets (включая правила, добавленные insertRule и
// CSS-in-JS, отсутствующие в исходном HTML). Cross-origin таблицы
// возвращаются с полем error вместо правил. Результат — JSON-строка.
const cssomScript = `() => {
  const dumpSheet = (sheet, source) => {
    const entry = { href: sheet.href || "", source: source, rules: [], error: "" };
    let rules;
    try {
      rules = sheet.cssRules;
    } catch (e) {
      entry.error = String((e && e.message) || e);
      return entry;
    }
    for (const rule of rules) {
      try {
        entry.rules.push(rule.cssText);
      } catch (e) {
        entry.error = String((e && e.message) || e);
      }
    }
    return entry;
  };
  const out = [];
  for (const sheet of document.styleSheets) out.push(dumpSheet(sheet, "document"));
  const adopted = document.adoptedStyleSheets || [];
  for (const sheet of adopted) out.push(dumpSheet(sheet, "adopted"));
  return JSON.stringify(out);
}`

// apiExtractScript — JS выгрузки накопленного window.__siteforgeApiCapture.
const apiExtractScript = `() => JSON.stringify(window.__siteforgeApiCapture || [])`

// domExtractScript — JS выгрузки отрендеренного DOM.
const domExtractScript = `() => document.documentElement.outerHTML`

// Capture выполняет полный цикл захвата донора (Шаг 07):
// запуск браузера → инъекция перехвата API → загрузка страницы →
// стабилизация сети → плавный скролл → выгрузка DOM/CSSOM/API →
// скриншоты desktop (1440x900) и mobile (390x844) → запись артефактов
// в <OutDir>/donor/. Контекст ограничивает все фазы. Некритичные сбои
// очистки попадают в CaptureResult.Warnings.
func Capture(ctx context.Context, opts CaptureOptions) (result *CaptureResult, err error) {
	if err := validateCaptureOptions(opts); err != nil {
		return nil, err
	}
	if opts.Viewport.Width == 0 && opts.Viewport.Height == 0 {
		opts.Viewport = DesktopViewport
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultCaptureTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	session, err := NewSession(ctx, opts.Browser)
	if err != nil {
		return nil, err
	}
	defer func() {
		// Ошибку закрытия не отбрасываем: артефакты уже сохранены, но
		// пользователь обязан узнать о сбое очистки (возможный зомби-процесс).
		if closeErr := session.Close(); closeErr != nil && err == nil && result != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("закрытие сессии браузера: %v", closeErr))
		}
	}()

	page := session.Page().Context(ctx)

	// Инъекция перехвата fetch/XHR — до навигации (EvalOnNewDocument).
	removeCapture, err := page.EvalOnNewDocument(apiCaptureScriptWithLimit())
	if err != nil {
		return nil, fmt.Errorf("scraper: инъекция перехвата API: %w", err)
	}

	result, err = runCapturePhases(ctx, page, opts)
	if err != nil {
		return nil, err
	}

	// Снятие инъекции после выгрузки: при ошибке инъекция живёт до закрытия
	// страницы, но предупреждение обязательно (Zero-Mock: без молчаливых отбросов).
	if removeCapture != nil {
		if removeErr := removeCapture(); removeErr != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("снятие инъекции API: %v", removeErr))
		}
	}

	written, err := WriteArtifacts(opts.OutDir, result)
	if err != nil {
		return nil, err
	}
	result.WrittenPaths = written
	return result, nil
}

// validateCaptureOptions проверяет вход CaptureOptions до запуска браузера.
func validateCaptureOptions(opts CaptureOptions) error {
	if strings.TrimSpace(opts.URL) == "" {
		return fmt.Errorf("scraper: не задан URL донора")
	}
	u, err := url.Parse(opts.URL)
	if err != nil {
		return fmt.Errorf("scraper: некорректный URL %q: %w", opts.URL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scraper: допустимы только http/https, получена схема %q", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("scraper: URL без хоста: %q", opts.URL)
	}
	if strings.TrimSpace(opts.OutDir) == "" {
		return fmt.Errorf("scraper: не задан каталог проекта (OutDir)")
	}
	return nil
}

// runCapturePhases выполняет фазы захвата на уже открытой странице.
func runCapturePhases(ctx context.Context, page *rod.Page, opts CaptureOptions) (*CaptureResult, error) {
	// Desktop-прогон.
	if err := applyViewport(page, opts.Viewport); err != nil {
		return nil, fmt.Errorf("scraper: вьюпорт desktop: %w", err)
	}
	if err := page.Navigate(opts.URL); err != nil {
		return nil, fmt.Errorf("scraper: навигация на %s: %w", opts.URL, err)
	}
	if err := page.WaitLoad(); err != nil {
		return nil, fmt.Errorf("scraper: ожидание загрузки: %w", err)
	}
	if err := waitRequestIdle(page, ctx); err != nil {
		return nil, err
	}

	// Плавный скролл для триггера ленивой загрузки, затем повторная стабилизация.
	if _, err := page.Eval(scrollScript); err != nil {
		return nil, fmt.Errorf("scraper: прогон скролла: %w", err)
	}
	if err := waitRequestIdle(page, ctx); err != nil {
		return nil, err
	}
	if err := page.WaitDOMStable(DomStableWindow, DomStableDiff); err != nil {
		return nil, fmt.Errorf("scraper: стабилизация DOM: %w", err)
	}

	result := &CaptureResult{}

	// Выгрузка DOM.
	domValue, err := page.Eval(domExtractScript)
	if err != nil {
		return nil, fmt.Errorf("scraper: выгрузка DOM: %w", err)
	}
	result.FinalHTML = domValue.Value.Str()

	// Выгрузка CSSOM (document.styleSheets + adoptedStyleSheets).
	cssomValue, err := page.Eval(cssomScript)
	if err != nil {
		return nil, fmt.Errorf("scraper: выгрузка CSSOM: %w", err)
	}
	if err := parseSheets(cssomValue.Value.Str(), &result.Sheets); err != nil {
		return nil, err
	}
	result.CSSOM = BuildCSSOMFile(result.Sheets)

	// Выгрузка перехваченных API-ответов (до mobile-релоада, сбрасывающего window).
	apiValue, err := page.Eval(apiExtractScript)
	if err != nil {
		return nil, fmt.Errorf("scraper: выгрузка API-ответов: %w", err)
	}
	result.APIResponses, err = parseCapturedResponses(apiValue.Value.Str())
	if err != nil {
		return nil, err
	}

	// Скриншот desktop (вьюпорт 1440x900; детерминированный размер для визуальной сверки).
	desktopShot, err := page.Screenshot(false, nil)
	if err != nil {
		return nil, fmt.Errorf("scraper: скриншот desktop: %w", err)
	}
	result.ScreenshotDesktop = desktopShot

	// Mobile-прогон: вьюпорт 390x844, повторная загрузка, скриншот.
	if err := applyViewport(page, MobileViewport); err != nil {
		return nil, fmt.Errorf("scraper: вьюпорт mobile: %w", err)
	}
	if err := page.Navigate(opts.URL); err != nil {
		return nil, fmt.Errorf("scraper: повторная навигация (mobile): %w", err)
	}
	if err := page.WaitLoad(); err != nil {
		return nil, fmt.Errorf("scraper: ожидание загрузки (mobile): %w", err)
	}
	if err := waitRequestIdle(page, ctx); err != nil {
		return nil, err
	}
	mobileShot, err := page.Screenshot(false, nil)
	if err != nil {
		return nil, fmt.Errorf("scraper: скриншот mobile: %w", err)
	}
	result.ScreenshotMobile = mobileShot

	return result, nil
}

// applyViewport применяет эмуляцию вьюпорта к странице.
func applyViewport(page *rod.Page, vp Viewport) error {
	return page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{
		Width:             vp.Width,
		Height:            vp.Height,
		DeviceScaleFactor: 1,
		Mobile:            vp.Mobile,
	})
}

// waitRequestIdle ждёт стабилизации сети (простой >= RequestIdleTimeout),
// ограничивая ожидание контекстом захвата.
func waitRequestIdle(page *rod.Page, ctx context.Context) error {
	done := page.WaitRequestIdle(RequestIdleTimeout, nil, nil, nil)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		done()
	}()
	select {
	case <-finished:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("scraper: ожидание стабилизации сети прервано: %w", ctx.Err())
	}
}

// parseSheets разбирает JSON-массив выгрузки таблиц стилей.
func parseSheets(raw string, out *[]SheetDump) error {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return fmt.Errorf("scraper: пустая выгрузка CSSOM")
	}
	var sheets []SheetDump
	if err := json.Unmarshal([]byte(raw), &sheets); err != nil {
		return fmt.Errorf("scraper: разбор CSSOM: %w", err)
	}
	*out = sheets
	return nil
}

// BuildCSSOMFile собирает содержимое синтетического файла cssom_extracted.css:
// заголовок, затем на каждую таблицу — комментарий с источником/href/числом
// правил и сами правила (cssText). Таблицы с ошибкой доступа фиксируются
// комментарием (cross-origin CSSOM не читается — это нормально и задокументировано).
func BuildCSSOMFile(sheets []SheetDump) string {
	var b strings.Builder
	b.WriteString("/* SiteForge Go — выгрузка CSSOM (Шаг 07)\n")
	b.WriteString("   Источники: document.styleSheets + document.adoptedStyleSheets.\n")
	b.WriteString("   Здесь фиксируются правила, отсутствующие в исходном HTML\n")
	b.WriteString("   (insertRule, constructable stylesheets, CSS-in-JS). */\n\n")
	for _, sheet := range sheets {
		b.WriteString("/* Таблица: ")
		b.WriteString(sheet.Source)
		if sheet.Href != "" {
			b.WriteString(", href: ")
			b.WriteString(sheet.Href)
		} else {
			b.WriteString(", href: (inline)")
		}
		fmt.Fprintf(&b, ", правил: %d */\n", len(sheet.Rules))
		if sheet.Error != "" {
			fmt.Fprintf(&b, "/* Ошибка доступа: %s */\n", sheet.Error)
		}
		for _, rule := range sheet.Rules {
			b.WriteString(strings.TrimSpace(rule))
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// WriteArtifacts сохраняет артефакты захвата в <dir>/donor/ атомарно
// (internal/storage.WriteAtomic):
//   - page.html — отрендеренный DOM;
//   - cssom_extracted.css — синтетическая выгрузка CSSOM;
//   - screenshot_desktop.png, screenshot_mobile.png — контрольные скриншоты;
//   - api/NN_<имя>.json — типизированные DTO перехваченных API-ответов.
//
// Возвращает список относительных путей записанных файлов. Регламент
// REVERSE_ENGINEERING.md: *.har и *.py сюда не пишутся в принципе.
func WriteArtifacts(dir string, result *CaptureResult) ([]string, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("scraper: не задан каталог проекта")
	}
	if result == nil {
		return nil, fmt.Errorf("scraper: пустой результат захвата")
	}
	if len(result.FinalHTML) == 0 {
		return nil, fmt.Errorf("scraper: пустой отрендеренный DOM")
	}
	if len(result.ScreenshotDesktop) == 0 || len(result.ScreenshotMobile) == 0 {
		return nil, fmt.Errorf("scraper: пустой контрольный скриншот (desktop/mobile)")
	}

	donor := filepath.Join(dir, "donor")
	var written []string

	write := func(relPath string, data []byte) error {
		path := filepath.Join(donor, relPath)
		if err := storage.WriteAtomic(path, data, 0o644); err != nil {
			return fmt.Errorf("scraper: запись %s: %w", relPath, err)
		}
		written = append(written, filepath.Join("donor", relPath))
		return nil
	}

	if err := write("page.html", []byte(result.FinalHTML)); err != nil {
		return nil, err
	}
	if err := write("cssom_extracted.css", []byte(result.CSSOM)); err != nil {
		return nil, err
	}
	if err := write("screenshot_desktop.png", result.ScreenshotDesktop); err != nil {
		return nil, err
	}
	if err := write("screenshot_mobile.png", result.ScreenshotMobile); err != nil {
		return nil, err
	}
	for i, resp := range result.APIResponses {
		name := fmt.Sprintf("%02d_%s.json", i+1, safeAPIFileName(resp.URL))
		if err := storage.WriteJSONAtomic(filepath.Join(donor, "api", name), resp, 0o644); err != nil {
			return nil, fmt.Errorf("scraper: запись API-ответа %s: %w", name, err)
		}
		written = append(written, filepath.Join("donor", "api", name))
	}
	return written, nil
}
