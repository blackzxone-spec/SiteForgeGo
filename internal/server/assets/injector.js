/* sf-injector.js — SiteForge Go (Шаг 20): доверенный инспектор внутри
 * preview-iframe (127.0.0.1:8788). Отдаётся исключительно PreviewServer'ом
 * по зарезервированному пути /__sf-injector.js из Go/embed (не из working/,
 * чтобы файл донора не мог его подменить) и подключается сервером к каждой
 * HTML-странице превью тегом с data-sf-nonce и data-sf-parent-origin.
 *
 * Контракт postMessage (SPEC_v3.md §2.2, steps/20_preview_injector_postmessage.md):
 *   - отправка ТОЛЬКО родительскому окну: targetOrigin = data-sf-parent-origin
 *     (origin редактора :8787), никогда "*";
 *   - payload — plain-объект {type, nonce, blockId?}, никакого HTML:
 *       SF_VIEWPORT_READY — инспектор готов (blockId отсутствует);
 *       SF_HOVER          — наведение на блок        {blockId};
 *       SF_SELECT         — клик по блоку; F4/AA-01: также фокус и
 *                           Enter/Space с клавиатуры (перехват перехода) {blockId};
 *   - blockId — строго sf-blk-NNN (regexp ^sf-blk-[0-9]{3,}$), извлекается
 *     только из class-листов, прошедших проверку;
 *   - получатель (bridge.js редактора, Шаг 20b) обязан сверить
 *     event.source === previewIframe.contentWindow, event.data.nonce ===
 *     sessionNonce и тип из белого списка; эталонная валидация на Go —
 *     internal/server/preview_inject.go (PreviewMessage/ValidatePreviewMessage).
 *   - Шага 23a (SF_TEST_STATE, редактор → iframe): приём команд тестирования
 *     состояний sf-runtime.js ТОЛЬКО при event.origin === editor-origin
 *     (data-sf-parent-origin), event.source === parent, event.data.nonce ===
 *     sessionNonce и точном наборе ключей {type, nonce, state}; state — строго
 *     "burger" | "tabs" | "modal" | "reset". Ответ — window.parent.postMessage
 *     {type:"SF_STATE_RESULT", nonce, state, found, active} с тем же
 *     targetOrigin = editor-origin (НИКАКОГО "*").
 *
 * Подсветка: рамка outline на найденном блоке (визуальная метка типа элемента
 * и панель инспектора — задача Шага 20b, web/).
 */
