// SiteForge Go — каркас UI (Шаг 19): сессионный токен, живой лог задач по
// SSE, heartbeat-контроль окна (Шаг 04). Без фреймворков и сборщиков:
// обычный браузерный JavaScript, отдаётся из embed.FS сервером 8787.
//
// Безопасность: все запросы к /api/ несут заголовок X-SF-Token (модель
// APIServer, Шаг 05). Токен выдаётся точкой /session (защищена
// middleware Host/Origin). SSE-поток читается через fetch + ReadableStream,
// потому что EventSource не умеет произвольные заголовки.

const apiStatusEl = document.getElementById("api-status");
const logStreamEl = document.getElementById("log-stream");
const jobsListEl = document.getElementById("jobs-list");
const progressBarEl = document.getElementById("progress-bar");
const progressTrackEl = document.querySelector(".progress-track");
// F2/UX-01/UX-04: селектор проектов, мастер «+ Новый проект» и баннер
// серверного режима.
const projectSelectEl = document.getElementById("project-select");
const newProjectBtn = document.getElementById("new-project-btn");
const serverBannerEl = document.getElementById("server-banner");
const npModal = document.getElementById("new-project-modal");
const npForm = document.getElementById("np-form");
const npUrlEl = document.getElementById("np-url");
const npNameEl = document.getElementById("np-name");
const npErrorEl = document.getElementById("np-error");
const npSubmitEl = document.getElementById("np-submit");
const npCloseEl = document.getElementById("np-close");
const npProgressEl = document.getElementById("np-progress");
const npProgressTextEl = document.getElementById("np-progress-text");
const npCancelEl = document.getElementById("np-cancel");

let sessionToken = "";
let sessionOk = false;
let sseStopped = false;
// F2: текущий проект панелей (URL ?project= имеет приоритет над серверным
// previewConfig.project) и задача захвата открытого мастера (для SSE-прогресса
// и отмены).
let currentProject = "";
let activeCaptureJobId = "";
let activeCaptureProject = "";
// F4/IX-09: идентификатор «главной» задачи, за которой следит прогресс-бар
// (первая сообщившая о прогрессе); параллельные задачи его не перетирают.
let barJobId = "";

// F1/IX-05: единый источник истины ревизии проекта — панели получают store
// через init({rev}); независимых currentRev/projectRev в панелях больше нет.
const projectRevStore = SFCore.createRevStore();

// F4/IX-17: проектный лок «одна мутация за раз» — передаётся всем панелям
// как init config.busy; параллельные мутации разных панелей одного проекта
// отбиваются честным статусом вместо 409-шторма.
const projectBusy = SFCore.createBusyCoordinator();

// F4/IX-07: при любой смене ревизии проекта обновлять рабочий кадр SplitView
// («ПОСЛЕ»), иначе сравнение расходится с превью после мутаций. RevStore.set
// игнорирует равные ревизии, поэтому лишних вызовов при выборе блока нет.
projectRevStore.subscribe((rev) => {
  if (window.SFSplitView && typeof window.SFSplitView.refreshWorking === "function") {
    window.SFSplitView.refreshWorking(rev);
  }
});

// --- Токен сессии и health-проверка -----------------------------------------

// fetchSessionToken бросает Error с видом причины: "network" (обрыв связи),
// "http:<код>" (сервер ответил не-ok — серверный режим), "empty" (пустой токен).
async function fetchSessionToken() {
  let resp;
  try {
    resp = await fetch("/session", { cache: "no-store" });
  } catch {
    throw new Error("network");
  }
  if (!resp.ok) throw new Error(`http:${resp.status}`);
  const data = await resp.json().catch(() => null);
  sessionToken = data && typeof data.token === "string" ? data.token : "";
  if (!sessionToken) throw new Error("empty");
}

