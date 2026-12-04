// The page's filters live in its URL's query, so that a link shows its receiver what its sender saw. Each page declares
// its keys with their default and allowed values and reads and writes them only here: a write replaces the history
// entry without a reload and leaves a default out, a value the page does not know is reported in the scope bar instead of
// being dropped silently, and back and forward call the listeners, which apply their entry's filters again. The hash
// stays the view's anchor; the cluster and namespace are the scope bar's form fields.
(() => {
  const specs = new Map();
  const listeners = [];
  const unknown = new Map();
  function report() {
    const notice = document.querySelector(".state-notice");
    if (!notice) return;
    const text = Array.from(unknown, ([key, value]) => "the " + key + " \u201c" + value + "\u201d").join(" and ");
    const message = text ? "This link names " + text + ", which this page does not know; it shows no such filter." : "";
    if (notice.textContent !== message) notice.textContent = message;
    notice.hidden = !message;
  }
  window.yoinkState = {
    declare(key, fallback = "", allowed = null) { specs.set(key, {fallback, allowed}); },
    get(key) {
      const spec = specs.get(key);
      const value = new URLSearchParams(location.search).get(key);
      unknown.delete(key);
      let result = spec.fallback;
      if (value && spec.allowed && !spec.allowed.includes(value)) unknown.set(key, value);
      else if (value) result = value;
      report();
      return result;
    },
    set(values) {
      const url = new URL(location.href);
      for (const [key, value] of Object.entries(values)) {
        if (!value || value === specs.get(key)?.fallback) url.searchParams.delete(key);
        else url.searchParams.set(key, value);
        unknown.delete(key);
      }
      report();
      if (url.href !== location.href) history.replaceState(history.state, "", url);
    },
    listen(listener) { listeners.push(listener); },
  };
  addEventListener("popstate", () => { for (const listener of listeners) listener(); });
})();

