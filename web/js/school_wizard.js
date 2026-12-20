// school_wizard.js — SiteForge Go (Шаг 22b): мастер профиля онлайн-школы
// (steps/22_school_wizard_audit_ui.md). Форма профиля (название, слоган,
// курсы, возраст, тарифы, педагоги, контакты, юрлица) с загрузкой .md-профиля
// и кнопкой «Обезличить и заполнить сайт» (фоновая задача jobs.Runner с
// отменой через POST /api/jobs/{id}/cancel). Завершение задачи отслеживается
// по SSE-потоку app.js (onJobEvent): после job.succeeded — перечитывание
// сводки аудита и reloadPreview.
//
// Источник project ID задаёт app.js при init() (previewConfig.project с
// фоллбэком на ?project=). КРИТИЧНО: если проект пуст, панель показывает
// нейтральный статус «Проект не подключён» и НЕ делает никаких HTTP-запросов
// к /api/projects/... (стенды Шагов 19/20/21).
//
// Безопасность рендера: все строки выводятся только через textContent и
// DOM API (innerHTML запрещён). Все запросы — через apiFetch (X-SF-Token);
// для FormData (загрузка .md) Content-Type НЕ выставляется.

(() => {
  let apiFetch = null; // из app.js: единственный способ доступа к API
  let currentProject = ""; // "" — проект не подключён
  let reloadPreview = () => {}; // app.js: перезагрузка iframe с ?sf_rev=<rev>
  let activeJobId = ""; // id запущенной задачи обезличивания ("")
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

  // --- HTTP-обёртка (зеркало inspector.js: JSON-заголовок, FormData — нет) ---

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

  // --- Поля формы профиля -------------------------------------------------------

  // listToText/listFromText — списки профиля <-> textarea (по строке на элемент).
  function listToText(list) {
    return Array.isArray(list) ? list.join("\n") : "";
  }

  function listFromText(text) {
    return text
      .split("\n")
      .map((line) => line.trim())
      .filter((line) => line !== "");
  }

  function fillForm(profile) {
    const p = profile && typeof profile === "object" ? profile : {};
    el.name.value = typeof p.name === "string" ? p.name : "";
    el.slogan.value = typeof p.slogan === "string" ? p.slogan : "";
    el.age.value = typeof p.age === "string" ? p.age : "";
    el.legal.value = typeof p.legal === "string" ? p.legal : "";
    el.courses.value = listToText(p.courses);
    el.pricing.value = listToText(p.pricing);
    el.teachers.value = listToText(p.teachers);
    el.contacts.value = listToText(p.contacts);
  }

  function readForm() {
    return {
      name: el.name.value.trim(),
      slogan: el.slogan.value.trim(),
      courses: listFromText(el.courses.value),
      age: el.age.value.trim(),
      pricing: listFromText(el.pricing.value),
      teachers: listFromText(el.teachers.value),
      contacts: listFromText(el.contacts.value),
      legal: el.legal.value.trim(),
    };
  }

  function setBusy(next) {
    busy = next;
    for (const control of el.controls) control.disabled = next;
    el.cancelBtn.disabled = next || activeJobId === "";
  }

  // --- Построение панели DOM ---------------------------------------------------

  function buildUI() {
    const root = document.getElementById("wizard-root");
    if (!root) return false;
    el.controls = [];

    const box = make("div", "insp-block");
    box.append(make("div", "insp-title", "Профиль школы"));

    function field(labelText, tag, id) {
      const wrap = make("div", "insp-field");
      const label = make("label", "", labelText);
      const input = document.createElement(tag);
      input.id = id;
      if (tag === "textarea") input.rows = 3;
      label.append(input);
      wrap.append(label);
      el.controls.push(input);
      return [wrap, input];
    }

    const [nameWrap, nameInput] = field("Название школы", "input", "wiz-name");
    const [sloganWrap, sloganInput] = field("Слоган", "input", "wiz-slogan");
    const [coursesWrap, coursesInput] = field(
      "Курсы (по строке на курс)",
      "textarea",
      "wiz-courses",
    );
    const [ageWrap, ageInput] = field("Возраст", "input", "wiz-age");
    const [pricingWrap, pricingInput] = field(
      "Тарифы (по строке на тариф)",
      "textarea",
      "wiz-pricing",
    );
    const [teachersWrap, teachersInput] = field(
      "Педагоги (по строке на педагога)",
      "textarea",
      "wiz-teachers",
    );
    const [contactsWrap, contactsInput] = field(
      "Контакты (по строке на контакт)",
      "textarea",
      "wiz-contacts",
    );
    const [legalWrap, legalInput] = field("Юрлица", "input", "wiz-legal");
    box.append(
      nameWrap,
      sloganWrap,
      coursesWrap,
      ageWrap,
      pricingWrap,
      teachersWrap,
      contactsWrap,
      legalWrap,
    );
    el.name = nameInput;
    el.slogan = sloganInput;
    el.courses = coursesInput;
    el.age = ageInput;
    el.pricing = pricingInput;
    el.teachers = teachersInput;
    el.contacts = contactsInput;
    el.legal = legalInput;

    // Кнопки: сохранение, загрузка .md, обезличивание, отмена задачи.
    const controlsRow = make("div", "insp-controls");
    const saveBtn = make("button", "insp-btn", "Сохранить профиль");
    saveBtn.type = "button";
    saveBtn.id = "wiz-save-btn";
    saveBtn.addEventListener("click", () => void saveProfile());
    const mdInput = document.createElement("input");
    mdInput.type = "file";
    mdInput.id = "wiz-md-input";
    mdInput.accept = ".md,text/markdown";
    mdInput.setAttribute("aria-label", "Загрузить .md-профиль");
    mdInput.addEventListener("change", () => void uploadMd());
    el.controls.push(mdInput);
    const anonBtn = make("button", "insp-btn", "Обезличить и заполнить сайт");
    anonBtn.type = "button";
    anonBtn.id = "wiz-anon-btn";
    anonBtn.addEventListener("click", () => void startAnonymize());
    const cancelBtn = make("button", "insp-btn insp-btn-danger", "Отменить задачу");
    cancelBtn.type = "button";
    cancelBtn.id = "wiz-cancel-btn";
    cancelBtn.disabled = true;
    cancelBtn.addEventListener("click", () => void cancelJob());
    controlsRow.append(saveBtn, anonBtn, cancelBtn);
    box.append(controlsRow, mdInput);
    el.saveBtn = saveBtn;
    el.anonBtn = anonBtn;
    el.cancelBtn = cancelBtn;
    el.mdInput = mdInput;

    const status = make("div", "insp-status");
    status.id = "wiz-status";
    el.status = status;
    root.append(box, status);
    return true;
  }

  // --- Загрузка/сохранение профиля ---------------------------------------------

  async function loadProfile() {
    if (currentProject === "" || busy) return;
    setBusy(true);
    const result = await apiCall(projectUrl("/profile"));
    setBusy(false);
    if (!result.ok) {
      setStatus(errorText(result, "Не удалось загрузить профиль"), "err");
      return;
    }
    const profile = result.data?.profile;
    fillForm(profile);
    setStatus(profile ? "Профиль загружен." : "Профиль ещё не заполнен.", "");
  }

  async function saveProfile() {
    if (currentProject === "" || busy) return;
    setBusy(true);
    const result = await apiCall(projectUrl("/profile"), {
      method: "PUT",
      body: JSON.stringify(readForm()),
    });
    setBusy(false);
    if (!result.ok) {
      setStatus(errorText(result, "Не удалось сохранить профиль"), "err");
      return;
    }
    const rev = result.data && typeof result.data.rev === "number" ? result.data.rev : 0;
    setStatus(`Профиль сохранён (ревизия ${rev}).`, "ok");
  }

  // uploadMd — загрузка .md-профиля (multipart, поле file): сервер парсит и
  // сохраняет профиль, форма заполняется из ответа.
  async function uploadMd() {
    if (currentProject === "" || busy) return;
    const file = el.mdInput ? el.mdInput.files[0] : null;
    if (!file) return;
    const form = new FormData();
    form.append("file", file);
    setBusy(true);
    const result = await apiCall(projectUrl("/profile/md"), { method: "POST", body: form });
    setBusy(false);
    if (!result.ok) {
      setStatus(errorText(result, "Не удалось разобрать .md-профиль"), "err");
      return;
    }
    if (result.data?.profile) fillForm(result.data.profile);
    setStatus(".md-профиль загружен, поля формы заполнены.", "ok");
  }

  // --- Задача «Обезличить и заполнить сайт» --------------------------------------

  async function startAnonymize() {
    if (currentProject === "" || busy) return;
    setBusy(true);
    const result = await apiCall(projectUrl("/jobs/anonymize"), { method: "POST" });
    setBusy(false);
    if (result.status === 409) {
      setStatus(errorText(result, "Обезличивание уже выполняется"), "warn");
      return;
    }
    if (result.status === 503) {
      // LLM-слоты не настроены: обезличивание без LLM недоступно, UI не падает.
      setStatus(errorText(result, "Обезличивание недоступно (нет LLM)"), "err");
      return;
    }
    if (!result.ok) {
      setStatus(errorText(result, "Не удалось запустить обезличивание"), "err");
      return;
    }
    activeJobId = result.data && typeof result.data.job_id === "string" ? result.data.job_id : "";
    if (activeJobId === "") {
      setStatus("Задача запущена, но сервер не вернул job_id.", "warn");
      return;
    }
    el.cancelBtn.disabled = false;
    setStatus(`Задача обезличивания запущена: ${activeJobId}.`, "");
  }

  async function cancelJob() {
    if (activeJobId === "" || busy) return;
    setBusy(true);
    const result = await apiCall(`/api/jobs/${encodeURIComponent(activeJobId)}/cancel`, {
      method: "POST",
    });
    setBusy(false);
    if (!result.ok) {
      // 409 — задача уже завершена: статус снимается, отмена не нужна.
      if (result.status === 409) activeJobId = "";
      setStatus(
        errorText(result, "Не удалось отменить задачу"),
        result.status === 409 ? "warn" : "err",
      );
      return;
    }
    activeJobId = "";
    setStatus("Задача отменена.", "warn");
  }

  // onJobEvent — событие SSE-потока app.js: после job.succeeded нашей задачи —
  // перечитать сводку аудита (Gate) и перезагрузить превью.
  async function onJobEvent(ev) {
    if (!ev || typeof ev !== "object" || ev.job_id !== activeJobId || activeJobId === "") return;
    if (ev.type === "job.succeeded") {
      activeJobId = "";
      el.cancelBtn.disabled = true;
      setStatus("Обезличивание завершено: превью и сводка аудита обновлены.", "ok");
      if (window.SFAuditPanel && typeof window.SFAuditPanel.load === "function") {
        await window.SFAuditPanel.load();
      }
      const rev =
        window.SFAuditPanel && typeof window.SFAuditPanel.rev === "function"
          ? window.SFAuditPanel.rev()
          : 0;
      if (rev > 0) reloadPreview(rev);
      return;
    }
    if (ev.type === "job.failed" || ev.type === "job.canceled") {
      activeJobId = "";
      el.cancelBtn.disabled = true;
      const canceled = ev.type === "job.canceled";
      setStatus(
        canceled
          ? "Задача обезличивания отменена."
          : `Задача остановлена: ${ev.message || "ошибка"}`,
        "warn",
      );
    }
  }

  // --- Публичный API (вызывается из web/app.js) -----------------------------------

  function init(config) {
    if (typeof config.apiFetch !== "function") return;
    apiFetch = config.apiFetch;
    currentProject = typeof config.project === "string" ? config.project : "";
    if (typeof config.reloadPreview === "function") reloadPreview = config.reloadPreview;
    if (!buildUI()) return;
    if (currentProject === "") {
      setStatus("Проект не подключён — мастер школы недоступен.", "");
      return;
    }
    void loadProfile();
  }

  window.SFSchoolWizard = { init, onJobEvent };
})();
