"""An object's page answers first whether all is well and what happens next, in a short summary under its state; the
details follow under their headings, and a long list shows its newest few with a link to all of it, which the URL
keeps."""

from __future__ import annotations

import re
from datetime import datetime
from typing import TYPE_CHECKING

import pytest
from playwright.sync_api import Page, expect

if TYPE_CHECKING:
    from conftest import Console

ORDERS = "/clusters/east/namespaces/shop/datasets/orders"
PAYMENTS_POINT = "/clusters/east/namespaces/shop/datasets/payments/points/20261127t080130z"


def glance(page: Page) -> dict[str, str]:
    """The summary's facts by their names."""
    region = page.get_by_role("region", name="At a glance")
    names = [str(t).strip() for t in region.locator("dt").all_text_contents()]
    values = [" ".join(str(t).split()) for t in region.locator("dd").all_text_contents()]
    return dict(zip(names, values, strict=True))


@pytest.mark.parametrize("tab", ["", "?tab=points", "?tab=runs", "?tab=storage", "?tab=events"])
def test_a_data_sets_summary_says_whether_it_is_ok_and_what_comes_next_on_every_tab(
    page: Page, console: Console, tab: str
) -> None:
    status = console.clusters["east"].find("Backup", "shop", "orders-20261127t1100z")["status"]
    finished = datetime.fromisoformat(status["finishedAt"])
    point_label = f"{finished.day} {finished:%b %H:%M} UTC"
    page.goto(ORDERS + tab)
    facts = glance(page)
    assert list(facts) == ["Newest point", "Next backup", "Last restore test", "Next restore test", "Stored"]
    assert facts["Newest point"].startswith(point_label + " "), facts
    assert re.search(r"ago$", facts["Newest point"]), facts
    assert facts["Next backup"].startswith("in "), facts
    assert facts["Last restore test"].startswith("Passed"), facts
    assert facts["Next restore test"].startswith("in "), facts
    # the binding quota is the storage's problem to name: the namespace's is nearly full
    assert facts["Stored"] == "21 GB Namespace quota shop 92 %", facts
    region = page.get_by_role("region", name="At a glance")
    # each fact leads to its details, one click away
    expect(region.get_by_role("link", name=point_label, exact=True)).to_have_attribute(
        "href", f"{ORDERS}/points/{status['point']['run']}"
    )
    expect(region.get_by_role("link", name="Passed")).to_have_attribute("href", re.compile(r"/runs/orders-test-latest-"))
    # storage is a tab of its own, as its sites and quotas are details
    expect(region.get_by_role("link", name="21 GB")).to_have_attribute("href", ORDERS + "?tab=storage")
    # the summary sits between the state and the tabs, so every tab shows it
    assert page.evaluate(
        "document.querySelector('#state').compareDocumentPosition(document.querySelector('#glance'))"
        " & Node.DOCUMENT_POSITION_FOLLOWING"
    )


def test_a_failing_data_sets_summary_names_its_problem_with_a_link(page: Page) -> None:
    page.goto("/clusters/east/namespaces/shop/datasets/payments")
    state = page.locator("#state")
    expect(state.get_by_role("link", name="The run and its log")).to_be_visible()
    expect(page.get_by_role("region", name="At a glance")).to_be_visible()


def test_the_finished_restores_show_the_newest_few_and_all_on_request(page: Page) -> None:
    page.goto(ORDERS)
    rows = page.locator("#finished-restores tbody tr")
    expect(rows).to_have_count(3)
    more = page.locator("#finished-restores").get_by_role("link", name="Show all 4 finished restores")
    expect(more).to_have_attribute("href", ORDERS + "?show=all#finished-restores")
    more.click()
    page.wait_for_url(re.compile(r"\?show=all#finished-restores$"))
    expect(rows).to_have_count(4)
    fewer = page.locator("#finished-restores").get_by_role("link", name="Show the newest 3")
    expect(fewer).to_have_attribute("href", ORDERS + "#finished-restores")
    # the tabs keep the choice: it is the page's state, and a shared link opens the same
    expect(page.get_by_role("navigation", name="orders").get_by_role("link", name="Runs")).to_have_attribute(
        "href", ORDERS + "?show=all&tab=runs"
    )


def test_a_link_with_an_unknown_show_value_is_refused(page: Page) -> None:
    response = page.goto(ORDERS + "?show=some")
    assert response is not None
    assert response.status == 400


def test_a_points_summary_says_what_it_holds_whether_its_copies_are_there_and_whether_it_restores(page: Page) -> None:
    page.goto(PAYMENTS_POINT)
    facts = glance(page)
    assert list(facts) == ["Data as of", "Captured", "Copies", "Locked until", "Restore"]
    assert facts["Copies"] == "2 of 2 complete", facts
    assert facts["Restore"] == "Possible", facts
    region = page.get_by_role("region", name="At a glance")
    expect(region.get_by_role("link", name="2 of 2 complete")).to_have_attribute("href", "#copies")
    expect(region.get_by_role("link", name="Possible")).to_have_attribute("href", "#restore")


@pytest.mark.parametrize("width", [390, 1920, 2560, 3440])
def test_restore_history_sits_beside_schedules_when_the_screen_has_room(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto(ORDERS)
    backup = page.locator("#backups").bounding_box()
    tests = page.locator("#restore-tests").bounding_box()
    history = page.locator("#finished-restores").bounding_box()
    assert backup is not None
    assert tests is not None
    assert history is not None
    if width >= 2400:
        assert abs(backup["y"] - history["y"]) <= 1
        assert history["x"] >= max(backup["x"] + backup["width"], tests["x"] + tests["width"])
        assert abs(backup["y"] - tests["y"]) <= 1
        assert page.locator("#finished-restores .table-wrap").evaluate("el => el.scrollWidth <= el.clientWidth + 1")
    else:
        assert history["y"] >= max(backup["y"] + backup["height"], tests["y"] + tests["height"])
    assert page.evaluate("document.documentElement.scrollWidth <= document.documentElement.clientWidth")


def test_runs_tab_reaches_retained_history_after_the_cluster_removes_its_runs(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    cluster.remove("Restore", "shop", "orders-test-latest-20261127t1000z")
    cluster.remove("Backup", "shop", "orders-20261127t1100z")
    page.goto(ORDERS + "?tab=runs")
    runs = page.get_by_role("region", name="Runs of orders")
    expect(runs.locator(".empty-state")).to_be_visible()
    history = runs.get_by_role("link", name="Finished restores")
    expect(history).to_have_attribute("href", ORDERS + "#finished-restores")
    history.click()
    expect(page.locator("#finished-restores")).to_be_in_viewport()
    expect(page.locator("#finished-restore-records tbody tr")).to_have_count(3)
