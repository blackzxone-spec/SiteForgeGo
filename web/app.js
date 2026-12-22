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

let sessionToken = "";
let sessionOk = false;
let sseStopped = false;

// F1/IX-05: единый источник истины ревизии проекта — панели получают store
// через init({rev}); независимых currentRev/projectRev в панелях больше нет.
const projectRevStore = SFCore.createRevStore();

// --- Токен сессии и health-проверка -----------------------------------------

async function fetchSessionToken() {
  const resp = await fetch("/session", { cache: "no-store" });
  if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
  const data = await resp.json();
  sessionToken = data.token || "";
  if (!sessionToken) throw new Error("пустой токен");
}

async function initSession() {
  try {
    await fetchSessionToken();
  } catch {
    // Серверный режим (Basic Auth) не выдаёт /session: каркас работает без
    // API-слоя задач, бейдж честно сообщает о недоступности.
    sessionToken = "";
    sessionOk = false;
    setApiStatus("API: недоступен", "err");
    return;
  }
  try {
    const resp = await apiFetch("/api/ping");
    sessionOk = resp.ok;
    setApiStatus(sessionOk ? "API: ok" : "API: ошибка", sessionOk ? "ok" : "err");
  } catch {
    sessionOk = false;
    setApiStatus("API: недоступен", "err");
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
  previewIframe.src = `${previewOriginCache}/?sf_rev=${encodeURIComponent(String(rev))}`;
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
  // Шаг 21b: ID проекта для панели правки — previewConfig.project (опциональное
  // поле сервера) с фоллбэком на ?project= в URL страницы. Если проект пуст,
  // панель показывает «Проект не подключён» и не делает запросов к
  // /api/projects/... (стенд Шага 20: InspectorAPI не подключён).
  const projectFromCfg =
    typeof cfg.project === "string" && cfg.project !== ""
      ? cfg.project
      : new URLSearchParams(location.search).get("project") || "";
  previewOriginCache = cfg.origin;
  if (window.SFInspector) {
    window.SFInspector.init({
      apiFetch,
      project: projectFromCfg,
      reloadPreview: reloadPreviewIframe,
      rev: projectRevStore,
    });
  }
  // Шаг 22b: мастер школы и панель аудита получают тот же контракт init, что
  // и инспектор (apiFetch + project + reloadPreview); при пустом project
  // выводят «Проект не подключён» и не делают запросов к /api/projects/...
  if (window.SFSchoolWizard) {
    window.SFSchoolWizard.init({
      apiFetch,
      project: projectFromCfg,
      reloadPreview: reloadPreviewIframe,
      rev: projectRevStore,
    });
  }
  if (window.SFAuditPanel) {
    window.SFAuditPanel.init({
      apiFetch,
      project: projectFromCfg,
      reloadPreview: reloadPreviewIframe,
      rev: projectRevStore,
    });
  }
  // Шаг 23b: Split-View «ДО / ПОСЛЕ» получает тот же контракт плюс
  // previewOrigin и сессионный nonce для iframe и postMessage
  // (SF_TEST_STATE/SF_STATE_RESULT); при пустом проекте — нейтральный
  // статус и никаких запросов к /api/projects/... (стенды 19–22).
  if (window.SFSplitView) {
    window.SFSplitView.init({
      apiFetch,
      project: projectFromCfg,
      origin: cfg.origin,
      nonce: cfg.nonce,
    });
  }
  // Шаг 24b: SEO-редактор и настройки слотов ИИ получают тот же контракт
  // (apiFetch + project + reloadPreview); при пустом проекте — нейтральный
  // статус и ноль запросов к /api/projects/...; глобальные /api/ai/...
  // вызываются только по явному действию пользователя (стенды 19–23).
  if (window.SFSeoSettings) {
    window.SFSeoSettings.init({
      apiFetch,
      project: projectFromCfg,
      reloadPreview: reloadPreviewIframe,
      rev: projectRevStore,
    });
  }
  // Шаг 28c: панель деплоя (сборка с Deploy Gate, SSH-деплой, откат) получает
  // тот же контракт init; при пустом проекте — нейтральный статус и ноль
  // запросов к /api/projects/... (стенды 19–27).
  if (window.SFDeployPanel) {
    window.SFDeployPanel.init({
      apiFetch,
      project: projectFromCfg,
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
  appendLogLine(`Снимок состояния: задач в реестре — ${jobs.length}`, "info");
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
      text = `задача отправлена: ${ev.message || ""}`;
      cls = "info";
      break;
    case "job.resumed":
      text = `задача возобновлена с чекпойнта ${ev.done || 0}/${ev.total || 0}`;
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
      text = `задача остановлена: ${ev.message || "ошибка шага"}`;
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
  if (ev.type === "job.progress" && ev.total > 0) {
    progressBarEl.style.width = `${Math.round((100 * ev.done) / ev.total)}%`;
    setJobCount(ev.job_id, ev.done, ev.total);
  }
  if (["job.succeeded", "job.failed", "job.canceled"].includes(ev.type)) {
    progressBarEl.style.width = "0%";
    refreshJobRow(ev.job_id, ev.type);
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
  statusEl.textContent = job.status;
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
  statusEl.textContent = status;
  statusEl.className = `badge ${statusClass(status)}`;
}

function statusClass(status) {
  if (status === "succeeded") return "ok";
  if (status === "failed") return "err";
  if (status === "running") return "warn";
  return "";
}

// --- Органы управления каркаса ------------------------------------------------

// Переключатель вьюпорта превью: 1440 / 768 / 390 px (Шаг 19; полноценный
// мобильный контроль — Шаг 23).
for (const btn of document.querySelectorAll(".viewport-toggle button")) {
  btn.addEventListener("click", () => {
    for (const other of document.querySelectorAll(".viewport-toggle button")) {
      other.classList.toggle("active", other === btn);
    }
    document.getElementById("preview-frame").style.maxWidth = `${btn.dataset.width}px`;
  });
}

// Вкладки правой панели: Инспектор / Факты и Ассеты / SEO и URL / Деплой.
for (const tab of document.querySelectorAll(".tab")) {
  tab.addEventListener("click", () => {
    for (const other of document.querySelectorAll(".tab")) {
      other.classList.toggle("active", other === tab);
    }
    for (const panel of document.querySelectorAll(".tab-panel")) {
      const active = panel.id === `panel-${tab.dataset.tab}`;
      panel.classList.toggle("active", active);
      panel.hidden = !active;
    }
  });
}

// Сворачивание панели живого лога.
const logsPanel = document.getElementById("logs-panel");
const logsToggle = document.getElementById("logs-toggle");
logsToggle.addEventListener("click", () => {
  const collapsed = logsPanel.classList.toggle("collapsed");
  logsToggle.setAttribute("aria-expanded", String(!collapsed));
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
    initPreviewBridge();
    connectSSE();
  }
}

main();
