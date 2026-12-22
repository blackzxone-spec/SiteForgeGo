// sf-inspector.js — SiteForge Go (Шаг 21b): панель правки блока
// (steps/21_inspector_diff_preview.md). Выбранный блок sf-blk-XXX: состояние
// и предупреждения, ИИ-предпросмотр патча с Diff-окном «Было / Стало» и
// применением через base_rev, быстрые детерминированные контролы (цвет,
// перемещение, удаление, загрузка изображения), Undo/Redo и мгновенная
// перезагрузка превью после любой мутации.
//
// Источник project ID задаёт app.js при init(): явный выбор URL (?project=,
// селектор проектов) имеет приоритет над previewConfig.project (GET
// /api/preview-config, опциональное поле). КРИТИЧНО: если проект не задан,
// на SF_SELECT панель выводит нейтральный статус «Проект не подключён» и НЕ
// делает никаких HTTP-запросов к /api/projects/... (стенд теста Шага 20:
// InspectorAPI не подключён).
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
  let revStore = null; // F1: единый источник ревизии проекта из app.js (init config.rev)
  let busyGate = null; // F4/IX-17: проектный лок из app.js (init config.busy)
  let gateHeld = false; // лок захвачен именно этой панелью (begin вернул true)
  let redoAvailable = false; // снимок redo-ветки ( authoritative от GET блока)
  let busy = false; // идёт запрос — контролы заблокированы
  // F4/AA-07: хранитель фокуса — до отключения контролов запоминает
  // сфокусированный элемент, после включения восстанавливает (иначе фокус
  // падает в <body> и табуляция начинается заново).
  const focusKeeper = SFCore.createFocusKeeper(() => document.body);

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
    aiBox.append(make("h2", "insp-title", "ИИ-правка блока")); // F4/AA-02: заголовок секции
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
    diff.append(make("h2", "insp-title", "Сравнение: Было / Стало")); // F4/AA-02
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
    quickBox.append(make("h2", "insp-title", "Быстрые правки")); // F4/AA-02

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
    el.deleteBtn = deleteBtn;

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
    const rev = revStore.get();
    el.rev.textContent = rev > 0 ? String(rev) : "—";
  }

  function updateButtons() {
    const projectOn = currentProject !== "";
    // F4/IX-17: контролы гасятся и во время собственного запроса панели, и
    // пока другая панель мутирует проект (проектный лок).
    const gateBusy = busyGate?.isBusy() === true;
    if (el.undoBtn) el.undoBtn.disabled = busy || gateBusy || !projectOn || revStore.get() <= 1;
    if (el.redoBtn) el.redoBtn.disabled = busy || gateBusy || !projectOn || !redoAvailable;
    const blockOn = projectOn && current !== null;
    for (const control of el.controls) control.disabled = busy || gateBusy || !blockOn;
    // Кнопки Diff-окна активны только при активном pending-патче.
    if (el.applyBtn) el.applyBtn.disabled = busy || gateBusy || pendingPatch === null;
    if (el.rejectBtn) el.rejectBtn.disabled = busy || gateBusy || pendingPatch === null;
  }

  function setBusy(on) {
    if (on) focusKeeper.beforeDisable();
    busy = on;
    // F4/IX-17: лок захватывается только при setBusy(true) и освобождается
    // только если захвачен этой панелью (gateHeld) — чтения (loadBlock) во
    // время чужой мутации чужой лок не трогают.
    if (busyGate !== null) {
      if (on && !gateHeld) {
        gateHeld = busyGate.begin();
      } else if (!on && gateHeld) {
        busyGate.end();
        gateHeld = false;
      }
    }
    updateButtons();
    if (!on) focusKeeper.afterEnable();
  }

  // tryGate — F4/IX-17: проверка проектного лока перед мутацией; если лок
  // занят другой панелью, действие не запускается и отказ назван честно
  // (IX-02: тихий отказ по условию busy исключён).
  function tryGate() {
    if (busyGate === null || !busyGate.isBusy() || busy) return true;
    setStatus("Операция над проектом уже выполняется — дождитесь её завершения.", "warn");
    return false;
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
      revStore.set(0);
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
        // Неизвестный вид предупреждения — текстовая сводка, не JSON-дамп.
        const text =
          warning && typeof warning === "object"
            ? warning.text || warning.path || ""
            : String(warning ?? "");
        item.textContent = `Предупреждение: ${warning?.kind || "неизвестно"}${text ? `: ${text}` : ""}`;
      }
      el.warnings.append(item);
    }
    el.warnings.hidden = false;
  }

  // --- HTTP-обёртка (общее ядро web/js/core.js) ---------------------------------------

  // apiCall — запрос через apiFetch (X-SF-Token). JSON-тело получает явный
  // Content-Type: application/json; для FormData заголовки НЕ трогаются —
  // браузер сам выставит multipart/form-data с boundary. Возвращает
  // {ok, status, data, networkError}.
  function apiCall(path, init = {}) {
    return SFCore.apiCall(apiFetch, path, init);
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
        revStore.set(0);
        redoAvailable = false;
        closeDiff();
        renderBlockInfo();
        renderWarnings([]);
        updateRevDisplay();
        updateButtons();
        setStatus(`Блок ${blockId} не найден — возможно, удалён или перемещён.`, "warn");
        return;
      }
      setStatus(SFCore.errorText(result, "Не удалось загрузить блок"), "err");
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
    revStore.set(typeof data.rev === "number" ? data.rev : 0);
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
    if (busy || !tryGate() || currentProject === "" || current === null) return;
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
      const detail = SFCore.errorText(result, "");
      setStatus(
        mapped
          ? detail
            ? `${mapped}: ${detail}`
            : mapped
          : SFCore.errorText(result, "Предпросмотр не выполнен"),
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
    if (busy || !tryGate() || pendingPatch === null || currentProject === "") return;
    setBusy(true);
    const result = await apiCall(projectUrl("/apply"), {
      method: "POST",
      body: JSON.stringify({ base_rev: pendingPatch.base_rev, ops: pendingPatch.ops }),
    });
    setBusy(false);
    if (result.ok) {
      const rev = result.data && typeof result.data.rev === "number" ? result.data.rev : 0;
      revStore.set(rev);
      redoAvailable = false;
      closeDiff();
      updateRevDisplay();
      updateButtons();
      reloadPreview(rev);
      setStatus(`Правка применена: ревизия ${rev}.`, "ok");
      await refreshBlockIfSelected();
      return;
    }
    if (result.status === 409) {
      handleConflict(result, "Сформируйте правку заново.");
      return;
    }
    setStatus(SFCore.errorText(result, "Не удалось применить патч"), "err");
  }

  // handleConflict — 409 Conflict: обновить ревизию из current_rev и показать
  // понятное предупреждение (WR-01: без тавтологии «Конфликт ревизий (409):» +
  // служебный префикс пакета — серверный текст уже человеческий);
  // Diff закрывается (патч больше не актуален).
  function handleConflict(result, note) {
    const cur = SFCore.conflictRev(result);
    if (cur > 0) {
      revStore.set(cur);
      updateRevDisplay();
    }
    closeDiff();
    updateButtons();
    setStatus(`${SFCore.errorText(result, "Ревизия устарела.")} ${note}`, "warn");
    void refreshBlockIfSelected();
  }

  // --- Быстрые контролы -------------------------------------------------------------

  async function postBlockAction(action, body, successNote) {
    if (busy || !tryGate() || currentProject === "" || current === null) return;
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
    void postBlockAction("color", { base_rev: revStore.get(), prop, value }, note);
  }

  function moveBlock(offset) {
    if (current === null) {
      setStatus("Сначала выберите блок в превью.", "warn");
      return;
    }
    const note = offset < 0 ? "Секция перемещена вверх." : "Секция перемещена вниз.";
    void postBlockAction("move", { base_rev: revStore.get(), offset }, note);
  }

  // Двухшаговое подтверждение деструктивного удаления (F4/IX-01): первый
  // клик взводит кнопку («Точно удалить?» на 4 секунды), второй — удаляет;
  // любое снятие взвода — смена выбранного блока. После успешного удаления
  // кнопка Undo подсвечивается (визуальная связь «удаление → откат»).
  let deleteArmed = false;
  let deleteTimer = 0;

  function disarmDelete() {
    if (!deleteArmed) return;
    deleteArmed = false;
    clearTimeout(deleteTimer);
    el.deleteBtn.textContent = "Удалить блок";
  }

  function deleteBlock() {
    if (current === null) {
      setStatus("Сначала выберите блок в превью.", "warn");
      return;
    }
    if (!deleteArmed) {
      deleteArmed = true;
      el.deleteBtn.textContent = "Точно удалить?";
      deleteTimer = setTimeout(disarmDelete, 4000);
      setStatus("Подтвердите удаление: нажмите «Точно удалить?» ещё раз (4 секунды).", "warn");
      return;
    }
    disarmDelete();
    void postBlockAction("delete", { base_rev: revStore.get() }, "Блок удалён.");
  }

  async function uploadImage(file) {
    if (busy || !tryGate() || currentProject === "" || current === null) return;
    setBusy(true);
    setStatus("Загрузка изображения…", "");
    const form = new FormData();
    form.append("file", file);
    form.append("base_rev", String(revStore.get()));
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
      // WR-18: лимит называет сервер (человекочитаемые единицы); фолбэк — без числа.
      setStatus(
        "Размер изображения превышает допустимый лимит — загрузите файл меньшего размера.",
        "err",
      );
      return;
    }
    setStatus(SFCore.errorText(result, "Не удалось загрузить изображение"), "err");
  }

  // handleMutationResult — единая обработка ответа любой мутации
  // (цвет/перемещение/удаление/изображение): обновление rev, кнопок Undo/Redo,
  // перезагрузка превью без кэша; для delete — сброс выделения БЕЗ запроса
  // удалённого блока (иначе гарантированный 404).
  async function handleMutationResult(result, action, successNote) {
    if (result.ok) {
      const rev = result.data && typeof result.data.rev === "number" ? result.data.rev : 0;
      revStore.set(rev);
      redoAvailable = false;
      updateRevDisplay();
      reloadPreview(rev);
      if (action === "delete") {
        current = null;
        closeDiff();
        renderBlockInfo();
        renderWarnings([]);
        updateButtons();
        // F4/IX-01: визуальная связь «удаление → Undo» — подсветка кнопки
        // отмены на время, пока откат актуален.
        if (el.undoBtn) {
          el.undoBtn.classList.add("undo-hint");
          setTimeout(() => el.undoBtn.classList.remove("undo-hint"), 4000);
        }
        setStatus("Блок удалён. При необходимости отмените действие кнопкой «Отменить».", "ok");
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
      // WR-18: лимит называет сервер; фолбэк — без захардкоженного числа.
      setStatus(
        "Размер изображения превышает допустимый лимит — загрузите файл меньшего размера.",
        "err",
      );
      return;
    }
    setStatus(SFCore.errorText(result, "Действие не выполнено"), "err");
  }

  // --- Undo / Redo (тулбар: #undo-btn / #redo-btn) ----------------------------------

  async function doUndo() {
    if (busy || !tryGate() || currentProject === "" || revStore.get() <= 1) return;
    setBusy(true);
    const result = await apiCall(projectUrl("/undo"), { method: "POST" });
    setBusy(false);
    if (result.ok) {
      const rev = result.data && typeof result.data.rev === "number" ? result.data.rev : 0;
      revStore.set(rev);
      redoAvailable = true; // Undo сохраняет снимок rev_<rev+1> — основа Redo
      updateRevDisplay();
      updateButtons();
      reloadPreview(rev);
      setStatus(`Действие отменено: ревизия ${rev}.`, "ok");
      await refreshBlockIfSelected();
      return;
    }
    if (result.status === 409) {
      handleConflict(result, "Обновите состояние и повторите.");
      return;
    }
    setStatus(SFCore.errorText(result, "Отмена не выполнена"), "err");
  }

  async function doRedo() {
    if (busy || !tryGate() || currentProject === "" || !redoAvailable) return;
    setBusy(true);
    const result = await apiCall(projectUrl("/redo"), { method: "POST" });
    setBusy(false);
    if (result.ok) {
      const rev = result.data && typeof result.data.rev === "number" ? result.data.rev : 0;
      revStore.set(rev);
      redoAvailable = false;
      updateRevDisplay();
      updateButtons();
      reloadPreview(rev);
      setStatus(`Действие повторено: ревизия ${rev}.`, "ok");
      await refreshBlockIfSelected();
      return;
    }
    if (result.status === 409) {
      handleConflict(result, "Выберите действие заново.");
      return;
    }
    setStatus(SFCore.errorText(result, "Повтор не выполнен"), "err");
  }

  // --- Публичный API (вызывается из web/app.js) --------------------------------------

  // init — подключение к приложению: apiFetch, project ID (previewConfig.project
  // с фоллбэком на ?project= в URL), перезагрузка превью, проектный лок (F4).
  function init(config) {
    if (typeof config.apiFetch !== "function") return;
    apiFetch = config.apiFetch;
    currentProject = typeof config.project === "string" ? config.project : "";
    if (typeof config.reloadPreview === "function") reloadPreview = config.reloadPreview;
    revStore =
      config.rev && typeof config.rev.get === "function" ? config.rev : SFCore.createRevStore();
    // F4/IX-17: проектный лок — подписка на смену состояния гасит контролы.
    busyGate = config.busy && typeof config.busy.begin === "function" ? config.busy : null;
    if (busyGate) busyGate.subscribe(() => updateButtons());
    renderProjectState();
  }

  // onBlockSelected — реакция на SF_SELECT из моста превью. Без проекта —
  // только нейтральный статус, НОЛЬ HTTP-запросов к /api/projects/...
  // (совместимость со стендом Шага 20, где InspectorAPI не подключён).
  function onBlockSelected(blockId) {
    if (typeof blockId !== "string" || blockId === "") return;
    disarmDelete(); // смена выбора снимает взвод подтверждения удаления (IX-01)
    if (currentProject === "") {
      current = null;
      closeDiff();
      renderBlockInfo();
      renderWarnings([]);
      revStore.set(0);
      redoAvailable = false;
      updateRevDisplay();
      updateButtons();
      setStatus(
        "Проект не подключён — редактирование недоступно. Откройте страницу с ?project=<имя> или выберите проект в тулбаре.",
        "",
      );
      return;
    }
    void loadBlock(blockId);
  }

  // escapeDiff — F4/IX-11: Escape закрывает Diff-окно правки (отклонение,
  // если есть pending-патч; без открытого патча — no-op). Вызывается из app.js.
  // Имя не `escape` — правило биоме noShadowRestrictedNames (тень глобального).
  function escapeDiff() {
    if (pendingPatch !== null) rejectPatch();
  }

  if (!buildUI()) return; // панель в DOM отсутствует — молчаливый отказ

  // F4/IX-11: публичные undo/redo/escape для глобальных горячих клавиш app.js.
  window.SFInspector = { init, onBlockSelected, undo: doUndo, redo: doRedo, escape: escapeDiff };
})();
