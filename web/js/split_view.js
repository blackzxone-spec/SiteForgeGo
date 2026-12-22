// split_view.js — SiteForge Go (Шаг 23b): вкладка Split-View «ДО / ПОСЛЕ»
// (steps/23_splitview_visual_regression.md). Два синхронных iframe на
// previewOrigin: «ДО (Донор)» — read-only маршрут /__sf-donor/ с строгим
// sandbox БЕЗ allow-scripts, «ПОСЛЕ (Рабочая)» — рабочая копия с
// sandbox="allow-scripts allow-same-origin". Переключатель ширины
// 1440/768/390 px синхронно задаёт ширину обоих кадров.
//
// Тестирование состояний sf-runtime (контракт injector.js, Шаг 23a): кнопки
// шлют SF_TEST_STATE {type, nonce, state} в working-iframe с точным
// targetOrigin = previewOrigin (НИКОГДА "*"); ответ SF_STATE_RESULT
// принимается только при event.origin === previewOrigin,
// event.source === workingIframe.contentWindow и совпадении nonce
// (строгий разбор — SFPreviewBridge.parseStateResult из bridge.js).
//
// Визуальная регрессия: кнопка «Визуальная проверка» шлёт
// POST /api/projects/{p}/visual-diff ({widths:[1440,768,390],
// max_diff_percent:15}) и рендерит проценты расхождения по ширинам и
// секциям — строго через textContent/DOM API (innerHTML запрещён).
//
// Совместимость со стендами 19–22: если проект пуст — нейтральный статус
// «Проект не подключён» и НИКАКИХ запросов к /api/projects/...; все запросы
// — только через apiFetch (X-SF-Token).

