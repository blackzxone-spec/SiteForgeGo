// audit_panel.js — SiteForge Go (Шаг 22b): панель аудита facts.json/assets.json
// и живой индикатор Deploy Gate (steps/22_school_wizard_audit_ui.md).
// Сводка GET /api/projects/{p}/audit: чужие факты («Заменить текстом школы» /
// «Удалить блок»), галерея донорских ассетов с одно-клик заменой фото/
// логотипа (multipart, строгая обработка 400/413) и таблица внешних ссылок
// (замена строго на http/https или удаление). Индикатор Gate (ready +
// счётчики блокеров facts/assets/links) обновляется в тулбаре (#deploy-gate)
// и в панели после каждой мутации и каждого reload.
//
// Источник project ID задаёт app.js при init(). КРИТИЧНО: если проект пуст,
// панель показывает нейтральный статус «Проект не подключён» и НЕ делает
// никаких HTTP-запросов к /api/projects/... (стенды Шагов 19/20/21).
//
// Контроль base_rev: каждая мутация несёт последнюю известную ревизию;
// 409 Conflict — rev обновляется из current_rev, сводка перечитывается,
// показывается понятное предупреждение. После успешной мутации — перечитывание
// /audit (пересчёт Gate) и reloadPreview(newRev).
//
// Безопасность рендера: все донорские/пользовательские строки — только
// textContent и DOM API (innerHTML запрещён); в href подставляется только
// http:/https: (иначе URL рендерится текстом). Запросы — через apiFetch
// (X-SF-Token); для FormData Content-Type НЕ выставляется.

