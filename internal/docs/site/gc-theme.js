// The book follows the dashboard's scheme. The dashboard has no switch of its own: it follows prefers-color-scheme. So the frame
// reads the same query from its same-origin parent window (its own when opened alone) and sets data-gc-theme on <html>, live.
(function () {
  var q = "(prefers-color-scheme: dark)", mq = matchMedia(q);
  try { if (parent !== window && parent.matchMedia) mq = parent.matchMedia(q); } catch (e) {}
  function set() { document.documentElement.setAttribute("data-gc-theme", mq.matches ? "dark" : "light"); }
  set();
  if (mq.addEventListener) mq.addEventListener("change", set); else mq.addListener(set);
})();

// The contents column (and its folded copy on a narrow screen) marks the section being read. Without this script the links still
// work; nothing is marked. The section is the last heading whose top has passed a line a quarter of the way down the window; at the
// top of the page it is the first heading.
function gcReady(fn) { if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", fn); else fn(); }
gcReady(function () {
  var links = [].slice.call(document.querySelectorAll(".book-toc a[href^='#'], .toc-inline a[href^='#']"));
  if (!links.length) return;
  var heads = [];
  links.forEach(function (a) {
    var id = decodeURIComponent(a.getAttribute("href").slice(1)), h = document.getElementById(id);
    if (h && heads.indexOf(h) < 0) heads.push(h);
  });
  heads.sort(function (a, b) { return a.getBoundingClientRect().top - b.getBoundingClientRect().top; });
  var cur = null, queued = false;
  function mark() {
    queued = false;
    var line = innerHeight * 0.25, pick = heads[0];
    heads.forEach(function (h) { if (h.getBoundingClientRect().top <= line) pick = h; });
    if (innerHeight + scrollY >= document.documentElement.scrollHeight - 2) pick = heads[heads.length - 1];
    if (pick === cur) return;
    cur = pick;
    links.forEach(function (a) {
      var on = decodeURIComponent(a.getAttribute("href").slice(1)) === pick.id;
      a.classList.toggle("current", on);
      if (on) a.setAttribute("aria-current", "location"); else a.removeAttribute("aria-current");
    });
  }
  function ask() { if (!queued) { queued = true; requestAnimationFrame(mark); } }
  addEventListener("scroll", ask, { passive: true });
  addEventListener("resize", ask);
  addEventListener("hashchange", ask);
  mark();
});

// Search: the theme's script fills #book-search-results as you type. When the box has a word and the list stays empty, say so.
gcReady(function () {
  var input = document.getElementById("book-search-input"), list = document.getElementById("book-search-results");
  var empty = document.getElementById("book-search-empty"), term = document.getElementById("book-search-term");
  if (!input || !list || !empty || !term) return;
  var t = null;
  function show() {
    var q = input.value.trim();
    var none = q !== "" && !list.children.length && !input.required;
    empty.hidden = !none;
    if (none) term.textContent = "“" + q + "”";
  }
  function soon() { empty.hidden = true; clearTimeout(t); t = setTimeout(show, 350); }
  input.addEventListener("input", soon);
  input.addEventListener("keyup", soon);
  new MutationObserver(soon).observe(list, { childList: true });
});
