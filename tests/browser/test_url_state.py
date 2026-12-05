"""Every filter lives in the URL: a link copied from one browser shows another browser the same rows in the same order with
the same controls chosen, back and forward restore the filters of their entry, and a value the viewer cannot see is shown
as such instead of falling back to another scope."""

from __future__ import annotations

import re
from typing import TYPE_CHECKING
from urllib.parse import parse_qs, urlsplit

import pytest
from conftest import OPERATOR, open_context, pick
from playwright.sync_api import Browser, Locator, Page, expect

if TYPE_CHECKING:
    from conftest import Console


def subjects(page: Page) -> list[str]:
    found = page.locator("#datasets tbody[data-record]:visible").evaluate_all("rows => rows.map(row => row.dataset.subject)")
    return [str(subject) for subject in found]


def query(url: str) -> dict[str, list[str]]:
    return parse_qs(urlsplit(url).query)


def chip(page: Page, name: str) -> Locator:
    return page.get_by_role("group", name="State").get_by_role("button", name=re.compile(rf"^{name}\b"))


def shared(browser: Browser, console: Console) -> Page:
    """The link opened by someone else: a fresh browser context with the same identity."""
    return open_context(browser, console, OPERATOR).new_page()


def test_the_filters_of_a_cluster_page_are_shared_by_its_url(page: Page, browser: Browser, console: Console) -> None:
    page.goto("/datasets?cluster=east")
    page.get_by_role("searchbox").fill("postgres")
    chip(page, "Failing").click()
    header = page.locator("#datasets thead th", has_text="Data set").get_by_role("button")
    header.click()
    header.click()
    expect(page.locator("#datasets thead th", has_text="Data set")).to_have_attribute("aria-sort", "descending")
    assert query(page.url) == {
        "cluster": ["east"],
        "q": ["postgres"],
        "status": ["fail"],
        "sort": ["name"],
        "order": ["descending"],
    }
    seen = subjects(page)
    assert seen == ["wiki/postgresql", "idp/postgresql"]

    other = shared(browser, console)
    other.goto(page.url)
    assert subjects(other) == seen
    expect(other.get_by_role("searchbox")).to_have_value("postgres")
    expect(chip(other, "Failing")).to_have_attribute("aria-pressed", "true")
    expect(other.locator("#datasets thead th", has_text="Data set")).to_have_attribute("aria-sort", "descending")
    other.context.close()


def test_the_default_filters_stay_out_of_the_url(page: Page) -> None:
    page.goto("/?cluster=east")
    failed = page.get_by_role("region", name="Health").get_by_role("button", name=re.compile("^Failed"))
    failed.click()
    failed.click()
    assert urlsplit(page.url).query == "cluster=east"


def test_the_fleets_scope_and_filters_are_shared_by_its_url(page: Page, browser: Browser, console: Console) -> None:
    page.goto("/datasets?cluster=east&namespace=idp")
    chip(page, "Failing").click()
    assert query(page.url) == {"cluster": ["east"], "namespace": ["idp"], "status": ["fail"]}
    other = shared(browser, console)
    other.goto(page.url)
    expect(other.get_by_role("combobox", name="Cluster")).to_have_value("east")
    expect(other.get_by_role("combobox", name="Namespace")).to_have_value("idp")
    assert subjects(other) == ["idp/postgresql"]
    other.context.close()


def test_a_new_scope_keeps_the_pages_other_filters(page: Page) -> None:
    page.goto("/?cluster=east&health=failed")
    pick(page.get_by_role("combobox", name="Namespace"), "idp")
    page.wait_for_url(re.compile(r"namespace=idp"))
    assert query(page.url) == {"cluster": ["east"], "namespace": ["idp"], "health": ["failed"]}


def test_back_and_forward_restore_the_filters_of_their_entry(page: Page) -> None:
    page.goto("/datasets?cluster=east")
    failed = chip(page, "Failing")
    failed.click()
    menu = page.get_by_role("navigation", name="Main navigation")
    menu.get_by_role("link", name="Runs").click()
    menu.get_by_role("link", name="Data sets").click()
    expect(page).to_have_url(re.compile(r"/datasets\?cluster=east$"))
    running = chip(page, "Running now")
    running.click()
    assert query(page.url) == {"cluster": ["east"], "status": ["running"]}
    page.go_back()
    page.go_back()
    expect(page).to_have_url(re.compile(r"status=fail"))
    expect(failed).to_have_attribute("aria-pressed", "true")
    expect(page.locator("#datasets tbody[data-record]:visible")).to_have_count(3)
    page.go_forward()
    page.go_forward()
    expect(running).to_have_attribute("aria-pressed", "true")
    expect(page.locator("#datasets tbody[data-record]:visible")).to_have_count(1)
    assert subjects(page) == ["relay-engine/relay"]


@pytest.mark.parametrize("cluster", ["nowhere", "east"])
def test_unread_cluster_inventory_does_not_label_the_namespace_empty(page: Page, console: Console, cluster: str) -> None:
    console.clusters["east"].unavailable.update({"datasets", "recoverypoints"})
    page.goto(f"/points?cluster={cluster}&namespace=shop")
    scope = page.get_by_role("region", name="Scope")
    picker = scope.get_by_role("combobox", name="Namespace")
    expect(picker).to_have_value("shop")
    expect(picker.locator("option:checked")).to_have_text("shop")
    expect(scope).not_to_contain_text("holds no records")
    if cluster == "nowhere":
        expect(scope).to_contain_text("which this console does not have")
    else:
        expect(page.get_by_role("main")).to_contain_text("The archive API does not answer")


def test_a_namespace_without_visible_records_is_shown_as_such(page: Page) -> None:
    page.goto("/datasets?cluster=east&namespace=nosuch")
    picker = page.get_by_role("combobox", name="Namespace")
    expect(picker).to_have_value("nosuch")
    expect(picker.locator("option:checked")).to_contain_text("no records you can read")
    expect(page.get_by_role("region", name="Scope")).to_contain_text("nosuch")
    expect(page.locator("#datasets tbody[data-record]")).to_have_count(0)


def test_an_unknown_filter_value_is_reported(page: Page) -> None:
    page.goto("/datasets?cluster=east&status=bogus&sort=nonsense")
    notice = page.get_by_role("region", name="Scope").locator(".state-notice")
    expect(notice).to_contain_text("bogus")
    expect(notice).to_contain_text("nonsense")


def test_editing_one_filter_preserves_unknown_values_in_the_link(page: Page) -> None:
    page.goto("/datasets?cluster=east&tier=T9&status=bogus&sort=nonsense")
    search = page.get_by_role("searchbox", name="Search")
    search.fill("shop")
    expected = {"cluster": ["east"], "tier": ["T9"], "status": ["bogus"], "sort": ["nonsense"], "q": ["shop"]}
    # the search writes the link once its input settles
    page.wait_for_url(lambda url: query(url) == expected)
    page.reload()
    notice = page.locator(".state-notice")
    for value in ("T9", "bogus", "nonsense"):
        expect(notice).to_contain_text(value)
    tier = page.get_by_role("combobox", name="Tier")
    pick(tier, "T2")
    expect(notice).not_to_contain_text("T9")
    expect(tier.locator('option[value="T9"]')).to_have_count(0)
    page.get_by_role("button", name="Clear filters").click()
    page.wait_for_url(lambda url: query(url) == {"cluster": ["east"], "sort": ["nonsense"]})
    expect(notice).to_contain_text("nonsense")
