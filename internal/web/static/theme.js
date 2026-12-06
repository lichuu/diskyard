// Applies the chosen theme before the page is drawn, so there is no flash of
// the other one. Loaded as a plain blocking script because the page allows no
// inline script. "system" (nothing stored) follows the device.
(function () {
  var surface = { light: '#ffffff', dark: '#1a242e' };
  function apply(theme) {
    var root = document.documentElement;
    if (theme === 'light' || theme === 'dark') root.setAttribute('data-theme', theme);
    else root.removeAttribute('data-theme');
    var shown = theme === 'light' || theme === 'dark' ? theme : (matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light');
    var meta = document.querySelector('meta[name="theme-color"]');
    if (meta) meta.setAttribute('content', surface[shown]);
  }
  function stored() {
    try { return localStorage.getItem('diskyard-theme') || 'system'; } catch (e) { return 'system'; }
  }
  window.diskyardTheme = {
    get: stored,
    set: function (theme) {
      try {
        if (theme === 'system') localStorage.removeItem('diskyard-theme');
        else localStorage.setItem('diskyard-theme', theme);
      } catch (e) { /* private mode: the choice lasts until the page closes */ }
      apply(theme);
    },
  };
  apply(stored());
  matchMedia('(prefers-color-scheme: dark)').addEventListener('change', function () { apply(stored()); });
})();
