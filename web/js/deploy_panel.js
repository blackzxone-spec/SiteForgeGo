// deploy_panel.js — SiteForge Go (Шаг 28c): вкладка «Деплой».
// Три действия над проектом: продакшн-сборка с Deploy Gate
// (POST /api/projects/{p}/deploy/build), SSH-деплой релизов
// (POST /api/projects/{p}/deploy/ssh) и откат current
// (POST /api/projects/{p}/deploy/rollback).
//
// Обработка кодов: 400 — блокеры/валидация (текст сервера + список
// блокеров Gate в ответе сборки), 404 — «проект не найден», 502 —
// ошибки SSH/DNS, 503 — сервис временно недоступен (WR-08). Сетевая
// ошибка — отдельная ветка.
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
  let busyGate = null; // F4/IX-17: проектный лок из app.js (init config.busy)
  let gateHeld = false; // лок захвачен именно этой панелью
  let busy = false;
  // F4/AA-07: хранитель фокуса при отключениях контролов.
  const focusKeeper = SFCore.createFocusKeeper(() => document.body);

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

  // --- HTTP-обёртка (общее ядро web/js/core.js) --------------------------------

  function apiCall(path, body) {
    return SFCore.apiCall(apiFetch, path, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
  }

  // Сообщения по кодам ответа: 404/502/503 — отдельные ветки (WR-08),
  // 400 — текст сервера (уже санитизирован на границе API).
  function reportError(result, fallback) {
    if (result.status === 404) {
      setStatus("Проект не найден (404).", "err");
      return;
    }
    if (result.status === 502) {
      const detail = result.data && typeof result.data.error === "string" ? result.data.error : "";
      setStatus(
        `Не удалось связаться с сервером (SSH/DNS)${detail ? `: ${detail}` : ""}. Проверьте хост, путь к ключу и known_hosts.`,
        "err",
      );
      return;
    }
    if (result.status === 503) {
      setStatus("Деплой не выполнен: сервис временно недоступен (503). Повторите позже.", "err");
      return;
    }
    setStatus(SFCore.errorText(result, fallback), "err");
  }

  function setBusy(next) {
    if (next) focusKeeper.beforeDisable();
    busy = next;
    // F4/IX-17: захват/освобождение проектного лока (gateHeld — только свой).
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
    for (const btn of buttons) btn.disabled = busy || gateBusy;
  }

  // tryGate — F4/IX-17: честный отказ, если проектный лок занят другой
  // панелью (тихий отказ по условию busy исключён).
  function tryGate() {
    if (busyGate === null || !busyGate.isBusy() || busy) return true;
    setStatus("Операция над проектом уже выполняется — дождитесь её завершения.", "warn");
    return false;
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
    buildBox.append(make("h2", "insp-title", "Финальная сборка (продакшн, Deploy Gate)")); // F4/AA-02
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

    // Секция 2: список блокеров Gate сборки (F5/VIS-08: карточки вместо
    // ul с длинными строками — категория/мета/причина/пример отдельными строками).
    const blockersWrap = make("div", "insp-block");
    blockersWrap.append(make("h2", "insp-title", "Блокеры Gate")); // F4/AA-02
    const blockers = make("div", "gate-list");
    blockers.id = "deploy-blockers";
    blockersWrap.append(blockers);
    el.blockers = blockers;
    el.blockersWrap = blockersWrap;
    blockersWrap.hidden = true;

    // Секция 3: SSH-деплой. Пути к ключам — только в полях формы,
    // в статус-строки не выводятся и в localStorage не сохраняются.
    const sshBox = make("div", "insp-block");
    sshBox.append(make("h2", "insp-title", "SSH-деплой")); // F4/AA-02
    const sshFields = {};
    for (const [key, id, label] of [
      ["domain", "deploy-ssh-domain", "Домен"],
      ["host", "deploy-ssh-host", "Хост (user@host)"],
      ["identity_file", "deploy-ssh-identity", "Путь к ключу (на сервере SiteForge)"],
      ["known_hosts_file", "deploy-ssh-known-hosts", "Путь к known_hosts (на сервере)"],
      ["remote_root", "deploy-ssh-root", "Удалённый каталог (абсолютный путь)"],
      ["formd_upstream", "deploy-ssh-formd", "Сервис форм formd — адрес (опционально)"],
      ["certbot_email", "deploy-ssh-certbot", "Email для Certbot (опционально)"],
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
    rollbackBox.append(make("h2", "insp-title", "Откат (rollback)")); // F4/AA-02
    const rollbackFields = {};
    for (const [key, id, label] of [
      ["domain", "deploy-rb-domain", "Домен"],
      ["host", "deploy-rb-host", "Хост (user@host)"],
      ["identity_file", "deploy-rb-identity", "Путь к ключу (на сервере SiteForge)"],
      ["known_hosts_file", "deploy-rb-known-hosts", "Путь к known_hosts (на сервере)"],
      ["remote_root", "deploy-rb-root", "Удалённый каталог (абсолютный путь)"],
    ]) {
      const field = labeledInput(id, label);
      rollbackFields[key] = field.input;
      rollbackBox.append(field.label);
    }
    const rollbackBtn = make("button", "insp-btn insp-btn-danger", "Откатить релиз");
    rollbackBtn.type = "button";
    rollbackBtn.id = "deploy-rollback-btn";
    rollbackBtn.addEventListener("click", () => void onRollback());
    buttons.push(rollbackBtn);
    rollbackBox.append(rollbackBtn);
    el.rollback = rollbackFields;
    el.rollbackBtn = rollbackBtn;

    const status = make("div", "insp-status");
    status.id = "deploy-status";
    status.setAttribute("role", "status"); // F4/AA-03: live-область статуса
    el.status = status;
    root.append(buildBox, blockersWrap, sshBox, rollbackBox, status);
    return true;
  }

  // --- Блокеры Gate ------------------------------------------------------------------

  // blockerCategory — русские имена категорий блокеров (WR-06, глоссарий).
  function blockerCategory(category) {
    const names = {
      facts: "Факты",
      assets: "Ассеты",
      links: "Ссылки",
      forms: "Формы",
      brand: "Бренд-скан",
    };
    return names[category] || category || "?";
  }

  // jumpToBlock — переход «блокере → блок» (UX-06): вкладка «Инспектор»
  // и выбор блока (контракт SFInspector.onBlockSelected, как у SF_SELECT).
  function jumpToBlock(blockId) {
    const tab = document.querySelector('.tab[data-tab="inspector"]');
    if (tab) tab.click();
    if (window.SFInspector && typeof window.SFInspector.onBlockSelected === "function") {
      window.SFInspector.onBlockSelected(blockId);
    }
  }

  // renderBlockers — блокеры Gate ответа 400 сборки (UX-06/WR-06): счётчики
  // категорий, «×N» агрегированных групп с выборкой блоков (клик — переход
  // к блоку), пометка «Список сокращён» и кнопка «Полный список»
  // (повторный запрос ?blockers=full). meta: {counts, truncated, full}.
  function renderBlockers(items, meta) {
    el.blockers.textContent = "";
    const list = Array.isArray(items) ? items : [];
    const info = meta && typeof meta === "object" ? meta : {};
    if (list.length === 0 && !info.counts) {
      el.blockersWrap.hidden = true;
      return;
    }
    if (info.counts && typeof info.counts === "object") {
      const entries = Object.entries(info.counts).filter(([, n]) => Number(n) > 0);
      const total = entries.reduce((sum, [, n]) => sum + Number(n), 0);
      const parts = entries.map(
        ([category, n]) => `${blockerCategory(category).toLowerCase()} ${n}`,
      );
      el.blockers.append(
        make(
          "div",
          "gate-card gate-card-summary",
          `Блокеры: всего ${total}${parts.length > 0 ? ` (${parts.join(", ")})` : ""}.`,
        ),
      );
    }
    for (const b of list) {
      if (!b || typeof b !== "object") continue;
      // F5/VIS-08: каждый блокер — отдельная карточка: категория, мета-строка
      // (файл/блок/×N), причина и пример — разными строками; ID блоков в
      // агрегированной группе остаются кликабельными (переход к блоку, UX-06).
      const card = make("div", "gate-card");
      card.append(make("div", "insp-title", blockerCategory(b.category)));
      const count = Number(b.count) > 1 ? ` · ×${b.count}` : "";
      card.append(
        make(
          "div",
          "gate-card-meta",
          `${b.file || ""}${b.block_id ? ` · ${b.block_id}` : ""}${count}`,
        ),
      );
      card.append(make("div", "", b.reason || ""));
      if (Array.isArray(b.sample_block_ids)) {
        const ids = make("div", "insp-controls");
        for (const id of b.sample_block_ids) {
          const link = make("button", "insp-btn", id);
          link.type = "button";
          link.addEventListener("click", () => jumpToBlock(id));
          ids.append(link);
        }
        card.append(ids);
      }
      const fragment = b.sample_fragment || b.fragment;
      if (fragment) card.append(make("div", "gate-card-meta", `пример: «${fragment}»`));
      el.blockers.append(card);
    }
    if (info.truncated === true) {
      const card = make("div", "gate-card gate-card-warn");
      card.append(make("span", "", "Список сокращён — показаны не все блокеры."));
      const fullBtn = make("button", "insp-btn", "Полный список");
      fullBtn.type = "button";
      fullBtn.addEventListener("click", () => void onBuild(true));
      card.append(fullBtn);
      el.blockers.append(card);
    }
    el.blockersWrap.hidden = false;
  }

  // --- Действия ------------------------------------------------------------------------

  async function onBuild(full) {
    if (currentProject === "" || busy || !tryGate()) return;
    setBusy(true);
    const result = await apiCall(
      projectUrl("/deploy/build") + (full === true ? "?blockers=full" : ""),
      {
        domain: inputVal("deploy-build-domain"),
        allow_draft: document.getElementById("deploy-build-draft").checked,
      },
    );
    setBusy(false);
    if (result.status === 404) {
      reportError(result, "Сборка не выполнена");
      return;
    }
    if (!result.ok) {
      // 400 сборки при блокировке Gate: текст сервера + структурированный
      // список блокеров и счётчики (контракт 32b/UX-06; renderBlockers
      // скроет список при пустом ответе).
      const data = result.data && typeof result.data === "object" ? result.data : {};
      renderBlockers(data.blockers, { counts: data.counts, truncated: data.truncated });
      reportError(result, "Сборка не выполнена");
      return;
    }
    const data = result.data || {};
    renderBlockers(data.blockers);
    const draft = data.draft === true ? " (черновик — не для публикации)" : "";
    // Путь к архиву из контракта deploy/build (A7/P2-9): показываем его в статусе.
    const zip = data.zip_path ? `, архив: ${data.zip_path}` : "";
    setStatus(
      `Сборка готова: ${data.out_dir || ""}${draft}${zip}`,
      data.draft === true ? "warn" : "ok",
    );
  }

  async function onSSHDeploy() {
    if (currentProject === "" || busy || !tryGate()) return;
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

  // Двухшаговое подтверждение деструктивного отката (F4/IX-01, UX-10):
  // первый клик взводит кнопку («Точно откатить?» на 4 секунды), второй
  // выполняет откат; повторный выбор без подтверждения исключён.
  let rollbackArmed = false;
  let rollbackTimer = 0;

  function disarmRollback() {
    if (!rollbackArmed) return;
    rollbackArmed = false;
    clearTimeout(rollbackTimer);
    el.rollbackBtn.textContent = "Откатить релиз";
  }

  async function onRollback() {
    if (currentProject === "" || busy) return;
    if (!rollbackArmed) {
      rollbackArmed = true;
      el.rollbackBtn.textContent = "Точно откатить?";
      rollbackTimer = setTimeout(disarmRollback, 4000);
      setStatus("Подтвердите откат: нажмите «Точно откатить?» ещё раз (4 секунды).", "warn");
      return;
    }
    if (!tryGate()) {
      disarmRollback();
      return;
    }
    disarmRollback();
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
    // WR-10: «откат» релиза не коллизирует с отменой ревизии инспектора.
    setStatus(`Релиз откачен к ${data.target || ""}.`, "ok");
  }

  // --- Публичный API (вызывается из web/app.js) -------------------------------------------

  function init(config) {
    if (typeof config.apiFetch !== "function") return;
    apiFetch = config.apiFetch;
    currentProject = typeof config.project === "string" ? config.project : "";
    // F4/IX-17: проектный лок — подписка гасит контролы на время чужой мутации.
    busyGate = config.busy && typeof config.busy.begin === "function" ? config.busy : null;
    if (busyGate) busyGate.subscribe(() => syncGateControls());
    if (!buildUI()) return;
    if (currentProject === "") {
      // WR-05: единая формулировка — причина и действие, не только «недоступно».
      setStatus(
        "Проект не подключён — редактирование недоступно. Откройте страницу с ?project=<имя> или выберите проект в тулбаре.",
        "",
      );
      return;
    }
    setStatus("Готово к сборке и деплою.", "");
  }

  window.SFDeployPanel = { init };
})();