async function initSession() {
  let tokenErr = null;
  try {
    await fetchSessionToken();
  } catch (err) {
    tokenErr = err;
  }
  if (tokenErr) {
    // Серверный режим (Basic Auth) не выдаёт /session: каркас работает без
    // API-слоя задач, бейдж честно сообщает о недоступности; F2/UX-04 —
    // явный баннер «редактор недоступен» вместо мёртвого кадра превью.
    // WR-09: обрыв сети и серверный режим различаются в надписи бейджа.
    sessionToken = "";
    sessionOk = false;
    if (String(tokenErr.message).startsWith("http:")) {
      setApiStatus("API: недоступен", "err");
      serverBannerEl.hidden = false;
    } else if (tokenErr.message === "empty") {
      setApiStatus("API: ошибка", "err");
    } else {
      setApiStatus("API: нет сети", "err");
    }
    return;
  }
  try {
    const resp = await apiFetch("/api/ping");
    sessionOk = resp.ok;
    // WR-09: 401/403 (протухший токен после перезапуска сервера) — отдельная
    // надпись с действием, не смешанная с «сети нет».
    if (sessionOk) setApiStatus("API: подключено", "ok");
    else if (resp.status === 401 || resp.status === 403)
      setApiStatus("API: сессия истекла — обновите страницу", "err");
    else setApiStatus("API: ошибка", "err");
  } catch {
    sessionOk = false;
    setApiStatus("API: нет сети", "err");
  }
}

function setApiStatus(text, cls) {
  apiStatusEl.textContent = text;
  apiStatusEl.className = cls ? `badge ${cls}` : "badge";
}

// F1/IX-05: таймаут отмены по умолчанию — зависший запрос (SSH-деплой,
// visual-diff, ИИ-правка) более 5 минут отменяется AbortController'ом,
// кнопка панели разблокируется. Переопределяется options.timeoutMs.
const API_TIMEOUT_MS = 300000;

// apiFetch — единственный способ обращения к API: X-SF-Token обязателен.
// SSE-поток /api/events — живое соединение, таймаут на него не ставится.
function apiFetch(path, options = {}) {
  const { timeoutMs, ...rest } = options;
  const headers = new Headers(rest.headers);
  if (sessionToken) headers.set("X-SF-Token", sessionToken);
  const init = { ...rest, headers, cache: "no-store" };
  if (!path.startsWith("/api/events")) {
    const controller = new AbortController();
    init.signal = controller.signal;
    setTimeout(
      () => controller.abort(),
      typeof timeoutMs === "number" ? timeoutMs : API_TIMEOUT_MS,
    );
  }
  return fetch(path, init);
}

// --- Шаг 20b: мост превью (postMessage nonce/origin) -------------------------

const previewIframe = document.getElementById("preview");

// Шаг 21b: перезагрузка iframe превью после мутаций блока/Undo/Redo —
// query-параметр ?sf_rev=<rev> на том же previewOrigin снимает устаревший
// кэш; слушатель bridge.js живёт в родительском окне и переживает
// навигацию iframe, SF_VIEWPORT_READY приходит заново. Первичная загрузка
// остаётся строго `${cfg.origin}/` без параметров.
let previewOriginCache = "";
function reloadPreviewIframe(rev) {
  if (previewOriginCache === "") return;
  // F5/IX-16: при перезагрузке кадра selections сбрасывается — старое
  // «Выбран …» с классом .selected больше не висит над новым кадром
  // (новый выбор придёт свежим SF_SELECT после перезагрузки).
  const selectEl = document.getElementById("select-block");
  const hoverEl = document.getElementById("hover-block");
  if (selectEl) {
    selectEl.textContent = "—";
    selectEl.classList.remove("selected");
  }
  if (hoverEl) hoverEl.textContent = "—";
  previewIframe.src = `${previewOriginCache}/?sf_rev=${encodeURIComponent(String(rev))}`;
}

// F4/IX-06: пересчёт Deploy Gate после успешных мутаций панелей, отличный
// от панели аудита (сама панель аудита пересчитывает Gate в afterMutation).
// Повторный вызов поглощается busy-гардом SFAuditPanel.load.
function reloadPreviewAndGate(rev) {
  reloadPreviewIframe(rev);
  if (window.SFAuditPanel && typeof window.SFAuditPanel.load === "function") {
    void window.SFAuditPanel.load();
  }
}

