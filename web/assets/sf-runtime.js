/* sf-runtime.js — SiteForge Go: локальный интерактив статики (Шаг 09).
 * Чистый Vanilla JS, без зависимостей, строго до 5 КБ. Подключается
 * санитайзером тегом <script src="sf-runtime.js" defer>.
 *
 * Контракт (атрибутные селекторы, делегирование от document):
 *   Бургер-меню:   [data-sf-burger] — цель: aria-controls/data-sf-menu-target
 *                  (id) либо [data-sf-menu]; класс sf-open + aria-expanded.
 *   Табы:          [data-sf-tab="ID"] + [data-sf-tabpanel="ID"];
 *                  класс sf-active + aria-selected.
 *   Аккордеон FAQ: [data-sf-acc-toggle] — панель: aria-controls (id) либо
 *                  следующий sibling [data-sf-acc-panel]; класс sf-open +
 *                  aria-expanded.
 *   Модалки:       [data-sf-modal] с id; открытие — [data-sf-modal-open="ID"]
 *                  или a[href="#ID"]; закрытие — [data-sf-modal-close],
 *                  клик по самому оверлею, Escape; класс sf-open + aria-hidden.
 */
(function () {
  'use strict';

  function byId(id) {
    return id ? document.getElementById(id) : null;
  }

  function closest(el, sel) {
    while (el && el.nodeType === 1) {
      if (el.matches(sel)) return el;
      el = el.parentElement;
    }
    return null;
  }

  function idOf(ref) {
    return ref && ref.charAt(0) === '#' ? ref.slice(1) : ref;
  }

  function setOpen(el, open) {
    el.classList.toggle('sf-open', open);
  }

  /* Бургер-меню: переключение мобильной навигации. */
  function burgerTarget(btn) {
    var ref = idOf(btn.getAttribute('data-sf-menu-target') || btn.getAttribute('aria-controls'));
    return byId(ref) || document.querySelector('[data-sf-menu]');
  }

  function onBurger(btn) {
    var target = burgerTarget(btn);
    if (!target) return;
    var open = !target.classList.contains('sf-open');
    setOpen(target, open);
    btn.setAttribute('aria-expanded', open ? 'true' : 'false');
  }

  /* Табы: активна ровно одна панель. */
  function onTab(tab) {
    var id = tab.getAttribute('data-sf-tab');
    document.querySelectorAll('[data-sf-tabpanel]').forEach(function (p) {
      p.classList.toggle('sf-active', p.getAttribute('data-sf-tabpanel') === id);
    });
    document.querySelectorAll('[data-sf-tab]').forEach(function (b) {
      b.setAttribute('aria-selected', b === tab ? 'true' : 'false');
    });
  }

  /* Аккордеон (FAQ): раскрытие панели вопроса. */
  function onAccordion(btn) {
    var panel = byId(idOf(btn.getAttribute('aria-controls')));
    if (!panel) {
      var sib = btn.nextElementSibling;
      if (sib && (sib.hasAttribute('data-sf-acc-panel') || sib.classList.contains('sf-acc-panel'))) {
        panel = sib;
      }
    }
    if (!panel) return;
    var open = !panel.classList.contains('sf-open');
    setOpen(panel, open);
    btn.setAttribute('aria-expanded', open ? 'true' : 'false');
  }

  function openModal(id) {
    var m = byId(id);
    if (!m || !m.hasAttribute('data-sf-modal')) return false;
    setOpen(m, true);
    m.setAttribute('aria-hidden', 'false');
    return true;
  }

  function closeModal(m) {
    setOpen(m, false);
    m.setAttribute('aria-hidden', 'true');
  }

  function closeAllModals() {
    document.querySelectorAll('[data-sf-modal].sf-open').forEach(closeModal);
  }

  document.addEventListener('click', function (e) {
    var el;
    if ((el = closest(e.target, '[data-sf-burger]'))) { onBurger(el); return; }
    if ((el = closest(e.target, '[data-sf-tab]'))) { onTab(el); return; }
    if ((el = closest(e.target, '[data-sf-acc-toggle]'))) { onAccordion(el); return; }
    if ((el = closest(e.target, '[data-sf-modal-open]'))) {
      if (openModal(el.getAttribute('data-sf-modal-open'))) e.preventDefault();
      return;
    }
    if ((el = closest(e.target, 'a[href^="#"]'))) {
      if (openModal(idOf(el.getAttribute('href')))) e.preventDefault();
      return;
    }
    if ((el = closest(e.target, '[data-sf-modal-close]'))) {
      var root = closest(el, '[data-sf-modal]');
      if (root) closeModal(root);
      return;
    }
    /* Клик по самому оверлею (вне контента) закрывает модалку. */
    var overlay = closest(e.target, '[data-sf-modal]');
    if (overlay && e.target === overlay) closeModal(overlay);
  });

  document.addEventListener('keydown', function (e) {
    if (e.key === 'Escape') closeAllModals();
  });
})();
