"""The live-update model: one server-sent event stream per page view, changes patched in place without moving the reader,
a pill in the scope bar only after 5 s without the stream, and a deliberate close when the page is left."""

from __future__ import annotations

import re
import time

import pytest
from conftest import Console, following, set_backup_phase
from playwright.sync_api import Page, Route, expect

INTERRUPTED = "Live updates interrupted · retrying"


def finish_relays_backup(console: Console) -> None:
    set_backup_phase(console.clusters["east"], "relay-engine", "relay", "Succeeded")


def test_a_page_opens_one_stream_scoped_like_itself(page: Page) -> None:
    streams: list[str] = []
    page.on("request", lambda request: streams.append(request.url) if "/events" in request.url else None)
    page.goto("/datasets?cluster=east&namespace=relay-engine")
    following(page)
    assert len(streams) == 1
    assert "cluster=east" in streams[0]
    assert "namespace=relay-engine" in streams[0]
    assert "since=east.datasets." in streams[0], "the stream starts where the page was read"


def test_a_change_is_patched_in_place_and_keeps_scroll_and_focus(page: Page, console: Console) -> None:
    page.set_viewport_size({"width": 1280, "height": 500})
    page.goto("/datasets?cluster=east")
    following(page)
    record = page.locator('tbody[data-subject="relay-engine/relay"]')
    link = record.get_by_role("link", name="relay", exact=True)
    link.focus()
    page.evaluate("window.scrollTo(0, 300)")
    record.evaluate("element => { element.marked = true; }")
    finish_relays_backup(console)
    expect(record.locator('td[data-label="Last backup"] .badge')).to_have_text("Succeeded")
    assert record.evaluate("element => element.marked === true"), "the row is the same element, patched"
    expect(link).to_be_focused()
    assert page.evaluate("window.scrollY") == 300


def test_an_outcome_is_announced_once(page: Page, console: Console) -> None:
    page.goto("/datasets?cluster=east")
    following(page)
    finish_relays_backup(console)
    announcer = page.locator("#live-announce")
    expect(announcer).to_have_text(re.compile(r"Backup relay-engine/relay · Succeeded"))


def test_no_pill_while_the_stream_recovers_within_5_s(page: Page, console: Console) -> None:
    page.goto("/?cluster=east")
    following(page)
    console.stop()
    expect(page.locator("html")).to_have_attribute("data-live", "down")
    page.wait_for_timeout(1500)
    console.start()
    following(page)
    page.wait_for_timeout(4000)
    expect(page.locator("#live-pill")).to_be_hidden()


def test_after_5_s_without_the_stream_one_pill_says_so_and_goes_on_reconnect(page: Page, console: Console) -> None:
    page.goto("/?cluster=east")
    following(page)
    # the stream ends as soon as the server is told to stop, before it has finished stopping: count from then
    started = time.monotonic()
    console.stop()
    pill = page.get_by_role("region", name="Scope").get_by_text(INTERRUPTED)
    expect(pill).to_be_visible(timeout=10000)
    assert time.monotonic() - started >= 4.5, "the pill waits 5 s"
    expect(page.locator("#live-pill")).to_have_count(1)
    # while interrupted, relative times stop counting
    clock = page.locator("time[data-rel]").first
    shown = clock.text_content()
    page.wait_for_timeout(2100)
    assert clock.text_content() == shown
    finish_relays_backup(console)
    console.start()
    expect(pill).to_be_hidden(timeout=20000)
    # the page resynced: the change made while it was interrupted is there
    expect(page.locator('#attention [data-subject="relay-engine/relay"]')).to_have_count(0)


# Every text the scope bar's notices show, kept in the tab's session storage across navigations.
RECORD_STATES = """
new MutationObserver(() => {
  const shown = Array.from(document.querySelectorAll("#live-pill:not([hidden]), .fleet-cluster .badge"), node => node.textContent.trim());
  const log = JSON.parse(sessionStorage.getItem("states") || "[]");
  for (const text of shown) if (text && log.at(-1) !== text) log.push(text);
  sessionStorage.setItem("states", JSON.stringify(log));
}).observe(document, {subtree: true, childList: true, characterData: true, attributes: true});
"""