// initPreviewBridge получает сессионные параметры превью с защищённого
// эндпоинта /api/preview-config (X-SF-Token + Host/Origin), подключает
// iframe к точному previewOrigin и вешает слушатель bridge.js. Все четыре
// условия приёма сообщений (origin, source, nonce, белый список) проверяет
// SFPreviewBridge; в UI выводятся только через textContent.
async function initPreviewBridge() {
  let cfg;
  try {
    const resp = await apiFetch("/api/preview-config");
    if (!resp.ok) return;
    cfg = await resp.json();
  } catch {
    return; // Нет API-слоя (серверный режим) — мост остаётся отключённым.
  }
  if (
    !cfg ||
    typeof cfg.nonce !== "string" ||
    cfg.nonce === "" ||
    typeof cfg.origin !== "string" ||
    cfg.origin === ""
  ) {
    return;
  }
  const statusEl = document.getElementById("preview-status");
  const stateEl = document.getElementById("bridge-state");
  const hoverEl = document.getElementById("hover-block");
  const selectEl = document.getElementById("select-block");
  statusEl.hidden = false;
  // Шаг 21b/F2: ID проекта для панелей — явный выбор URL (?project=,
  // ставит селектор проектов) имеет приоритет над серверным
  // previewConfig.project (единственный/последний обновлённый проект
  // десктопного режима). Если проект пуст, панели показывают
  // «Проект не подключён» и не делают запросов к /api/projects/...
  // (стенд Шага 20: InspectorAPI не подключён).
  const urlProject = new URLSearchParams(location.search).get("project") || "";
  currentProject =
    urlProject !== "" ? urlProject : typeof cfg.project === "string" ? cfg.project : "";
  previewOriginCache = cfg.origin;
  if (window.SFInspector) {
    window.SFInspector.init({
      apiFetch,
      project: currentProject,
      reloadPreview: reloadPreviewAndGate,
      rev: projectRevStore,
      busy: projectBusy,
    });
  }
  // Шаг 22b: мастер школы и панель аудита получают тот же контракт init, что
  // и инспектор (apiFetch + project + reloadPreview); при пустом project
  // выводят «Проект не подключён» и не делают запросов к /api/projects/...
  if (window.SFSchoolWizard) {
    window.SFSchoolWizard.init({
      apiFetch,
      project: currentProject,
      reloadPreview: reloadPreviewAndGate,
      rev: projectRevStore,
      busy: projectBusy,
    });
  }
  if (window.SFAuditPanel) {
    window.SFAuditPanel.init({
      apiFetch,
      project: currentProject,
      reloadPreview: reloadPreviewIframe,
      rev: projectRevStore,
      busy: projectBusy,
    });
  }
  // Шаг 23b: Split-View «ДО / ПОСЛЕ» получает тот же контракт плюс
  // previewOrigin и сессионный nonce для iframe и postMessage
  // (SF_TEST_STATE/SF_STATE_RESULT); при пустом проекте — нейтральный
  // статус и никаких запросов к /api/projects/... (стенды 19–22).
  if (window.SFSplitView) {
    window.SFSplitView.init({
      apiFetch,
      project: currentProject,
      origin: cfg.origin,
      nonce: cfg.nonce,
      busy: projectBusy,
    });
  }
  // Шаг 24b: SEO-редактор и настройки слотов ИИ получают тот же контракт
  // (apiFetch + project + reloadPreview); при пустом проекте — нейтральный
  // статус и ноль запросов к /api/projects/...; глобальные /api/ai/...
  // вызываются только по явному действию пользователя (стенды 19–23).
  if (window.SFSeoSettings) {
    window.SFSeoSettings.init({
      apiFetch,
      project: currentProject,
      reloadPreview: reloadPreviewAndGate,
      rev: projectRevStore,
      busy: projectBusy,
    });
  }
  // Шаг 28c: панель деплоя (сборка с Deploy Gate, SSH-деплой, откат) получает
  // тот же контракт init; при пустом проекте — нейтральный статус и ноль
  // запросов к /api/projects/... (стенды 19–27).
  if (window.SFDeployPanel) {
    window.SFDeployPanel.init({
      apiFetch,
      project: currentProject,
      busy: projectBusy,
    });
  }
  window.SFPreviewBridge.attachPreviewBridge({
    iframe: previewIframe,
    nonce: cfg.nonce,
    origin: cfg.origin,
    onEvent(msg) {
      // Безопасный вывод: только textContent и классы, никогда innerHTML.
      if (msg.type === "SF_VIEWPORT_READY") {
        stateEl.textContent = "готов";
        stateEl.className = "badge ok";
      } else if (msg.type === "SF_HOVER") {
        hoverEl.textContent = msg.blockId;
      } else if (msg.type === "SF_SELECT") {
        selectEl.textContent = msg.blockId;
        selectEl.classList.add("selected");
        // Шаг 21b: панель правки загружает состояние выбранного блока
        // (при непустом project; иначе — только нейтральный статус).
        if (window.SFInspector) window.SFInspector.onBlockSelected(msg.blockId);
      }
    },
  });
  // Подключение iframe к точному previewOrigin (порт из ответа сервера,
  // не захардкожен в HTML); перезагрузка гарантирует, что SF_VIEWPORT_READY
  // будет отправлен уже после навешивания слушателя.
  previewIframe.src = `${cfg.origin}/`;
}