(() => {
  function fragment() {
    try { return decodeURIComponent(location.hash.slice(1)); } catch { return ""; }
  }
  // The data sets and the restores were sections of the overview before they became views of their own: a link from then
  // names one by its fragment, or a record in it, and opens that view, at the record.
  if (location.pathname.endsWith("/")) {
    const id = fragment();
    const view = /^(restores$|restore-|request-)/.test(id) ? "restores" : /^(datasets$|dataset-|source-)/.test(id) ? "datasets" : "";
    if (view) {
      const url = new URL(view, location.href);
      url.search = location.search;
      url.hash = id === view ? "" : location.hash;
      location.replace(url);
      return;
    }
  }

  // A data set has a page of its own now: a link to its row in Data sets (dataset-<namespace>/<name>, or
  // dataset-<cluster>/<namespace>/<name> from the fleet) opens its page.
  if (location.pathname === "/datasets") {
    const parts = fragment().match(/^dataset-(.+)$/)?.[1].split("/") ?? [];
    const cluster = parts.length === 3 ? parts[0] : new URLSearchParams(location.search).get("cluster");
    const [namespace, name] = parts.slice(-2);
    if (parts.length >= 2 && cluster) {
      location.replace("/clusters/" + encodeURIComponent(cluster) + "/namespaces/" + encodeURIComponent(namespace) + "/datasets/" + encodeURIComponent(name));
      return;
    }
  }

  // The Restores list of earlier versions is the Runs now: a link to one restore (restore-<namespace>/<name>, or
  // restore-<cluster>/<namespace>/<name> from the fleet) opens that run's page.
  if (location.pathname === "/runs") {
    const parts = fragment().match(/^restore-(.+)$/)?.[1].split("/") ?? [];
    const cluster = parts.length === 3 ? parts[0] : new URLSearchParams(location.search).get("cluster");
    const [namespace, name] = parts.slice(-2);
    if (parts.length >= 2 && cluster) {
      location.replace("/clusters/" + encodeURIComponent(cluster) + "/namespaces/" + encodeURIComponent(namespace) + "/runs/" + encodeURIComponent(name));
      return;
    }
  }

  // A link to a step of a run (#step-<n>) opens it.
  const opened = () => {
    const step = document.getElementById(fragment());
    if (step?.matches("details.step")) {
      step.open = true;
      step.scrollIntoView({block: "start"});
    }
  };
  opened();
  addEventListener("hashchange", opened);

  // Below 860 px the sidebar is a drawer behind the scope bar's menu button: it opens with focus on the current section over a
  // backdrop that holds the page still, and closes on Escape, the backdrop, or a chosen link, returning focus to the
  // button.
  const toggle = document.querySelector(".menu-toggle");
  const drawer = document.getElementById("sidebar");
  const backdrop = document.querySelector(".drawer-backdrop");
  const closeButton = drawer?.querySelector(".drawer-close");
  if (toggle && drawer && backdrop && closeButton) {
    const background = document.querySelectorAll(".skip, .scopebar, main");
    toggle.hidden = false;
    const open = () => toggle.getAttribute("aria-expanded") === "true";
    const show = expanded => {
      toggle.setAttribute("aria-expanded", String(expanded));
      drawer.classList.toggle("open", expanded);
      backdrop.hidden = closeButton.hidden = !expanded;
      for (const element of background) element.inert = expanded;
      if (expanded) {
        drawer.setAttribute("role", "dialog");
        drawer.setAttribute("aria-label", "Menu");
        drawer.setAttribute("aria-modal", "true");
      } else {
        for (const attribute of ["role", "aria-label", "aria-modal"]) drawer.removeAttribute(attribute);
      }
      document.documentElement.classList.toggle("drawer-open", expanded);
    };
    toggle.addEventListener("click", () => {
      show(!open());
      if (open()) {
        const destination = drawer.querySelector('nav a[aria-current="page"]') ?? drawer.querySelector("nav a");
        destination?.focus();
      }
    });
    const dismiss = () => {
      show(false);
      toggle.focus();
    };
    drawer.addEventListener("keydown", event => {
      if (!open()) return;
      if (event.key === "Escape") {
        dismiss();
      } else if (event.key === "Tab") {
        const controls = drawer.querySelectorAll("a[href], button");
        const first = controls[0], last = controls[controls.length - 1];
        if (event.target === (event.shiftKey ? first : last)) {
          event.preventDefault();
          (event.shiftKey ? last : first).focus();
        }
      }
    });
    closeButton.addEventListener("click", dismiss);
    backdrop.addEventListener("click", dismiss);
    drawer.addEventListener("click", event => { if (open() && event.target.closest("a")) dismiss(); });
    // a window widened past the drawer's width has no drawer to keep open
    matchMedia("(min-width: 860px)").addEventListener("change", event => { if (event.matches) show(false); });
  }

  // The person menu closes when focus or a click moves outside. Escape returns focus to its button. Its appearance
  // is this browser's setting (theme.js); "What may I do?" asks the page's cluster once, when it is opened.
  const person = document.getElementById("person");
  if (person) {
    const button = person.querySelector("summary");
    document.addEventListener("keydown", event => {
      if (event.key !== "Escape" || !person.open) return;
      person.open = false;
      button.focus();
    });
    for (const type of ["click", "focusin"]) {
      document.addEventListener(type, event => { if (person.open && !person.contains(event.target)) person.open = false; });
    }
    const appearance = document.getElementById("appearance");
    appearance.value = document.documentElement.dataset.theme ?? "";
    appearance.addEventListener("change", () => {
      if (appearance.value) document.documentElement.dataset.theme = appearance.value;
      else delete document.documentElement.dataset.theme;
      try { localStorage.setItem("yoink-theme", appearance.value); } catch { /* the choice lasts this page only */ }
    });
    const rights = person.querySelector("details[data-rights]");
    rights?.addEventListener("toggle", async () => {
      const list = rights.querySelector(".rights-list");
      if (!rights.open || list.dataset.asked) return;
      list.dataset.asked = "true";
      const item = (text, allowed) => {
        const li = document.createElement("li");
        if (allowed !== undefined) {
          const pill = document.createElement("span");
          pill.className = "badge " + (allowed ? "ok" : "off");
          pill.textContent = allowed ? "Yes" : "No";
          li.append(pill, " ");
        }
        li.append(text);
        return li;
      };
      try {
        const reply = await fetch(rights.dataset.rights, {cache: "no-store", redirect: "error"});
        if (!reply.ok) throw Error("HTTP " + reply.status);
        list.replaceChildren(...(await reply.json()).map(r => item(r.label, r.allowed)));
      } catch (err) {
        list.replaceChildren(item("The cluster did not answer: " + err.message));
        delete list.dataset.asked;
      }
    });
  }

  // A scope form applies its choice as soon as it changes; its button is for browsers without scripts. A new cluster has
  // namespaces of its own, so choosing one starts with all of them. A new scope opens the page's section's list in it,
  // which keeps the list's other filters.
  // WCAG 3.2.2 On Input: a pointer or a finger applies its choice at once, but arrowing through a closed select with the
  // keyboard only moves the choice; Enter, or leaving the select after a change, applies it.
  // Wire a form's choices to apply at once: a select chosen with the pointer, or with the keyboard on Enter or when focus
  // leaves it after a change; any other field when its change is committed. The forms' buttons are for browsers
  // without scripts.
  function applyOnChoice(form, apply) {
    for (const button of form.querySelectorAll("button[type=submit]")) button.hidden = true;
    let pointer = false;
    const chosen = new Map(Array.from(form.querySelectorAll("select, input:not([type=hidden])"), field => [field, field.value]));
    const commit = field => {
      chosen.set(field, field.value);
      apply(field);
    };
    for (const field of chosen.keys()) {
      if (field.tagName !== "SELECT") {
        field.addEventListener("change", () => { if (field.value !== chosen.get(field)) commit(field); });
        continue;
      }
      field.addEventListener("pointerdown", () => { pointer = true; });
      field.addEventListener("keydown", event => {
        pointer = false;
        if (event.key === "Enter" && field.value !== chosen.get(field)) {
          event.preventDefault();
          commit(field);
        }
      });
      field.addEventListener("blur", () => { if (field.value !== chosen.get(field)) commit(field); });
      field.addEventListener("change", () => { if (pointer) commit(field); });
    }
    form.addEventListener("submit", event => {
      event.preventDefault();
      apply(null);
    });
  }

  for (const disclosure of document.querySelectorAll(".filter-disclosure")) {
    const desktop = matchMedia("(min-width: 860px)");
    const fitFilters = () => {
      disclosure.open = desktop.matches || disclosure.hasAttribute("data-active") || disclosure.contains(document.activeElement);
    };
    fitFilters();
    desktop.addEventListener("change", fitFilters);
    // Once the operator opens or closes the filters, resizing should keep that choice.
    disclosure.querySelector("summary").addEventListener("click", () => desktop.removeEventListener("change", fitFilters), {once: true});
  }

  // A list's filters: the form's fields are the URL's query, empty ones left out.
  const filters = document.querySelector("form[data-filters]");
  if (filters) {
    applyOnChoice(filters, () => {
      const url = new URL(filters.action);
      for (const field of filters.elements) if (field.name && field.value) url.searchParams.set(field.name, field.value);
      location.assign(url);
    });
  }

  // The scope: a new scope opens the page's section's list in it, which keeps the list's other filters. A new cluster
  // has namespaces of its own, so choosing one starts with all of them.
  const form = document.querySelector("form[data-scope]");
  if (!form) return;
  applyOnChoice(form, choice => {
    const url = new URL(form.action);
    // the same list keeps its other filters in the new scope; a data set belongs to its namespace
    if (url.pathname === location.pathname) {
      for (const [key, value] of new URLSearchParams(location.search)) if (!["cluster", "namespace", "dataset"].includes(key)) url.searchParams.set(key, value);
    }
    for (const field of form.elements) {
      if (field.name && field.value && !field.disabled && !(choice?.name === "cluster" && field.name === "namespace")) url.searchParams.set(field.name, field.value);
    }
    location.assign(url);
  });

  // A page limited to one namespace lists only the namespaces of its own records. Load the wider choices of its scope's
  // unlimited listing once, with this browser's credentials; namespaces themselves need no list permission. Never change an
  // open or focused select: Chromium closes the dropdown of a select whose options change. The select carries data-widened
  // once its choices are final, so that a script driving the page knows when to pick.
  const picker = form.querySelector("[data-namespace-picker]");
  if (!picker) return;
  const final = () => {
    if (!picker.hasAttribute("data-widened")) picker.setAttribute("data-widened", "");
  };
  const choices = select => Array.from(select.options, option => [option.value, option.text]);
  let pending;
  function applyChoices() {
    if (!pending) return;
    const value = picker.value;
    picker.replaceChildren(...pending.map(([key, label]) => new Option(label, key)));
    picker.value = value;
    pending = undefined;
    final();
  }
  function updateChoices(wanted) {
    const current = choices(picker);
    if (wanted.length === current.length && wanted.every(([key, label], i) => key === current[i][0] && label === current[i][1])) {
      pending = undefined;
      final();
      return;
    }
    pending = wanted;
    if (document.activeElement !== picker) applyChoices();
  }
  picker.addEventListener("blur", applyChoices);
  if (!picker.value) {
    final();
    if (!picker.disabled) {
      // The unscoped live page already lists all namespaces visible to this caller.
      document.addEventListener("yoink:incoming", event => {
        const other = event.detail.ownerDocument.querySelector("[data-namespace-picker]");
        if (other && !other.disabled) updateChoices(choices(other));
      });
    }
    return;
  }
  async function widen() {
    const url = new URL(form.action);
    const cluster = form.elements.namedItem("cluster");
    if (cluster instanceof HTMLSelectElement && cluster.value) url.searchParams.set("cluster", cluster.value);
    try {
      const reply = await fetch(url, {cache: "no-store", redirect: "error"});
      if (!reply.ok) return final();
      const other = new DOMParser().parseFromString(await reply.text(), "text/html").querySelector("[data-namespace-picker]");
      if (!other) return final();
      const labels = new Map([...choices(other), ...choices(picker)]);
      updateChoices(Array.from(labels.keys()).sort().map(key => [key, labels.get(key)]));
    } catch {
      final(); // the visible choices still work when the wider scope is unavailable
    }
  }
  widen();

  // An action's form, open because its URL names it (?do=), is a modal dialog; leaving it (Escape, or Cancel) leaves its
  // URL too. Without scripts it shows in the page.
  const action = document.querySelector("dialog[data-modal]");
  const point = action?.querySelector("#action-point");
  function showPointTest() {
    const result = point.selectedOptions[0]?.dataset.testResult;
    action.querySelector("#selected-point-test").textContent = result ? "Selected point: " + result + "." : "";
  }
  if (point) showPointTest();
  point?.addEventListener("change", () => {
    showPointTest();
    const warning = action.querySelector("[data-unlisted-point]");
    if (warning) warning.hidden = point.value !== warning.dataset.unlistedPoint;
    for (const arg of action.querySelectorAll("[data-point-format]")) {
      arg.textContent = point.selectedOptions[0].dataset[arg.dataset.pointFormat];
    }
    window.yoinkState.set({point: point.value});
    for (const link of action.querySelectorAll(".choices a")) {
      const url = new URL(link.href);
      url.searchParams.set("point", point.value);
      link.href = url.href;
    }
  });
  if (action instanceof HTMLDialogElement && action.open && typeof action.showModal === "function") {
    action.close();
    action.showModal();
    action.addEventListener("cancel", event => {
      event.preventDefault();
      location.assign(action.dataset.cancel);
    });
  }
})();
