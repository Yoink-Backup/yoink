// The page is the platform's present. It opens one server-sent event stream scoped like itself (main's data-stream, which
// names the list versions the page was read at); each "change" makes it read itself again and patch what differs in
// place, so that scroll position, focus, open rows and steps, form input and text selections stay. Nothing is polled and
// there is no refresh button or update time.
//
// While the stream is down the page retries silently with backoff; after 5 s one pill in the scope bar says so and the
// relative times stop counting. On reconnect the page reads itself again and the pill goes. Leaving the page closes the
// stream deliberately first, so that nothing on the way out can show an error or a reconnection.
(() => {
  "use strict";
  const main = document.querySelector("main[data-stream]");
  const pill = document.getElementById("live-pill");
  const announcer = document.getElementById("live-announce");

  // Relative times say what the server's do ("3 minutes ago", "yesterday", records.go age) and change at most once a
  // minute; durations of what still runs count on by the second ("2 min 16 s so far"). Only those elements change.
  const relative = new Intl.RelativeTimeFormat("en", {numeric: "auto"});
  const months = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
  const MINUTE = 60000, HOUR = 60 * MINUTE, DAY = 24 * HOUR;
  function ago(at, now) {
    const ms = now - at, span = Math.abs(ms), sign = ms > 0 ? -1 : 1;
    if (span < MINUTE) return [ms >= 0 ? "less than a minute ago" : "in less than a minute", false];
    if (span < HOUR) return [relative.format(sign * Math.floor(span / MINUTE), "minute"), false];
    if (span < DAY) return [relative.format(sign * Math.floor(span / HOUR), "hour"), false];
    // a day or more away, days count by the UTC calendar every date of the console is in
    const days = Math.abs(Math.floor(now / DAY) - Math.floor(at / DAY));
    if (days < 7) return [relative.format(sign * days, "day"), false];
    // a date stands alone: the page shows no second date beside it (data-dated)
    const date = new Date(at);
    return [date.getUTCDate() + " " + months[date.getUTCMonth()] + " " + date.getUTCFullYear(), true];
  }
  function duration(ms) {
    const s = Math.round(Math.max(0, ms) / 1000), m = Math.floor(s / 60), h = Math.floor(s / 3600);
    if (s < 60) return s + " s";
    if (m < 10 && s % 60) return m + " min " + s % 60 + " s";
    if (m < 60) return m + " min";
    if (h < 48) return h + " h" + (m % 60 ? " " + m % 60 + " min" : "");
    return Math.floor(h / 24) + " d" + (h % 24 ? " " + h % 24 + " h" : "");
  }
  function tick(root = document, now = Date.now()) {
    for (const time of root.querySelectorAll("time[data-rel], time[data-elapsed]:not(.gone *)")) {
      const at = Date.parse(time.dateTime);
      if (!Number.isFinite(at)) continue;
      const suffix = time.dataset.elapsed;
      let text;
      if (suffix === undefined) {
        const [words, dated] = ago(at, now);
        text = words;
        if (time.hasAttribute("data-dated") !== dated) time.toggleAttribute("data-dated", dated);
      } else {
        text = duration(now - at) + (suffix ? " " + suffix : "");
      }
      if (time.textContent !== text) time.textContent = text;
    }
  }
  let counting = true;
  tick();
  setInterval(() => { if (counting && !document.hidden) tick(); }, 1000);
  if (!main || !main.dataset.stream) return;

  let source, leaving = false, retries = 0, retryTimer, pillTimer, interrupted = false, reading = false, again = false;

  function interrupt() {
    interrupted = true;
    if (pillTimer || !pill.hidden) return;
    pillTimer = setTimeout(() => {
      pillTimer = undefined;
      if (leaving) return;
      pill.hidden = false;
      counting = false;
    }, 5000);
  }
  function recover() {
    interrupted = false;
    clearTimeout(pillTimer);
    pillTimer = undefined;
    pill.hidden = true;
    counting = true;
    tick();
  }

  // The stream: one per page view, opened from the versions the page shows now.
  // what a stream follows, apart from the versions it starts from: a page whose followed log changes opens a new one
  const followed = href => {
    const url = new URL(href, location.href);
    for (const key of ["since", "after"]) url.searchParams.delete(key);
    return url.href;
  };
  // the stream URL, which follows a log from the last line the page shows of it, not from where the page was read
  function streamURL() {
    const url = new URL(main.dataset.stream, location.href);
    const log = main.querySelector("pre.log[data-follow]");
    if (log && url.searchParams.has("log")) {
      // The kept log owns its cursor even when a page refresh supplies a newer snapshot.
      log.dataset.after ??= url.searchParams.get("after") || "";
      if (log.dataset.after) url.searchParams.set("after", log.dataset.after);
      else url.searchParams.delete("after");
    }
    return url.href;
  }
  function open() {
    if (leaving || document.hidden || !main.dataset.stream) return;
    source = new EventSource(streamURL());
    source.followed = followed(main.dataset.stream);
    source.addEventListener("open", () => {
      retries = 0;
      document.documentElement.dataset.live = "open";
      if (interrupted) read();
    });
    source.addEventListener("change", () => read());
    // every watch of the page is open: one reading catches what changed while they opened
    source.addEventListener("ready", () => read());
    // a line the running step's container just wrote: appended, and followed while the log is scrolled to its end
    source.addEventListener("log", event => {
      const log = main.querySelector("pre.log[data-follow]");
      if (!log) return;
      // the raw log takes the line as it came; the view beside it, when the page shows one, classifies it
      const view = log.nextElementSibling?.matches("[data-log-view]") ? log.nextElementSibling : null;
      const shown = view || log;
      const following = shown.scrollTop + shown.clientHeight >= shown.scrollHeight - 4;
      log.dataset.after = event.data.split(/\s/, 1)[0];
      log.append(event.data + "\n");
      if (view) window.yoinkStepLog?.append(view, event.data);
      if (following) shown.scrollTop = shown.scrollHeight;
    });
    source.addEventListener("access", () => read());
    source.addEventListener("error", () => {
      if (leaving) return;
      source.close();
      source = undefined;
      document.documentElement.dataset.live = "down";
      interrupt();
      clearTimeout(retryTimer);
      retryTimer = setTimeout(open, Math.min(15000, 500 * 2 ** retries++));
    });
  }
  function close() {
    clearTimeout(retryTimer);
    clearTimeout(readRetryTimer);
    source?.close();
    source = undefined;
  }

  // Read the page again and patch it in place. Reads never overlap: a change during a read reads once more after it.
  let controller, readRetryTimer, readFailures = 0;
  async function read() {
    if (leaving || document.hidden) return;
    clearTimeout(readRetryTimer);
    if (reading) { again = true; return; }
    reading = true;
    controller = new AbortController();
    try {
      const reply = await fetch(location.href, {cache: "no-store", redirect: "manual", signal: AbortSignal.any([controller.signal, AbortSignal.timeout(30000)])});
      if (reply.type === "opaqueredirect" || reply.status === 401) { ended("Your sign-in ended · ", "sign in again"); return; }
      // A server or gateway error may have an HTML page of its own. Keep the last view and retry.
      if (reply.status >= 500) throw Error("HTTP " + reply.status);
      if (!(reply.headers.get("Content-Type") || "").startsWith("text/html")) {
        // a page that is gone, or that the person may no longer read, does not come back by retrying
        if (reply.status === 403) { ended("You may no longer read this page · ", "reload it"); return; }
        if (reply.status === 404 || reply.status === 410) { ended("This is no longer in the cluster · ", "reload the page"); return; }
        throw Error("HTTP " + reply.status);
      }
      const page = new DOMParser().parseFromString(await reply.text(), "text/html");
      const next = page.querySelector("main");
      if (!next) throw Error("no page");
      if (leaving) return;
      readFailures = 0;
      apply(page, next);
      window.yoinkStepLog?.wire(main);
      if (interrupted) recover();
    } catch {
      if (leaving || document.hidden) return;
      interrupt();
      readRetryTimer = setTimeout(read, Math.min(15000, 1000 * 2 ** Math.min(readFailures++, 4)));
    } finally {
      reading = false;
      if (again && !leaving) { again = false; read(); }
    }
  }

  // The page cannot follow any more (the sign-in ended, the page is gone or no longer readable): it stays as it was, its
  // stream closes, and the pill says so and how to go on.
  function ended(words, action) {
    close();
    leaving = true;
    clearTimeout(pillTimer);
    const text = pill.querySelector("span");
    text.textContent = words;
    const link = document.createElement("a");
    link.href = location.href;
    link.textContent = action;
    text.append(link);
    pill.hidden = false;
    counting = false;
  }

  // What changed outcomes, announced once through the polite live region: a record's phase and its running step. Ticking
  // times and counters stay silent.
  function outcomes(root) {
    const found = new Map();
    for (const badge of root.querySelectorAll("[data-progress]")) {
      const record = badge.closest("[data-record]") ?? badge.closest("[data-subject]");
      const name = badge.dataset.progress + " " + (record?.dataset.subject ?? "");
      const step = record?.querySelector(".steps .run strong");
      found.set(name, badge.textContent.trim() + (step ? " · " + step.textContent : ""));
    }
    return found;
  }

  function apply(page, next) {
    document.dispatchEvent(new CustomEvent("yoink:incoming", {detail: next}));
    tick(next);
    const before = outcomes(main);
    morph(main, next, false);
    const after = outcomes(main);
    const changed = Array.from(after).filter(([name, state]) => before.has(name) && before.get(name) !== state).slice(0, 3);
    if (changed.length && announcer) announcer.textContent = changed.map(([name, state]) => name + " · " + state).join(". ");
    if (page.title && document.title !== page.title) document.title = page.title;
    main.dataset.stream = next.dataset.stream || "";
    if (source && (!main.dataset.stream || source.followed !== followed(main.dataset.stream))) {
      close();
      open();
    }
    document.dispatchEvent(new CustomEvent("yoink:updated"));
  }

  // The patch: elements keep their identity where the new page has the same element (by id, data-key, or a form's
  // bindings), so focus, scroll, open disclosures and typed input survive. A details element keeps the person's choice
  // unless the server's intent (data-open) changed, as when a step fails. An element marked data-live="keep" is never
  // touched. A list of records the person points at or works in keeps its order: its rows update in place, new ones come
  // at its end and gone ones stay, dimmed, until the person leaves it.
  function formKey(form) {
    return JSON.stringify([form.dataset.operation, form.getAttribute("action"), Array.from(form.querySelectorAll("input[type=hidden]"), i => [i.name, i.value])]);
  }
  function key(node) {
    if (node.nodeType !== Node.ELEMENT_NODE) return null;
    if (node.id) return "#" + node.id;
    if (node.dataset.key) return "k" + node.dataset.key;
    if (node.tagName === "FORM") return "f" + formKey(node);
    return null;
  }
  const busy = list => list.matches(":hover, :focus-within");
  function update(old, next, held) {
    if (old.nodeType === Node.TEXT_NODE || old.nodeType === Node.COMMENT_NODE) {
      if (old.nodeValue !== next.nodeValue) old.nodeValue = next.nodeValue;
      return;
    }
    // kept while the new page keeps it too: a followed log the stream appends to, which stops being kept when its step ends
    if (old.dataset.live === "keep" && next.dataset.live === "keep") return;
    const keepOpen = old.tagName === "DETAILS" && old.dataset.open === next.dataset.open;
    for (const {name} of Array.from(old.attributes)) {
      if (!next.hasAttribute(name) && !(keepOpen && name === "open")) old.removeAttribute(name);
    }
    for (const {name, value} of Array.from(next.attributes)) {
      if (keepOpen && name === "open") continue;
      if (old.getAttribute(name) !== value) old.setAttribute(name, value);
    }
    if (old.tagName === "DETAILS" && !keepOpen) old.open = next.hasAttribute("open");
    morph(old, next, held || (old.matches("[data-records]") && busy(old)));
  }
  function morph(from, to, held) {
    const pool = new Map();
    for (const child of from.childNodes) {
      const k = key(child);
      if (k) pool.set(k, child);
    }
    const used = new Set();
    let cursor = from.firstChild;
    for (const next of Array.from(to.childNodes)) {
      while (cursor && used.has(cursor)) cursor = cursor.nextSibling;
      const k = key(next);
      let match = null;
      if (k) {
        const candidate = pool.get(k);
        if (candidate && candidate.nodeName === next.nodeName && !used.has(candidate)) match = candidate;
      } else if (cursor && !key(cursor) && cursor.nodeName === next.nodeName) {
        match = cursor;
      }
      if (match) {
        used.add(match);
        if (match !== cursor && !held) from.insertBefore(match, cursor);
        update(match, next, held);
      } else {
        const fresh = document.importNode(next, true);
        if (held && k) from.append(fresh); else from.insertBefore(fresh, cursor);
        used.add(fresh);
        if (k && fresh.matches("[data-record], tr")) fresh.classList.add("arrived");
      }
    }
    for (const child of Array.from(from.childNodes)) {
      if (used.has(child)) continue;
      if (held && key(child)) child.classList.add("gone");
      else child.remove();
    }
  }
  // a list the person leaves takes its order, and drops its gone rows at once
  for (const type of ["pointerout", "focusout"]) {
    document.addEventListener(type, event => {
      const list = event.target.closest?.("[data-records]");
      if (!list || list.contains(event.relatedTarget)) return;
      if (list.querySelector(".gone")) read();
      else document.dispatchEvent(new CustomEvent("yoink:updated"));
    });
  }

  // Leaving the page closes the stream and cancels its read before anything else happens; a navigation that never
  // unloads the page (a download) opens it again after a while.
  let back;
  function leave() {
    leaving = true;
    close();
    controller?.abort();
    clearTimeout(pillTimer);
    clearTimeout(back);
    back = setTimeout(() => { leaving = false; open(); }, 10000);
  }
  if (window.navigation) navigation.addEventListener("navigate", event => { if (!event.destination.sameDocument && !event.downloadRequest) leave(); });
  addEventListener("beforeunload", leave);
  addEventListener("pagehide", () => { leave(); clearTimeout(back); });
  addEventListener("pageshow", event => {
    if (!event.persisted) return;
    leaving = false;
    open();
    read();
  });
  // a hidden tab holds no stream; it reads itself when it is shown again
  document.addEventListener("visibilitychange", () => {
    if (leaving) return;
    if (document.hidden) { close(); return; }
    open();
    read();
  });
  open();
})();
