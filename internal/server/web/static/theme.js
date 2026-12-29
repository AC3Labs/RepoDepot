// Before the page is drawn: the theme chosen in this browser, else the one
// from Settings.
(function () {
  var t = document.currentScript.dataset.theme;
  try { t = localStorage.getItem("rd-theme") || t; } catch (e) { }
  if (t === "system") t = matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark";
  document.documentElement.setAttribute("data-theme", t);
})();
