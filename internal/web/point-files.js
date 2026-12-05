// Searching a large manifest only narrows the screen view. Printing includes every recorded path.
(() => {
  const filter = document.getElementById("file-filter");
  const input = filter.querySelector("input");
  const status = filter.querySelector('[role="status"]');
  const files = Array.from(document.querySelectorAll("#point-files tbody tr"), row => ({
    row,
    path: row.querySelector("th code").textContent.toLowerCase(),
  }));

  function apply() {
    const query = input.value.toLowerCase();
    let matches = 0;
    for (const {row, path} of files) {
      const match = path.includes(query);
      row.classList.toggle("file-unmatched", !match);
      if (match) matches++;
    }
    status.textContent = query ? (matches ? matches + " of " + files.length + " files" : "No matching files.") : "";
  }

  input.addEventListener("input", apply);
  window.addEventListener("pageshow", apply);
  filter.hidden = false;
})();