@pytest.mark.parametrize(
    ("start", "link"),
    [
        ("/", "/?cluster=east"),
        ("/?cluster=east", "/runs?cluster=east&namespace=idp"),
        ("/runs?cluster=east&namespace=relay-engine", "/datasets?cluster=east"),
        ("/datasets", "/runs"),
        ("/runs?cluster=east&namespace=idp", "/clusters/east/namespaces/idp/runs/postgresql-beside-20261127"),
    ],
)
def test_leaving_a_page_never_reports_its_updates_as_interrupted(page: Page, start: str, link: str) -> None:
    # Leaving a page closes its stream; that is no outage, so nothing may say so on the way out, however slow the next page.
    page.add_init_script(RECORD_STATES)
    page.goto(start)
    following(page)

    def slow(route: Route) -> None:
        # only the way to the next page is slow: the page's own re-read of that URL once it arrived (live.js) must not
        # wait, or its handler outlives the test and fails the next one on its worker
        if route.request.is_navigation_request():
            page.wait_for_timeout(6500)
        route.continue_()

    page.route(re.compile(r".*" + re.escape(link) + r"$"), slow)
    page.evaluate("href => { const a = document.createElement('a'); a.href = href; document.body.append(a); a.click(); }", link)
    page.wait_for_url("**" + link, timeout=15000)
    following(page)
    states = page.evaluate("JSON.parse(sessionStorage.getItem('states') || '[]')")
    assert not [s for s in states if re.search("unavailable|interrupted|Reconnecting", s)], states


def test_a_list_under_the_pointer_keeps_its_order_until_the_pointer_leaves(page: Page, console: Console) -> None:
    page.goto("/datasets?cluster=east")
    following(page)
    first = page.locator("#datasets tbody[data-record]").first
    subject = first.get_attribute("data-subject")
    first.hover()
    # the failing data set recovers: it would move down, problems first
    namespace, name = (subject or "").split("/")
    set_backup_phase(console.clusters["east"], namespace, name, "Succeeded")
    expect(first.locator('td[data-label="Last backup"] .badge')).to_have_text("Succeeded")
    assert page.locator("#datasets tbody[data-record]").first.get_attribute("data-subject") == subject
    page.mouse.move(5, 5)
    expect(page.locator("#datasets tbody[data-record]").first).not_to_have_attribute("data-subject", subject or "")


def test_a_runs_page_follows_its_run(page: Page, console: Console) -> None:
    page.goto("/clusters/east/namespaces/relay-engine/runs/relay-backup-29929558")
    following(page)
    outcome = page.locator(".banner .badge")
    expect(outcome).to_have_text("Running")
    set_backup_phase(console.clusters["east"], "relay-engine", "relay", "Succeeded")
    expect(outcome).to_have_text("Succeeded")


@pytest.mark.parametrize(
    ("status", "words"), [(404, "This is no longer in the cluster"), (403, "You may no longer read this page")]
)
def test_a_page_that_is_gone_or_denied_says_so_once_instead_of_retrying(
    page: Page, console: Console, status: int, words: str
) -> None:
    page.goto("/datasets?cluster=east")
    following(page)
    page.route("**/datasets?cluster=east", lambda route: route.fulfill(status=status, body="gone", content_type="text/plain"))
    finish_relays_backup(console)
    pill = page.locator("#live-pill")
    expect(pill).to_contain_text(words)
    expect(page.locator("html")).to_have_attribute("data-live", "open")
    page.wait_for_timeout(3000)
    expect(pill).to_contain_text(words)


def test_html_server_error_keeps_the_live_view_and_retries(page: Page, console: Console) -> None:
    url = "/datasets?cluster=east"
    page.goto(url)
    following(page)
    backup = page.locator('tbody[data-subject="relay-engine/relay"] td[data-label="Last backup"] .badge')
    expect(backup).to_have_text("Running")
    outage = True

    def refresh(route: Route) -> None:
        if outage:
            route.fulfill(status=502, content_type="text/html", body="<main><h1>Cluster unavailable</h1></main>")
        else:
            route.continue_()

    page.route("**" + url, refresh)
    finish_relays_backup(console)
    pill = page.locator("#live-pill")
    expect(pill).to_be_visible(timeout=10000)
    expect(backup).to_have_text("Running")
    outage = False
    expect(backup).to_have_text("Succeeded", timeout=20000)
    expect(pill).to_be_hidden()


def test_a_successful_refresh_cancels_the_pending_retry(page: Page, console: Console) -> None:
    url = "/datasets?cluster=east"
    page.clock.pause_at("2026-11-27T12:00:00Z")
    with page.expect_event(
        "requestfinished", predicate=lambda request: request.resource_type == "fetch" and request.url.endswith(url)
    ):
        page.goto(url)
    page.route("**" + url, lambda route: route.fulfill(status=503, body="Unavailable"), times=1)
    with page.expect_response(lambda response: response.status == 503):
        finish_relays_backup(console)
    set_backup_phase(console.clusters["east"], "relay-engine", "relay", "Failed")
    badge = page.locator('tbody[data-subject="relay-engine/relay"] td[data-label="Last backup"] .badge')
    expect(badge).to_have_text("Failed")
    reads: list[str] = []
    page.on("request", lambda request: reads.append(request.url) if request.resource_type == "fetch" else None)
    page.clock.fast_forward(16000)
    assert reads == []
