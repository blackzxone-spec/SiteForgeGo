// deploy_panel.js — SiteForge Go (Шаг 28c): вкладка «Деплой».
// Три действия над проектом: продакшн-сборка с Deploy Gate
// (POST /api/projects/{p}/deploy/build), SSH-деплой релизов
// (POST /api/projects/{p}/deploy/ssh) и откат current
// (POST /api/projects/{p}/deploy/rollback).
//
// Обработка кодов: 400 — блокеры/валидация (текст сервера + список
// блокеров Gate в ответе сборки), 404 — «проект не найден», 502 —
// ошибки SSH/DNS (префикс «Ошибка SSH/DNS»). Сетевая ошибка — отдельная
// ветка.
//
// Безопасность: пути к SSH-ключам и other секреты НЕ логируются
// (ни в статус-строки, ни в консоль) и НЕ сохраняются в localStorage —
// хранилище не используется вовсе; значения полей живут только в DOM до
// перезагрузки страницы. Рендер — строго textContent/DOM API
// (innerHTML запрещён); запросы — через apiFetch (X-SF-Token).
//
// Совместимость со стендами 19–27: при пустом проекте — нейтральный
// статус «Проект не подключён» и НИКАКИХ запросов к /api/projects/...

(() => {
  let apiFetch = null;
  let currentProject = "";
  let busy = false;

  const el = {};
  const buttons = [];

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

  function projectUrl(suffix) {
    return `/api/projects/${encodeURIComponent(currentProject)}${suffix}`;
  }

  // --- HTTP-обёртка ----------------------------------------------------------------

  async function apiCall(path, body) {
    let resp;
    try {
      resp = await apiFetch(path, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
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

  // Сообщения по кодам ответа: 404/502 — отдельные ветки, 400 — текст сервера.
  function reportError(result, fallback) {
    if (result.status === 404) {
      setStatus("Проект не найден (404).", "err");
      return;
    }
    if (result.status === 502) {
      setStatus(`Ошибка SSH/DNS: ${errorText(result, "деплой не выполнен")}`, "err");
      return;
    }
    setStatus(errorText(result, fallback), "err");
  }

  function setBusy(next) {
    busy = next;
    for (const btn of buttons) btn.disabled = next;
  }

  // --- Построение панели DOM -------------------------------------------------------

  function labeledInput(id, labelText) {
    const label = make("label", "seo-field");
    label.append(make("span", "", labelText));
    const input = document.createElement("input");
    input.type = "text";
    input.id = id;
    input.className = "insp-field";
    label.appendChild(input);
    return { label, input };
  }

  function inputVal(id) {
    const node = document.getElementById(id);
    return node && typeof node.value === "string" ? node.value.trim() : "";
  }

  function buildUI() {
    const root = document.getElementById("deploy-root");
    if (!root) return false;

    // Секция 1: продакшн-сборка с Deploy Gate.
    const buildBox = make("div", "insp-block");
    buildBox.append(make("div", "insp-title", "Продакшн-сборка (Deploy Gate)"));
    const buildDomain = labeledInput("deploy-build-domain", "Домен (sitemap/robots)");
    const draftLabel = make("label", "seo-field", "Разрешить черновик при блокерах");
    const draftCheck = document.createElement("input");
    draftCheck.type = "checkbox";
    draftCheck.id = "deploy-build-draft";
    draftLabel.prepend(draftCheck);
    const buildBtn = make("button", "insp-btn", "Собрать");
    buildBtn.type = "button";
    buildBtn.id = "deploy-build-btn";
    buildBtn.addEventListener("click", () => void onBuild());
    buttons.push(buildBtn);
    buildBox.append(buildDomain.label, draftLabel, buildBtn);

    // Секция 2: список блокеров Gate сборки.
    const blockersWrap = make("div", "insp-block");
    blockersWrap.append(make("div", "insp-title", "Блокеры Gate"));
    const blockers = make("ul", "insp-warnings");
    blockers.id = "deploy-blockers";
    blockersWrap.append(blockers);
    el.blockers = blockers;
    el.blockersWrap = blockersWrap;
    blockersWrap.hidden = true;

    // Секция 3: SSH-деплой. Пути к ключам — только в полях формы,
    // в статус-строки не выводятся и в localStorage не сохраняются.
    const sshBox = make("div", "insp-block");
    sshBox.append(make("div", "insp-title", "SSH-деплой"));
    const sshFields = {};
    for (const [key, id, label] of [
      ["domain", "deploy-ssh-domain", "Домен"],
      ["host", "deploy-ssh-host", "Хост (user@host)"],
      ["identity_file", "deploy-ssh-identity", "Путь к ключу (на сервере SiteForge)"],
      ["known_hosts_file", "deploy-ssh-known-hosts", "Путь к known_hosts (на сервере)"],
      ["remote_root", "deploy-ssh-root", "Remote root (абсолютный путь)"],
      ["formd_upstream", "deploy-ssh-formd", "formd upstream (опционально)"],
      ["certbot_email", "deploy-ssh-certbot", "Certbot email (опционально)"],
    ]) {
      const field = labeledInput(id, label);
      sshFields[key] = field.input;
      sshBox.append(field.label);
    }
    const sshBtn = make("button", "insp-btn", "Задеплоить");
    sshBtn.type = "button";
    sshBtn.id = "deploy-ssh-btn";
    sshBtn.addEventListener("click", () => void onSSHDeploy());
    buttons.push(sshBtn);
    sshBox.append(sshBtn);
    el.ssh = sshFields;

    // Секция 4: откат.
    const rollbackBox = make("div", "insp-block");
    rollbackBox.append(make("div", "insp-title", "Откат (rollback)"));
    const rollbackFields = {};
    for (const [key, id, label] of [
      ["domain", "deploy-rb-domain", "Домен"],
      ["host", "deploy-rb-host", "Хост (user@host)"],
      ["identity_file", "deploy-rb-identity", "Путь к ключу (на сервере SiteForge)"],
      ["known_hosts_file", "deploy-rb-known-hosts", "Путь к known_hosts (на сервере)"],
      ["remote_root", "deploy-rb-root", "Remote root (абсолютный путь)"],
    ]) {
      const field = labeledInput(id, label);
      rollbackFields[key] = field.input;
      rollbackBox.append(field.label);
    }
    const rollbackBtn = make("button", "insp-btn insp-btn-danger", "Откатить");
    rollbackBtn.type = "button";
    rollbackBtn.id = "deploy-rollback-btn";
    rollbackBtn.addEventListener("click", () => void onRollback());
    buttons.push(rollbackBtn);
    rollbackBox.append(rollbackBtn);
    el.rollback = rollbackFields;

    const status = make("div", "insp-status");
    status.id = "deploy-status";
    el.status = status;
    root.append(buildBox, blockersWrap, sshBox, rollbackBox, status);
    return true;
  }

  // --- Блокеры Gate ------------------------------------------------------------------

  function renderBlockers(list) {
    el.blockers.textContent = "";
    const items = Array.isArray(list) ? list : [];
    if (items.length === 0) {
      el.blockersWrap.hidden = true;
      return;
    }
    for (const b of items) {
      if (!b || typeof b !== "object") continue;
      const block = b.block_id ? ` ${b.block_id}` : "";
      const fragment = b.fragment ? ` — ${b.fragment}` : "";
      el.blockers.append(
        make(
          "li",
          "",
          `${b.category || "?"}: ${b.file || ""}${block}: ${b.reason || ""}${fragment}`,
        ),
      );
    }
    el.blockersWrap.hidden = false;
  }

  // --- Действия ------------------------------------------------------------------------

  async function onBuild() {
    if (currentProject === "" || busy) return;
    setBusy(true);
    const result = await apiCall(projectUrl("/deploy/build"), {
      domain: inputVal("deploy-build-domain"),
      allow_draft: document.getElementById("deploy-build-draft").checked,
    });
    setBusy(false);
    if (result.status === 404) {
      reportError(result, "Сборка не выполнена");
      return;
    }
    if (!result.ok) {
      // 400 сборки при блокировке Gate: текст сервера + структурированный
      // список блокеров в ответе (контракт 32b; renderBlockers скроет список при null).
      renderBlockers(
        result.data && Array.isArray(result.data.blockers) ? result.data.blockers : null,
      );
      reportError(result, "Сборка не выполнена");
      return;
    }
    const data = result.data || {};
    renderBlockers(data.blockers);
    const draft = data.draft === true ? " (черновик DRAFT_DO_NOT_PUBLISH)" : "";
    setStatus(`Сборка готова: ${data.out_dir || ""}${draft}`, data.draft === true ? "warn" : "ok");
  }

  async function onSSHDeploy() {
    if (currentProject === "" || busy) return;
    setBusy(true);
    const result = await apiCall(projectUrl("/deploy/ssh"), {
      domain: el.ssh.domain.value.trim(),
      host: el.ssh.host.value.trim(),
      identity_file: el.ssh.identity_file.value.trim(),
      known_hosts_file: el.ssh.known_hosts_file.value.trim(),
      remote_root: el.ssh.remote_root.value.trim(),
      formd_upstream: el.ssh.formd_upstream.value.trim(),
      certbot_email: el.ssh.certbot_email.value.trim(),
    });
    setBusy(false);
    if (!result.ok) {
      reportError(result, "Деплой не выполнен");
      return;
    }
    const data = result.data || {};
    const certbot = data.certbot_ran === true ? ", certbot выполнен" : "";
    setStatus(`Деплой выполнен: релиз ${data.release_dir || ""}${certbot}.`, "ok");
  }

  async function onRollback() {
    if (currentProject === "" || busy) return;
    setBusy(true);
    const result = await apiCall(projectUrl("/deploy/rollback"), {
      domain: el.rollback.domain.value.trim(),
      host: el.rollback.host.value.trim(),
      identity_file: el.rollback.identity_file.value.trim(),
      known_hosts_file: el.rollback.known_hosts_file.value.trim(),
      remote_root: el.rollback.remote_root.value.trim(),
    });
    setBusy(false);
    if (!result.ok) {
      reportError(result, "Откат не выполнен");
      return;
    }
    const data = result.data || {};
    setStatus(`Откат выполнен: current → ${data.target || ""}.`, "ok");
  }

  // --- Публичный API (вызывается из web/app.js) -------------------------------------------

  function init(config) {
    if (typeof config.apiFetch !== "function") return;
    apiFetch = config.apiFetch;
    currentProject = typeof config.project === "string" ? config.project : "";
    if (!buildUI()) return;
    if (currentProject === "") {
      setStatus("Проект не подключён — панель деплоя недоступна.", "");
      return;
    }
    setStatus("Готово к сборке и деплою.", "");
  }

  window.SFDeployPanel = { init };
})();
