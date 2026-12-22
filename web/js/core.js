// core.js — SiteForge Go (шаг F1): общее фронтенд-ядро панелей
// (audit_panel/inspector/school_wizard/seo_settings/split_view/deploy_panel).
// Единые примитивы вместо построчных копий в панелях:
//   errorText(result, fallback) — маппер результата apiCall в текст ошибки;
//     F3/WR-01/WR-09: сетевая ошибка, 401/403 (сессия истекла — обновите
//     страницу) и фолбэк с HTTP-кодом разделены;
//   conflictText(result, note) — единый шаблон 409 (WR-02): судьба действия
//     пользователя названа явно («не выполнено — повторите»);
//   apiCall(apiFetch, path, init) — JSON-конверт {ok, status, data, networkError}
//     (Content-Type: application/json для не-FormData тел, безопасный parse);
//   createRevStore() — единый источник истины ревизии проекта (base_rev
//     мутаций): get/set/subscribe + adopt(data.rev) + resolveConflict(409);
//   conflictRev(result) — извлечение current_rev из тела 409-конфликта.
//
// Таймауты/AbortController и SSE-переподключение живут в app.js: apiFetch —
// единственная точка injections в панели, поэтому отмена по таймауту
// покрывает все панели без их участия. F3: текст errorText переведён на
// понятные русские формулировки (правки WR-01..WR-18 сверены с e2e-контрактом).

(() => {
  // errorText — единый маппер ошибок (F3/WR-01/WR-09): сетевая ошибка —
  // отдельно; серверное поле error (уже санитизировано на границе API) —
  // следующим; 401/403 (plain-text тело, data=null) — сессия истекла;
  // остальное — fallback + HTTP-код.
  function errorText(result, fallback) {
    if (result.networkError) return `Сетевая ошибка: ${result.networkError}`;
    const msg = result.data && typeof result.data.error === "string" ? result.data.error : "";
    if (msg) return msg;
    if (result.status === 401 || result.status === 403) {
      return `Сессия истекла или токен не принят — обновите страницу (HTTP ${result.status}).`;
    }
    return `${fallback} (HTTP ${result.status})`;
  }

  // conflictText — единый шаблон 409 (WR-02): действие пользователя НЕ
  // применено, это названо явно; note — судьба несохранённых данных
  // («введённый текст не сохранён», «несохранённые правки сброшены…»).

  // apiCall — запрос через apiFetch (X-SF-Token проставляет app.js).
  // JSON-тело получает явный Content-Type; для FormData заголовки НЕ
  // трогаются — браузер сам выставит multipart/form-data с boundary.
  // Ответ всегда конверт {ok, status, data, networkError}; не-JSON тело —
  // data=null (статус всё равно информативен). AbortError (таймаут app.js)
  // маппится в человеческий текст, не служебный сообщение движка.
  async function apiCall(apiFetch, path, init = {}) {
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
      const message =
        err instanceof Error && err.name === "AbortError"
          ? "превышен таймаут запроса"
          : err instanceof Error
            ? err.message
            : String(err);
      return { ok: false, status: 0, data: null, networkError: message };
    }
    let data = null;
    try {
      data = await resp.json();
    } catch {
      data = null;
    }
    return { ok: resp.ok, status: resp.status, data, networkError: "" };
  }

  // createRevStore — единый счётчик ревизии проекта. Панели больше не
  // держат независимых currentRev/projectRev: обновление только из ответов
  // сервера (adopt после мутации, resolveConflict после 409).
  function createRevStore() {
    let rev = 0;
    const listeners = new Set();
    function set(next) {
      if (typeof next !== "number" || !Number.isFinite(next) || next === rev) return rev;
      rev = next;
      for (const fn of listeners) fn(rev);
      return rev;
    }
    return {
      get() {
        return rev;
      },
      set(next) {
        return set(next);
      },
      subscribe(fn) {
        listeners.add(fn);
        return () => listeners.delete(fn);
      },
      // adopt — ревизия из успешного ответа (data.rev); отсутствие числа
      // оставляет прежее значение (клиентская эвристика «+1» исключена).
      adopt(data) {
        const next = data && typeof data.rev === "number" ? data.rev : rev;
        return set(next);
      },
      // resolveConflict — ревизия из тела 409 (data.current_rev).
      resolveConflict(data) {
        const cur = data && typeof data.current_rev === "number" ? data.current_rev : 0;
        if (cur > 0) set(cur);
        return cur;
      },
    };
  }

  // conflictRev — current_rev из тела 409-конфликта (0, если поле отсутствует).
  function conflictRev(result) {
    return result?.data && typeof result.data.current_rev === "number"
      ? result.data.current_rev
      : 0;
  }

  function conflictText(result, note) {
    const cur = conflictRev(result);
    const base = cur > 0 ? `Данные обновлены до ревизии ${cur}.` : "Данные обновлены.";
    return `${base} Ваше действие не выполнено${note ? `, ${note}` : ""} — повторите его.`;
  }

  window.SFCore = { errorText, conflictText, apiCall, createRevStore, conflictRev };
})();
