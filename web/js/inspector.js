// sf-inspector.js — SiteForge Go (Шаг 21b): панель правки блока
// (steps/21_inspector_diff_preview.md). Выбранный блок sf-blk-XXX: состояние
// и предупреждения, ИИ-предпросмотр патча с Diff-окном «Было / Стало» и
// применением через base_rev, быстрые детерминированные контролы (цвет,
// перемещение, удаление, загрузка изображения), Undo/Redo и мгновенная
// перезагрузка превью после любой мутации.
//
// Источник project ID задаёт app.js при init(): previewConfig.project
// (GET /api/preview-config, опциональное поле) с фоллбэком на ?project= в
// URL страницы. КРИТИЧНО: если проект не задан, на SF_SELECT панель выводит
// нейтральный статус «Проект не подключён» и НЕ делает никаких HTTP-запросов
// к /api/projects/... (стенд теста Шага 20: InspectorAPI не подключён).
//
// Безопасность рендера: все серверные/AI-пользовательские строки выводятся
// только через textContent и DOM API (innerHTML запрещён). Все запросы идут
// через apiFetch из app.js (X-SF-Token); для FormData (загрузка изображения)
// Content-Type НЕ выставляется — браузер сам ставит multipart/form-data
// с boundary (apiFetch заголовок не перезаписывает).