// --- F2/UX-01: выбор проекта и мастер «+ Новый проект» ----------------------

// populateProjectSelect заполняет селектор из GET /api/projects и отмечает
// текущий проект; если список недоступен — селектор остаётся отключённым.
async function populateProjectSelect() {
  const result = await SFCore.apiCall(apiFetch, "/api/projects");
  if (!result.ok || !result.data || !Array.isArray(result.data.projects)) return;
  projectSelectEl.textContent = "";
  const placeholder = document.createElement("option");
  placeholder.value = "";
  placeholder.textContent = "—";
  projectSelectEl.appendChild(placeholder);
  for (const p of result.data.projects) {
    if (!p || typeof p.id !== "string" || p.id === "") continue;
    const opt = document.createElement("option");
    opt.value = p.id;
    opt.textContent = typeof p.name === "string" && p.name !== "" ? `${p.name} (${p.id})` : p.id;
    projectSelectEl.appendChild(opt);
  }
  if (currentProject !== "") projectSelectEl.value = currentProject;
  projectSelectEl.disabled = false;
}

// Смена проекта — перезагрузка страницы с ?project=: панели, RevStore и SSE
// пересоздаются с новой ревизией. shortcut: корень превью сервера фиксируется
// при старте (cmd/siteforge/main.go selectStartupProject) — iframe не
// пересоздаётся под выбранный проект до перезапуска приложения.
projectSelectEl.addEventListener("change", () => {
  const id = projectSelectEl.value;
  if (id === "") return;
  const params = new URLSearchParams(location.search);
  params.set("project", id);
  location.search = params.toString();
});

// validateDonorURL — клиентская http/https-валидация + SSRF-пре-чек
// (ui_specs/04 §2.1): localhost и приватные диапазоны блокируются до отправки.
// Серверная защита от SSRF не заменяется этой проверкой, а дополняется ею.
function validateDonorURL(raw) {
  let u;
  try {
    u = new URL(raw);
  } catch {
    return "некорректный URL";
  }
  if (u.protocol !== "http:" && u.protocol !== "https:") return "разрешены только http/https";
  const host = u.hostname.replace(/^\[|\]$/g, "").toLowerCase();
  if (host === "localhost" || host.endsWith(".localhost")) {
    return "localhost запрещён (SSRF-политика)";
  }
  const v4 = host.match(/^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/);
  if (v4) {
    const a = Number(v4[1]);
    const b = Number(v4[2]);
    const private4 =
      a === 0 ||
      a === 10 ||
      a === 127 ||
      (a === 169 && b === 254) ||
      (a === 172 && b >= 16 && b <= 31) ||
      (a === 192 && b === 168);
    if (private4) return "приватный IP запрещён (SSRF-политика)";
  }
  if (host === "::1" || /^f[cd][0-9a-f]{2}:/i.test(host) || /^fe[89ab][0-9a-f]:/i.test(host)) {
    return "приватный IPv6 запрещён (SSRF-политика)";
  }
  return "";
}

function showNpError(text) {
  npErrorEl.textContent = text;
  npErrorEl.hidden = false;
}

newProjectBtn.addEventListener("click", () => {
  npForm.reset();
  npErrorEl.hidden = true;
  npProgressEl.hidden = true;
  npSubmitEl.disabled = false;
  npCancelEl.disabled = true;
  npModal.showModal();
});
npCloseEl.addEventListener("click", () => npModal.close());

// Запуск: POST /api/projects (создание) → POST .../jobs/capture (захват);
// прогресс и отмена — через SSE-поток и POST .../jobs/capture/cancel.
npForm.addEventListener("submit", async (event) => {
  event.preventDefault();
  const url = npUrlEl.value.trim();
  const name = npNameEl.value.trim();
  const validationError = validateDonorURL(url);
  if (validationError !== "") {
    showNpError(validationError);
    return;
  }
  npErrorEl.hidden = true;
  npSubmitEl.disabled = true;
  const created = await SFCore.apiCall(apiFetch, "/api/projects", {
    method: "POST",
    body: JSON.stringify({ name: name !== "" ? name : new URL(url).hostname, source_url: url }),
  });
  if (
    !created.ok ||
    !created.data ||
    typeof created.data.id !== "string" ||
    created.data.id === ""
  ) {
    showNpError(SFCore.errorText(created, "не удалось создать проект"));
    npSubmitEl.disabled = false;
    return;
  }
  const project = created.data.id;
  const started = await SFCore.apiCall(
    apiFetch,
    `/api/projects/${encodeURIComponent(project)}/jobs/capture`,
    { method: "POST", body: "{}" },
  );
  if (!started.ok || !started.data || typeof started.data.job_id !== "string") {
    showNpError(SFCore.errorText(started, "не удалось запустить захват"));
    npSubmitEl.disabled = false;
    return;
  }
  activeCaptureProject = project;
  activeCaptureJobId = started.data.job_id;
  npProgressEl.hidden = false;
  npProgressTextEl.textContent = "захват: задача запущена…";
  npCancelEl.disabled = false;
});

