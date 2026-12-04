"""How the console shows times and states: relative times in words that change once a minute, the exact instant on
hover, running durations that count on in their element alone, and every state in the one pill of its tone."""

from __future__ import annotations

import json
import re
from datetime import datetime

from conftest import BACKUP_OPERATOR, OPERATOR, ROOT, Console, open_context
from playwright.sync_api import Browser, Page, expect

VECTORS = json.loads((ROOT / "internal" / "web" / "testdata" / "relative-times.json").read_text(encoding="utf-8"))
EXACT = re.compile(r"^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} UTC$")
SECONDS = re.compile(r"\d+ s\b|\bseconds?\b")

# times added to the page outside main, which a reading of the page never replaces
ADD_TIMES = """([at, offsets]) => {
  const box = document.createElement("div");
  box.id = "probe";
  for (const seconds of offsets) {
    const time = document.createElement("time");
    time.dataset.rel = "";
    time.dateTime = new Date(at - seconds * 1000).toISOString();
    box.append(time);
  }
  document.body.append(box);
}"""


def test_the_page_says_every_relative_time_in_the_servers_words(page: Page) -> None:
    now = datetime.fromisoformat(VECTORS["now"])
    page.clock.pause_at(now)
    page.goto("/?cluster=east")
    offsets = [seconds for seconds, _ in VECTORS["cases"]]
    # each time is set one second after now: the page's next tick, one second on, shows it at its case's distance
    page.evaluate(ADD_TIMES, [now.timestamp() * 1000 + 1000, offsets])
    page.clock.run_for(1000)
    shown = page.locator("#probe time").all_text_contents()
    assert shown == [words for _, words in VECTORS["cases"]]


def test_a_relative_time_changes_once_a_minute(page: Page) -> None:
    now = datetime.fromisoformat(VECTORS["now"])
    page.clock.pause_at(now)
    page.goto("/?cluster=east")
    page.evaluate(ADD_TIMES, [now.timestamp() * 1000, [30]])
    time = page.locator("#probe time")
    # the page ticks every second, so each check stands a second off a minute's turn: 59, 61, 119 and 121 s old
    for seconds, words in [(29, "less than a minute ago"), (2, "1 minute ago"), (58, "1 minute ago"), (2, "2 minutes ago")]:
        page.clock.run_for(seconds * 1000)
        expect(time).to_have_text(words)