(() => {
  let apiFetch = null;
  let currentProject = "";
  let reloadPreview = () => {};
  let revStore = null; // F1: единый источник ревизии из app.js (init config.rev)
  let busyGate = null; // F4/IX-17: проектный лок из app.js (init config.busy)
  let gateHeld = false; // лок захвачен именно этой панелью
  let busy = false;
  // F4/AA-07: хранитель фокуса при отключениях контролов.
  const focusKeeper = SFCore.createFocusKeeper(() => document.body);

  const el = {};

  function make(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  function setStatus(text, cls) {
    el.status.textContent = text;
    el.status.className = cls ? `insp-status insp-status-${cls}` : "insp-status";
  }

  // --- Индикатор Deploy Gate ------------------------------------------------------

  function renderGate(gate) {
    const ready = gate && gate.ready === true;
    const b = gate?.blockers || { facts: 0, assets: 0, links: 0 };
    // UX-05: индикатор считает только факты/ассеты/ссылки аудита — рамка
    // проверки названа явно, чтобы «готов» не противоречил 400 сборки
    // (полный Gate: формы и бренд-скан проверяются сборкой).
    const scope = "формы и бренд-скан проверяет сборка";
    const text = ready
      ? `Deploy Gate: готов — проверены факты/ассеты/ссылки аудита; ${scope}.`
      : `Deploy Gate: не готов (факты ${b.facts} / ассеты ${b.assets} / ссылки ${b.links}) — проверены только они; ${scope}.`;
    // Тулбар (элемент из index.html) и локальная строка панели.
    const badge = document.getElementById("deploy-gate");
    if (badge) {
      badge.textContent = ready ? "готов" : "не готов";
      badge.className = ready ? "badge ok" : "badge err";
      badge.title = `Рамка индикатора: факты, ассеты и ссылки аудита; ${scope}.`;
    }
    el.gate.textContent = text;
    // F5/VIS-02: состояние «не готов» — тот же err-цвет, что и у бейджа
    // тулбара (ранее рассинхрон: warn в панели против err в тулбаре).
    el.gate.className = ready ? "insp-status insp-status-ok" : "insp-status insp-status-err";
  }

  // --- HTTP-обёртка (общее ядро web/js/core.js) ---------------------------------------

  function apiCall(path, init = {}) {
    return SFCore.apiCall(apiFetch, path, init);
  }

  function projectUrl(suffix) {
    return `/api/projects/${encodeURIComponent(currentProject)}${suffix}`;
  }

  // 409 Conflict (WR-02): обновить rev из current_rev, перечитать сводку и
  // явно назвать судьбу действия: оно НЕ выполнено, введённый текст утрачен.
  async function handleConflict(result) {
    revStore.resolveConflict(result.data);
    setStatus(
      `${SFCore.conflictText(result, "введённый текст не сохранён")} Сводка перечитана.`,
      "warn",
    );
    await load();
  }

  // После успешной мутации: перечитать /audit (пересчёт Gate) и обновить превью.
  async function afterMutation(okText) {
    await load();
    const rev = revStore.get();
    if (rev > 0) reloadPreview(rev);
    setStatus(okText, "ok");
  }

  // --- Построение панели DOM -------------------------------------------------------

  function buildUI() {
    const root = document.getElementById("audit-root");
    if (!root) return false;

    const box = make("div", "insp-block");
    const gate = make("div", "insp-status");
    gate.id = "audit-gate";
    el.gate = gate;
    const reloadBtn = make("button", "insp-btn", "Обновить сводку");
    reloadBtn.type = "button";
    reloadBtn.id = "audit-reload-btn";
    reloadBtn.addEventListener("click", () => void load());
    const filter = document.createElement("input");
    filter.type = "checkbox";
    filter.id = "audit-assets-filter";
    filter.checked = true;
    filter.addEventListener("change", renderAssets);
    const filterLabel = make(
      "label",
      "inline-check",
      "Только неподтверждённые донорские изображения",
    );
    filterLabel.prepend(filter);
    box.append(gate, reloadBtn, filterLabel);
    el.reloadBtn = reloadBtn;
    el.filter = filter;

    function section(title, listId) {
      const wrap = make("div", "insp-block");
      wrap.append(make("h2", "insp-title", title)); // F4/AA-02: заголовок секции
      const list = make("ul", "insp-warnings");
      list.id = listId;
      list.hidden = false;
      wrap.append(list);
      return [wrap, list];
    }
    const [factsWrap, factsList] = section("Чужие факты", "audit-facts-list");
    const [assetsWrap, assetsList] = section("Донорские изображения", "audit-assets-list");
    const [linksWrap, linksList] = section("Внешние ссылки", "audit-links-list");
    el.facts = factsList;
    el.assets = assetsList;
    el.links = linksList;

    const status = make("div", "insp-status");
    status.id = "audit-status";
    status.setAttribute("role", "status"); // F4/AA-03: live-область статуса
    el.status = status;
    root.append(box, factsWrap, assetsWrap, linksWrap, status);
    return true;
  }

  // --- Рендер списков -----------------------------------------------------------------

  // factRow — строка факта/ссылки: id+текст (textContent) и кнопки мутаций.
  function actionRow(kind, id, text, actions) {
    const li = make("li", "job-row");
    const info = make("div", "");
    info.append(make("div", "insp-value", text), make("div", "block-label", `${kind} ${id}`));
    const btns = make("div", "insp-controls");
    for (const [label, cls, onClick] of actions) {
      const btn = make("button", cls, label);
      btn.type = "button";
      btn.dataset.actionId = id;
      btn.addEventListener("click", () => onClick(li)); // F5/UX-08: обработчик получает строку
      btns.append(btn);
    }
    li.append(info, btns);
    return li;
  }

  function renderFacts(facts) {
    el.facts.textContent = "";
    const list = Array.isArray(facts) ? facts.filter((f) => f && f.kind !== "link") : [];
    if (list.length === 0) {
      el.facts.append(make("li", "empty-state", "Чужих фактов нет."));
      return;
    }
    for (const fact of list) {
      const row = actionRow(fact.kind || "fact", fact.id || "", fact.text || "", [
        // F5/UX-08: вместо window.prompt — инлайн-поле прямо в строке факта.
        [
          "Заменить текстом школы",
          "insp-btn",
          (li) =>
            openReplaceEditor(li, {
              value: "",
              placeholder: "Наш текст вместо чужого факта",
              validate: (t) =>
                t === "" ? "Введите текст школы — пустая замена не отправляется." : "",
              onSubmit: (text) => submitFactReplace(fact, text),
            }),
        ],
        ["Удалить факт", "insp-btn insp-btn-danger", () => void deleteFact(fact.id)],
      ]);
      if (fact.verified === true) {
        row.append(make("span", "badge ok", "подтверждён"));
      }
      el.facts.append(row);
    }
  }

  function renderAssets(assets) {
    el.assets.textContent = "";
    const onlyDonor = el.filter.checked;
    const list = (Array.isArray(assets) ? assets : []).filter(
      (a) => a && (!onlyDonor || a.origin === "donor_unverified"),
    );
    if (list.length === 0) {
      el.assets.append(make("li", "empty-state", "Донорских изображений нет."));
      return;
    }
    for (const asset of list) {
      const li = make("li", "job-row");
      const info = make("div", "");
      info.append(
        make("div", "insp-value", asset.path || ""),
        make("div", "block-label", asset.mime_type || ""),
      );
      const file = document.createElement("input");
      file.type = "file";
      file.accept = "image/png,image/jpeg,image/webp,image/gif";
      file.className = "insp-prompt";
      file.setAttribute("aria-label", `Заменить ${asset.path || "изображение"}`);
      const btn = make("button", "insp-btn", "Заменить фото");
      btn.type = "button";
      btn.dataset.actionId = asset.path || "";
      btn.addEventListener("click", () => void replaceAsset(asset, file));
      li.append(info, file, btn);
      el.assets.append(li);
    }
  }

  function renderLinks(links) {
    el.links.textContent = "";
    const list = Array.isArray(links) ? links : [];
    if (list.length === 0) {
      el.links.append(make("li", "empty-state", "Внешних ссылок нет."));
      return;
    }
    for (const link of list) {
      const url = typeof link.url === "string" ? link.url : "";
      const safe = /^https?:\/\//i.test(url) ? url : ""; // href — только http/https
      const row = actionRow("link", link.id || "", url, [
        // F5/UX-08: вместо window.prompt — инлайн-поле с текущим URL.
        [
          "Заменить",
          "insp-btn",
          (li) =>
            openReplaceEditor(li, {
              value: url,
              placeholder: "https://… — абсолютный URL школы",
              validate: (t) =>
                /^https?:\/\/\S+$/i.test(t) ? "" : "Требуется абсолютный URL http:// или https://.",
              onSubmit: (text) => submitLinkReplace(link, text),
            }),
        ],
        ["Удалить ссылку", "insp-btn insp-btn-danger", () => void deleteFact(link.id)],
      ]);
      if (safe !== "") {
        const a = make("a", "block-label", url);
        a.href = safe;
        a.rel = "noopener noreferrer";
        row.firstElementChild.append(a);
      }
      if (link.verified === true) row.append(make("span", "badge ok", "подтверждена"));
      el.links.append(row);
    }
  }

  // --- Инлайн-замена (F5/UX-08) -----------------------------------------------------------
  // window.prompt упразднён: текст/URL вводятся в инлайн-поле строки списка.
  // Кнопка «Заменить» в строке открывает поле, «Заменить» в поле отправляет,
  // «Отмена» закрывает; одновременно открыто не более одного поля.

  let openEditor = null;

  function closeEditor() {
    if (openEditor) openEditor.remove();
    openEditor = null;
  }

  function openReplaceEditor(li, opts) {
    const same = openEditor !== null && openEditor.parentElement === li;
    closeEditor();
    if (same) return; // Повторный клик по той же строке — закрыть поле.
    const box = make("div", "inline-replace");
    const input = document.createElement("input");
    input.type = "text";
    input.className = "insp-field inline-replace-input";
    input.value = opts.value || "";
    input.placeholder = opts.placeholder;
    input.setAttribute("aria-label", opts.placeholder);
    const confirm = make("button", "insp-btn", "Заменить");
    confirm.type = "button";
    confirm.dataset.inlineConfirm = "";
    const cancel = make("button", "insp-btn", "Отмена");
    cancel.type = "button";
    const submit = () => {
      const text = input.value.trim();
      const err = opts.validate(text);
      if (err !== "") {
        setStatus(err, "warn");
        return;
      }
      closeEditor();
      void opts.onSubmit(text);
    };
    confirm.addEventListener("click", submit);
    input.addEventListener("keydown", (event) => {
      if (event.key === "Enter") submit();
    });
    cancel.addEventListener("click", closeEditor);
    box.append(input, confirm, cancel);
    li.append(box);
    openEditor = box;
    input.focus();
  }

  // --- Мутации --------------------------------------------------------------------------

  async function postFact(path, body) {
    if (currentProject === "" || busy || !tryGate()) return;
    setBusy(true);
    const result = await apiCall(projectUrl(path), { method: "POST", body: JSON.stringify(body) });
    setBusy(false);
    return result;
  }

  async function submitFactReplace(fact, text) {
    const result = await postFact(`/facts/${encodeURIComponent(fact.id)}/replace`, {
      base_rev: revStore.get(),
      text,
    });
    if (!result) return;
    if (result.status === 409) {
      await handleConflict(result);
      return;
    }
    if (!result.ok) {
      setStatus(SFCore.errorText(result, "Замена факта не выполнена"), "err");
      return;
    }
    await afterMutation(`Факт ${fact.id} заменён.`);
  }

  async function deleteFact(id) {
    if (id === "") return;
    const result = await postFact(`/facts/${encodeURIComponent(id)}/delete`, {
      base_rev: revStore.get(),
    });
    if (!result) return;
    if (result.status === 409) {
      await handleConflict(result);
      return;
    }
    if (!result.ok) {
      setStatus(SFCore.errorText(result, "Удаление блока не выполнено"), "err");
      return;
    }
    await afterMutation(`Блок ${id} удалён.`);
  }

  async function submitLinkReplace(link, url) {
    const result = await postFact(`/facts/${encodeURIComponent(link.id)}/replace`, {
      base_rev: revStore.get(),
      text: url,
    });
    if (!result) return;
    if (result.status === 409) {
      await handleConflict(result);
      return;
    }
    if (!result.ok) {
      setStatus(SFCore.errorText(result, "Замена ссылки не выполнена"), "err");
      return;
    }
    await afterMutation(`Ссылка ${link.id} заменена.`);
  }

  async function replaceAsset(asset, fileInput) {
    if (currentProject === "" || busy || !tryGate()) return;
    const file = fileInput.files[0];
    if (!file) {
      setStatus("Выберите изображение для замены.", "warn");
      return;
    }
    const form = new FormData();
    form.append("file", file);
    form.append("path", asset.path || "");
    form.append("base_rev", String(revStore.get()));
    setBusy(true);
    const result = await apiCall(projectUrl("/assets/replace"), { method: "POST", body: form });
    setBusy(false);
    if (result.status === 409) {
      await handleConflict(result);
      return;
    }
    if (result.status === 400) {
      setStatus(
        SFCore.errorText(result, "Файл не принят: требуется изображение PNG/JPEG/WEBP/GIF."),
        "err",
      );
      return;
    }
    if (result.status === 413) {
      setStatus(SFCore.errorText(result, "Файл слишком большой — изображение не принято."), "err");
      return;
    }
    if (!result.ok) {
      setStatus(SFCore.errorText(result, "Замена изображения не выполнена"), "err");
      return;
    }
    await afterMutation(`Изображение ${asset.path} заменено.`);
  }

  function setBusy(next) {
    if (next) focusKeeper.beforeDisable();
    busy = next;
    // F4/IX-17: захват/освобождение проектного лока (только если захвачен
    // этой панелью — чужой лок не трогаем).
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

  // syncGateControls — F4/IX-02: во время busy гасятся ВСЕ контролы панели,
  // включая кнопки мутаций в списках (раньше гасилась только «Обновить
  // сводку», а клики по кнопкам списков молча отбрасывались busy-гардом).
  function syncGateControls() {
    const gateBusy = busyGate?.isBusy() === true;
    const root = document.getElementById("audit-root");
    if (!root) return;
    for (const node of root.querySelectorAll("button, input, select")) {
      node.disabled = busy || gateBusy;
    }
  }

  // tryGate — F4/IX-17: честный отказ, если проектный лок занят другой
  // панелью (тихий отказ по условию busy исключён).
  function tryGate() {
    if (busyGate === null || !busyGate.isBusy() || busy) return true;
    setStatus("Операция над проектом уже выполняется — дождитесь её завершения.", "warn");
    return false;
  }

  // --- Загрузка сводки --------------------------------------------------------------------

  async function load() {
    if (currentProject === "" || busy) return;
    setBusy(true);
    const result = await apiCall(projectUrl("/audit"));
    setBusy(false);
    if (!result.ok) {
      setStatus(SFCore.errorText(result, "Не удалось загрузить сводку аудита"), "err");
      return;
    }
    const data = result.data;
    if (!data || typeof data !== "object") {
      setStatus("Некорректный ответ сервера о сводке аудита", "err");
      return;
    }
    revStore.adopt(result.data);
    renderGate(data.gate);
    renderFacts(data.facts);
    renderAssets(data.assets);
    renderLinks(data.links);
    setStatus(`Сводка аудита загружена (ревизия ${revStore.get()}).`, "");
  }

  // --- Публичный API (вызывается из web/app.js) -------------------------------------------

  function init(config) {
    if (typeof config.apiFetch !== "function") return;
    apiFetch = config.apiFetch;
    currentProject = typeof config.project === "string" ? config.project : "";
    if (typeof config.reloadPreview === "function") reloadPreview = config.reloadPreview;
    revStore =
      config.rev && typeof config.rev.get === "function" ? config.rev : SFCore.createRevStore();
    // F4/IX-17: проектный лок — подписка гасит контролы на время чужой мутации.
    busyGate = config.busy && typeof config.busy.begin === "function" ? config.busy : null;
    if (busyGate) busyGate.subscribe(() => syncGateControls());
    if (!buildUI()) return;
    if (currentProject === "") {
      renderGate(null);
      // WR-05: единая формулировка — причина и действие, не только «недоступно».
      setStatus(
        "Проект не подключён — редактирование недоступно. Откройте страницу с ?project=<имя> или выберите проект в тулбаре.",
        "",
      );
      return;
    }
    void load();
  }

  window.SFAuditPanel = {
    init,
    load,
    rev() {
      return revStore.get();
    },
  };
})();