npCancelEl.addEventListener("click", async () => {
  if (activeCaptureProject === "") return;
  npCancelEl.disabled = true;
  const result = await SFCore.apiCall(
    apiFetch,
    `/api/projects/${encodeURIComponent(activeCaptureProject)}/jobs/capture/cancel`,
    { method: "POST" },
  );
  if (!result.ok) {
    showNpError(SFCore.errorText(result, "не удалось отменить задачу"));
    npCancelEl.disabled = false;
  }
});

// handleCaptureEvent — обновление модалки по событиям своей задачи захвата
// (терминальные события возвращают форму в исходное состояние).
function handleCaptureEvent(ev) {
  if (ev.type === "job.log") {
    npProgressTextEl.textContent = `захват: ${ev.message || ""}`;
  } else if (ev.type === "job.progress" || ev.type === "job.step_done") {
    npProgressTextEl.textContent = `захват: прогресс ${ev.done || 0}/${ev.total || 0}`;
  } else if (ev.type === "job.succeeded") {
    npProgressTextEl.textContent = "захват завершён успешно";
    npCancelEl.disabled = true;
    // ui_specs/04 §3: новый проект становится активным в главном окне.
    const params = new URLSearchParams(location.search);
    params.set("project", activeCaptureProject);
    location.search = params.toString();
  } else if (ev.type === "job.failed") {
    npProgressTextEl.textContent = `захват завершился ошибкой: ${ev.message || "ошибка шага"}`;
    npCancelEl.disabled = true;
    npSubmitEl.disabled = false;
    showNpError("захват завершился ошибкой — подробности в живом логе");
  } else if (ev.type === "job.canceled") {
    npProgressTextEl.textContent = "захват отменён";
    npCancelEl.disabled = true;
    npSubmitEl.disabled = false;
  }
}

// --- Heartbeat-контроль окна (Шаг 04, SPEC_v3.md §1) ------------------------
// Сервер фиксирует обращения и при закрытии окна прекращает их получение.

async function beat() {
  try {
    await fetch("/heartbeat", { cache: "no-store" });
  } catch {
    // Окно закрывается — сервер увидит молчание сам; здесь делать нечего.
  }
}

// --- Живой лог: SSE-поток задач ----------------------------------------------

// connectSSE — цикл подключения с переподключением: разрыв потока (в том
// числе перезапуск сервера) не роняет UI. F1/IX-08: пауза растёт экспоненциально
// (2с → ×2 → потолок 30с) и сбрасывается после успешно принятого кадра; при
// 401/403 (протухший токен после перезапуска сервера) сессия перепроверяется
// через /session — старый токен не зацикливает переподключения.
async function connectSSE() {
  let backoff = 2000;
  while (!sseStopped && sessionOk) {
    let reader = null;
    let gotFrame = false;
    try {
      const resp = await apiFetch("/api/events");
      if (resp.status === 401 || resp.status === 403) {
        await initSession(); // ре-верификация токена; при неудаче цикл выйдет
        if (sessionOk) backoff = 2000;
        continue;
      }
      if (!resp.ok || !resp.body) throw new Error(`HTTP ${resp.status}`);
      reader = resp.body.getReader();
      const decoder = new TextDecoder();
      let buf = "";
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        buf += decoder.decode(value, { stream: true });
        for (let sep = buf.indexOf("\n\n"); sep >= 0; sep = buf.indexOf("\n\n")) {
          const raw = buf.slice(0, sep);
          buf = buf.slice(sep + 2);
          handleSSEFrame(raw);
          gotFrame = true;
        }
      }
    } catch {
      // Обрыв связи: выходим из внутреннего цикла и переподключаемся.
    } finally {
      if (reader) reader.cancel().catch(() => {});
    }
    if (!sseStopped && sessionOk) {
      await sleep(backoff);
      backoff = gotFrame ? 2000 : Math.min(backoff * 2, 30000);
    }
  }
}

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

