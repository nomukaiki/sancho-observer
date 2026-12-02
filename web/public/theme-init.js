// Applies the saved light/dark choice before first paint so the page never flashes the wrong theme.
try {
  var t = localStorage.getItem("sancho.theme");
  if (t === "light" || t === "dark") document.documentElement.setAttribute("data-theme", t);
} catch (e) {}
