// seo_settings.js — SiteForge Go (Шаг 24b): вкладка «SEO и URL»
// (steps/24_seo_url_ai_settings.md). Редактор страниц из urlmap.json: slug и
// мета-теги (title, description, og:title, og:description, og:image,
// canonical) через GET/PUT /api/projects/{p}/seo под контролем base_rev
// (409 → current_rev + перечитка), детектор остатков домена донора
// (donor_leaks[]), и панель настроек слотов ИИ (GET/PUT /api/ai/settings,
// POST /api/ai/models, POST /api/ai/test).
//
// Совместимость со стендами 19–23: если проект пуст — нейтральный статус и
// НИКАКИХ запросов к /api/projects/...; глобальные маршруты /api/ai/...
// вызываются только по явному действию пользователя (загрузка настроек,
// сохранение, загрузка моделей, проверка соединения), никогда на
// авто-инициализации. Все запросы — строго через apiFetch (X-SF-Token).
//
// Безопасность: DOM строится строго через textContent/DOM API (innerHTML
// запрещён); api_key вводится в password-поле и очищается после любой
// отправки; маска (••••) никогда не отправляется в PUT /api/ai/settings.

(() => {
  let apiFetch = null;
  let currentProject = "";
  let reloadPreview = null;
  let revStore = null; // F1: единый источник ревизии из app.js (init config.rev)
  let busyGate = null; // F4/IX-17: проектный лок из app.js (init config.busy)
  let gateHeld = false; // лок захвачен именно этой панелью
  let busy = false; // F4/IX-04: защита от повторного входа всей вкладки
  let pages = []; // последняя серверная выдача pages[] (для save и 409-перечитки)
  // F4/AA-07: хранитель фокуса при отключениях контролов.
  const focusKeeper = SFCore.createFocusKeeper(() => document.body);

  const el = {};
  const aiSlots = []; // ссылки на DOM слотов ИИ: {name, baseUrl, modelId, timeout, reasoning, key, status, models}

  function make(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  function setStatus(target, text, cls) {
    target.textContent = text;
    target.className = cls ? `badge ${cls}` : "badge";
  }

  function setLine(target, text, cls) {
    target.textContent = text;
    target.className = cls ? `insp-status ${cls}` : "insp-status";
  }

  // Поле формы: подпись + input (значение — только через .value, textContent
  // для подписей; id стабилен для e2e).
  function labeledInput(id, labelText, type) {
    const label = make("label", "seo-field");
    label.append(make("span", "", labelText));
    const input = document.createElement("input");
    input.type = type || "text";
    input.id = id;
    input.className = "insp-field";
    label.appendChild(input);
    return { label, input };
  }

  function inputVal(id) {
    const node = document.getElementById(id);
    return node && typeof node.value === "string" ? node.value.trim() : "";
  }

  // --- DOM вкладки ----------------------------------------------------------------

  function buildUI() {
    const root = document.getElementById("seo-root");
    if (!root) return false;
    root.textContent = "";

    // SEO: статус, кнопка перечитки, список страниц, сохранение, ревизия.
    const statusRow = make("div", "splitview-row");
    el.status = make("span", "badge", "SEO: загрузка…");
    el.status.id = "seo-status";
    el.status.setAttribute("role", "status"); // F4/AA-03: live-область статуса
    el.reloadBtn = make("button", "insp-btn", "Обновить"); // F5/VIS-01
    el.reloadBtn.id = "seo-reload-btn";
    el.reloadBtn.type = "button";
    el.reloadBtn.addEventListener("click", () => void loadSEO());
    statusRow.append(make("span", "", "Статус"), el.status, el.reloadBtn);
    root.appendChild(statusRow);

    el.pages = make("div", "seo-pages");
    el.pages.id = "seo-pages";
    root.appendChild(el.pages);

    const saveRow = make("div", "splitview-row");
    el.saveBtn = make("button", "insp-btn", "Сохранить SEO"); // F5/VIS-01
    el.saveBtn.id = "seo-save-btn";
    el.saveBtn.type = "button";
    el.saveBtn.addEventListener("click", () => void saveSEO());
    el.rev = make("span", "badge", "Ревизия: —");
    el.rev.id = "seo-rev";
    saveRow.append(el.saveBtn, el.rev);
    root.appendChild(saveRow);

    // Детектор остатков домена донора (заголовок + строки file/kind/value).
    el.leaks = make("div", "seo-leaks");
    el.leaks.id = "seo-donor-leaks";
    el.leaks.hidden = true;
    root.appendChild(el.leaks);

    // Панель настроек ИИ: загрузка — только по явному действию пользователя.
    root.appendChild(make("h2", "insp-title", "Настройки слотов ИИ")); // F4/AA-02
    const aiRow = make("div", "splitview-row");
    el.aiLoadBtn = make("button", "insp-btn", "Загрузить настройки ИИ"); // F5/VIS-01
    el.aiLoadBtn.id = "ai-load-btn";
    el.aiLoadBtn.type = "button";
    el.aiLoadBtn.addEventListener("click", () => void loadAISettings());
    el.aiStatus = make("span", "badge", "настройки не загружены");
    el.aiStatus.id = "ai-status";
    el.aiStatus.setAttribute("role", "status"); // F4/AA-03: live-область статуса
    aiRow.append(el.aiLoadBtn, el.aiStatus);
    root.appendChild(aiRow);

    el.aiRoles = make("p", "insp-status", "Назначения: —");
    el.aiRoles.id = "ai-roles";
    root.appendChild(el.aiRoles);
    el.aiSlots = make("div", "seo-ai-slots");
    el.aiSlots.id = "ai-slots";
    root.appendChild(el.aiSlots);
    el.aiSaveBtn = make("button", "insp-btn", "Сохранить настройки ИИ"); // F5/VIS-01
    el.aiSaveBtn.id = "ai-save-btn";
    el.aiSaveBtn.type = "button";
    el.aiSaveBtn.addEventListener("click", () => void saveAISettings());
    const aiSaveRow = make("div", "splitview-row");
    aiSaveRow.appendChild(el.aiSaveBtn);
    root.appendChild(aiSaveRow);
    return true;
  }

  // --- HTTP-обёртка (общее ядро web/js/core.js: X-SF-Token через apiFetch) -----------

  function apiCall(path, init = {}) {
    return SFCore.apiCall(apiFetch, path, init);
  }

  function projectUrl(suffix) {
    return `/api/projects/${encodeURIComponent(currentProject)}${suffix}`;
  }

  // --- SEO: загрузка, рендер страниц, сохранение ----------------------------------

  async function loadSEO() {
    if (currentProject === "" || busy || !tryGate()) return;
    setStatus(el.status, "SEO: загрузка…");
    setBusy(true);
    const result = await apiCall(projectUrl("/seo"));
    setBusy(false);
    if (!result.ok) {
      setStatus(el.status, SFCore.errorText(result, "Не удалось загрузить SEO-состояние"), "err");
      return;
    }
    const data = result.data;
    revStore.adopt(data);
    el.rev.textContent = `Ревизия: ${revStore.get()}`;
    renderPages(Array.isArray(data?.pages) ? data.pages : []);
    renderLeaks(data?.donor_leaks);
    setStatus(el.status, "SEO: загружено", "ok");
  }

  // WR-12: двухъязычные подписи — русский термин + имя поля API в скобках.
  const PAGE_FIELDS = [
    ["slug", "Slug (адрес страницы)"],
    ["title", "Заголовок (title)"],
    ["description", "Описание (description)"],
    ["og_title", "OG-заголовок (og:title)"],
    ["og_description", "OG-описание (og:description)"],
    ["og_image", "OG-изображение (og:image)"],
    ["canonical", "Канонический URL (canonical)"],
  ];

  function renderPages(list) {
    pages = list;
    el.pages.textContent = "";
    for (const [i, page] of list.entries()) {
      const box = make("div", "seo-page");
      box.id = `seo-page-${i}`;
      const head = make("h3", "insp-title"); // F4/AA-02: заголовок карточки страницы
      head.textContent =
        `${page.original_url || "—"}${page.local_file ? ` → ${page.local_file}` : ""}` +
        ` [${page.status || "?"}]`;
      box.appendChild(head);
      for (const [key, label] of PAGE_FIELDS) {
        const { label: lab, input } = labeledInput(`seo-${i}-${key}`, label);
        const value = page[key];
        input.value = typeof value === "string" ? value : "";
        box.appendChild(lab);
      }
      el.pages.appendChild(box);
    }
    // F5/VIS-09: пустое состояние списка страниц — явная подсказка вместо
    // пустого блока (сохранение при pages.length===0 и так предупреждает).
    if (list.length === 0) {
      el.pages.appendChild(
        make("div", "empty-state", "Страниц нет — выполните захват сайта или обновите сводку."),
      );
    }
  }

  function renderLeaks(leaks) {
    el.leaks.textContent = "";
    const list = Array.isArray(leaks) ? leaks : [];
    el.leaks.hidden = list.length === 0;
    if (list.length === 0) return;
    el.leaks.appendChild(make("div", "insp-title", "Остатки домена донора"));
    for (const leak of list) {
      el.leaks.appendChild(
        make("p", "seo-leak", `${leak?.file || "?"}: ${leak?.kind || "?"} — ${leak?.value || ""}`),
      );
    }
  }

  async function saveSEO() {
    if (currentProject === "" || busy || !tryGate()) return;
    if (pages.length === 0) {
      setStatus(el.status, "Нет страниц для сохранения", "warn");
      return;
    }
    const edits = pages.map((page, i) => {
      const edit = { original_url: page.original_url || "" };
      for (const [key] of PAGE_FIELDS) edit[key] = inputVal(`seo-${i}-${key}`);
      return edit;
    });
    setBusy(true);
    const result = await apiCall(projectUrl("/seo"), {
      method: "PUT",
      body: JSON.stringify({ base_rev: revStore.get(), pages: edits }),
    });
    setBusy(false);
    const data = result.data;
    if (result.ok) {
      // F1: ревизия только из ответа сервера (эвристика «+1» исключена).
      revStore.adopt(data);
      el.rev.textContent = `Ревизия: ${revStore.get()}`;
      renderPages(Array.isArray(data?.pages) ? data.pages : []);
      renderLeaks(data?.donor_leaks);
      if (typeof reloadPreview === "function") reloadPreview(revStore.get());
      setStatus(el.status, `SEO сохранено — ревизия ${revStore.get()}`, "ok");
      return;
    }
    if (result.status === 409) {
      // Конфликт ревизий (WR-02): действие НЕ применено, несохранённые правки
      // сброшены при перечитке — сказано явно, до перечитки.
      revStore.resolveConflict(data);
      await loadSEO();
      setStatus(
        el.status,
        SFCore.conflictText(result, "несохранённые правки сброшены при перечитке"),
        "warn",
      );
      return;
    }
    setStatus(el.status, SFCore.errorText(result, "Сохранение SEO не выполнено"), "err");
  }

  // --- Настройки слотов ИИ ---------------------------------------------------------

  async function loadAISettings() {
    if (busy || !tryGate()) return;
    setStatus(el.aiStatus, "загрузка…");
    setBusy(true);
    const result = await apiCall("/api/ai/settings");
    setBusy(false);
    if (!result.ok) {
      setStatus(el.aiStatus, SFCore.errorText(result, "Не удалось загрузить настройки ИИ"), "err");
      return;
    }
    renderAISettings(result.data);
    setStatus(el.aiStatus, "загружены", "ok");
  }

  function renderAISettings(data) {
    const roles = data?.roles && typeof data.roles === "object" ? data.roles : {};
    el.aiRoles.textContent =
      `Назначения: worker (правка сайта) — ${roles.worker || "—"}; ` +
      `architect (проверка) — ${roles.architect || "—"}`;
    el.aiSlots.textContent = "";
    aiSlots.length = 0;
    const slots = Array.isArray(data?.slots) ? data.slots : [];
    for (const slot of slots) renderSlot(slot, roles);
  }

  function renderSlot(slot, roles) {
    const name = typeof slot.name === "string" ? slot.name : "";
    if (name === "") return;
    const safe = name.replace(/[^A-Za-z0-9_-]/g, "_");
    const box = make("div", "seo-page");
    box.id = `ai-slot-${safe}`;
    const usedBy = [];
    if (roles.worker === name) usedBy.push("worker");
    if (roles.architect === name) usedBy.push("architect");
    const head = make("h3", "insp-title"); // F4/AA-02: заголовок карточки слота
    head.textContent = `${name} (${slot.type || "?"})${
      usedBy.length > 0 ? ` — роль: ${usedBy.join(", ")}` : ""
    }`;
    box.appendChild(head);

    const fields = [
      [`ai-${safe}-base-url`, "Адрес API (base_url)", slot.base_url],
      [`ai-${safe}-model-id`, "Идентификатор модели (model_id)", slot.model_id],
      [`ai-${safe}-timeout`, "Таймаут, сек (timeout_sec)", slot.timeout_sec],
      [`ai-${safe}-reasoning`, "Усилие рассуждений (reasoning_effort)", slot.reasoning_effort],
    ];
    const inputs = {};
    for (const [id, label, value] of fields) {
      const type = id.endsWith("-timeout") ? "number" : "text";
      const { label: lab, input } = labeledInput(id, label, type);
      input.value =
        typeof value === "number" && Number.isFinite(value) && value > 0
          ? String(value)
          : typeof value === "string"
            ? value
            : "";
      box.appendChild(lab);
      inputs[id] = input;
    }

    // Ключ: маска — только текстовая подпись; ввод нового ключа — password-поле.
    const mask = make("p", "insp-status");
    mask.id = `ai-${safe}-mask`;
    mask.textContent = slot.api_key_set
      ? `Текущий ключ: ${slot.api_key_masked || "••••"}`
      : "Ключ не задан";
    box.appendChild(mask);
    const keyField = labeledInput(`ai-${safe}-key`, "Новый API-ключ (api_key)");
    keyField.input.type = "password";
    keyField.input.autocomplete = "off";
    keyField.input.placeholder = "Оставьте пустым, чтобы сохранить текущий ключ";
    box.appendChild(keyField.label);

    // Список моделей (POST /api/ai/models) + проверка соединения (POST /api/ai/test).
    const modelsRow = make("div", "insp-controls");
    const modelsBtn = make("button", "insp-btn", "Загрузить модели"); // F5/VIS-01
    modelsBtn.id = `ai-${safe}-models-btn`;
    modelsBtn.type = "button";
    const models = document.createElement("select");
    models.id = `ai-${safe}-models`;
    models.className = "insp-field";
    models.setAttribute("aria-label", `Модели слота ${name}`);
    modelsRow.append(modelsBtn, models);
    box.appendChild(modelsRow);
    const testBtn = make("button", "insp-btn", "Проверить соединение"); // F5/VIS-01
    testBtn.id = `ai-${safe}-test-btn`;
    testBtn.type = "button";
    box.appendChild(testBtn);
    const status = make("p", "insp-status", "—");
    status.id = `ai-${safe}-status`;
    box.appendChild(status);
    el.aiSlots.appendChild(box);

    const entry = {
      name,
      baseUrl: inputs[`ai-${safe}-base-url`],
      modelId: inputs[`ai-${safe}-model-id`],
      timeout: inputs[`ai-${safe}-timeout`],
      reasoning: inputs[`ai-${safe}-reasoning`],
      key: keyField.input,
      models,
      status,
    };
    aiSlots.push(entry);
    modelsBtn.addEventListener("click", () => void loadModels(entry));
    testBtn.addEventListener("click", () => void testConnection(entry));
    models.addEventListener("change", () => {
      if (models.value !== "") entry.modelId.value = models.value;
    });
  }

  // Ключ в тело запроса только если пользователь ввёл новый (маска не уходит).
  function keyBody(entry, body) {
    const key = entry.key.value;
    if (key !== "" && !key.startsWith("••••")) body.api_key = key;
  }

  // После любой отправки ключевое поле очищается: введённый ключ не остаётся
  // в DOM и нигде не логируется.
  function clearKeys() {
    for (const entry of aiSlots) entry.key.value = "";
  }

  async function saveAISettings() {
    if (busy || !tryGate()) return;
    if (aiSlots.length === 0) {
      setStatus(el.aiStatus, "Сначала загрузите настройки ИИ", "warn");
      return;
    }
    const slots = [];
    for (const entry of aiSlots) {
      const item = {
        name: entry.name,
        base_url: entry.baseUrl.value.trim(),
        model_id: entry.modelId.value.trim(),
        reasoning_effort: entry.reasoning.value.trim(),
      };
      const timeout = Number(entry.timeout.value);
      if (entry.timeout.value.trim() !== "" && Number.isFinite(timeout) && timeout >= 0) {
        item.timeout_sec = Math.trunc(timeout);
      }
      keyBody(entry, item);
      slots.push(item);
    }
    setBusy(true);
    const result = await apiCall("/api/ai/settings", {
      method: "PUT",
      body: JSON.stringify({ slots }),
    });
    setBusy(false);
    clearKeys();
    if (!result.ok) {
      setStatus(
        el.aiStatus,
        SFCore.errorText(result, "Сохранение настроек ИИ не выполнено"),
        "err",
      );
      return;
    }
    renderAISettings(result.data);
    setStatus(el.aiStatus, "сохранены", "ok");
  }

  async function loadModels(entry) {
    if (busy || !tryGate()) return;
    const body = { slot: entry.name };
    keyBody(entry, body);
    setBusy(true);
    const result = await apiCall("/api/ai/models", {
      method: "POST",
      body: JSON.stringify(body),
    });
    setBusy(false);
    clearKeys();
    if (!result.ok) {
      setLine(
        entry.status,
        SFCore.errorText(result, "Список моделей не получен"),
        "insp-status-err",
      );
      return;
    }
    const models = Array.isArray(result.data?.models) ? result.data.models : [];
    entry.models.textContent = "";
    const placeholder = document.createElement("option");
    placeholder.value = "";
    placeholder.textContent = "— выберите модель —";
    entry.models.appendChild(placeholder);
    for (const id of models) {
      const option = document.createElement("option");
      option.value = id;
      option.textContent = id;
      if (id === entry.modelId.value.trim()) option.selected = true;
      entry.models.appendChild(option);
    }
    setLine(entry.status, `Моделей получено: ${models.length}`, "insp-status-ok");
  }

  async function testConnection(entry) {
    if (busy || !tryGate()) return;
    const body = { slot: entry.name, model_id: entry.modelId.value.trim() };
    keyBody(entry, body);
    setBusy(true);
    const result = await apiCall("/api/ai/test", {
      method: "POST",
      body: JSON.stringify(body),
    });
    setBusy(false);
    clearKeys();
    if (!result.ok) {
      setLine(
        entry.status,
        SFCore.errorText(result, "Проверка соединения не выполнена"),
        "insp-status-err",
      );
      return;
    }
    const data = result.data;
    // WR-12: токен-счётчики пользователю бессмысленны — итог подключения и число моделей.
    const modelsCount = Number(data?.models_count) || 0;
    setLine(
      entry.status,
      `Подключение установлено: доступно ${modelsCount} ${modelsPlural(modelsCount)}.`,
      "insp-status-ok",
    );
  }

  // modelsPlural — русский плюрал для числа моделей (1 модель / 2 модели / 5 моделей).
  function modelsPlural(n) {
    const mod10 = n % 10;
    const mod100 = n % 100;
    if (mod10 === 1 && mod100 !== 11) return "модель";
    if (mod10 >= 2 && mod10 <= 4 && (mod100 < 10 || mod100 >= 20)) return "модели";
    return "моделей";
  }

  // setBusy — F4/IX-04: единый busy-флаг вкладки (образец inspector.js):
  // на время запроса гасятся все кнопки вкладки; повторный вход (двойной
  // клик «Сохранить SEO») отсекается. F4/IX-17: захват проектного лока.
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
    const root = document.getElementById("seo-root");
    if (!root) return;
    for (const node of root.querySelectorAll("button")) node.disabled = busy || gateBusy;
  }

  // tryGate — F4/IX-17: честный отказ, если проектный лок занят другой
  // панелью (тихий отказ по условию busy исключён).
  function tryGate() {
    if (busyGate === null || !busyGate.isBusy() || busy) return true;
    setStatus(
      el.status,
      "Операция над проектом уже выполняется — дождитесь её завершения.",
      "warn",
    );
    return false;
  }

  // --- Публичный API (вызывается из web/app.js) ------------------------------------

  function init(config) {
    if (typeof config.apiFetch !== "function") return;
    apiFetch = config.apiFetch;
    currentProject = typeof config.project === "string" ? config.project : "";
    reloadPreview = typeof config.reloadPreview === "function" ? config.reloadPreview : null;
    revStore =
      config.rev && typeof config.rev.get === "function" ? config.rev : SFCore.createRevStore();
    // F4/IX-17: проектный лок — подписка гасит контролы на время чужой мутации.
    busyGate = config.busy && typeof config.busy.begin === "function" ? config.busy : null;
    if (busyGate) busyGate.subscribe(() => syncGateControls());
    if (!buildUI()) return;
    // Стенды 19–23: пустой проект — нейтральный статус и ноль запросов к
    // /api/projects/...; /api/ai/... — только по явному действию пользователя.
    if (currentProject === "") {
      // WR-05: единая формулировка — причина и действие, не только «недоступно».
      setStatus(
        el.status,
        "Проект не подключён — редактирование недоступно. Откройте страницу с ?project=<имя> или выберите проект в тулбаре.",
        "",
      );
      return;
    }
    void loadSEO();
  }

  window.SFSeoSettings = { init };
})();