// handleSSEFrame разбирает один кадр «event: <type>\ndata: <json>\n\n».
function handleSSEFrame(raw) {
  let event = "message";
  const dataLines = [];
  for (const line of raw.split("\n")) {
    if (line.startsWith("event: ")) event = line.slice(7);
    else if (line.startsWith("data: ")) dataLines.push(line.slice(6));
  }
  if (dataLines.length === 0) return;
  let payload;
  try {
    payload = JSON.parse(dataLines.join("\n"));
  } catch {
    return; // некорректный кадр пропускаем, поток не рвём
  }
  if (event === "snapshot") renderSnapshot(payload.jobs || []);
  else applyEvent(payload);
}

// renderSnapshot — восстановление списка задач из снимка состояния: первый
// кадр SSE-потока гарантирует, что UI не зависнет на «выполняется» для
// задач, завершившихся до подключения или при отбрасывании событий.
function renderSnapshot(jobs) {
  jobsListEl.textContent = "";
  jobRows.clear(); // DOM очищен — ссылки на строки устарели
  for (const job of jobs) upsertJobRow(job);
  // F4/IX-09: бар не наследует ширину прошлой сессии; главная задача
  // определяется заново первым же прогресс-событием после снимка.
  barJobId = "";
  setProgressWidth(0);
  appendLogLine(`Задачи восстановлены: ${jobs.length}`, "info");
}

// setProgressWidth — ширина полосы + F4/AA-04: aria-valuenow прогресс-бара
// обновляется вместе с визуальной шириной.
function setProgressWidth(pct) {
  progressBarEl.style.width = `${pct}%`;
  if (progressTrackEl) progressTrackEl.setAttribute("aria-valuenow", String(pct));
}

// applyEvent — живое событие задачи: строка лога + обновление строки задачи.
function applyEvent(ev) {
  const time = ev.at ? new Date(ev.at).toLocaleTimeString() : "";
  const who = ev.job_id ? `[${ev.job_id}]` : "";
  const step = ev.step ? ` (${ev.step})` : "";
  let cls = "info";
  let text = "";
  switch (ev.type) {
    case "job.started":
      text = `задача запущена: ${ev.message || ""}`;
      cls = "info";
      break;
    case "job.resumed":
      text = `задача продолжена с шага ${ev.done || 0}/${ev.total || 0}`;
      cls = "warn";
      break;
    case "job.log":
      text = ev.message || "";
      cls = "info";
      break;
    case "job.progress":
      text = `прогресс: ${ev.done || 0}/${ev.total || 0}`;
      cls = "info";
      break;
    case "job.step_done":
      text = `шаг завершён: ${ev.done || 0}/${ev.total || 0}`;
      cls = "info";
      break;
    case "job.succeeded":
      text = "задача завершена успешно";
      cls = "ok";
      break;
    case "job.failed":
      // WR-04: ошибка не смешивается с штатной отменой (canceled).
      text = `задача завершилась ошибкой: ${ev.message || "ошибка шага"}`;
      cls = "err";
      break;
    case "job.canceled":
      text = "задача отменена";
      cls = "warn";
      break;
    default:
      text = `${ev.type || "событие"}: ${ev.message || ""}`;
      cls = "info";
  }
  appendLogLine(`${time} ${who}${step} ${text}`.trim(), cls);
  // Задача, отправленная после снимка состояния, создаёт строку списка
  // по первому же живому событию (иначе список оставался бы пустым).
  if (ev.job_id) ensureJobRow(ev);
  // F4/IX-09: прогресс-бар следует за одной «главной» задачей: job.started
  // сбрасывает старую ширину, чужое терминальное событие бар не обнуляет.
  if (ev.type === "job.started" && ev.job_id && barJobId === "") {
    barJobId = ev.job_id;
    setProgressWidth(0);
  }
  if (ev.type === "job.progress" && ev.total > 0) {
    if (barJobId === "" || barJobId === ev.job_id) {
      if (ev.job_id) barJobId = ev.job_id;
      setProgressWidth(Math.round((100 * ev.done) / ev.total));
    }
    setJobCount(ev.job_id, ev.done, ev.total);
  }
  if (["job.succeeded", "job.failed", "job.canceled"].includes(ev.type)) {
    if (!ev.job_id || ev.job_id === barJobId) {
      barJobId = "";
      setProgressWidth(0);
    }
    refreshJobRow(ev.job_id, ev.type);
  }
  // F2/UX-01: мастер «+ Новый проект» отслеживает свою задачу захвата по
  // этому же SSE-потоку: прогресс — в модалке, успех — переход к новому
  // проекту, отмена/сбой — сообщение в модалке.
  if (activeCaptureJobId !== "" && ev.job_id === activeCaptureJobId) {
    handleCaptureEvent(ev);
  }
  // Шаг 22b: мастер школы отслеживает завершение своей задачи обезличивания
  // по этому же SSE-потоку (после succeeded — reloadPreview + сводка аудита).
  if (window.SFSchoolWizard && typeof window.SFSchoolWizard.onJobEvent === "function") {
    window.SFSchoolWizard.onJobEvent(ev);
  }
}

