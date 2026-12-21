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

  const el = {};
  const widthButtons = [];

  // Кнопки состояний зеркалируют белый список injector.js (Шаг 23a):
  // burger|tabs|modal|reset; подписи — только для отображения.
  const STATE_BUTTONS = [
    { state: "burger", label: "Бургер" },
    { state: "tabs", label: "Табы" },
    { state: "modal", label: "Модалка" },
    { state: "reset", label: "Сброс" },
  ];
  const DIFF_WIDTHS = [1440, 768, 390];
  const MAX_DIFF_PERCENT = 15;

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
    el.status = make("span", "badge", "Split-View: загрузка…");
    el.status.id = "splitview-status";
    statusRow.append(make("span", "", "Статус"), el.status);
    root.appendChild(statusRow);

    // Явное предупреждение при donor_available=false (без подмены статуса).
    el.donorWarning = make(
      "p",
      "splitview-warning",
      "Донор недоступен: каталог donor/ пуст — кадр «ДО» не покажет оригинал.",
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
      btn.addEventListener("click", () => applyWidth(width));
      widthButtons.push(btn);
      widths.appendChild(btn);
    }
    root.appendChild(widths);

    // Два синхронных кадра: донор — статика (БЕЗ allow-scripts), рабочая
    // копия — с allow-scripts (injector.js состояний sf-runtime).
    const frames = make("div", "splitview-frames");
    el.donorFrame = document.createElement("iframe");
    el.donorFrame.id = "splitview-donor-frame";
    el.donorFrame.title = "ДО (Донор)";
    el.donorFrame.setAttribute("sandbox", "allow-same-origin");
    el.workingFrame = document.createElement("iframe");
    el.workingFrame.id = "splitview-working-frame";
    el.workingFrame.title = "ПОСЛЕ (Рабочая)";
    el.workingFrame.setAttribute("sandbox", "allow-scripts allow-same-origin");
    frames.append(el.donorFrame, el.workingFrame);
    root.appendChild(frames);

    // Кнопки состояний sf-runtime + строка результата (только textContent).
    const stateRow = make("div", "splitview-row");
    stateRow.id = "splitview-state-buttons";
    for (const item of STATE_BUTTONS) {
      const btn = make("button", "", item.label);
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
    root.appendChild(el.stateResult);

    // Визуальная регрессия: кнопка, сводный бейдж OK/Превышен порог, таблица.
    const diffRow = make("div", "splitview-row");
    el.diffBtn = make("button", "", "Визуальная проверка");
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
      btn.classList.toggle("active", Number(btn.dataset.splitWidth) === width);
    }
    el.donorFrame.style.width = `${width}px`;
    el.workingFrame.style.width = `${width}px`;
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
      `${label}: ${msg.found ? "состояние найдено" : "состояние не найдено"}, ` +
      `${msg.active ? "активно" : "не активно"}`;
  }
  window.addEventListener("message", onWindowMessage);

  // --- HTTP-обёртка (зеркало audit_panel.js: X-SF-Token через apiFetch) ----------

  async function apiCall(path, init = {}) {
    const opts = { ...init };
    if (opts.body !== undefined) {
      const headers = new Headers(opts.headers);
      headers.set("Content-Type", "application/json");
      opts.headers = headers;
    }
    let resp;
    try {
      resp = await apiFetch(path, opts);
    } catch (err) {
      return {
        ok: false,
        status: 0,
        data: null,
        networkError: err instanceof Error ? err.message : String(err),
      };
    }
    let data = null;
    try {
      data = await resp.json();
    } catch {
      data = null;
    }
    return { ok: resp.ok, status: resp.status, data, networkError: "" };
  }

  function errorText(result, fallback) {
    if (result.networkError) return `Сетевая ошибка: ${result.networkError}`;
    const msg = result.data && typeof result.data.error === "string" ? result.data.error : "";
    if (msg) return msg;
    return `${fallback} (HTTP ${result.status})`;
  }

  function projectUrl(suffix) {
    return `/api/projects/${encodeURIComponent(currentProject)}${suffix}`;
  }

  // --- Загрузка конфигурации Split-View ------------------------------------------

  async function load() {
    const result = await apiCall(projectUrl("/splitview"));
    if (!result.ok) {
      setStatus(errorText(result, "Не удалось загрузить конфигурацию Split-View"), "err");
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
    setStatus("Split-View: загружен", "ok");
  }

  // --- Визуальная регрессия: POST /visual-diff ------------------------------------

  function fmtPercent(value) {
    return typeof value === "number" && Number.isFinite(value) ? `${value.toFixed(2)}%` : "—";
  }

  async function runVisualDiff() {
    el.diffBadge.textContent = "—";
    el.diffBadge.className = "badge";
    el.diffResults.textContent = "";
    const result = await apiCall(projectUrl("/visual-diff"), {
      method: "POST",
      body: JSON.stringify({ widths: DIFF_WIDTHS, max_diff_percent: MAX_DIFF_PERCENT }),
    });
    if (!result.ok) {
      el.diffBadge.textContent = "Ошибка";
      el.diffBadge.className = "badge err";
      el.diffResults.appendChild(
        make(
          "p",
          "insp-status insp-status-err",
          errorText(result, "Визуальная проверка не выполнена"),
        ),
      );
      return;
    }
    const data = result.data;
    const passed = data?.passed === true;
    // Бейдж строго через textContent: OK / Превышен порог.
    el.diffBadge.textContent = passed ? "OK" : "Превышен порог";
    el.diffBadge.className = passed ? "badge ok" : "badge err";
    const viewports = Array.isArray(data?.viewports) ? data.viewports : [];
    for (const vp of viewports) {
      el.diffResults.appendChild(
        make(
          "div",
          "splitview-row",
          `${vp?.width ?? "—"}px: ${fmtPercent(vp?.diff_percent)} — ` +
            `${vp?.passed === true ? "OK" : "Превышен порог"}`,
        ),
      );
      const sections = Array.isArray(vp?.sections) ? vp.sections : [];
      for (const section of sections) {
        el.diffResults.appendChild(
          make(
            "p",
            "insp-status",
            `Секция (${section?.x ?? 0}, ${section?.y ?? 0}) ` +
              `${section?.width ?? 0}×${section?.height ?? 0}: ${fmtPercent(section?.percent)} ` +
              `(${section?.diff_pixels ?? 0}/${section?.total_pixels ?? 0} px)`,
          ),
        );
      }
    }
  }

  // --- Публичный API (вызывается из web/app.js) ------------------------------------

  function init(config) {
    if (typeof config.apiFetch !== "function") return;
    apiFetch = config.apiFetch;
    currentProject = typeof config.project === "string" ? config.project : "";
    previewOrigin = typeof config.origin === "string" ? config.origin : "";
    sessionNonce = typeof config.nonce === "string" ? config.nonce : "";
    if (!buildUI()) return;
    // Стенды 19–22: пустой проект — нейтральный статус и ноль запросов
    // к /api/projects/... (инициализация без проекта не трогает сеть).
    if (currentProject === "") {
      setStatus("Проект не подключён — Split-View недоступен.", "");
      return;
    }
    if (previewOrigin === "") {
      setStatus("Превью не настроено — Split-View недоступен.", "");
      return;
    }
    void load();
  }

  window.SFSplitView = { init };
})();
