// A step's log as the console shows it: the step program's records apart from the tool's output (steplog.go, which
// renders the page; testdata/step-logs.json holds the cases both classify alike). This script classifies the lines a
// live log's stream appends (live.js calls yoinkStepLog.append) and copies or downloads the raw log, which stays in the
// page as the exact text the cluster or the platform holds.
(() => {
  "use strict";
  const RECORD_KEYS = ["time", "level", "msg", "stepDigest", "phase", "step"];
  const CUT = /^\[… (\d+) bytes cut …\]$/;
  const RFC3339 = /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)$/;

  // classify says what one line is: {kind: "record", time, level, message, fields}, {kind: "cut", cut} or
  // {kind: "tool", text}. Only an object with every key of the step program's records, a time that is one and a
  // step's identity is a record; anything else, a tool's own JSON included, is the tool's.
  function classify(line) {
    const cut = CUT.exec(line);
    if (cut) return {kind: "cut", cut: Number(cut[1])};
    const tool = {kind: "tool", text: line};
    if (!line.startsWith("{")) return tool;
    let o;
    try { o = JSON.parse(line); } catch { return tool; }
    if (!o || typeof o !== "object" || Array.isArray(o) || !RECORD_KEYS.every(key => key in o)) return tool;
    const strings = ["time", "level", "msg", "stepDigest", "phase"].every(key => typeof o[key] === "string");
    if (!strings || typeof o.step !== "number" || !RFC3339.test(o.time) || !Number.isFinite(Date.parse(o.time))) return tool;
    const fields = Object.entries(o).filter(([key]) => !["time", "level", "msg"].includes(key))
      .map(([key, value]) => [key, typeof value === "string" ? value : JSON.stringify(value)]);
    return {kind: "record", time: o.time, level: o.level, message: o.msg, fields};
  }

  // the bytes a cut left out in words, as api.ByteSize says them
  function bytes(n) {
    if (n < 1000) return n + " bytes";
    const units = ["kB", "MB", "GB", "TB", "PB"];
    let value = n / 1000, i = 0;
    const shown = () => value.toFixed(value < 9.95 ? 1 : 0);
    while (i < units.length - 1 && Number(shown()) >= 1000) { value /= 1000; i++; }
    return shown() + " " + units[i];
  }

  function element(tag, className, text) {
    const e = document.createElement(tag);
    if (className) e.className = className;
    if (text !== undefined) e.textContent = text;
    return e;
  }
  function levelPill(level) {
    const word = level.toUpperCase();
    const tone = {ERROR: "fail", WARN: "warn", WARNING: "warn"}[word] || "off";
    return element("span", "badge " + tone, word ? word[0] + word.slice(1).toLowerCase() : "Note");
  }
  function utc(at) {
    return new Date(at).toISOString().replace("T", " ").replace(/\.\d+Z$|Z$/, " UTC");
  }

  // append adds one line a live log's stream sent (its cluster timestamp first) to a step's view.
  function append(view, line) {
    const space = line.indexOf(" ");
    if (space > 0 && RFC3339.test(line.slice(0, space))) line = line.slice(space + 1);
    const entry = classify(line);
    if (entry.kind === "record") {
      const row = element("div", "log-record");
      const time = element("time", "", "less than a minute ago");
      time.dateTime = new Date(entry.time).toISOString();
      time.setAttribute("data-rel", "");
      time.title = utc(entry.time);
      row.append(element("span", "log-time"), levelPill(entry.level), element("span", "log-msg", entry.message));
      row.firstChild.append(time);
      for (const [key, value] of entry.fields) {
        const field = element("span", "log-field");
        field.append(element("span", "log-key", key), " " + value);
        row.append(field);
        if (key === "program") view.dataset.program = value;
      }
      view.append(row);
    } else if (entry.kind === "cut") {
      const cut = element("div", "log-cut");
      cut.setAttribute("role", "separator");
      cut.append(element("span", "", bytes(entry.cut) + " cut"));
      view.append(cut);
    } else {
      const last = view.lastElementChild;
      if (last && last.matches("figure.log-tool")) {
        last.querySelector("pre.log-text").append("\n" + entry.text);
        return;
      }
      const block = element("figure", "log-tool");
      const caption = element("figcaption", "", "Step " + view.dataset.step + " · ");
      caption.append(view.dataset.program ? element("code", "", view.dataset.program) : "tool output");
      block.append(caption, element("pre", "log-text", entry.text));
      view.append(block);
    }
  }

  // copy and download take the raw log, which needs a script; without one the raw toggle shows it to select.
  function raw(button) { return button.closest(".log-tools").nextElementSibling.textContent; }
  function wire(root = document) {
    for (const button of root.querySelectorAll("[data-log-copy]")) {
      button.hidden = false;
      button.onclick = async () => {
        try { await navigator.clipboard.writeText(raw(button)); button.textContent = "Copied"; } catch { button.textContent = "Copy failed"; }
        setTimeout(() => { button.textContent = "Copy"; }, 2000);
      };
    }
    for (const button of root.querySelectorAll("[data-log-download]")) {
      button.hidden = false;
      button.onclick = () => {
        const link = element("a");
        link.href = URL.createObjectURL(new Blob([raw(button)], {type: "text/plain;charset=utf-8"}));
        link.download = button.dataset.logDownload;
        link.click();
        setTimeout(() => URL.revokeObjectURL(link.href), 1000);
      };
    }
  }
  wire();
  window.yoinkStepLog = {classify, append, wire};
})();