function appendLogLine(text, cls) {
  const line = document.createElement("div");
  line.className = `log-line-${cls || "info"}`;
  line.textContent = text;
  logStreamEl.appendChild(line);
  // Ограничение роста DOM: храним последние 500 строк живого лога.
  while (logStreamEl.childElementCount > 500) logStreamEl.removeChild(logStreamEl.firstChild);
  logStreamEl.scrollTop = logStreamEl.scrollHeight;
}

// jobRows — строки задач панелью лога: идентификатор задачи → элемент.
const jobRows = new Map();

// ensureJobRow — строка задачи создаётся по живому событию, если задача
// появилась после снимка состояния (подключение к SSE после Submit).
function ensureJobRow(ev) {
  if (jobRows.has(ev.job_id)) return;
  let status = "running";
  if (ev.type === "job.succeeded") status = "succeeded";
  else if (ev.type === "job.failed") status = "failed";
  else if (ev.type === "job.canceled") status = "canceled";
  upsertJobRow({
    id: ev.job_id,
    label: ev.message || "",
    kind: ev.type,
    status,
    units_done: ev.done || 0,
    units_total: ev.total || 0,
  });
}

// setJobCount — счётчик «готово/всего» строки задачи на событии прогресса.
function setJobCount(jobId, done, total) {
  const row = jobRows.get(jobId);
  if (row) row.querySelector(".job-count").textContent = `${done}/${total}`;
}

function upsertJobRow(job) {
  let row = jobRows.get(job.id);
  if (!row) {
    row = document.createElement("li");
    row.className = "job-row";
    const label = document.createElement("span");
    label.className = "job-label";
    const status = document.createElement("span");
    status.className = "badge";
    const count = document.createElement("span");
    count.className = "job-count";
    row.append(label, status, count);
    jobsListEl.appendChild(row);
    jobRows.set(job.id, row);
  }
  row.querySelector(".job-label").textContent = `${job.id} — ${job.label || job.kind}`;
  const statusEl = row.querySelector(".badge");
  // WR-03: русская метка статуса; enum сохранён в data-status (контракт тестов).
  statusEl.textContent = statusLabel(job.status);
  statusEl.dataset.status = job.status;
  statusEl.className = `badge ${statusClass(job.status)}`;
  row.querySelector(".job-count").textContent =
    job.units_total > 0 ? `${job.units_done}/${job.units_total}` : "";
}

function refreshJobRow(jobId, finalType) {
  const row = jobRows.get(jobId);
  if (!row) return;
  const statusEl = row.querySelector(".badge");
  const status =
    finalType === "job.succeeded"
      ? "succeeded"
      : finalType === "job.failed"
        ? "failed"
        : "canceled";
  statusEl.textContent = statusLabel(status);
  statusEl.dataset.status = status;
  statusEl.className = `badge ${statusClass(status)}`;
}

// statusLabel — русские лейблы статусов задач (WR-03, единый глоссарий);
// неизвестное значение возвращается как есть (не ломаем будущие enum).
function statusLabel(status) {
  if (status === "running") return "выполняется";
  if (status === "succeeded") return "завершена";
  if (status === "failed") return "ошибка";
  if (status === "canceled") return "отменена";
  return status;
}

function statusClass(status) {
  if (status === "succeeded") return "ok";
  if (status === "failed") return "err";
  if (status === "running") return "warn";
  return "";
}

// --- Органы управления каркаса ------------------------------------------------

