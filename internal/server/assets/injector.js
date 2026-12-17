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
 *       SF_SELECT         — клик по блоку (перехват перехода) {blockId};
 *   - blockId — строго sf-blk-NNN (regexp ^sf-blk-[0-9]{3,}$), извлекается
 *     только из class-листов, прошедших проверку;
 *   - получатель (bridge.js редактора, Шаг 20b) обязан сверить
 *     event.source === previewIframe.contentWindow, event.data.nonce ===
 *     sessionNonce и тип из белого списка; эталонная валидация на Go —
 *     internal/server/preview_inject.go (PreviewMessage/ValidatePreviewMessage).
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

  send('SF_VIEWPORT_READY');
})();