def test_every_time_names_its_exact_instant_and_counts_no_seconds(page: Page) -> None:
    for path in ["/runs", "/clusters/east/namespaces/shop/datasets/orders", "/switchovers"]:
        page.goto(path)
        times = page.locator("time[data-rel]")
        assert times.count() > 0, path
        for time in times.all():
            assert EXACT.match(time.get_attribute("title") or ""), f"{path}: {time.get_attribute('title')}"
            assert re.match(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$", time.get_attribute("datetime") or "")
            assert not SECONDS.search(time.text_content() or ""), f"{path}: {time.text_content()}"


def test_a_running_duration_counts_on_in_its_element_without_reading_the_page(browser: Browser, console: Console) -> None:
    context = open_context(browser, console, BACKUP_OPERATOR)
    page = context.new_page()
    page.clock.install()
    page.goto("/clusters/east/namespaces/relay-engine/runs/relay-backup-29929558")
    took = page.locator("#main .banner time[data-elapsed]")
    expect(took).to_have_text(re.compile(r"^\d+ (min \d+ )?s$"))
    reads: list[str] = []
    page.on("request", lambda request: reads.append(request.url) if request.resource_type == "fetch" else None)
    before = took.text_content()
    page.clock.run_for(2000)
    expect(took).not_to_have_text(before or "")
    assert reads == [], "the duration counts on without reading the page again"
    context.close()


def test_every_finished_restore_shows_its_outcome_in_the_pill_of_its_tone(page: Page) -> None:
    page.goto("/clusters/east/namespaces/shop/datasets/orders?show=all")
    outcomes = page.locator("#finished-restores td[data-label=Outcome] .badge")
    expect(outcomes).to_have_count(4)
    tones = {(badge.text_content(), (badge.get_attribute("class") or "").split()[-1]) for badge in outcomes.all()}
    assert tones == {("Passed", "ok"), ("Succeeded", "ok"), ("Failed", "fail"), ("Aborted", "fail")}
    # newest first, like every other list of runs
    first = page.locator("#finished-restores tbody tr").first
    expect(first).to_contain_text("orders-test-latest-20261127t1000z")


def test_a_pill_on_a_banner_stands_out_from_it(page: Page) -> None:
    page.goto("/clusters/east/namespaces/shop/datasets/payments")
    banner = page.locator("#state")
    pill = banner.locator(".badge")
    background = pill.evaluate("e => getComputedStyle(e).backgroundColor")
    assert background != banner.evaluate("e => getComputedStyle(e).backgroundColor")


def test_a_time_a_week_away_shows_its_date_once(page: Page) -> None:
    page.goto("/clusters/east/namespaces/shop/datasets/orders?show=all")
    row = page.locator("#finished-restores tbody tr", has_text="orders-test-20261120t1000z")
    expect(row.locator("time[data-dated]")).to_have_text(re.compile(r"^\d{1,2} [A-Z][a-z]{2} \d{4}$"))
    stamp = row.locator("time[data-dated]").get_attribute("datetime")
    assert stamp is not None
    clock = datetime.fromisoformat(stamp).strftime("%H:%M UTC")
    expect(row.locator(".at")).to_be_visible()
    assert row.locator(".at").inner_text().removeprefix("· ").strip() == clock
    recent = page.locator("#finished-restores tbody tr", has_text="orders-test-20261126t1000z")
    expect(recent.locator(".at")).to_be_visible()


def test_a_failure_the_platform_gave_only_a_code_reads_as_a_sentence_with_its_code(page: Page) -> None:
    page.goto("/runs?cluster=east&namespace=wiki")
    cause = page.locator("tr", has_text="postgresql-drill-20261126").locator(".cause")
    expect(cause).to_have_text("The checks of the restored data failed. VerifyFailed")
    expect(cause.locator("code")).to_have_text("VerifyFailed")


def test_a_finished_restore_links_its_run_while_the_cluster_has_it(page: Page) -> None:
    page.goto("/clusters/east/namespaces/shop/datasets/orders")
    table = page.locator("#finished-restores")
    expect(table.get_by_role("link", name="orders-test-latest-20261127t1000z")).to_have_attribute(
        "href", "/clusters/east/namespaces/shop/runs/orders-test-latest-20261127t1000z"
    )
    expect(table.get_by_role("link", name="orders-test-20261126t1000z")).to_have_count(0)


def test_a_switchover_links_the_points_it_took(page: Page) -> None:
    page.goto("/clusters/east/switchovers/20261127t090000z-m4x2")
    point = page.locator("#points").get_by_role("link", name="sha256:4f1d0c2a9b8e")
    expect(point).to_have_attribute("title", "sha256:4f1d0c2a9b8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6c5b4a392817065f4e")
    # the provision phase's only step was undone by the rollback: it did not succeed
    expect(page.locator("#phase-provision .badge")).to_have_text("Undone")
    point.click()
    expect(page).to_have_url(re.compile(r"/clusters/east/namespaces/shop/datasets/payments/points/20261127t080130z$"))


def test_a_phones_scope_bar_is_one_row(browser: Browser, console: Console) -> None:
    context = open_context(browser, console, OPERATOR, 390, 844)
    page = context.new_page()
    page.goto("/datasets")
    bar = page.get_by_role("region", name="Scope")
    person = page.locator("#person > summary")
    expect(person).to_have_accessible_name(re.compile(r"Signed in as oidc:operator"))
    controls = [person, bar.get_by_role("combobox", name="Cluster"), bar.get_by_role("combobox", name="Namespace")]
    boxes = [control.bounding_box() for control in controls]
    tops = {round(box["y"]) for box in boxes if box}
    assert len(tops) == 1, f"the scope bar wraps: {tops}"
    box = person.bounding_box()
    assert box
    assert box["x"] + box["width"] <= 390
    context.close()


def test_restore_history_exposes_full_point_ids_on_demand(page: Page, console: Console) -> None:
    page.set_viewport_size({"width": 390, "height": 844})
    url = "/clusters/east/namespaces/shop/datasets/orders"
    page.goto(url)
    history = page.locator("#finished-restores")
    toggle = history.get_by_role("checkbox", name="Show full point IDs")
    expect(toggle).to_be_hidden()
    cluster = console.clusters["east"]
    status = cluster.find("DataSet", "shop", "orders")["status"]
    sealed = cluster.find("Backup", "shop", "orders-20261127t1100z")["status"]["point"]
    digest = sealed["id"]
    cluster.remove("Restore", "shop", status["restores"][-1]["restore"])
    restores = [*status["restores"][:-1], {**status["restores"][-1], "point": digest}]
    cluster.update("DataSet", "shop", "orders", {"status": {**status, "restores": restores}})
    page.reload()
    point = history.locator("tbody tr").first.locator("td[data-label=Point] code")
    link = point.get_by_role("link")
    expect(link).to_have_attribute("href", f"{url}/points/{sealed['run']}")
    expect(point).to_have_text(digest[:19], use_inner_text=True)
    toggle.focus()
    page.keyboard.press("Space")
    expect(point).to_have_text(digest, use_inner_text=True)
    toggle.uncheck()
    page.emulate_media(media="print")
    expect(point).to_have_text(digest, use_inner_text=True)
