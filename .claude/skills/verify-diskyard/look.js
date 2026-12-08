// look: what a careful person sees is wrong with a screen without reading a
// word of it. Run inside the page by drive.js's `look` step. It returns a
// list of sentences; an empty list means nothing was found.
//
// It checks the things a screenshot shows and a functional test misses:
// a page that scrolls sideways, a word broken across two lines, a short
// label that wraps, text cut off, something sticking out of the screen, two
// controls on top of each other, and a control too small for a finger.
module.exports = function look() {
  const out = [];
  const de = document.documentElement;
  const vw = de.clientWidth;
  const top = document.querySelector('dialog[open]:last-of-type') || [...document.querySelectorAll('dialog[open]')].pop() || null;
  const root = top || document.body;
  const say = (s) => { if (!out.includes(s) && out.length < 12) out.push(s); };
  const shown = (el) => {
    const r = el.getBoundingClientRect();
    if (r.width < 2 || r.height < 2) return false;
    // Inside a closed disclosure, or otherwise not drawn.
    if (el.checkVisibility && !el.checkVisibility()) return false;
    const s = getComputedStyle(el);
    return s.visibility !== 'hidden' && s.display !== 'none' && s.opacity !== '0';
  };
  const where = (el) => {
    const bits = [];
    for (let e = el; e && e !== document.body && bits.length < 3; e = e.parentElement) {
      bits.unshift(e.tagName.toLowerCase() + (e.className && typeof e.className === 'string' ? '.' + e.className.trim().split(/\s+/).join('.') : ''));
    }
    return bits.join(' > ');
  };
  // Anything inside a box that scrolls sideways on purpose (a file preview,
  // a log) is allowed to be wider than the screen.
  const scrolls = (el) => {
    for (let e = el.parentElement; e && e !== document.body; e = e.parentElement) {
      const o = getComputedStyle(e).overflowX;
      if ((o === 'auto' || o === 'scroll') && e.scrollWidth > e.clientWidth) return true;
    }
    return false;
  };
  // Paths, keys and file contents may break anywhere; words may not.
  const free = 'pre, code, textarea, .path, .logtext, .secret, .file';

  if (de.scrollWidth > vw + 1) say(`the page scrolls sideways: it is ${de.scrollWidth} wide on a ${vw} wide screen`);

  // Words broken across lines.
  const range = document.createRange();
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
  for (let n; (n = walker.nextNode());) {
    const el = n.parentElement;
    if (!el || !shown(el) || el.closest(free)) continue;
    const re = /[\p{L}\p{N}]{2,}/gu;
    for (let m; (m = re.exec(n.data));) {
      range.setStart(n, m.index);
      range.setEnd(n, m.index + m[0].length);
      const tops = new Set([...range.getClientRects()].filter((r) => r.width > 0).map((r) => Math.round(r.top)));
      if (tops.size > 1) { say(`the word "${m[0]}" is broken across lines in ${where(el)}`); break; }
    }
  }

  // Short labels that take more than one line: buttons, tabs, states, tags,
  // table headings and the names of facts.
  for (const el of root.querySelectorAll('button, .btn, .tab, .state, .tag, th, dt, h3')) {
    if (!shown(el) || el.closest(free)) continue;
    const text = el.textContent.trim().replace(/\s+/g, ' ');
    if (!text || text.length > 26) continue;
    // Text kept for screen readers only is a 1px box; it is not a line.
    const tops = [];
    const tw = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
    for (let t; (t = tw.nextNode());) {
      const box = t.parentElement.getBoundingClientRect();
      if (box.width <= 2 || box.height <= 2) continue;
      range.selectNodeContents(t);
      for (const r of range.getClientRects()) if (r.width > 1 && r.height > 6) tops.push(Math.round(r.top));
    }
    const lines = new Set();
    for (const t of tops) if (![...lines].some((l) => Math.abs(l - t) < 6)) lines.add(t);
    if (lines.size > 1) say(`the label "${text}" takes ${lines.size} lines in ${where(el)}`);
  }

  for (const el of root.querySelectorAll('*')) {
    if (!shown(el)) continue;
    const s = getComputedStyle(el);
    const r = el.getBoundingClientRect();
    // Text cut off by its own box.
    if ((s.overflowX === 'hidden' || s.overflowX === 'clip') && el.clientWidth > 4 && el.scrollWidth > el.clientWidth + 1 && el.textContent.trim() && !el.closest('.sr, .theme .name')) {
      say(`text is cut off in ${where(el)} ("${el.textContent.trim().slice(0, 30)}")`);
    }
    // Sticking out of the screen.
    if ((r.right > vw + 1 || r.left < -1) && !scrolls(el) && s.position !== 'fixed' && !el.closest('.sr')) {
      say(`${where(el)} sticks out of the screen (${Math.round(r.left)} to ${Math.round(r.right)} of ${vw})`);
    }
  }

  // Controls on top of each other, and controls too small to press.
  const controls = [...root.querySelectorAll('button, a[href], input, select, textarea, summary')].filter(shown);
  const coarse = matchMedia('(pointer: coarse)').matches || vw < 640;
  // The bar of sections floats over the page by design; so do the messages.
  const floats = (el) => {
    if (el.closest('.tabs, #toasts')) return true;
    // A bar that stays put while the form scrolls under it.
    for (let e = el; e && e !== root; e = e.parentElement) {
      const p = getComputedStyle(e).position;
      if (p === 'sticky' || p === 'fixed') return true;
    }
    return false;
  };
  // Scrolled out of its box: not on the screen at this point at all.
  const drawnAt = (el, x, y) => document.elementsFromPoint(x, y).some((e) => e === el || el.contains(e) || e.contains(el) && e.tagName === 'LABEL');
  for (let i = 0; i < controls.length; i++) {
    const a = controls[i];
    const ra = a.getBoundingClientRect();
    if (coarse && (ra.width < 24 || ra.height < 24) && !['checkbox', 'radio'].includes(a.type)) {
      say(`${where(a)} is ${Math.round(ra.width)} by ${Math.round(ra.height)}: too small to press with a finger`);
    }
    for (let j = i + 1; j < controls.length; j++) {
      const b = controls[j];
      if (a.contains(b) || b.contains(a) || floats(a) !== floats(b)) continue;
      // A label wraps its own input; that is one control.
      if (a.closest('label') && a.closest('label') === b.closest('label')) continue;
      const rb = b.getBoundingClientRect();
      const w = Math.min(ra.right, rb.right) - Math.max(ra.left, rb.left);
      const h = Math.min(ra.bottom, rb.bottom) - Math.max(ra.top, rb.top);
      if (w <= 3 || h <= 3) continue;
      const cx = Math.max(ra.left, rb.left) + w / 2, cy = Math.max(ra.top, rb.top) + h / 2;
      if (!drawnAt(a, cx, cy) || !drawnAt(b, cx, cy)) continue;
      say(`${where(a)} and ${where(b)} overlap`);
    }
  }
  return out;
};
