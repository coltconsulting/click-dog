(function () {
  var tip = document.getElementById('tip');
  function target(e) {
    return e.target.closest ? e.target.closest('[data-tip]') : null;
  }
  function place(x, y) {
    var pad = 14, w = tip.offsetWidth, h = tip.offsetHeight;
    var left = x + pad, top = y + pad;
    if (left + w > window.innerWidth - 8) left = Math.max(8, x - w - pad);
    if (top + h > window.innerHeight - 8) top = Math.max(8, y - h - pad);
    tip.style.left = left + 'px';
    tip.style.top = top + 'px';
  }
  function show(el, x, y) {
    // Marks in one row share a heading, kept on the row to save space.
    var row = el.closest('[data-tip-row]');
    tip.textContent = (row ? row.getAttribute('data-tip-row') + '\n' : '') + el.getAttribute('data-tip');
    tip.hidden = false;
    place(x, y);
  }
  function hide() { tip.hidden = true; }

  document.addEventListener('pointerover', function (e) {
    var el = target(e);
    if (el) show(el, e.clientX, e.clientY); else hide();
  });
  document.addEventListener('pointermove', function (e) {
    if (!tip.hidden && target(e)) place(e.clientX, e.clientY);
  });
  document.addEventListener('focusin', function (e) {
    var el = target(e);
    if (!el) return;
    var r = el.getBoundingClientRect();
    show(el, r.left + r.width / 2, r.top + r.height / 2);
  });
  document.addEventListener('focusout', hide);
  document.addEventListener('scroll', hide, true);
  document.addEventListener('keydown', function (e) { if (e.key === 'Escape') hide(); });
})();
