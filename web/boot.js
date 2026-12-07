// Boot preferences before the stylesheets paint, so the panel never flashes the
// wrong palette or typeface. Kept in an external file because the app's CSP is
// `default-src 'self'` with no 'unsafe-inline': an inline <script> here is
// silently dropped, which left every real launch on the CSS fallback.
// popover.js and settings-ui.js own the rest of the theme/font cycle.
(function () {
  var params = new URLSearchParams(location.search);

  var themes = ['auto', 'light', 'dark'];
  var stored = localStorage.getItem('gauge-theme') || 'auto';
  var forced = params.get('theme');
  var theme = themes.includes(forced) ? forced : (themes.includes(stored) ? stored : 'auto');
  if (theme === 'light' || theme === 'dark') document.documentElement.dataset.theme = theme;

  var fonts = ['space-grotesk', 'system', 'avenir-next'];
  var storedFont = localStorage.getItem('gauge-font') || 'space-grotesk';
  var forcedFont = params.get('font');
  var font = fonts.includes(forcedFont) ? forcedFont : (fonts.includes(storedFont) ? storedFont : 'space-grotesk');
  document.documentElement.dataset.font = font;
})();