(() => {
  let apiFetch = null;
  let currentProject = "";
  let previewOrigin = "";
  let sessionNonce = "";
  let donorPath = "/__sf-donor/";
  let workingPath = "/";
  let activeWidth = 1440;
  let fitWidth = true; // F5/UX-07: масштаб «по ширине панели» (переключается на 1:1)
  let busyGate = null; // F4/IX-17: проектный лок из app.js (init config.busy)
  let gateHeld = false; // лок захвачен именно этой панелью
  let busy = false; // F4/IX-03: защита от повторного входа visual-diff
  // F4/AA-07: хранитель фокуса при отключениях контролов.
  const focusKeeper = SFCore.createFocusKeeper(() => document.body);

  const el = {};
  const widthButtons = [];

  // Кнопки состояний зеркалируют белый список injector.js (Шаг 23a):
  // burger|tabs|modal|reset; подписи — только для отображения.
  const STATE_BUTTONS = [
    { state: "burger", label: "Бургер" },
    { state: "tabs", label: "Табы" },
    { state: "modal", label: "Модальное окно" },
    { state: "reset", label: "Сброс" },
  ];
  const DIFF_WIDTHS = [1440, 768, 390];
  const MAX_DIFF_PERCENT = 15;
  const FRAME_HEIGHT = 420; // высота кадра в px (зеркалит styles.css)
  const FRAMES_GAP = 8; // зазор между кадрами (зеркалит styles.css)

  function make(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  function setStatus(text, cls) {
    el.status.textContent = text;
    el.status.className = cls ? `badge ${cls}` : "badge";
  }

  // --- DOM вкладки ----------------------------------------------------------------

  function buildUI() {
    const root = document.getElementById("splitview-root");
    if (!root) return false;
    root.textContent = "";

    const statusRow = make("div", "splitview-row");
    el.status = make("span", "badge", "Сравнение «ДО / ПОСЛЕ»: загрузка…");
    el.status.id = "splitview-status";
    el.status.setAttribute("role", "status"); // F4/AA-03: live-область статуса
    statusRow.append(make("span", "", "Статус"), el.status);
    root.appendChild(statusRow);

    // Явное предупреждение при donor_available=false (без подмены статуса).
    // WR-07: причина и действие, без технического пути к файлу.
    el.donorWarning = make(
      "p",
      "splitview-warning",
      "Донорская копия сайта недоступна: кадр «ДО» не покажет оригинал. Повторите захват сайта.",
    );
    el.donorWarning.hidden = true;
    el.donorWarning.id = "splitview-donor-warning";
    root.appendChild(el.donorWarning);

    // Переключатель ширины 1440/768/390 px (тот же набор, что в тулбаре).
    const widths = make("fieldset", "viewport-toggle splitview-widths");
    widths.id = "splitview-widths";
    const legend = make("legend", "visually-hidden", "Ширина Split-View");
    widths.appendChild(legend);
    for (const width of DIFF_WIDTHS) {
      const btn = make("button", width === activeWidth ? "active" : "", `${width}px`);
      btn.type = "button";
      btn.dataset.splitWidth = String(width);
      // F4/AA-06/IX-12: состояние кнопки ширины — класс .active И aria-pressed.
      btn.setAttribute("aria-pressed", String(width === activeWidth));
      btn.addEventListener("click", () => applyWidth(width));
      widthButtons.push(btn);
      widths.appendChild(btn);
    }
    root.appendChild(widths);

    // F5/UX-07: переключатель масштаба — «по ширине» (оба кадра равномерно
    // вписываются в панель) либо 1:1 (естественная ширина + прокрутка).
    el.scaleBtn = make("button", "insp-btn splitview-scale-btn", "Масштаб: по ширине");
    el.scaleBtn.type = "button";
    el.scaleBtn.id = "splitview-scale-btn";
    el.scaleBtn.setAttribute("aria-pressed", "true");
    el.scaleBtn.addEventListener("click", () => {
      fitWidth = !fitWidth;
      el.scaleBtn.textContent = fitWidth ? "Масштаб: по ширине" : "Масштаб: 1:1";
      el.scaleBtn.setAttribute("aria-pressed", String(fitWidth));
      applyScale();
    });
    root.appendChild(el.scaleBtn);

    // Два синхронных кадра: донор — статика (БЕЗ allow-scripts), рабочая
    // копия — с allow-scripts (injector.js состояний sf-runtime).
    // F5/VIS-04: у каждого кадра видимая подпись «ДО/ПОСЛЕ» (ранее была
    // только title-атрибут iframe — невидимая глазу).
    const frames = make("div", "splitview-frames");
    // F4/AA-08: контейнер горизонтальной прокрутки фокусируем и прокручивается
    // стрелками ←/→ (иначе клавиатурная прокрутка достижима только «через» iframe).
    frames.tabIndex = 0;
    frames.setAttribute("role", "group");
    frames.setAttribute("aria-label", "Кадры ДО/ПОСЛЕ (горизонтальная прокрутка стрелками)");
    frames.addEventListener("keydown", (event) => {
      if (event.key !== "ArrowLeft" && event.key !== "ArrowRight") return;
      event.preventDefault();
      frames.scrollLeft += event.key === "ArrowRight" ? 64 : -64;
    });
    el.frames = frames;
    function frameWrap(caption, iframe) {
      const wrap = make("div", "splitview-frame-wrap");
      wrap.appendChild(make("div", "splitview-caption", caption));
      const box = make("div", "splitview-frame-box");
      box.appendChild(iframe);
      wrap.appendChild(box);
      return [wrap, box];
    }
    el.donorFrame = document.createElement("iframe");
    el.donorFrame.id = "splitview-donor-frame";
    el.donorFrame.title = "ДО (Донор)";
    el.donorFrame.setAttribute("sandbox", "allow-same-origin");
    el.workingFrame = document.createElement("iframe");
    el.workingFrame.id = "splitview-working-frame";
    el.workingFrame.title = "ПОСЛЕ (Рабочая)";
    el.workingFrame.setAttribute("sandbox", "allow-scripts allow-same-origin");
    const [donorWrap, donorBox] = frameWrap("ДО — донор", el.donorFrame);
    const [workingWrap, workingBox] = frameWrap("ПОСЛЕ — рабочая копия", el.workingFrame);
    el.donorBox = donorBox;
    el.workingBox = workingBox;
    frames.append(donorWrap, workingWrap);
    root.appendChild(frames);
    // F5/UX-07: масштаб пересчитывается при любой смене размера контейнера
    // (показ вкладки, ресайз окна/панели, в т.ч. 2K media-запрос AA-14).
    if (typeof ResizeObserver === "function") {
      new ResizeObserver(() => applyScale()).observe(frames);
    }

    // Кнопки состояний sf-runtime + строка результата (только textContent).
    const stateRow = make("div", "splitview-row");
    stateRow.id = "splitview-state-buttons";
    for (const item of STATE_BUTTONS) {
      const btn = make("button", "insp-btn", item.label); // F5/VIS-01: единый стиль кнопок
      btn.type = "button";
      btn.dataset.sfState = item.state;
      // Без сессионного nonce инжектор команду не примет — кнопки выключены.
      btn.disabled = sessionNonce === "";
      btn.addEventListener("click", () => sendState(item.state));
      stateRow.appendChild(btn);
    }
    root.appendChild(stateRow);
    el.stateResult = make("p", "insp-status", "Состояние: —");
    el.stateResult.id = "splitview-state-result";
    el.stateResult.setAttribute("role", "status"); // F4/AA-03: live-область результата
    root.appendChild(el.stateResult);

    // Визуальная регрессия: кнопка, сводный бейдж OK/Превышен порог, таблица.
    const diffRow = make("div", "splitview-row");
    el.diffBtn = make("button", "insp-btn", "Сравнить версии"); // F5/VIS-01
    el.diffBtn.id = "splitview-diff-btn";
    el.diffBtn.type = "button";
    el.diffBtn.addEventListener("click", () => void runVisualDiff());
    el.diffBadge = make("span", "badge", "—");
    el.diffBadge.id = "splitview-diff-badge";
    diffRow.append(el.diffBtn, el.diffBadge);
    root.appendChild(diffRow);
    el.diffResults = make("div", "splitview-diff-results");
    el.diffResults.id = "splitview-diff-results";
    root.appendChild(el.diffResults);
    return true;
  }

  // Синхронная ширина обоих кадров + активная кнопка переключателя.
  function applyWidth(width) {
    activeWidth = width;
    for (const btn of widthButtons) {
      const active = Number(btn.dataset.splitWidth) === width;
      btn.classList.toggle("active", active);
      btn.setAttribute("aria-pressed", String(active)); // F4/AA-06
    }
    el.donorFrame.style.width = `${width}px`;
    el.workingFrame.style.width = `${width}px`;
    applyScale();
  }

  // applyScale — F5/UX-07: в режиме «по ширине» оба кадра равномерно
  // масштабируются под ширину контейнера (transform: scale, origin top-left,
  // обёртка overflow hidden); в режиме 1:1 кадры держат естественную ширину,
  // контейнер прокручивается горизонтально.
  function applyScale() {
    if (!el.donorBox || !el.workingBox) return;
    const boxes = [el.donorBox, el.workingBox];
    const frameEls = [el.donorFrame, el.workingFrame];
    if (!fitWidth) {
      for (const box of boxes) {
        box.style.width = `${activeWidth}px`;
        box.style.height = `${FRAME_HEIGHT}px`;
      }
      for (const f of frameEls) f.style.transform = "";
      return;
    }
    const avail = el.frames ? el.frames.clientWidth : 0;
    const scale = avail > 0 ? Math.min(1, (avail - FRAMES_GAP) / (2 * activeWidth)) : 1;
    for (const box of boxes) {
      box.style.width = `${Math.floor(activeWidth * scale)}px`;
      box.style.height = `${Math.floor(FRAME_HEIGHT * scale)}px`;
    }
    for (const f of frameEls) f.style.transform = scale < 1 ? `scale(${scale})` : "";
  }

  // --- SF_TEST_STATE / SF_STATE_RESULT (контракт injector.js, Шаг 23a) -----------

  function sendState(state) {
    const frame = el.workingFrame;
    if (!frame?.contentWindow || previewOrigin === "" || sessionNonce === "") return;
    // Ровно три ключа {type, nonce, state} — строгий набор injector.js;
    // targetOrigin — точный previewOrigin (НИКОГДА "*").
    frame.contentWindow.postMessage(
      { type: "SF_TEST_STATE", nonce: sessionNonce, state },
      previewOrigin,
    );
  }

  // Приём SF_STATE_RESULT: все четыре условия (origin, source, разбор,
  // nonce) — любое несовпадение молчаливый отказ; вывод только textContent.
  function onWindowMessage(event) {
    if (event.origin !== previewOrigin) return;
    if (!el.workingFrame || event.source !== el.workingFrame.contentWindow) return;
    const parse = window.SFPreviewBridge?.parseStateResult;
    if (typeof parse !== "function") return;
    const msg = parse(event.data);
    if (msg === null || msg.nonce !== sessionNonce) return;
    const item = STATE_BUTTONS.find((entry) => entry.state === msg.state);
    const label = item ? item.label : msg.state;
    el.stateResult.textContent =
      `${label}: ${msg.found ? "найдено" : "не найдено"}` +
      `${msg.active ? ", активно" : ", не активно"}`;
  }
  window.addEventListener("message", onWindowMessage);

  // --- HTTP-обёртка (общее ядро web/js/core.js: X-SF-Token через apiFetch) ----------

  function apiCall(path, init = {}) {
    return SFCore.apiCall(apiFetch, path, init);
  }

  function projectUrl(suffix) {
    return `/api/projects/${encodeURIComponent(currentProject)}${suffix}`;
  }

  // --- Загрузка конфигурации Split-View ------------------------------------------

  async function load() {
    const result = await apiCall(projectUrl("/splitview"));
    if (!result.ok) {
      setStatus(SFCore.errorText(result, "Не удалось загрузить конфигурацию Split-View"), "err");
      return;
    }
    const data = result.data;
    if (typeof data?.donor_path === "string" && data.donor_path !== "") donorPath = data.donor_path;
    if (typeof data?.working_path === "string" && data.working_path !== "") {
      workingPath = data.working_path;
    }
    el.donorWarning.hidden = data?.donor_available === true;
    el.donorFrame.src = previewOrigin + donorPath;
    el.workingFrame.src = previewOrigin + workingPath;
    applyWidth(activeWidth);
    // Канон имени функции (WR-15): вкладка «ДО / ПОСЛЕ», кнопка «Сравнить версии».
    setStatus("Сравнение «ДО / ПОСЛЕ»: загружено", "ok");
  }

  // --- Визуальная регрессия: POST /visual-diff ------------------------------------

  function fmtPercent(value) {
    return typeof value === "number" && Number.isFinite(value) ? `${value.toFixed(2)}%` : "—";
  }

  async function runVisualDiff() {
    // F4/IX-03: защита от повторного входа — двойной клик по «Сравнить
    // версии» больше не шлёт два POST и не смешивает результаты.
    if (busy || !tryGate()) return;
    setBusy(true);
    try {
      await runVisualDiffInner();
    } finally {
      setBusy(false);
    }
  }

  async function runVisualDiffInner() {
    el.diffBadge.textContent = "—";
    el.diffBadge.className = "badge";
    el.diffResults.textContent = "";
    const result = await apiCall(projectUrl("/visual-diff"), {
      method: "POST",
      body: JSON.stringify({ widths: DIFF_WIDTHS, max_diff_percent: MAX_DIFF_PERCENT }),
    });
    // F5/UX-14: 409 — сравнение невозможно (нет донорской/рабочей копии):
    // текст сервера с причиной и действием показывается как warn, бейдж
    // остаётся нейтральным (не «Ошибка» — это не сбой, а состояние проекта).
    if (result.status === 409) {
      el.diffBadge.textContent = "—";
      el.diffBadge.className = "badge";
      el.diffResults.appendChild(
        make("p", "insp-status insp-status-warn", SFCore.errorText(result, "Сравнение недоступно")),
      );
      return;
    }
    if (!result.ok) {
      el.diffBadge.textContent = "Ошибка";
      el.diffBadge.className = "badge err";
      el.diffResults.appendChild(
        make(
          "p",
          "insp-status insp-status-err",
          SFCore.errorText(result, "Визуальная проверка не выполнена"),
        ),
      );
      return;
    }
    const data = result.data;
    const passed = data?.passed === true;
    // Бейдж строго через textContent: OK / Превышен порог расхождения (порог назван).
    const threshold = `Превышен порог расхождения (${MAX_DIFF_PERCENT}%)`;
    el.diffBadge.textContent = passed ? "OK" : threshold;
    el.diffBadge.className = passed ? "badge ok" : "badge err";
    const viewports = Array.isArray(data?.viewports) ? data.viewports : [];
    for (const vp of viewports) {
      el.diffResults.appendChild(
        make(
          "div",
          "splitview-row",
          `${vp?.width ?? "—"}px: ${fmtPercent(vp?.diff_percent)} — ` +
            `${vp?.passed === true ? "OK" : threshold}`,
        ),
      );
      const sections = Array.isArray(vp?.sections) ? vp.sections : [];
      for (const section of sections) {
        el.diffResults.appendChild(
          make(
            "p",
            "insp-status",
            `Секция ${section?.x ?? 0}×${section?.y ?? 0}: ${fmtPercent(section?.percent)} расхождения`,
          ),
        );
      }
    }
  }

  // setBusy — F4/IX-03/IX-17: блокировка кнопки visual-diff на время запроса
  // (зеркало inspector.js) + захват/освобождение проектного лока.
  function setBusy(next) {
    if (next) focusKeeper.beforeDisable();
    busy = next;
    if (busyGate !== null) {
      if (next && !gateHeld) gateHeld = busyGate.begin();
      else if (!next && gateHeld) {
        busyGate.end();
        gateHeld = false;
      }
    }
    syncGateControls();
    if (!next) focusKeeper.afterEnable();
  }

  function syncGateControls() {
    const gateBusy = busyGate?.isBusy() === true;
    if (el.diffBtn) el.diffBtn.disabled = busy || gateBusy;
  }

  // tryGate — F4/IX-17: честный отказ, если проектный лок занят другой
  // панелью (тихий отказ по условию busy исключён).
  function tryGate() {
    if (busyGate === null || !busyGate.isBusy() || busy) return true;
    setStatus("Операция над проектом уже выполняется — дождитесь её завершения.", "warn");
    return false;
  }

  // refreshWorking — F4/IX-07: обновление кадра «ПОСЛЕ (Рабочая)» после
  // мутаций проекта (вызывается из app.js при смене ревизии RevStore):
  // иначе SplitView расходится с главным превью. ?sf_rev= снимает кэш
  // (тот же приём, что у главного iframe в app.js).
  function refreshWorking(rev) {
    if (!el.workingFrame || previewOrigin === "") return;
    const suffix =
      typeof rev === "number" && rev > 0 ? `?sf_rev=${encodeURIComponent(String(rev))}` : "";
    el.workingFrame.src = previewOrigin + workingPath + suffix;
  }

  // --- Публичный API (вызывается из web/app.js) ------------------------------------

  function init(config) {
    if (typeof config.apiFetch !== "function") return;
    apiFetch = config.apiFetch;
    currentProject = typeof config.project === "string" ? config.project : "";
    previewOrigin = typeof config.origin === "string" ? config.origin : "";
    sessionNonce = typeof config.nonce === "string" ? config.nonce : "";
    // F4/IX-17: проектный лок — подписка гасит кнопку на время чужой мутации.
    busyGate = config.busy && typeof config.busy.begin === "function" ? config.busy : null;
    if (busyGate) busyGate.subscribe(() => syncGateControls());
    if (!buildUI()) return;
    // Стенды 19–22: пустой проект — нейтральный статус и ноль запросов
    // к /api/projects/... (инициализация без проекта не трогает сеть).
    if (currentProject === "") {
      // WR-05: единая формулировка — причина и действие, не только «недоступно».
      setStatus(
        "Проект не подключён — редактирование недоступно. Откройте страницу с ?project=<имя> или выберите проект в тулбаре.",
        "",
      );
      return;
    }
    if (previewOrigin === "") {
      setStatus("Превью не настроено — сравнение «ДО / ПОСЛЕ» недоступно.", "");
      return;
    }
    void load();
  }

  window.SFSplitView = { init, refreshWorking };
})();
