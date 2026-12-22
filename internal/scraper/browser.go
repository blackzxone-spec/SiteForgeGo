// Package scraper — браузерный движок SiteForge Go для захвата сайтов-доноров
// (Шаг 07): отрендеренный DOM, сетевые ресурсы (JSON API), динамические
// правила CSSOM (document.styleSheets + adoptedStyleSheets) и контрольные
// скриншоты desktop/mobile.
//
// Движок — github.com/go-rod/rod с отключённым автоскачиванием браузера:
// бинарник разрешается цепочкой internal/launcher (config.browser_path →
// $SITEFORGE_BROWSER → кандидаты PATH) и передаётся через launcher.New().Bin().
//
// Регламент REVERSE_ENGINEERING.md: в репозиторий не попадают *.har, *.py,
// браузерные профили и сырые дампы трафика; артефакты захвата хранятся только
// в каталоге проекта <OutDir>/donor/.
//
// Публичный API пакета (A7/P2-9): наряду с точками входа движка экспортируются
// и вспомогательные функции — они задокументированы как публичный API пакета,
// покрыты тестами того же пакета и предназначены для повторного использования:
// BuildCSSOMFile, BuildURLMap, CSSRefs, IsSameOrigin, NormalizeURL,
// ResolveBrowserPath, ResolveRef, RewriteCSS, SEOSlugFromPath,
// StripURLFragment, TokenizeCSS, UniqueSlug, WriteArtifacts. Пакет лежит в
// internal/ и не может импортироваться извне модуля.
package scraper

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-rod/rod"
	rodlauncher "github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"

	"siteforge/internal/launcher"
)

const (
	// DefaultLaunchTimeout — предел запуска браузера и CDP-подключения.
	DefaultLaunchTimeout = 60 * time.Second

	// RequestIdleTimeout — минимальное время простоя сети для считывания
	// стабилизации (WaitRequestIdle: d — не таймаут ожидания, а порог idle).
	RequestIdleTimeout = 2 * time.Second

	// DomStableWindow и DomStableDiff — окно и допустимая дифференция
	// стабильности DOM (WaitDOMStable).
	DomStableWindow = 1 * time.Second
	DomStableDiff   = 1.0
)

// Viewport — параметры эмуляции вьюпорта (Шаг 07: desktop 1440x900,
// mobile 390x844).
type Viewport struct {
	Width  int
	Height int
	Mobile bool
}

// Контрольные вьюпорты Шага 07.
var (
	DesktopViewport = Viewport{Width: 1440, Height: 900}
	MobileViewport  = Viewport{Width: 390, Height: 844, Mobile: true}
)

// BrowserOptions — параметры запуска браузера.
type BrowserOptions struct {
	// BrowserPath — явный путь (config.browser_path). Пустая строка —
	// поиск цепочкой internal/launcher.FindBrowser.
	BrowserPath string

	// Headless — headless-режим (--headless=new). По умолчанию true.
	Headless bool

	// Timeout — предел запуска браузера и подключения; 0 → DefaultLaunchTimeout.
	Timeout time.Duration
}

// Session — браузерная сессия SiteForge Go (страница + lifecycle).
// Создание: NewSession; обязательное завершение: Close.
type Session struct {
	browser *rod.Browser
	page    *rod.Page
}

// ResolveBrowserPath разрешает бинарник браузера: явный путь (configured)
// либо цепочка internal/launcher (config.browser_path → $SITEFORGE_BROWSER →
// chromium / chromium-browser / google-chrome-stable в PATH). Автоскачивание
// браузера rod отключено на уровне вызова: Bin() задаёт готовый бинарник.
func ResolveBrowserPath(configured string) (string, error) {
	return launcher.FindBrowser(configured)
}

// NewSession запускает браузер в headless-режиме и открывает страницу.
// Ошибка запуска или подключения возвращает понятную диагностику с путём
// бинарника; при неудаче страницы уже запущенный браузер закрывается.
func NewSession(ctx context.Context, opts BrowserOptions) (*Session, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultLaunchTimeout
	}
	bin, err := ResolveBrowserPath(opts.BrowserPath)
	if err != nil {
		return nil, fmt.Errorf("scraper: %w", err)
	}

	// Bin() отключает автоскачивание браузера rod: используется готовый бинарник.
	wsURL, err := rodlauncher.New().Bin(bin).HeadlessNew(opts.Headless).Launch()
	if err != nil {
		return nil, fmt.Errorf("scraper: не удалось запустить браузер %s: %w", bin, err)
	}

	b := rod.New().ControlURL(wsURL).Context(ctx)
	if err := b.Connect(); err != nil {
		return nil, closeAndWrap(b, fmt.Errorf("scraper: не удалось подключиться к CDP %s: %w", wsURL, err))
	}

	page, err := b.Page(proto.TargetCreateTarget{})
	if err != nil {
		return nil, closeAndWrap(b, fmt.Errorf("scraper: не удалось создать страницу: %w", err))
	}
	return &Session{browser: b, page: page}, nil
}

// closeAndWrap гасит браузер после неудачного запуска и, если закрытие тоже
// не удалось, добавляет его ошибку к основной (полная диагностика без молчаливых отбросов).
func closeAndWrap(b *rod.Browser, err error) error {
	if closeErr := b.Close(); closeErr != nil {
		return fmt.Errorf("%w; ошибка закрытия браузера: %v", err, closeErr)
	}
	return err
}

// Page возвращает страницу сессии.
func (s *Session) Page() *rod.Page { return s.page }

// Close закрывает страницу и браузер (Browser.close завершает процесс).
// Ошибки обеих операций объединяются; метод идемпотентен по смыслу вызова
// один раз на сессию.
func (s *Session) Close() error {
	pageErr := s.page.Close()
	browserErr := s.browser.Close()
	return errors.Join(pageErr, browserErr)
}
