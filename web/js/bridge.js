// sf-bridge.js — SiteForge Go (Шаг 20b): безопасный мост postMessage между
// preview-iframe (127.0.0.1:<preview_port>, доверенный injector.js из
// internal/server/assets/) и окном редактора (:8787).
//
// Контракт (internal/server/preview_inject.go, Шаг 20a): iframe отправляет
// parent.postMessage({type, nonce, blockId?}, previewOrigin), где type ∈
// {SF_VIEWPORT_READY, SF_HOVER, SF_SELECT}, blockId — строго sf-blk-NNN.
// Сообщение принимается ТОЛЬКО при выполнении всех четырёх условий:
//   1) event.origin === previewOrigin (точный origin preview-сервера);
//   2) event.source === previewIframe.contentWindow (сообщение из этого iframe);
//   3) event.data.nonce === previewNonce (строгое совпадение с nonce сессии;
//      nonce — 256-битный crypto/rand, сравнение по значению безопасно);
//   4) строгий белый список типов и точный набор ключей (лишние поля —
//      отказ, зеркало Go-валидации DisallowUnknownFields): SF_SELECT/SF_HOVER
//      несут ровно {type, nonce, blockId} с blockId =~ ^sf-blk-[0-9]{3,}$,
//      SF_VIEWPORT_READY — ровно {type, nonce} и без blockId.
// Любое несовпадение — молчаливый отказ. Входящие строки в DOM выводятся
// только через textContent (innerHTML запрещён).
//
// Шаг 23b: parseStateResult — строгий разбор ответа инжектора SF_STATE_RESULT
// ({type, nonce, state, found, active}) для вкладки Split-View; проверки
// origin/source/nonce выполняет web/js/split_view.js (свой слушатель с
// привязкой к working-iframe).

(() => {
  const BLOCK_RE = /^sf-blk-[0-9]{3,}$/;
  const TYPES = new Set(["SF_SELECT", "SF_HOVER", "SF_VIEWPORT_READY"]);

  // parsePreviewMessage — строгий разбор payload: возвращает объект сообщения
  // либо null (невалидный тип/ключевой набор/формат — отказ без исключений).
  function parsePreviewMessage(data) {
    if (data === null || typeof data !== "object" || Array.isArray(data)) {
      return null;
    }
    if (!TYPES.has(data.type) || typeof data.nonce !== "string" || data.nonce === "") {
      return null;
    }
    const keys = Object.keys(data);
    if (data.type === "SF_VIEWPORT_READY") {
      // Ровно два ключа type и nonce; blockId у VIEWPORT_READY запрещён.
      if (keys.length !== 2 || !("type" in data) || !("nonce" in data)) return null;
      return { type: data.type, nonce: data.nonce };
    }
    // Ровно три ключа; blockId — строка строгого формата sf-blk-NNN.
    if (keys.length !== 3 || !("blockId" in data)) return null;
    if (typeof data.blockId !== "string" || !BLOCK_RE.test(data.blockId)) return null;
    return { type: data.type, nonce: data.nonce, blockId: data.blockId };
  }

  const STATE_TYPES = new Set(["burger", "tabs", "modal", "reset"]);

  // parseStateResult — строгий разбор ответа инжектора SF_STATE_RESULT
  // (контракт Шага 23a): ровно ключи {type, nonce, state, found, active};
  // state — белый список burger|tabs|modal|reset; found/active — булевы.
  // Любое несовпадение — null (молчаливый отказ, без исключений).
  function parseStateResult(data) {
    if (data === null || typeof data !== "object" || Array.isArray(data)) {
      return null;
    }
    if (data.type !== "SF_STATE_RESULT") return null;
    if (typeof data.nonce !== "string" || data.nonce === "") return null;
    const keys = Object.keys(data);
    if (keys.length !== 5 || !("state" in data) || !("found" in data) || !("active" in data)) {
      return null;
    }
    if (typeof data.state !== "string" || !STATE_TYPES.has(data.state)) return null;
    if (typeof data.found !== "boolean" || typeof data.active !== "boolean") return null;
    return {
      type: data.type,
      nonce: data.nonce,
      state: data.state,
      found: data.found,
      active: data.active,
    };
  }

  // attachPreviewBridge подключает приём сообщений от единственного
  // preview-iframe. nonce и origin выдаёт сервер защищённым эндпоинтом
  // /api/preview-config (X-SF-Token + Host/Origin). Возвращает функцию
  // отключения слушателя.
  function attachPreviewBridge({ iframe, nonce, origin, onEvent }) {
    if (!iframe?.contentWindow || !nonce || !origin) return () => {};
    function handler(event) {
      if (event.origin !== origin) return; // условие 1
      if (event.source !== iframe.contentWindow) return; // условие 2
      const msg = parsePreviewMessage(event.data);
      if (msg === null) return; // условие 4: тип/ключи/формат
      if (msg.nonce !== nonce) return; // условие 3: nonce сессии
      if (typeof onEvent === "function") onEvent(msg);
    }
    window.addEventListener("message", handler);
    return () => window.removeEventListener("message", handler);
  }

  window.SFPreviewBridge = { attachPreviewBridge, parsePreviewMessage, parseStateResult, BLOCK_RE };
})();