(() => {
  // --- Состояние --------------------------------------------------------------

  let apiFetch = null; // из app.js: единственный способ доступа к API
  let currentProject = ""; // "" — проект не подключён
  let reloadPreview = () => {}; // app.js: перезагрузка iframe с ?sf_rev=<rev>
  let current = null; // blockResponse выбранного блока (GET .../blocks/{block})
  let pendingPatch = null; // последний preview: {block, base_rev, ops, before, after}
  let projectRev = 0; // последняя известная ревизия проекта (0 — неизвестна)
  let redoAvailable = false; // снимок redo-ветки ( authoritative от GET блока)
  let busy = false; // идёт запрос — контролы заблокированы

  const $ = (id) => document.getElementById(id);
  const el = {}; // ссылки на элементы панели (fill в buildUI)
  const controls = []; // все контролы правки (блокируются без выбранного блока)

  // make — создание элемента с классом и textContent (внутренний HTML не
  // используется никогда: только текст).
  function make(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  function makeRow(labelText, valueId) {
    const row = make("div", "insp-row");
    row.append(make("span", "", labelText), make("span", "insp-value", "—"));
    const value = row.lastElementChild;
    value.id = valueId;
    return row;
  }

  // --- Построение панели DOM ---------------------------------------------------

  function buildUI() {
    const root = $("inspector-edit");
    if (!root) return false;

    // Статус проекта и ревизии.
    // Ссылки на значения строк захватываются напрямую из созданных узлов
    // (row.lastElementChild), а НЕ через getElementById: до root.append()
    // блоки не подключены к документу, и $(...) вернул бы null (регрессия,
    // обнаруженная браузерным e2e Шага 21c).
    const projectBox = make("div", "insp-block");
    const projectRow = makeRow("Проект", "insp-project");
    const revRow = makeRow("Ревизия", "insp-rev");
    projectBox.append(projectRow, revRow);
    el.project = projectRow.lastElementChild;
    el.rev = revRow.lastElementChild;

    // Сведения о выбранном блоке.
    const blockBox = make("div", "insp-block");
    const blockRow = makeRow("Выбран блок", "insp-block");
    blockBox.append(blockRow);
    el.block = blockRow.lastElementChild;
    const info = make("div", "insp-block-info");
    info.id = "insp-block-info";
    info.hidden = true;
    const tagRow = makeRow("Тег", "insp-tag");
    const typeRow = makeRow("Тип", "insp-type");
    const textRow = makeRow("Текст", "insp-text");
    info.append(tagRow, typeRow, textRow);
    el.tag = tagRow.lastElementChild;
    el.type = typeRow.lastElementChild;
    el.text = textRow.lastElementChild;
    const warnings = make("ul", "insp-warnings");
    warnings.id = "insp-warnings";
    warnings.hidden = true;
    el.warnings = warnings;
    blockBox.append(info, warnings);

    // ИИ-правка: промпт + «Сформировать правку» + Diff-окно.
    const aiBox = make("div", "insp-block");
    aiBox.append(make("div", "insp-title", "ИИ-правка блока"));
    const prompt = document.createElement("textarea");
    prompt.id = "insp-prompt";
    prompt.className = "insp-prompt";
    prompt.rows = 4;
    prompt.placeholder = "Опишите правку блока: текст, стиль, изображение…";
    prompt.setAttribute("aria-label", "Промпт ИИ-правки");
    el.prompt = prompt;
    controls.push(prompt);
    const previewBtn = make("button", "insp-btn", "Сформировать правку");
    previewBtn.type = "button";
    previewBtn.id = "insp-preview-btn";
    previewBtn.addEventListener("click", () => void generatePreview());
    el.previewBtn = previewBtn;
    controls.push(previewBtn);
    aiBox.append(prompt, previewBtn);

    // Diff-окно «Было / Стало» (скрыто до ответа preview).
    const diff = make("div", "insp-diff");
    diff.id = "insp-diff";
    diff.hidden = true;
    diff.append(make("div", "insp-title", "Diff: Было / Стало"));
    const beforePane = make("pre", "insp-diff-text");
    beforePane.id = "insp-diff-before";
    const afterPane = make("pre", "insp-diff-text");
    afterPane.id = "insp-diff-after";
    beforePane.textContent = "";
    afterPane.textContent = "";
    const diffHeadBefore = make("div", "insp-diff-label", "Было");
    const diffHeadAfter = make("div", "insp-diff-label", "Стало");
    const ops = make("ul", "insp-ops");
    ops.id = "insp-diff-ops";
    el.diff = diff;
    el.diffBefore = beforePane;
    el.diffAfter = afterPane;
    el.diffOps = ops;
    diff.append(diffHeadBefore, beforePane, diffHeadAfter, afterPane, ops);
    const diffButtons = make("div", "insp-controls");
    const applyBtn = make("button", "insp-btn", "Принять");
    applyBtn.type = "button";
    applyBtn.id = "insp-apply-btn";
    applyBtn.addEventListener("click", () => void applyPatch());
    const rejectBtn = make("button", "insp-btn", "Отклонить");
    rejectBtn.type = "button";
    rejectBtn.id = "insp-reject-btn";
    rejectBtn.addEventListener("click", () => rejectPatch());
    diffButtons.append(applyBtn, rejectBtn);
    diff.append(diffButtons);
    el.applyBtn = applyBtn;
    el.rejectBtn = rejectBtn;

    // Быстрые контролы: цвет, перемещение, удаление, изображение.
    const quickBox = make("div", "insp-block");
    quickBox.append(make("div", "insp-title", "Быстрые правки"));

    const colorRow = make("div", "insp-controls");
    const colorProp = document.createElement("select");
    colorProp.id = "insp-color-prop";
    colorProp.className = "insp-field";
    colorProp.setAttribute("aria-label", "Свойство цвета");
    for (const [value, label] of [
      ["color", "Цвет текста"],
      ["background-color", "Цвет фона"],
    ]) {
      const option = document.createElement("option");
      option.value = value;
      option.textContent = label;
      colorProp.append(option);
    }
    const colorValue = document.createElement("input");
    colorValue.type = "color";
    colorValue.id = "insp-color-value";
    colorValue.className = "insp-field";
    colorValue.value = "#4f8cff";
    colorValue.setAttribute("aria-label", "HEX-цвет");
    const colorBtn = make("button", "insp-btn", "Применить цвет");
    colorBtn.type = "button";
    colorBtn.id = "insp-color-btn";
    colorBtn.addEventListener("click", () => applyColor());
    colorRow.append(colorProp, colorValue, colorBtn);
    el.colorProp = colorProp;
    el.colorValue = colorValue;
    controls.push(colorProp, colorValue, colorBtn);

    const moveRow = make("div", "insp-controls");
    const upBtn = make("button", "insp-btn", "Переместить вверх");
    upBtn.type = "button";
    upBtn.id = "insp-move-up-btn";
    upBtn.addEventListener("click", () => void moveBlock(-1));
    const downBtn = make("button", "insp-btn", "Переместить вниз");
    downBtn.type = "button";
    downBtn.id = "insp-move-down-btn";
    downBtn.addEventListener("click", () => void moveBlock(1));
    moveRow.append(upBtn, downBtn);
    controls.push(upBtn, downBtn);

    const deleteBtn = make("button", "insp-btn insp-btn-danger", "Удалить блок");
    deleteBtn.type = "button";
    deleteBtn.id = "insp-delete-btn";
    deleteBtn.addEventListener("click", () => void deleteBlock());
    controls.push(deleteBtn);

    const fileLabel = make("label", "insp-controls");
    const fileInput = document.createElement("input");
    fileInput.type = "file";
    fileInput.id = "insp-image-input";
    fileInput.className = "insp-field";
    fileInput.accept = "image/png,image/jpeg,image/webp,image/gif";
    fileInput.addEventListener("change", () => {
      const file = fileInput.files?.[0];
      // Сброс value: повторный выбор того же файла снова даёт change-событие.
      fileInput.value = "";
      if (file) void uploadImage(file);
    });
    fileLabel.append(make("span", "", "Изображение с диска:"), fileInput);
    controls.push(fileInput);
    el.imageInput = fileInput;

    quickBox.append(colorRow, moveRow, deleteBtn, fileLabel);

    // Статус/ошибки (role=status: озвучивается скринридером, текст — только
    // через textContent).
    const status = make("div", "insp-status");
    status.id = "insp-status";
    status.setAttribute("role", "status");
    status.setAttribute("aria-live", "polite");
    el.status = status;

    // Undo/Redo — кнопки верхнего тулбара (web/index.html, Шаги 19/21).
    el.undoBtn = $("undo-btn");
    el.redoBtn = $("redo-btn");
    if (el.undoBtn) el.undoBtn.addEventListener("click", () => void doUndo());
    if (el.redoBtn) el.redoBtn.addEventListener("click", () => void doRedo());

    root.append(projectBox, blockBox, aiBox, diff, quickBox, status);
    el.controls = controls;
    return true;
  }

  // --- Отображение состояния ----------------------------------------------------

  function updateRevDisplay() {
    el.rev.textContent = projectRev > 0 ? String(projectRev) : "—";
  }

  function updateButtons() {
    const projectOn = currentProject !== "";
    if (el.undoBtn) el.undoBtn.disabled = busy || !projectOn || projectRev <= 1;
    if (el.redoBtn) el.redoBtn.disabled = busy || !projectOn || !redoAvailable;
    const blockOn = projectOn && current !== null;
    for (const control of el.controls) control.disabled = busy || !blockOn;
    // Кнопки Diff-окна активны только при активном pending-патче.
    if (el.applyBtn) el.applyBtn.disabled = busy || pendingPatch === null;
    if (el.rejectBtn) el.rejectBtn.disabled = busy || pendingPatch === null;
  }

  function setBusy(on) {
    busy = on;
    updateButtons();
  }

  function setStatus(text, cls) {
    el.status.textContent = text || "";
    el.status.className = text ? `insp-status${cls ? ` insp-status-${cls}` : ""}` : "insp-status";
  }

  function renderProjectState() {
    if (currentProject === "") {
      el.project.textContent = "Проект не подключён";
      current = null;
      pendingPatch = null;
      projectRev = 0;
      redoAvailable = false;
      closeDiff();
      renderBlockInfo();
      renderWarnings([]);
      updateRevDisplay();
      updateButtons();
      return;
    }
    el.project.textContent = currentProject;
    if (current) {
      renderBlockInfo();
    } else {
      setStatus(`Проект «${currentProject}» подключён. Выберите блок в превью.`, "");
    }
    updateRevDisplay();
    updateButtons();
  }

  function renderBlockInfo() {
    const has = current !== null && current.block !== undefined;
    $("insp-block-info").hidden = !has;
    if (!has) {
      el.block.textContent = "—";
      return;
    }
    el.block.textContent = current.block.id || "—";
    el.tag.textContent = current.block.tag || "—";
    el.type.textContent = current.block.type || "—";
    el.text.textContent = current.block.text || "—";
  }

  function renderWarnings(warnings) {
    el.warnings.textContent = "";
    if (!Array.isArray(warnings) || warnings.length === 0) {
      el.warnings.hidden = true;
      return;
    }
    for (const warning of warnings) {
      const item = make("li");
      if (warning && warning.kind === "fact_unverified") {
        item.textContent = `Факт не подтверждён: ${warning.text || ""}${warning.id ? ` (${warning.id})` : ""}`;
      } else if (warning && warning.kind === "asset_unverified") {
        item.textContent = `Донорский ассет без подтверждения: ${warning.path || ""}`;
      } else {
        item.textContent = JSON.stringify(warning);
      }
      el.warnings.append(item);
    }
    el.warnings.hidden = false;
  }

  // --- HTTP-обёртка ---------------------------------------------------------------

  // apiCall — запрос через apiFetch (X-SF-Token). JSON-тело получает явный
  // Content-Type: application/json; для FormData заголовки НЕ трогаются —
  // браузер сам выставит multipart/form-data с boundary (apiFetch добавляет
  // только X-SF-Token и Content-Type не перезаписывает). Возвращает
  // {ok, status, data, networkError}.
  async function apiCall(path, init = {}) {
    const opts = { ...init };
    if (opts.body !== undefined && !(opts.body instanceof FormData)) {
      const headers = new Headers(opts.headers);
      headers.set("Content-Type", "application/json");
      opts.headers = headers;
    }
    let resp;
    try {
      resp = await apiFetch(path, opts);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      return { ok: false, status: 0, data: null, networkError: message };
    }
    let data = null;
    try {
      data = await resp.json();
    } catch {
      data = null; // пустое/не-JSON тело: статус всё равно информативен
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

  // --- Загрузка выбранного блока -------------------------------------------------

  async function loadBlock(blockId) {
    setBusy(true);
    const result = await apiCall(projectUrl(`/blocks/${encodeURIComponent(blockId)}`));
    setBusy(false);
    if (!result.ok) {
      if (result.status === 404) {
        // Блок исчез (удалён/перемещён): сброс карточки без повторных запросов.
        current = null;
        projectRev = 0;
        redoAvailable = false;
        closeDiff();
        renderBlockInfo();
        renderWarnings([]);
        updateRevDisplay();
        updateButtons();
        setStatus(`Блок ${blockId} не найден — возможно, удалён или перемещён.`, "warn");
        return;
      }
      setStatus(errorText(result, "Не удалось загрузить блок"), "err");
      return;
    }
    const data = result.data;
    if (!data || typeof data !== "object" || !data.block) {
      setStatus("Некорректный ответ сервера о блоке", "err");
      return;
    }
    current = data;
    pendingPatch = null;
    closeDiff();
    projectRev = typeof data.rev === "number" ? data.rev : 0;
    redoAvailable = data.redo_available === true;
    renderBlockInfo();
    renderWarnings(data.warnings);
    updateRevDisplay();
    updateButtons();
    setStatus("", "");
  }

  async function refreshBlockIfSelected() {
    if (currentProject === "" || current === null || !current.block) return;
    await loadBlock(current.block.id);
  }

  // --- ИИ-предпросмотр и Diff «Было / Стало» --------------------------------------

  async function generatePreview() {
    if (busy || currentProject === "" || current === null) return;
    const request = el.prompt.value.trim();
    if (request === "") {
      setStatus("Введите промпт правки перед генерацией.", "warn");
      return;
    }
    setBusy(true);
    setStatus("Генерация правки…", "");
    const result = await apiCall(
      projectUrl(`/blocks/${encodeURIComponent(current.block.id)}/preview`),
      { method: "POST", body: JSON.stringify({ request }) },
    );
    setBusy(false);
    if (!result.ok) {
      // Внятная расшифровка кодов ИИ-конвейера (internal/server/inspector_api.go).
      const mapped = {
        400: "Некорректный запрос (400)",
        404: "Блок не найден (404)",
        422: "Ответ модели не соответствует контракту или патч не прошёл валидацию — состояние проекта не изменено (422)",
        502: "LLM-эндпоинт недоступен (502)",
        503: "AI-редактор недоступен: слот worker не настроен (503)",
      }[result.status];
      const detail = errorText(result, "");
      setStatus(
        mapped
          ? detail
            ? `${mapped}: ${detail}`
            : mapped
          : errorText(result, "Предпросмотр не выполнен"),
        "err",
      );
      return;
    }
    const data = result.data;
    pendingPatch = {
      block: typeof data.block === "string" ? data.block : current.block.id,
      base_rev: typeof data.base_rev === "number" ? data.base_rev : 0,
      ops: Array.isArray(data.ops) ? data.ops : [],
      before: typeof data.before === "string" ? data.before : "",
      after: typeof data.after === "string" ? data.after : "",
    };
    renderDiff();
    setStatus("Предпросмотр готов: сравните «Было / Стало» и примите или отклоните правку.", "");
  }

  function renderDiff() {
    if (pendingPatch === null) {
      closeDiff();
      return;
    }
    // Только textContent: before/after и строки ops — данные модели.
    el.diffBefore.textContent = pendingPatch.before;
    el.diffAfter.textContent = pendingPatch.after;
    el.diffOps.textContent = "";
    for (const op of pendingPatch.ops) {
      const parts = [`${op?.id ?? "?"}: ${op?.op ?? "?"}`];
      if (op && typeof op.text === "string") parts.push(`текст: «${op.text}»`);
      if (op && typeof op.prop === "string") parts.push(`${op.prop}: ${op.value}`);
      if (op && typeof op.value === "string" && typeof op.prop !== "string")
        parts.push(`значение: ${op.value}`);
      if (op && typeof op.index === "number") parts.push(`index: ${op.index}`);
      el.diffOps.append(make("li", "", parts.join("; ")));
    }
    el.diff.hidden = false;
    updateButtons();
  }

  function closeDiff() {
    pendingPatch = null;
    el.diff.hidden = true;
    el.diffBefore.textContent = "";
    el.diffAfter.textContent = "";
    el.diffOps.textContent = "";
    updateButtons();
  }

  function rejectPatch() {
    closeDiff();
    setStatus("Правка отклонена: состояние проекта не изменено.", "");
  }

  async function applyPatch() {
    if (busy || pendingPatch === null || currentProject === "") return;
    setBusy(true);
    const result = await apiCall(projectUrl("/apply"), {
      method: "POST",
      body: JSON.stringify({ base_rev: pendingPatch.base_rev, ops: pendingPatch.ops }),
    });
    setBusy(false);
    if (result.ok) {
      const rev = result.data && typeof result.data.rev === "number" ? result.data.rev : 0;
      projectRev = rev;
      redoAvailable = false;
      if (current) {
        current.rev = rev;
        current.undo_available = rev > 1;
      }
      closeDiff();
      updateRevDisplay();
      updateButtons();
      reloadPreview(rev);
      setStatus(`Правка применена: ревизия ${rev}.`, "ok");
      await refreshBlockIfSelected();
      return;
    }
    if (result.status === 409) {
      handleConflict(result, "Патч устарел — сформируйте правку заново.");
      return;
    }
    setStatus(errorText(result, "Не удалось применить патч"), "err");
  }

  // handleConflict — 409 Conflict: обновить ревизию из current_rev и показать
  // понятное предупреждение; Diff закрывается (патч больше не актуален).
  function handleConflict(result, note) {
    const cur =
      result.data && typeof result.data.current_rev === "number" ? result.data.current_rev : 0;
    if (cur > 0) {
      projectRev = cur;
      if (current) current.rev = cur;
      updateRevDisplay();
    }
    closeDiff();
    updateButtons();
    const detail = errorText(result, "base_rev устарел");
    setStatus(
      `Конфликт ревизий (409): ${detail}. ${note} Актуальная ревизия: ${cur > 0 ? cur : "неизвестна"}.`,
      "warn",
    );
    void refreshBlockIfSelected();
  }

  // --- Быстрые контролы -------------------------------------------------------------

  async function postBlockAction(action, body, successNote) {
    if (busy || currentProject === "" || current === null) return;
    setBusy(true);
    const result = await apiCall(
      projectUrl(`/blocks/${encodeURIComponent(current.block.id)}/${action}`),
      { method: "POST", body: JSON.stringify(body) },
    );
    setBusy(false);
    await handleMutationResult(result, action, successNote);
  }

  function applyColor() {
    if (current === null) {
      setStatus("Сначала выберите блок в превью.", "warn");
      return;
    }
    const prop = el.colorProp.value === "background-color" ? "background-color" : "color";
    const value = el.colorValue.value;
    if (!/^#[0-9a-fA-F]{6}$/.test(value)) {
      setStatus("Некорректный цвет: ожидается HEX вида #rrggbb.", "warn");
      return;
    }
    const note =
      prop === "color" ? `Цвет текста изменён: ${value}.` : `Цвет фона изменён: ${value}.`;
    void postBlockAction("color", { base_rev: current.rev, prop, value }, note);
  }

  function moveBlock(offset) {
    if (current === null) {
      setStatus("Сначала выберите блок в превью.", "warn");
      return;
    }
    const note = offset < 0 ? "Секция перемещена вверх." : "Секция перемещена вниз.";
    void postBlockAction("move", { base_rev: current.rev, offset }, note);
  }

  function deleteBlock() {
    if (current === null) {
      setStatus("Сначала выберите блок в превью.", "warn");
      return;
    }
    void postBlockAction("delete", { base_rev: current.rev }, "Блок удалён.");
  }

  async function uploadImage(file) {
    if (busy || currentProject === "" || current === null) return;
    setBusy(true);
    setStatus("Загрузка изображения…", "");
    const form = new FormData();
    form.append("file", file);
    form.append("base_rev", String(current.rev));
    // Content-Type НЕ выставляется: браузер сам поставит multipart/form-data
    // с boundary (apiFetch заголовок не перезаписывает).
    const result = await apiCall(
      projectUrl(`/blocks/${encodeURIComponent(current.block.id)}/image`),
      { method: "POST", body: form },
    );
    setBusy(false);
    if (result.ok) {
      await handleMutationResult(result, "image", "Изображение загружено.");
      return;
    }
    if (result.status === 409) {
      handleConflict(result, "Повторите загрузку заново.");
      return;
    }
    if (result.status === 413) {
      setStatus("Изображение превышает лимит 8 MiB — загрузите файл меньшего размера.", "err");
      return;
    }
    setStatus(errorText(result, "Не удалось загрузить изображение"), "err");
  }

  // handleMutationResult — единая обработка ответа любой мутации
  // (цвет/перемещение/удаление/изображение): обновление rev, кнопок Undo/Redo,
  // перезагрузка превью без кэша; для delete — сброс выделения БЕЗ запроса
  // удалённого блока (иначе гарантированный 404).
  async function handleMutationResult(result, action, successNote) {
    if (result.ok) {
      const rev = result.data && typeof result.data.rev === "number" ? result.data.rev : 0;
      projectRev = rev;
      redoAvailable = false;
      if (current) {
        current.rev = rev;
        current.undo_available = rev > 1;
      }
      updateRevDisplay();
      reloadPreview(rev);
      if (action === "delete") {
        current = null;
        closeDiff();
        renderBlockInfo();
        renderWarnings([]);
        updateButtons();
        setStatus("Блок удалён. При необходимости откатите действие через Undo.", "ok");
        return;
      }
      updateButtons();
      const path = result.data && typeof result.data.path === "string" ? result.data.path : "";
      setStatus(
        path ? `${successNote} Ревизия ${rev}, путь: ${path}.` : `${successNote} Ревизия ${rev}.`,
        "ok",
      );
      await refreshBlockIfSelected();
      return;
    }
    if (result.status === 409) {
      handleConflict(result, "Повторите действие заново.");
      return;
    }
    if (result.status === 413) {
      setStatus("Изображение превышает лимит 8 MiB — загрузите файл меньшего размера.", "err");
      return;
    }
    setStatus(errorText(result, "Действие не выполнено"), "err");
  }

  // --- Undo / Redo (тулбар: #undo-btn / #redo-btn) ----------------------------------

  async function doUndo() {
    if (busy || currentProject === "" || projectRev <= 1) return;
    setBusy(true);
    const result = await apiCall(projectUrl("/undo"), { method: "POST" });
    setBusy(false);
    if (result.ok) {
      const rev = result.data && typeof result.data.rev === "number" ? result.data.rev : 0;
      projectRev = rev;
      redoAvailable = true; // Undo сохраняет снимок rev_<rev+1> — основа Redo
      updateRevDisplay();
      updateButtons();
      reloadPreview(rev);
      setStatus(`Откат выполнен: ревизия ${rev}.`, "ok");
      await refreshBlockIfSelected();
      return;
    }
    if (result.status === 409) {
      handleConflict(result, "Откат невозможен — обновите состояние и повторите.");
      return;
    }
    setStatus(errorText(result, "Откат не выполнен"), "err");
  }

  async function doRedo() {
    if (busy || currentProject === "" || !redoAvailable) return;
    setBusy(true);
    const result = await apiCall(projectUrl("/redo"), { method: "POST" });
    setBusy(false);
    if (result.ok) {
      const rev = result.data && typeof result.data.rev === "number" ? result.data.rev : 0;
      projectRev = rev;
      redoAvailable = false;
      updateRevDisplay();
      updateButtons();
      reloadPreview(rev);
      setStatus(`Повтор выполнен: ревизия ${rev}.`, "ok");
      await refreshBlockIfSelected();
      return;
    }
    if (result.status === 409) {
      handleConflict(result, "Повторить нечего — выберите действие заново.");
      return;
    }
    setStatus(errorText(result, "Повтор не выполнен"), "err");
  }

  // --- Публичный API (вызывается из web/app.js) --------------------------------------

  // init — подключение к приложению: apiFetch, project ID (previewConfig.project
  // с фоллбэком на ?project= в URL), перезагрузка превью.
  function init(config) {
    if (typeof config.apiFetch !== "function") return;
    apiFetch = config.apiFetch;
    currentProject = typeof config.project === "string" ? config.project : "";
    if (typeof config.reloadPreview === "function") reloadPreview = config.reloadPreview;
    renderProjectState();
  }

  // onBlockSelected — реакция на SF_SELECT из моста превью. Без проекта —
  // только нейтральный статус, НОЛЬ HTTP-запросов к /api/projects/...
  // (совместимость со стендом Шага 20, где InspectorAPI не подключён).
  function onBlockSelected(blockId) {
    if (typeof blockId !== "string" || blockId === "") return;
    if (currentProject === "") {
      current = null;
      closeDiff();
      renderBlockInfo();
      renderWarnings([]);
      projectRev = 0;
      redoAvailable = false;
      updateRevDisplay();
      updateButtons();
      setStatus("Проект не подключён — правка блоков недоступна.", "");
      return;
    }
    void loadBlock(blockId);
  }

  if (!buildUI()) return; // панель в DOM отсутствует — молчаливый отказ

  window.SFInspector = { init, onBlockSelected };
})();
