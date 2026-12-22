// core.js — SiteForge Go (шаг F1): общее фронтенд-ядро панелей
// (audit_panel/inspector/school_wizard/seo_settings/split_view/deploy_panel).
// Единые примитивы вместо построчных копий в панелях:
//   errorText(result, fallback) — маппер результата apiCall в текст ошибки;
//   apiCall(apiFetch, path, init) — JSON-конверт {ok, status, data, networkError}
//     (Content-Type: application/json для не-FormData тел, безопасный parse);
//   createRevStore() — единый источник истины ревизии проекта (base_rev
//     мутаций): get/set/subscribe + adopt(data.rev) + resolveConflict(409);
//   conflictRev(result) — извлечение current_rev из тела 409-конфликта.
//
// Таймауты/AbortController и SSE-переподключение живут в app.js: apiFetch —
// единственная точка injections в панели, поэтому отмена по таймауту
// покрывает все панели без их участия. Текст errorText НЕ менялся —
// пользовательские строки и e2e-контракт сохранены (правки текстов — шаг F3).

(() => {
  // errorText — прежняя семантика шести копий: сетевая ошибка → префикс
  // «Сетевая ошибка: », затем серверное поле error, иначе fallback + HTTP-код.
  function errorText(result, fallback) {
    if (result.networkError) return `Сетевая ошибка: ${result.networkError}`;
    const msg = result.data && typeof result.data.error === "string" ? result.data.error : "";
    if (msg) return msg;
    return `${fallback} (HTTP ${result.status})`;
  }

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

  window.SFCore = { errorText, apiCall, createRevStore, conflictRev };
})();
