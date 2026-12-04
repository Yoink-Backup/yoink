// The records of a view: the overview's health tiles and the Data sets list's state chips filter its data sets (and only
// those), as do the list's tier and kind selects, the column headers sort the data set table, the search box narrows the
// records, and a link to a record shows its row.
// The records are the children marked data-record of a list marked data-records (datasets, or the overview's restores):
// the overview's attention list, or the Data sets table. The server orders the data sets problems first and computes every record; this
// script only shows, hides and reorders them. Live updates shape the incoming records like the shown ones before they are
// patched in, which keeps the filter and the order.
(() => {
  "use strict";
  document.documentElement.classList.add("js");
  // live updates replace the lists, so they are looked up every time
  const lists = (root = document) => Array.from(root.matches?.("[data-records]") ? [root] : root.querySelectorAll("[data-records]"));
  if (!lists().length) return;
  // the tiles or chips: the record attribute they filter by is their group's key (health on the overview, status on the list)
  const group = document.querySelector("[data-filter-key]");
  const filterKey = group?.dataset.filterKey ?? "health";
  const tiles = Array.from(group?.querySelectorAll("[data-filter]") ?? []);
  // the list's selects, each matching its record attribute (tier, kind) exactly
  const selects = Array.from(document.querySelectorAll("select[data-filter-field]"));
  const query = document.getElementById("record-query");
  const disclosure = document.getElementById("dataset-filters");
  const filterSummary = document.getElementById("dataset-filter-summary");
  const clear = document.getElementById("clear-filters");
  const result = document.getElementById("filter-result");
  const counter = document.querySelector("[data-record-count]");
  const sortable = document.querySelectorAll("th[data-sort]").length > 0;
  // the records shown when the person last filtered: a live update never takes one away under them, it stays, dimmed,
  // until they filter again or leave
  let stay = new Set();
  // the filters, the sort and the search live in the URL (navigation.js yoinkState)
  const state = window.yoinkState;
  if (tiles.length) state.declare(filterKey, "", tiles.map(tile => tile.dataset.filter));
  if (sortable) {
    state.declare("sort", "health", Array.from(document.querySelectorAll("th[data-sort]"), th => th.dataset.sort));
    state.declare("order", "ascending", ["ascending", "descending"]);
  }
  if (query) state.declare("q");
  let filter = "", sort = {key: "health", direction: "ascending"}, sorting = false;
  const fields = {};
  const choices = select => Array.from(select.querySelectorAll("option:not([data-unknown])"), option => option.value).filter(Boolean);
  function loadSelect(select) {
    const key = select.dataset.filterField;
    state.declare(key, "", choices(select));
    fields[key] = state.get(key);
    // A value the link names that the list does not know stays chosen, as such, and filters nothing.
    const named = new URLSearchParams(location.search).get(key) ?? "";
    select.querySelector("option[data-unknown]")?.remove();
    if (named && !fields[key]) {
      const option = new Option(named + " (unknown)", named);
      option.dataset.unknown = "";
      select.append(option);
    }
    select.value = fields[key] || named;
  }
  function markActiveFilters() {
    if (!filterSummary) return false;
    const chip = tiles.find(tile => tile.dataset.filter === filter);
    const labels = [chip?.querySelector("[data-filter-label]")?.textContent,
      ...selects.filter(select => select.value).map(select => select.selectedOptions[0].textContent)].filter(Boolean);
    const text = labels.length ? " · " + labels.join(" · ") : "";
    if (filterSummary.textContent !== text) filterSummary.textContent = text;
    disclosure.toggleAttribute("data-active", Boolean(text));
    return Boolean(text);
  }
  function load() {
    if (tiles.length) filter = state.get(filterKey);
    for (const select of selects) loadSelect(select);
    if (sortable) sort = {key: state.get("sort"), direction: state.get("order")};
    if (query) query.value = state.get("q");
    if (markActiveFilters() && disclosure) disclosure.open = true;
  }
  load();
  // the filters work with scripts only, so they show only then
  for (const box of document.querySelectorAll("#record-filter, .list-filters")) box.hidden = false;

  const records = list => Array.from(list.children).filter(child => child.matches("[data-record]:not(.gone)"));
  // a record's identity across live updates: its list, cluster, id, UID and subject, as the same namespace/name can be a
  // data set and a restore, or a data set in two clusters
  const key = record => [record.parentElement?.dataset.records, record.dataset.cluster || "", record.id, record.dataset.uid || "", record.dataset.subject].join("\n");

  // These columns start newest or largest first. The URL's order toggles that default.
  const descendingFirst = new Set(["backup", "point", "stored"]);

  function compare(a, b) {
    const field = "sort" + sort.key[0].toUpperCase() + sort.key.slice(1);
    const x = a.dataset[field] ?? "", y = b.dataset[field] ?? "";
    const reverse = descendingFirst.has(sort.key);
    const numeric = sort.key === "health" || reverse;
    let order = numeric ? Number(x) - Number(y) : x.localeCompare(y);
    if (reverse) order = -order;
    if (!order) order = (Number(a.dataset.sortHealth) - Number(b.dataset.sortHealth)) || (a.dataset.sortCluster ?? "").localeCompare(b.dataset.sortCluster ?? "") || a.dataset.sortName.localeCompare(b.dataset.sortName);
    return sort.direction === "ascending" ? order : -order;
  }

  // Filter and order the records of the lists in root as the page shows them: the live page, or a part a live
  // update is about to put in its place, so that an unchanged part compares equal and stays.
  function shape(root) {
    const summary = {total: 0, matching: 0, retained: 0, counts: {}};
    if (!root) return summary;
    const term = query?.value.trim().toLowerCase() ?? "";
    for (const list of lists(root)) {
      const kind = list.dataset.records;
      const all = records(list);
      for (const record of all) {
        const keys = (record.dataset[filterKey] || "").split(" ").filter(Boolean);
        if (kind === "datasets") for (const key of keys) summary.counts[key] = (summary.counts[key] || 0) + 1;
        const names = (record.dataset.subject + " " + (record.dataset.related || "")).toLowerCase();
        // the tiles, chips and selects filter only data sets
        const chosen = Object.entries(fields).every(([field, value]) => !value || kind !== "datasets" || record.dataset[field] === value);
        const matches = !((filter && kind === "datasets" && !keys.includes(filter)) || !chosen || !names.includes(term));
        const hidden = !matches && !stay.has(key(record));
        if (record.hidden !== hidden) record.hidden = hidden;
        record.classList.toggle("unmatched", !matches && !hidden);
        if (kind === "datasets") {
          if (matches) summary.matching++;
          else if (!hidden) summary.retained++;
        }
      }
      if (kind === "datasets") {
        summary.total += all.length;
        // a list the person points at or works in keeps its order until they leave it (live.js)
        const held = root === document && list.matches(":hover, :focus-within") && !sorting;
        const ordered = all.slice().sort(compare);
        if (!held && ordered.some((record, i) => record !== all[i])) for (const record of ordered) list.append(record);
        const descending = descendingFirst.has(sort.key) !== (sort.direction === "descending");
        for (const th of list.querySelectorAll("th[data-sort]")) {
          if (th.dataset.sort === sort.key) th.setAttribute("aria-sort", descending ? "descending" : "ascending");
          else th.removeAttribute("aria-sort");
        }
      }
    }
    return summary;
  }

  function fragment() {
    try { return decodeURIComponent(location.hash.slice(1)); } catch { return ""; }
  }

  // A link names a record of a view by its fragment: the record's row, or an element in it.
  function linked() {
    const anchor = document.getElementById(fragment());
    return anchor?.closest("[data-record]") ?? null;
  }

  // A record the link names that this view does not hold, such as a data set that is gone.
  function locate() {
    const notice = document.getElementById("record-location");
    if (!notice) return;
    const missing = /^(dataset|source)-/.test(fragment()) && !linked();
    const message = missing ? "The linked record is no longer in this view." : "";
    if (notice.textContent !== message) notice.textContent = message;
    notice.hidden = !missing;
  }

  // apply shows the records as the filters say; refilter is the person's new filter, which starts what stays anew
  function refilter() {
    stay = new Set();
    apply();
    stay = new Set(lists().flatMap(records).filter(record => !record.hidden).map(key));
  }

  function apply() {
    markActiveFilters();
    const {total, matching, retained, counts} = shape(document);
    for (const tile of tiles) {
      const count = String(counts[tile.dataset.filter] || 0);
      const label = tile.querySelector("[data-count]");
      if (label.textContent !== count) label.textContent = count;
      tile.toggleAttribute("data-zero", count === "0");
      tile.setAttribute("aria-pressed", String(tile.dataset.filter === filter));
    }
    // the view's own records are its data sets; the overview's restores only follow the search
    const filtering = Boolean(filter || query?.value.trim() || Object.values(fields).some(Boolean));
    let message = filtering && total ? (matching ? matching + " of " + total + " data sets" : "No matching data sets.") : "";
    if (retained) {
      if (matching) message += ".";
      message += retained === 1 ? " 1 previous match is still shown." : " " + retained + " previous matches are still shown.";
    }
    if (result && result.textContent !== message) result.textContent = message;
    if (clear) {
      const params = new URLSearchParams(location.search);
      clear.hidden = !filtering && !params.get(filterKey) && !selects.some(select => params.get(select.dataset.filterField));
    }
    if (counter) {
      const text = total + " data sets";
      if (counter.textContent !== text) counter.textContent = text;
    }
    locate();
  }

  function clearFilters() {
    const values = Object.fromEntries(selects.map(select => [select.dataset.filterField, ""]));
    if (tiles.length) values[filterKey] = "";
    if (query) values.q = "";
    state.set(values);
    load();
    refilter();
  }

  // Show the record a link names, even when the filters hid it, and bring it into view.
  function reveal() {
    refilter();
    const record = linked();
    if (record) {
      if (record.hidden) clearFilters();
      record.querySelector("a[href]")?.focus({preventScroll: true});
      record.scrollIntoView({block: "start"});
    }
    const notice = document.getElementById("record-location");
    if (!record && notice && !notice.hidden) notice.focus();
  }

  for (const tile of tiles) {
    tile.addEventListener("click", () => {
      filter = filter === tile.dataset.filter ? "" : tile.dataset.filter;
      state.set({[filterKey]: filter});
      refilter();
    });
  }
  query?.addEventListener("input", () => { state.set({q: query.value.trim()}); refilter(); });
  // a select applies at once
  for (const select of selects) {
    // Keep an open picker stable. On blur, apply the most recent choices the stream supplied.
    let pending;
    const refresh = () => {
      if (!pending) return;
      const current = choices(select);
      if (current.length !== pending.length || current.some((value, i) => value !== pending[i])) {
        const previous = fields[select.dataset.filterField];
        select.replaceChildren(select.options[0], ...pending.map(value => new Option(value, value)));
        loadSelect(select);
        if (fields[select.dataset.filterField] !== previous) stay.clear();
      }
      pending = undefined;
    };
    document.addEventListener("yoink:incoming", event => {
      const next = event.detail.querySelector("#" + select.id);
      if (!next) return;
      pending = choices(next);
      if (document.activeElement !== select) refresh();
    });
    select.addEventListener("blur", () => {
      if (!pending) return;
      refresh();
      apply();
    });
    select.addEventListener("change", () => {
      const key = select.dataset.filterField;
      fields[key] = select.value;
      state.set({[key]: select.value});
      select.querySelector("option[data-unknown]")?.remove();
      refilter();
    });
  }
  state.listen(() => { load(); refilter(); });
  clear?.addEventListener("click", () => {
    const focusTarget = query ?? tiles.find(tile => tile.dataset.filter === filter) ?? tiles[0];
    clearFilters();
    focusTarget?.focus();
  });
  document.addEventListener("click", event => {
    const header = event.target.closest("th[data-sort] button");
    if (header) {
      const next = header.parentElement.dataset.sort;
      sort = {key: next, direction: sort.key === next && sort.direction === "ascending" ? "descending" : "ascending"};
      state.set({sort: sort.key, order: sort.direction});
      sorting = true; // the person's own sort reorders the list they are in
      apply();
      sorting = false;
      return;
    }
  });
  addEventListener("hashchange", reveal);

  // a live update (live.js): the incoming page is shaped like this one before it is patched in, then counted
  document.addEventListener("yoink:incoming", event => shape(event.detail));
  document.addEventListener("yoink:updated", apply);
  reveal();
})();
