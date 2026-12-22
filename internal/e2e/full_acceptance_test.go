// full_acceptance_test.go — Шаг 30: финальный приёмочный прогон на реальном
// сайте https://tochka-school.ru/ (сценарий steps/30_final_e2e_tochka_school.md):
// 1) автодетект локальной модели 127.0.0.1:8080/v1; 2) многостраничный обход
// (главная + 2+ внутренние); 3) обезличивание worker+architect; 4) три правки
// (заголовок, цвет кнопки, изображение) + Undo/Redo; 5) очистка facts/assets/
// ссылок до зелёного Deploy Gate; 6) продакшн-сборка + headless-браузер на
// 1440/768/390 (0 внешних запросов, 0 ответов 404) + отправка формы в formd;
// 7) гигиена артефактов (без .har/.tmp/.log в каталоге проекта).
//
// ГЕЙТ: тест выполняет live-вызовы только при явном флаге
// SITEFORGE_ACCEPTANCE_LIVE=1; дефолтный `go test -race ./...` детерминированно
// пропускает его (без сети и Basalt). Браузерный гейт — $SITEFORGE_BROWSER
// (requireBrowser). Эндпоинт локального инференса переопределяется через
// $SITEFORGE_LLM_URL (только приёмка; дефолт продакшена :8080 не меняется):
// прогон на альтернативном слоте (напр. :8090) без Basalt :8080.
// Запуск с ограничением параллелизма:
//
//	SITEFORGE_ACCEPTANCE_LIVE=1 SITEFORGE_BROWSER=/usr/bin/brave \
//	  go test -p 1 -timeout 30m -run TestFullAcceptanceTochkaSchool ./internal/e2e/
package e2e

import (
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"

	"siteforge/internal/ai"
	"siteforge/internal/config"
	"siteforge/internal/deploy"
	"siteforge/internal/formd"
	"siteforge/internal/patcher"
	"siteforge/internal/scraper"
	"siteforge/internal/server"
	"siteforge/internal/storage"
)

const (
	envAcceptanceLive = "SITEFORGE_ACCEPTANCE_LIVE"
	// envLLMURL — переопределение эндпоинта локального инференса (worker и
	// architect слоты приёмки); пусто → дефолт http://127.0.0.1:8080/v1.
	envLLMURL        = "SITEFORGE_LLM_URL"
	acceptanceTarget = "https://tochka-school.ru/"
	// defaultAcceptanceLLMURL — дефолтный эндпоинт Basalt (:8080).
	defaultAcceptanceLLMURL = "http://127.0.0.1:8080/v1"
)

// requireAcceptanceLive пропускает тест без явного opt-in-флага: дефолтный
// прогон go test не делает сетевых вызовов к донору и Basalt.
func requireAcceptanceLive(t *testing.T) {
	t.Helper()
	if os.Getenv(envAcceptanceLive) != "1" {
		t.Skipf("live-приёмка пропущена: установите %s=1 для прогона на %s и %s (дефолт %s)",
			envAcceptanceLive, acceptanceTarget, envLLMURL, defaultAcceptanceLLMURL)
	}
}

