// The viewer's appearance (light, dark, or the system's), applied before the page paints. It is this browser's setting
// alone and never part of a link. Scripts are on, which the frame's styles need to know before the first paint too.
(() => {
  const root = document.documentElement;
  root.classList.add("js");
  try {
    const theme = localStorage.getItem("yoink-theme");
    if (theme === "light" || theme === "dark") root.dataset.theme = theme;
  } catch { /* storage is unavailable: the system's appearance applies */ }
})();