// Переключатель вьюпорта превью: 1440 / 768 / 390 px (Шаг 19; полноценный
// мобильный контроль — Шаг 23). F4/AA-06/IX-12: состояние кнопки — класс
// .active И aria-pressed (AT слышит, какая ширина активна).
for (const btn of document.querySelectorAll(".viewport-toggle button")) {
  btn.addEventListener("click", () => {
    for (const other of document.querySelectorAll(".viewport-toggle button")) {
      other.classList.toggle("active", other === btn);
      other.setAttribute("aria-pressed", String(other === btn));
    }
    document.getElementById("preview-frame").style.maxWidth = `${btn.dataset.width}px`;
  });
}

// Вкладки правой панели: Инспектор / Факты и Ассеты / SEO и URL / Деплой /
// ДО-ПОСЛЕ. F4/AA-05/IX-12: полный ARIA-паттерн — aria-selected, roving
// tabindex и навигация стрелками/Home/End внутри tablist.
const tabButtons = [...document.querySelectorAll(".tab")];

function activateTab(tab, focus) {
  for (const other of tabButtons) {
    const active = other === tab;
    other.classList.toggle("active", active);
    other.setAttribute("aria-selected", String(active));
    other.tabIndex = active ? 0 : -1;
  }
  for (const panel of document.querySelectorAll(".tab-panel")) {
    const active = panel.id === `panel-${tab.dataset.tab}`;
    panel.classList.toggle("active", active);
    panel.hidden = !active;
  }
  if (focus) tab.focus();
}

for (const tab of tabButtons) {
  tab.addEventListener("click", () => activateTab(tab, false));
}

document.querySelector(".tabs").addEventListener("keydown", (event) => {
  const current = tabButtons.indexOf(document.activeElement);
  if (current === -1) return;
  let next = -1;
  if (event.key === "ArrowRight") next = (current + 1) % tabButtons.length;
  else if (event.key === "ArrowLeft") next = (current - 1 + tabButtons.length) % tabButtons.length;
  else if (event.key === "Home") next = 0;
  else if (event.key === "End") next = tabButtons.length - 1;
  if (next === -1) return;
  event.preventDefault();
  activateTab(tabButtons[next], true);
});

// Сворачивание панели живого лога.
const logsPanel = document.getElementById("logs-panel");
const logsToggle = document.getElementById("logs-toggle");
logsToggle.addEventListener("click", () => {
  const collapsed = logsPanel.classList.toggle("collapsed");
  logsToggle.setAttribute("aria-expanded", String(!collapsed));
});

// F4/AA-13: на узких экранах (≤900px) лог стартует свёрнутым — 40vh лога
// + 30vh инспектора сжимают превью до ~130–190px.
if (window.matchMedia("(max-width: 900px)").matches) {
  logsPanel.classList.add("collapsed");
  logsToggle.setAttribute("aria-expanded", "false");
}

// F4/IX-11: горячие клавиши — Ctrl+Z / Ctrl+Shift+Z (Ctrl+Y) для Undo/Redo,
// Escape закрывает Diff-окно правки. Внутри полей ввода (input/textarea/
// select/contenteditable) Undo/Redo игнорируются — там они принадлежат
// отмене самого поля; Escape срабатывает везде (в Diff-окне полей ввода нет).
window.addEventListener("keydown", (event) => {
  if (event.key === "Escape") {
    if (window.SFInspector && typeof window.SFInspector.escape === "function") {
      window.SFInspector.escape();
    }
    return;
  }
  const target = event.target;
  if (
    target instanceof HTMLElement &&
    (target.tagName === "INPUT" ||
      target.tagName === "TEXTAREA" ||
      target.tagName === "SELECT" ||
      target.isContentEditable)
  ) {
    return;
  }
  if (!(event.ctrlKey || event.metaKey)) return;
  const key = event.key.toLowerCase();
  if (key === "z" && !event.shiftKey) {
    event.preventDefault();
    if (window.SFInspector && typeof window.SFInspector.undo === "function") {
      window.SFInspector.undo();
    }
  } else if ((key === "z" && event.shiftKey) || key === "y") {
    event.preventDefault();
    if (window.SFInspector && typeof window.SFInspector.redo === "function") {
      window.SFInspector.redo();
    }
  }
});

// --- Запуск --------------------------------------------------------------------

window.addEventListener("pagehide", () => {
  sseStopped = true;
});

async function main() {
  beat();
  setInterval(beat, 3000); // Шаг 04: heartbeat-контроль закрытия окна.
  await initSession();
  if (sessionOk) {
    // F2: сначала мост (currentProject из preview-config/?project=), затем
    // селектор проектов (отмечает текущий); живой лог — параллельно.
    await initPreviewBridge();
    populateProjectSelect();
    connectSSE();
  }
}

main();