func TestFullAcceptanceTochkaSchool(t *testing.T) {
	requireAcceptanceLive(t)
	bin := requireBrowser(t)

	mgr := storage.NewManagerAt(t.TempDir())
	projectID := "acceptance-tochka"
	// Имя проекта: слова длиной >=3 runes попадают в токены Brand Scan
	// (nameWordMin=3) — выбраны слова, не встречающиеся в контенте приёмки.
	if _, err := mgr.Init(projectID, "Синтетический Клон", acceptanceTarget); err != nil {
		t.Fatalf("Init проекта: %v", err)
	}
	projDir := mgr.ProjectDir(projectID)

	cfg := config.Default()
	// $SITEFORGE_LLM_URL — переопределение эндпоинта локального инференса
	// (приёмка на альтернативном слоте, напр. :8090, без Basalt :8080);
	// дефолт продакшена не меняется. Слот архитектора — тот же сервер
	// инференса: на приёмке worker+architect работают через один слот
	// (escalation-путь).
	llmURL := strings.TrimSpace(os.Getenv(envLLMURL))
	if llmURL == "" {
		llmURL = defaultAcceptanceLLMURL
	}
	// Нормализация: сервер инференса обслуживает completions только под /v1;
	// автодетект (/models) работает и без префикса, поэтому голый base
	// (напр. http://127.0.0.1:8090) молча ронял все чанки обезличивания 404.
	if u, err := url.Parse(llmURL); err == nil && (u.Path == "" || u.Path == "/") {
		llmURL = strings.TrimRight(llmURL, "/") + "/v1"
	}
	worker := cfg.Providers[cfg.Roles.Worker]
	worker.BaseURL = llmURL
	cfg.Providers[cfg.Roles.Worker] = worker
	cfg.Providers[cfg.Roles.Architect] = config.Provider{
		Type:       worker.Type,
		BaseURL:    llmURL,
		APIKey:     "local",
		TimeoutSec: 180,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	// Шаг 1 — автодетект локальной модели на эндпоинте $SITEFORGE_LLM_URL
	// (дефолт 127.0.0.1:8080/v1).
	t.Run("llm_autodetect", func(t *testing.T) {
		for _, s := range config.AutoDetectProviders(ctx, cfg) {
			if s.Provider != cfg.Roles.Worker {
				continue
			}
			if !s.Reachable || s.Err != nil {
				t.Fatalf("слот %s: сервер недоступен: %v", s.Provider, s.Err)
			}
			if s.ModelID == "" {
				t.Fatalf("слот %s: модель не определена (пустый /v1/models)", s.Provider)
			}
			t.Logf("слот %s: модель %s", s.Provider, s.ModelID)
		}
	})

	// Шаг 2 — многостраничный обход: главная + 2+ внутренние страницы.
	t.Run("crawl_multipage", func(t *testing.T) {
		crawler, err := scraper.NewCrawler(&http.Client{Timeout: 30 * time.Second}, mgr, projectID,
			scraper.CrawlerOptions{StartURL: acceptanceTarget, MaxPages: 5, MaxDepth: 2})
		if err != nil {
			t.Fatalf("NewCrawler: %v", err)
		}
		// Бюджет обхода: целевой сайт тяжёлый (тысячи ассетов на страницу,
		// 4 воркера × 60s на запрос) — 4 минуты детерминированно не хватало
		// (прогон 30b-live, :8090); общий предел сцены (20 мин) сохраняется.
		crawlCtx, cancelCrawl := context.WithTimeout(ctx, 10*time.Minute)
		defer cancelCrawl()
		if _, err := crawler.Crawl(crawlCtx); err != nil {
			t.Fatalf("Crawl(%s): %v", acceptanceTarget, err)
		}
		um := readJSON[storage.URLMap](t, filepath.Join(projDir, storage.FileURLMap))
		captured := 0
		for _, p := range um.Pages {
			if p.Status == storage.URLStatusCaptured {
				captured++
			}
		}
		if captured < 3 {
			t.Errorf("captured-страниц %d, ожидалось не менее 3 (главная + 2 внутренние)", captured)
		}
		if _, err := os.Stat(filepath.Join(projDir, storage.DirWorking, "index.html")); err != nil {
			t.Errorf("working/index.html: %v", err)
		}
		t.Logf("urlmap: captured %d из %d", captured, len(um.Pages))
	})

	// Шаг 3 — пакетное обезличивание worker+architect тестовым профилем.
	t.Run("anonymize_worker_architect", func(t *testing.T) {
		pool, err := ai.NewPool(cfg)
		if err != nil {
			t.Fatalf("NewPool: %v", err)
		}
		profile := ai.SchoolProfile{
			Name:     "Тестовая школа «Вектор»",
			Courses:  []string{"Математика", "Английский язык"},
			Teachers: []string{"Иванова А.И."},
			Contacts: []string{"+7 (900) 000-00-00", "info@example.com"},
		}
		anon, err := ai.NewAnonymizer(pool, mgr, profile, ai.AnonymizerOptions{})
		if err != nil {
			t.Fatalf("NewAnonymizer: %v", err)
		}
		anonCtx, cancelAnon := context.WithTimeout(ctx, 6*time.Minute)
		defer cancelAnon()
		rep, err := anon.Run(anonCtx, projectID)
		if err != nil {
			t.Fatalf("Anonymizer.Run: %v", err)
		}
		if rep.TotalBlocks == 0 {
			t.Errorf("TotalBlocks=0: на целевом сайте не найдено текстовых элементов")
		}
		if rep.AppliedChunks == 0 {
			t.Errorf("не применён ни один чанк обезличивания")
		}
		t.Logf("обезличивание: блоков=%d чанков=%d применено=%d verified-фактов=%d",
			rep.TotalBlocks, rep.Chunks, rep.AppliedBlocks, rep.VerifiedFacts)
		// Детерминированный бренд-свип всех страниц working/ (продуктовый хук:
		// задача обезличивания wizard_audit_api.go): LLM-патч покрывает только
		// index.html, Brand Scan Gate — все страницы; остатки донора на
		// подстраницах нейтрализуются свипом до раундов очистки шага 5.
		sweep, err := deploy.SweepBrandResidue(projDir, deploy.SweepOptions{
			Glossary: deploy.SweepGlossary{
				Name:  profile.Name,
				Email: "info@example.com",
				Phone: "+7 (900) 000-00-00",
			},
		})
		if err != nil {
			t.Fatalf("SweepBrandResidue: %v", err)
		}
		t.Logf("бренд-свип: страниц=%d изменено=%d замен=%d", sweep.Pages, sweep.ChangedFiles, sweep.Replacements)
	})

	// Шаг 4 — три точечные правки (заголовок, цвет кнопки, изображение) и
	// Undo/Redo на уровне хранилища (механизм кнопок Undo/Redo UI).
	t.Run("edits_undo_redo", func(t *testing.T) {
		indexRel := filepath.Join(storage.DirWorking, "index.html")
		readIndex := func() []byte {
			data, err := os.ReadFile(filepath.Join(projDir, indexRel))
			if err != nil {
				t.Fatalf("чтение working/index.html: %v", err)
			}
			return data
		}
		// Правка 1: смена текста заголовка (h1, запасной h2).
		src := readIndex()
		newHeading := "Приемочный заголовок — Шаг 30"
		reHeading := regexp.MustCompile(`(?is)(<h1\b[^>]*>).*?(</h1>)`)
		if !reHeading.Match(src) {
			reHeading = regexp.MustCompile(`(?is)(<h2\b[^>]*>).*?(</h2>)`)
		}
		if !reHeading.Match(src) {
			t.Fatalf("на целевой странице нет h1/h2 — правка заголовка невозможна")
		}
		src = reHeading.ReplaceAll(src, []byte("${1}"+newHeading+"${2}"))
		if err := mgr.Mutate(projectID, "edit1_heading", func(tx *storage.Tx) error {
			return tx.WriteFile(indexRel, src, 0o644)
		}); err != nil {
			t.Fatalf("Mutate(edit1_heading): %v", err)
		}
		// Правка 2: цвет кнопки через custom_overrides.css.
		overrideRule := "/* Шаг 30: приемочная правка цвета кнопки */\n" +
			"button, .btn, .button { background-color: rgb(18, 52, 86) !important; }\n"
		if err := mgr.Mutate(projectID, "edit2_button_color", func(tx *storage.Tx) error {
			return tx.WriteFile(filepath.Join(storage.DirWorking, "assets", "css", "custom_overrides.css"), []byte(overrideRule), 0o644)
		}); err != nil {
			t.Fatalf("Mutate(edit2_button_color): %v", err)
		}
		// Правка 3: замена первого изображения на локальный плейсхолдер.
		reImg := regexp.MustCompile(`(?is)(<img\b[^>]*\bsrc=")assets/[^"]+("[^>]*>)`)
		src = readIndex()
		if !reImg.Match(src) {
			t.Fatalf(`на целевой странице нет <img src="assets/..."> — правка изображения невозможна`)
		}
		src = reImg.ReplaceAll(src, []byte("${1}assets/images/acceptance-placeholder.svg${2}"))
		placeholderSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="64" height="64"><rect width="64" height="64" fill="#123456"/></svg>`)
		if err := mgr.Mutate(projectID, "edit3_image", func(tx *storage.Tx) error {
			if err := tx.WriteFile(indexRel, src, 0o644); err != nil {
				return err
			}
			return tx.WriteFile(filepath.Join(storage.DirWorking, "assets", "images", "acceptance-placeholder.svg"), placeholderSVG, 0o644)
		}); err != nil {
			t.Fatalf("Mutate(edit3_image): %v", err)
		}
		// Undo/Redo: откат последней правки и повторное применение.
		const marker = "acceptance-placeholder.svg"
		metaBefore, err := mgr.ReadMeta(projectID)
		if err != nil {
			t.Fatalf("ReadMeta: %v", err)
		}
		if err := mgr.Undo(projectID); err != nil {
			t.Fatalf("Undo: %v", err)
		}
		metaUndo, err := mgr.ReadMeta(projectID)
		if err != nil {
			t.Fatalf("ReadMeta после Undo: %v", err)
		}
		if metaUndo.Rev != metaBefore.Rev-1 {
			t.Errorf("Undo: ревизия %d, ожидалась %d", metaUndo.Rev, metaBefore.Rev-1)
		}
		if strings.Contains(string(readIndex()), marker) {
			t.Errorf("Undo не отменил правку 3 (маркер %q на месте)", marker)
		}
		if err := mgr.Redo(projectID); err != nil {
			t.Fatalf("Redo: %v", err)
		}
		metaRedo, err := mgr.ReadMeta(projectID)
		if err != nil {
			t.Fatalf("ReadMeta после Redo: %v", err)
		}
		if metaRedo.Rev != metaBefore.Rev {
			t.Errorf("Redo: ревизия %d, ожидалась %d", metaRedo.Rev, metaBefore.Rev)
		}
		if !strings.Contains(string(readIndex()), marker) {
			t.Errorf("Redo не вернул правку 3 (маркер %q отсутствует)", marker)
		}
	})

	// Шаг 5 — очистка реестров и ссылок до полного зелёного Deploy Gate.
	t.Run("gate_cleanup", func(t *testing.T) {
		// 5a. Формы: wiring патчером (action=/api/forms/submit, honeypot, согласия).
		pages, err := patcher.ApplyForms(mgr, projectID, patcher.FormsConfig{
			PDPrivacyURL: "https://example.com/privacy",
			AdsPolicyURL: "https://example.com/ads",
		})
		if err != nil {
			t.Fatalf("ApplyForms: %v", err)
		}
		t.Logf("форм под патч 152-ФЗ: %d страниц", pages)

		// 5b. facts.json: очистка — остаются только verified-факты.
		facts := readJSON[storage.FactRegistry](t, filepath.Join(projDir, storage.FileFactRegistry))
		kept := make([]storage.Fact, 0, len(facts.Facts))
		for _, f := range facts.Facts {
			if f.Verified {
				kept = append(kept, f)
			}
		}
		if len(kept) != len(facts.Facts) {
			if err := mgr.Mutate(projectID, "cleanup_facts", func(tx *storage.Tx) error {
				return tx.WriteJSON(storage.FileFactRegistry, storage.FactRegistry{Facts: kept})
			}); err != nil {
				t.Fatalf("Mutate(cleanup_facts): %v", err)
			}
		}

		// 5c. assets.json: donor_unverified → user_uploaded (эквивалент
		// проверки пользователем в панели аудита, wizard_audit_api.go).
		assets := readJSON[storage.AssetRegistry](t, filepath.Join(projDir, storage.FileAssetRegistry))
		promoted := 0
		for i := range assets.Assets {
			if assets.Assets[i].Origin == storage.OriginDonorUnverified {
				assets.Assets[i].Origin = storage.OriginUserUploaded
				promoted++
			}
		}
		if promoted > 0 {
			if err := mgr.Mutate(projectID, "cleanup_assets", func(tx *storage.Tx) error {
				return tx.WriteJSON(storage.FileAssetRegistry, assets)
			}); err != nil {
				t.Fatalf("Mutate(cleanup_assets): %v", err)
			}
		}
		t.Logf("ассетов переведено в user_uploaded: %d", promoted)

		// 5d. Ссылки-Gate: внешние на banned-хосты и битые внутренние —
		// точечная перезапись значения атрибута в "#" до зелёного Gate.
		reHostInFragment := regexp.MustCompile(`(?:https?:)?//([^/\s"'<>]+)`)
		for round := 1; round <= 5; round++ {
			rep, err := deploy.RunDeployGate(projDir, deploy.GateOptions{})
			if err != nil {
				t.Fatalf("RunDeployGate: %v", err)
			}
			if !rep.Blocked {
				t.Logf("Deploy Gate зелёный (раунд %d): страниц %d, блокеров 0", round, rep.Pages)
				return
			}
			rewritten := false
			for _, b := range rep.Blockers {
				if b.Category != deploy.CatLinks {
					continue
				}
				if strings.Contains(b.Reason, "CSS/JS") {
					t.Fatalf("banned-хост в CSS/JS (%s): %s — дефект локализации, не костылится", b.File, b.Reason)
				}
				if !strings.HasSuffix(b.File, ".html") {
					continue
				}
				data, rErr := os.ReadFile(filepath.Join(projDir, b.File))
				if rErr != nil {
					t.Errorf("чтение %s: %v", b.File, rErr)
					continue
				}
				// Граница слева ([^\w-]) исключает data-src/srcset и прочие хвосты;
				// inline-JS в рабочих страницах нет (SanitizeHTML оставляет единственный
				// sf-runtime.js), поэтому перезапись по границе атрибута безопасна.
				// Кавычки одиночные/двойные/отсутствуют; форма //host учитывается.
				attrAlt := `(?:href|src|poster|data)`
				var newData []byte
				if m := reHostInFragment.FindStringSubmatch(b.Fragment); m != nil {
					reLink := regexp.MustCompile(`(?i)([^\w-]` + attrAlt + `\s*=\s*)(["']?)((?:https?:)?//` + regexp.QuoteMeta(m[1]) + `)[^"'\s>]*`)
					// $2 — кавычка (могла быть): закрывающая кавычка остаётся в исходнике.
					newData = reLink.ReplaceAll(data, []byte("$1$2#"))
				} else {
					// RE2 без обратных ссылок: кавычки и форма без кавычек — раздельные проходы;
					// (?i:) — только для имени атрибута (значение пути регистрозависимо).
					attrEQ := `((?i:[^\w-]` + attrAlt + `\s*=\s*))`
					frag := regexp.QuoteMeta(b.Fragment)
					newData = data
					newData = regexp.MustCompile(attrEQ+`"`+frag+`"`).ReplaceAll(newData, []byte(`$1"#"`))
					newData = regexp.MustCompile(attrEQ+`'`+frag+`'`).ReplaceAll(newData, []byte(`$1'#'`))
					newData = regexp.MustCompile(attrEQ+frag+`([\s>])`).ReplaceAll(newData, []byte("$1#$2"))
				}
				if string(newData) == string(data) {
					continue
				}
				rel, fileData := b.File, newData
				if err := mgr.Mutate(projectID, "cleanup_links", func(tx *storage.Tx) error {
					return tx.WriteFile(rel, fileData, 0o644)
				}); err != nil {
					t.Errorf("Mutate(cleanup_links, %s): %v", rel, err)
					continue
				}
				rewritten = true
			}
			if !rewritten {
				t.Fatalf("Gate заблокирован без кандидатов на перезапись: counts=%+v блокеры=%+v brand=%+v",
					rep.Counts, firstBlockers(rep, 3), catBlockers(rep, deploy.CatBrand, 5))
			}
		}
		rep, err := deploy.RunDeployGate(projDir, deploy.GateOptions{})
		if err != nil {
			t.Fatalf("RunDeployGate (финал): %v", err)
		}
		t.Fatalf("Deploy Gate не зелёный после 5 раундов: counts=%+v brand=%+v",
			rep.Counts, catBlockers(rep, deploy.CatBrand, 5))
	})

	// Шаг 6 — продакшн-сборка, headless-браузер на трёх ширинах, отправка формы.
	var buildRes deploy.BuildResult
	t.Run("production_build", func(t *testing.T) {
		res, err := deploy.BuildProduction(projDir, deploy.BuildOptions{
			// Канонический домен в sitemap/robots (плейсхолдер домена пользователя).
			Domain: "tochka-school.ru",
		})
		if err != nil {
			t.Fatalf("BuildProduction: %v", err)
		}
		buildRes = res
		if res.Draft {
			t.Errorf("сборка помечена DRAFT: ожидался зелёный Gate")
		}
		for _, rel := range []string{"sitemap.xml", "robots.txt", "index.html", "assets/css/custom_overrides.css"} {
			if _, err := os.Stat(filepath.Join(res.OutDir, rel)); err != nil {
				t.Errorf("сборка %s: %v", rel, err)
			}
		}
		if res.ZipPath == "" {
			t.Fatalf("ZipPath пуст: ZIP-экспорт не привязан к сборке")
		}
		if info, err := os.Stat(res.ZipPath); err != nil || info.Size() == 0 {
			t.Errorf("site.zip: отсутствует или пуст (%v)", err)
		}
		t.Logf("сборка: %s; ZIP: %s", res.OutDir, res.ZipPath)
	})

	t.Run("browser_3_widths", func(t *testing.T) {
		if buildRes.OutDir == "" {
			t.Skip("продакшн-сборка не выполнена")
		}
		preview, err := server.NewPreviewServer("127.0.0.1:0", buildRes.OutDir, "http://127.0.0.1:8787")
		if err != nil {
			t.Fatalf("NewPreviewServer: %v", err)
		}
		if err := preview.Start(); err != nil {
			t.Fatalf("Start preview: %v", err)
		}
		t.Cleanup(func() {
			ctxShutdown, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancelShutdown()
			if err := preview.Shutdown(ctxShutdown); err != nil {
				t.Errorf("Shutdown preview: %v", err)
			}
		})
		previewURL := "http://" + preview.Addr() + "/"

		session, err := scraper.NewSession(ctx, scraper.BrowserOptions{BrowserPath: bin, Headless: true})
		if err != nil {
			t.Fatalf("браузер приёмки: %v", err)
		}
		defer func() {
			if closeErr := session.Close(); closeErr != nil {
				t.Errorf("закрытие браузера: %v", closeErr)
			}
		}()
		page := session.Page()
		for _, vp := range []struct{ width, height, mobile int }{
			{1440, 900, 0}, {768, 1024, 1}, {390, 844, 1},
		} {
			external, notFound := acceptanceViewportCheck(t, page, previewURL, vp)
			if external > 0 {
				t.Errorf("%dpx: внешних сетевых запросов %d, ожидалось 0", vp.width, external)
			}
			if notFound > 0 {
				t.Errorf("%dpx: ответов 404 — %d, ожидалось 0", vp.width, notFound)
			}
		}
	})

	t.Run("formd_submit", func(t *testing.T) {
		j, err := formd.NewJournal(t.TempDir())
		if err != nil {
			t.Fatalf("NewJournal: %v", err)
		}
		h := formd.NewHandler(j, formd.HandlerConfig{})
		defer h.Close()
		srv := httptest.NewServer(h)
		defer srv.Close()

		valid := url.Values{
			"name": {"Приемка"}, "phone": {"+7 (999) 123-45-67"},
			"message": {"Шаг 30"}, "consent_pd": {"on"}, "consent_ads": {"on"},
		}
		resp, err := srv.Client().PostForm(srv.URL+"/api/forms/submit", valid)
		if err != nil {
			t.Fatalf("POST заявки: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			t.Errorf("валидная заявка: код %d, ожидался успех", resp.StatusCode)
		}
		// 152-ФЗ: заявка без согласия на обработку ПДн отклоняется.
		noConsent := url.Values{"name": {"Без согласия"}, "phone": {"+7 (999) 000-00-00"}}
		resp2, err := srv.Client().PostForm(srv.URL+"/api/forms/submit", noConsent)
		if err != nil {
			t.Fatalf("POST заявки без согласия: %v", err)
		}
		resp2.Body.Close()
		if resp2.StatusCode < 400 {
			t.Errorf("заявка без согласия: код %d, ожидался отказ (>=400)", resp2.StatusCode)
		}
	})

	// Шаг 7 — гигиена: артефакты только в тестовом каталоге, без .har/.tmp/.log.
	t.Run("repo_hygiene", func(t *testing.T) {
		if err := filepath.WalkDir(projDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			switch filepath.Ext(p) {
			case ".har", ".tmp", ".log":
				t.Errorf("запрещённый артефакт в каталоге проекта: %s", p)
			}
			return nil
		}); err != nil {
			t.Errorf("WalkDir: %v", err)
		}
		if !strings.HasPrefix(projDir, os.TempDir()) {
			t.Errorf("каталог проекта %q вне тестового TempDir — артефакты могут попасть в репозиторий", projDir)
		}
	})
}

// acceptanceViewportCheck открывает превью на заданной ширине и возвращает
// число внешних запросов и ответов 404 (перехват CDP, паттерн Шага 12).
func acceptanceViewportCheck(t *testing.T, page *rod.Page, previewURL string, vp struct{ width, height, mobile int }) (external, notFound int) {
	t.Helper()
	if err := page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{
		Width: vp.width, Height: vp.height, DeviceScaleFactor: 1, Mobile: vp.mobile != 0,
	}); err != nil {
		t.Fatalf("вьюпорт %dpx: %v", vp.width, err)
	}
	var mu sync.Mutex
	var reqURLs []string
	type respPair struct {
		url    string
		status int
	}
	var responses []respPair
	stop := page.EachEvent(
		func(e *proto.NetworkRequestWillBeSent) {
			mu.Lock()
			reqURLs = append(reqURLs, e.Request.URL)
			mu.Unlock()
		},
		func(e *proto.NetworkResponseReceived) {
			mu.Lock()
			responses = append(responses, respPair{e.Response.URL, e.Response.Status})
			mu.Unlock()
		},
	)
	// EachEvent доставляет события ТОЛЬКО пока выполняется возвращённая wait-
	// функция (паттерн milestone1): запуск в горутине; завершится с session.Close.
	go stop()

	if err := page.Navigate(previewURL); err != nil {
		t.Fatalf("навигация %dpx: %v", vp.width, err)
	}
	if err := page.WaitLoad(); err != nil {
		t.Fatalf("ожидание загрузки %dpx: %v", vp.width, err)
	}
	// Ожидание тишины сети (паттерн milestone1): каждый новый запрос сбрасывает
	// таймер простоя; общий предел защищает от висящих запросов.
	const quietFor = 1500 * time.Millisecond
	deadline := time.Now().Add(20 * time.Second)
	lastCount, lastChange := -1, time.Now()
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(reqURLs)
		mu.Unlock()
		if n != lastCount {
			lastCount, lastChange = n, time.Now()
		} else if time.Since(lastChange) >= quietFor {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)

	previewHost := ""
	if u, err := url.Parse(previewURL); err == nil {
		previewHost = u.Host
	}
	mu.Lock()
	for _, raw := range reqURLs {
		u, err := url.Parse(raw)
		if err != nil {
			external++
			continue
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			continue // data:/blob: — не сетевые запросы на внешний хост
		}
		if u.Host != previewHost {
			external++
		}
	}
	for _, r := range responses {
		if r.status != 404 {
			continue
		}
		// favicon.ico запрашивается headless-браузером автоматически — не дефект сборки.
		if u, err := url.Parse(r.url); err == nil && strings.HasSuffix(strings.ToLower(u.Path), "/favicon.ico") {
			continue
		}
		notFound++
	}
	mu.Unlock()
	return external, notFound
}

// firstBlockers — первые n блокеров отчёта Gate для диагностики Fatalf.
func firstBlockers(rep deploy.GateReport, n int) []deploy.GateBlocker {
	if len(rep.Blockers) > n {
		return rep.Blockers[:n]
	}
	return rep.Blockers
}

// catBlockers — первые n блокеров отчёта Gate заданной категории
// (информативный вывод CatBrand при недозелённом Gate).
func catBlockers(rep deploy.GateReport, cat string, n int) []deploy.GateBlocker {
	var out []deploy.GateBlocker
	for _, b := range rep.Blockers {
		if b.Category == cat {
			out = append(out, b)
			if len(out) >= n {
				break
			}
		}
	}
	return out
}
