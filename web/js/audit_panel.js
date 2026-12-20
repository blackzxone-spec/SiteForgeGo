// audit_panel.js — SiteForge Go (Шаг 22b): панель аудита facts.json/assets.json
// и живой индикатор Deploy Gate (steps/22_school_wizard_audit_ui.md).
// Сводка GET /api/projects/{p}/audit: чужие факты («Заменить на наше» /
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
  let currentRev = 0; // последняя известная ревизия проекта (base_rev мутаций)
  let busy = false;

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
    const text = ready
      ? "Deploy Gate: готов"
      : `Deploy Gate: не готов (факты ${b.facts} / ассеты ${b.assets} / ссылки ${b.links})`;
    // Тулбар (элемент из index.html) и локальная строка панели.
    const badge = document.getElementById("deploy-gate");
    if (badge) {
      badge.textContent = ready ? "готов" : "не готов";
      badge.className = ready ? "badge ok" : "badge err";
    }
    el.gate.textContent = text;
    el.gate.className = ready ? "insp-status insp-status-ok" : "insp-status insp-status-warn";
  }

  // --- HTTP-обёртка ----------------------------------------------------------------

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

  // 409 Conflict: обновить rev из current_rev, перечитать сводку, предупредить.
  async function handleConflict(result, fallback) {
    const current =
      result.data && typeof result.data.current_rev === "number" ? result.data.current_rev : 0;
    if (current > 0) currentRev = current;
    setStatus(
      `${errorText(result, fallback)} Ревизия обновлена (rev ${current || "?"}), данные перечитаны.`,
      "warn",
    );
    await load();
  }

  // После успешной мутации: перечитать /audit (пересчёт Gate) и обновить превью.
  async function afterMutation(okText) {
    await load();
    if (currentRev > 0) reloadPreview(currentRev);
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
    const filterLabel = make("label", "", "фильтр donor_unverified");
    filterLabel.prepend(filter);
    box.append(gate, reloadBtn, filterLabel);
    el.reloadBtn = reloadBtn;
    el.filter = filter;

    function section(title, listId) {
      const wrap = make("div", "insp-block");
      wrap.append(make("div", "insp-title", title));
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
      btn.addEventListener("click", onClick);
      btns.append(btn);
    }
    li.append(info, btns);
    return li;
  }

  function renderFacts(facts) {
    el.facts.textContent = "";
    const list = Array.isArray(facts) ? facts.filter((f) => f && f.kind !== "link") : [];
    if (list.length === 0) {
      el.facts.append(make("li", "", "Чужих фактов нет."));
      return;
    }
    for (const fact of list) {
      const row = actionRow(fact.kind || "fact", fact.id || "", fact.text || "", [
        ["Заменить на наше", "insp-btn", () => void replaceFact(fact)],
        ["Удалить блок", "insp-btn insp-btn-danger", () => void deleteFact(fact.id)],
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
      el.assets.append(make("li", "", "Донорских изображений нет."));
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
      el.links.append(make("li", "", "Внешних ссылок нет."));
      return;
    }
    for (const link of list) {
      const url = typeof link.url === "string" ? link.url : "";
      const safe = /^https?:\/\//i.test(url) ? url : ""; // href — только http/https
      const row = actionRow("link", link.id || "", url, [
        ["Заменить", "insp-btn", () => void replaceLink(link)],
        ["Удалить блок", "insp-btn insp-btn-danger", () => void deleteFact(link.id)],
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

  // --- Мутации --------------------------------------------------------------------------

  async function postFact(path, body) {
    if (currentProject === "" || busy) return;
    setBusy(true);
    const result = await apiCall(projectUrl(path), { method: "POST", body: JSON.stringify(body) });
    setBusy(false);
    return result;
  }

  async function replaceFact(fact) {
    const text = window.prompt(`Заменить факт ${fact.id} на наш текст:`);
    if (text === null || text.trim() === "") return;
    const result = await postFact(`/facts/${encodeURIComponent(fact.id)}/replace`, {
      base_rev: currentRev,
      text: text.trim(),
    });
    if (!result) return;
    if (result.status === 409) {
      await handleConflict(result, "Конфликт ревизий при замене факта.");
      return;
    }
    if (!result.ok) {
      setStatus(errorText(result, "Замена факта не выполнена"), "err");
      return;
    }
    await afterMutation(`Факт ${fact.id} заменён.`);
  }

  async function deleteFact(id) {
    if (id === "") return;
    const result = await postFact(`/facts/${encodeURIComponent(id)}/delete`, {
      base_rev: currentRev,
    });
    if (!result) return;
    if (result.status === 409) {
      await handleConflict(result, "Конфликт ревизий при удалении.");
      return;
    }
    if (!result.ok) {
      setStatus(errorText(result, "Удаление блока не выполнено"), "err");
      return;
    }
    await afterMutation(`Блок ${id} удалён.`);
  }

  async function replaceLink(link) {
    const url = window.prompt(`Заменить ссылку ${link.id} на URL школы (http/https):`);
    if (url === null || !/^https?:\/\/\S+$/i.test(url.trim())) {
      setStatus("Требуется абсолютный URL http:// или https://.", "warn");
      return;
    }
    const result = await postFact(`/facts/${encodeURIComponent(link.id)}/replace`, {
      base_rev: currentRev,
      text: url.trim(),
    });
    if (!result) return;
    if (result.status === 409) {
      await handleConflict(result, "Конфликт ревизий при замене ссылки.");
      return;
    }
    if (!result.ok) {
      setStatus(errorText(result, "Замена ссылки не выполнена"), "err");
      return;
    }
    await afterMutation(`Ссылка ${link.id} заменена.`);
  }

  async function replaceAsset(asset, fileInput) {
    if (currentProject === "" || busy) return;
    const file = fileInput.files[0];
    if (!file) {
      setStatus("Выберите изображение для замены.", "warn");
      return;
    }
    const form = new FormData();
    form.append("file", file);
    form.append("path", asset.path || "");
    form.append("base_rev", String(currentRev));
    setBusy(true);
    const result = await apiCall(projectUrl("/assets/replace"), { method: "POST", body: form });
    setBusy(false);
    if (result.status === 409) {
      await handleConflict(result, "Конфликт ревизий при замене изображения.");
      return;
    }
    if (result.status === 400) {
      setStatus(
        errorText(result, "Файл не принят: требуется изображение PNG/JPEG/WEBP/GIF."),
        "err",
      );
      return;
    }
    if (result.status === 413) {
      setStatus(errorText(result, "Файл слишком большой — изображение не принято."), "err");
      return;
    }
    if (!result.ok) {
      setStatus(errorText(result, "Замена изображения не выполнена"), "err");
      return;
    }
    await afterMutation(`Изображение ${asset.path} заменено.`);
  }

  function setBusy(next) {
    busy = next;
    el.reloadBtn.disabled = next;
  }

  // --- Загрузка сводки --------------------------------------------------------------------

  async function load() {
    if (currentProject === "" || busy) return;
    setBusy(true);
    const result = await apiCall(projectUrl("/audit"));
    setBusy(false);
    if (!result.ok) {
      setStatus(errorText(result, "Не удалось загрузить сводку аудита"), "err");
      return;
    }
    const data = result.data;
    if (!data || typeof data !== "object") {
      setStatus("Некорректный ответ сервера о сводке аудита", "err");
      return;
    }
    currentRev = typeof data.rev === "number" ? data.rev : currentRev;
    renderGate(data.gate);
    renderFacts(data.facts);
    renderAssets(data.assets);
    renderLinks(data.links);
    setStatus(`Сводка аудита загружена (ревизия ${currentRev}).`, "");
  }

  // --- Публичный API (вызывается из web/app.js) -------------------------------------------

  function init(config) {
    if (typeof config.apiFetch !== "function") return;
    apiFetch = config.apiFetch;
    currentProject = typeof config.project === "string" ? config.project : "";
    if (typeof config.reloadPreview === "function") reloadPreview = config.reloadPreview;
    if (!buildUI()) return;
    if (currentProject === "") {
      renderGate(null);
      setStatus("Проект не подключён — панель аудита недоступна.", "");
      return;
    }
    void load();
  }

  window.SFAuditPanel = {
    init,
    load,
    rev() {
      return currentRev;
    },
  };
})();