(function () {
  'use strict';

  var tag = document.currentScript;
  if (!tag) return;
  var nonce = tag.getAttribute('data-sf-nonce') || '';
  var parentOrigin = tag.getAttribute('data-sf-parent-origin') || '';
  // Без nonce и явного origin редактора инспектор бездействует: подключённый
  // куда попало скрипт не может ни принимать, ни рассылать доверенные события.
  if (!nonce || !parentOrigin) return;

  var BLOCK_RE = /^sf-blk-[0-9]{3,}$/;
  var highlighted = null;

  function blockIdOf(el) {
    for (var i = 0; i < el.classList.length; i++) {
      if (BLOCK_RE.test(el.classList[i])) return el.classList[i];
    }
    return null;
  }

  // closest-по-блоку: подъём от цели события до первого элемента с sf-blk-NNN.
  function blockOf(node) {
    while (node && node.nodeType === 1) {
      if (blockIdOf(node)) return node;
      node = node.parentElement;
    }
    return null;
  }

  function send(type, blockId) {
    var msg = { type: type, nonce: nonce };
    if (blockId) msg.blockId = blockId;
    try {
      parent.postMessage(msg, parentOrigin);
    } catch (e) {
      // Родительское окно недоступно (прямое открытие страницы вне iframe) —
      // сообщение просто не доставляется, инспектор продолжает работу.
    }
  }

  function clearHighlight() {
    if (highlighted) {
      highlighted.style.outline = '';
      highlighted = null;
    }
  }

  document.addEventListener('mouseover', function (e) {
    var el = blockOf(e.target);
    clearHighlight();
    if (!el) return;
    highlighted = el;
    el.style.outline = '2px solid #2b7bee';
    send('SF_HOVER', blockIdOf(el));
  }, true);

  document.addEventListener('mouseout', function () {
    clearHighlight();
  }, true);

  document.addEventListener('click', function (e) {
    var el = blockOf(e.target);
    if (!el) return;
    // Перехват перехода по ссылке внутри iframe: выбор блока не уходит по href.
    e.preventDefault();
    e.stopPropagation();
    send('SF_SELECT', blockIdOf(el));
  }, true);

  /* --- F4/AA-01 (WCAG 2.1.1): клавиатурный выбор блока -----------------------
   * Фокус на элементе блока (или его потомке) и Enter/Space шлют SF_SELECT —
   * тот же контракт, что и у клика: тот же nonce и точный targetOrigin
   * (parentOrigin), белый список типов bridge.js не меняется. Идентификатор
   * блока извлекается из class-листа (основной контракт sf-blk-NNN) и из
   * атрибута id ([id^=sf-blk-], строгий BLOCK_RE — как в мосте). */
  function blockHitOf(node) {
    while (node && node.nodeType === 1) {
      var id = blockIdOf(node);
      if (!id && node.id && BLOCK_RE.test(node.id)) id = node.id;
      if (id) return { el: node, id: id };
      node = node.parentElement;
    }
    return null;
  }

  // Фокус с клавиатуры — эквивалент наведения+клика: блок выбирается и
  // подсвечивается рамкой (та же метка, что и у мышиного hover).
  document.addEventListener('focusin', function (e) {
    var hit = blockHitOf(e.target);
    if (!hit) return;
    clearHighlight();
    highlighted = hit.el;
    hit.el.style.outline = '2px solid #2b7bee';
    send('SF_SELECT', hit.id);
  }, true);

  // Enter/Space на сфокусированном элементе блока — выбор с перехватом
  // действия по умолчанию (переход по href / активация кнопки донора).
  document.addEventListener('keydown', function (e) {
    if (e.key !== 'Enter' && e.key !== ' ' && e.key !== 'Spacebar') return;
    var hit = blockHitOf(e.target);
    if (!hit) return;
    e.preventDefault();
    e.stopPropagation();
    send('SF_SELECT', hit.id);
  }, true);

  /* --- SF_TEST_STATE (Шаг 23a): команды редактора на состояния sf-runtime.js ---
   * Селекторы зеркалируют web/assets/sf-runtime.js: [data-sf-burger] →
   * [data-sf-menu]/aria-controls; [data-sf-tab] + [data-sf-tabpanel];
   * [data-sf-modal-open] + [data-sf-modal]. Состояние проверяется по классам
   * sf-open/sf-active, которые выставляет сам runtime после клика. */
  function findPanel(attr, id) {
    var list = document.querySelectorAll('[' + attr + ']');
    for (var i = 0; i < list.length; i++) {
      if (list[i].getAttribute(attr) === id) return list[i];
    }
    return null;
  }

  function burgerState() {
    var btn = document.querySelector('[data-sf-burger]');
    if (!btn) return { found: false, active: false };
    btn.click();
    var ref = btn.getAttribute('data-sf-menu-target') || btn.getAttribute('aria-controls');
    var menu = (ref && ref.charAt(0) === '#' ? document.getElementById(ref.slice(1)) : null) ||
      document.querySelector('[data-sf-menu]');
    return { found: true, active: !!(menu && menu.classList.contains('sf-open')) };
  }

  function tabsState() {
    var tab = document.querySelector('[data-sf-tab]');
    if (!tab) return { found: false, active: false };
    tab.click();
    var panel = findPanel('data-sf-tabpanel', tab.getAttribute('data-sf-tab'));
    return { found: true, active: !!(panel && panel.classList.contains('sf-active')) };
  }

  function modalState() {
    var opener = document.querySelector('[data-sf-modal-open]');
    if (!opener) return { found: false, active: false };
    opener.click();
    var id = opener.getAttribute('data-sf-modal-open');
    var modals = document.querySelectorAll('[data-sf-modal]');
    for (var i = 0; i < modals.length; i++) {
      if (modals[i].id === id) {
        return { found: true, active: modals[i].classList.contains('sf-open') };
      }
    }
    return { found: true, active: false };
  }

  function resetState() {
    // Escape закрывает модалки через sf-runtime; остальное состояние
    // (бургер/панели/аккордеоны) сбрасывается напрямую по классам runtime.
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    var open = document.querySelectorAll('.sf-open');
    for (var i = 0; i < open.length; i++) open[i].classList.remove('sf-open');
    var toggles = document.querySelectorAll('[aria-expanded]');
    for (var j = 0; j < toggles.length; j++) toggles[j].setAttribute('aria-expanded', 'false');
    // Табы: sf-active снимается с панелей, aria-selected — с кнопок (иначе
    // после reset следующий прогон стартует с загрязнённого состояния).
    var panels = document.querySelectorAll('[data-sf-tabpanel].sf-active');
    for (var k = 0; k < panels.length; k++) panels[k].classList.remove('sf-active');
    var tabs = document.querySelectorAll('[data-sf-tab]');
    for (var m = 0; m < tabs.length; m++) tabs[m].setAttribute('aria-selected', 'false');
    return { found: true, active: false };
  }

  window.addEventListener('message', function (e) {
    // Приём команды ТОЛЬКО от окна редактора: точное совпадение origin и
    // source === parent (посторонний фрейм/вкладка команду не получит).
    if (e.origin !== parentOrigin || e.source !== parent) return;
    var d = e.data;
    if (!d || typeof d !== 'object') return;
    // Точный набор ключей {type, nonce, state}: лишние/пропущенные — отброс.
    var keys = Object.keys(d);
    if (keys.length !== 3) return;
    if (d.type !== 'SF_TEST_STATE') return;
    if (d.nonce !== nonce) return;
    // Явное сравнение, а не поиск в объекте: ключи прототипа ("toString",
    // "constructor") не должны проходить белый список состояний.
    if (d.state !== 'burger' && d.state !== 'tabs' && d.state !== 'modal' && d.state !== 'reset') return;
    var res;
    if (d.state === 'burger') res = burgerState();
    else if (d.state === 'tabs') res = tabsState();
    else if (d.state === 'modal') res = modalState();
    else res = resetState();
    try {
      parent.postMessage(
        { type: 'SF_STATE_RESULT', nonce: nonce, state: d.state, found: res.found, active: res.active },
        parentOrigin);
    } catch (err) {
      // Родительское окно недоступно — ответ просто не доставляется.
    }
  });

  send('SF_VIEWPORT_READY');
})();
