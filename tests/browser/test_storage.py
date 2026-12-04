"""Sizes and storage quotas: what each recovery point captured and stores per copy, what a data set, a namespace and a
cluster hold per site and repository, and the quotas that apply with the one that binds. A quota takes a colour only
when a person should act."""

from __future__ import annotations

import copy
import re
from typing import TYPE_CHECKING, Any

import pytest
from playwright.sync_api import Page, expect

if TYPE_CHECKING:
    from conftest import Console

PAYMENTS = "/clusters/east/namespaces/shop/datasets/payments"
CARTS = "/clusters/east/namespaces/shop/datasets/carts"
NEWEST = PAYMENTS + "/points/20261127t080130z"
REFUSAL = (
    "namespace shop's quota shop is exceeded (52 GB of 50 GB stored) and refuses new backups. "
    "Nothing is deleted: raise the quota, or wait until stored points expire."
)


def refuse(console: Console) -> None:
    """The shop namespace's quota is exceeded and refuses, as the coordinator records it on carts."""
    cluster = console.clusters["east"]
    status: dict[str, Any] = copy.deepcopy(cluster.find("DataSet", "shop", "carts")["status"])
    for quota in status["storage"]["quotas"]:
        if quota["level"] == "Namespace":
            quota.update(usedBytes=52_000_000_000, state="Exceeded", enforcement="Refuse")
    status["storage"]["captureRefused"] = REFUSAL
    cluster.update("DataSet", "shop", "carts", {"status": status})


def fits(page: Page) -> bool:
    """Whether the page is no wider than its window: nothing scrolls sideways."""
    return bool(page.evaluate("document.documentElement.scrollWidth <= document.documentElement.clientWidth"))


def test_a_point_says_what_it_captured_and_what_each_copy_stores(page: Page) -> None:
    page.goto(NEWEST)
    holds = page.locator("#holds")
    expect(holds.locator("dt", has_text="Captured").locator("+ dd")).to_contain_text("7.3 GB")
    expect(holds.locator("dt", has_text="Stored").locator("+ dd")).to_contain_text("7.8 GB")
    copies = page.locator("#copies tbody tr")
    expect(copies).to_have_count(2)
    expect(copies.first.locator("td[data-label=Stored]")).to_have_text("3.9 GB")
    expect(copies.first.locator("td[data-label='Only this point']")).to_have_text("415 MB")
    # one size for what it captured: its archive's share is said there, not in rows of its own
    expect(holds.locator("dt", has_text="Captured").locator("+ dd")).to_contain_text("5.2 MB of it are the point's archive")
    expect(holds.locator("dt")).to_have_text(["Store", "Data as of", "Captured", "Stored", "ID", "Payload digest"])
    # shared chunks: the page says what each size counts
    expect(page.locator("#copies .note")).to_contain_text("counts every chunk this point needs in full")
    expect(page.locator("#copies .note")).to_contain_text("add up to more than their data set holds")


def test_a_point_without_measured_copies_says_so(page: Page) -> None:
    page.goto("/points?cluster=east&namespace=shop&dataset=orders")
    row = page.locator("tbody tr").first
    expect(row.locator("td[data-label=Stored]")).to_have_text("Not measured")


def test_a_data_set_shows_its_storage_per_location_and_the_quota_that_binds(page: Page) -> None:
    page.goto(PAYMENTS + "?tab=storage")
    storage = page.locator("#storage")
    expect(storage.locator("dt", has_text="Stored").locator("+ dd")).to_contain_text("17 GB")
    expect(storage.locator("dt", has_text="Newest point").locator("+ dd")).to_contain_text("7.3 GB")
    expect(storage.locator("dt", has_text="Projected").locator("+ dd")).to_contain_text("25 GB")
    places = storage.locator("table.storage-places tbody tr")
    expect(places).to_have_count(2)
    expect(places.nth(0).locator("th")).to_have_text("region-a")
    expect(places.nth(0).locator("td[data-label=Stored]")).to_have_text("8.3 GB")
    expect(places.nth(0).locator("td[data-label=Projected]")).to_have_text("12 GB")
    repositories = places.nth(0).locator("td[data-label='By repository'] li")
    expect(repositories).to_have_text(["objects-region-a 6.2 GB", "points-region-a 2.1 GB"])
    quotas = storage.locator(".quota")
    expect(quotas).to_have_count(3)
    cluster, namespace, own = quotas.nth(0), quotas.nth(1), quotas.nth(2)
    expect(cluster.locator("strong")).to_have_text("Cluster quota")
    expect(cluster.locator(".quota-use")).to_have_text("512 GB of 2.0 TB · 25 %")
    # within its limit: no colour, no badge
    expect(cluster).to_have_class("quota off")
    expect(cluster.locator(".badge")).to_have_count(0)
    expect(cluster.locator(".binding")).to_have_count(0)
    # the namespace's is nearly full and has the least room: it binds
    expect(namespace).to_have_class("quota warn")
    expect(namespace.locator(".binding")).to_have_text("binds")
    expect(namespace.locator(".badge")).to_have_text("Nearly full")
    expect(namespace.locator("progress")).to_have_attribute("value", "92")
    expect(namespace.locator(".reason")).to_contain_text("Counts every data set of namespace shop.")
    expect(own.locator("strong")).to_have_text("Its own quota")
    expect(own).to_have_class("quota off")
    # a quota within its limit is drawn in the neutral colour, one that needs a person in the warning's
    neutral = cluster.locator("progress").evaluate("e => getComputedStyle(e).color")
    assert neutral == own.locator("progress").evaluate("e => getComputedStyle(e).color")
    assert neutral != namespace.locator("progress").evaluate("e => getComputedStyle(e).color")


def test_a_data_set_whose_sizes_are_not_recorded_says_so(page: Page) -> None:
    page.goto("/datasets?cluster=west")
    row = page.locator("tbody[data-record]").first
    expect(row.locator("td[data-label=Stored]")).to_have_text("Not measured")
    row.locator("th a").first.click()
    page.get_by_role("navigation", name=re.compile(".")).get_by_role("link", name="Storage").click()
    expect(page.locator("#storage")).to_contain_text("The platform has recorded no sizes for this data set yet")


def test_a_data_set_without_a_quota_is_unlimited(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    status: dict[str, Any] = copy.deepcopy(cluster.find("DataSet", "idp", "postgresql")["status"])
    status["storage"]["quotas"] = []
    cluster.update("DataSet", "idp", "postgresql", {"status": status})
    page.goto("/clusters/east/namespaces/idp/datasets/postgresql?tab=storage")
    expect(page.locator("#storage")).to_contain_text("No storage quota applies: this data set may store without limit.")
    expect(page.locator("#storage .quota")).to_have_count(0)


def test_a_namespaces_list_sums_its_storage_and_shows_its_quota(page: Page) -> None:
    page.goto("/datasets?cluster=east&namespace=shop")
    summary = page.locator("details.storage-summary")
    expect(summary).to_have_count(1)
    # a quota that needs a person opens the summary by itself and is named in its heading
    expect(summary).to_have_attribute("open", "")
    expect(summary.locator(":scope > summary")).to_contain_text("Storage · east")
    expect(summary.locator(":scope > summary")).to_contain_text("46 GB stored")
    expect(summary.locator("summary .badge")).to_have_text("Namespace quota shop: Nearly full")
    places = summary.locator("table.storage-places")
    expect(places).to_be_hidden()
    expect(summary.get_by_text("Namespace quota shop", exact=True)).to_be_visible()
    breakdown = summary.get_by_text("Storage by location and repository", exact=True)
    breakdown.focus()
    page.keyboard.press("Enter")
    expect(places).to_be_visible()
    expect(summary.locator("table.storage-places tbody tr")).to_have_count(2)
    expect(summary.locator("table.storage-places tbody tr").first.locator("td[data-label=Stored]")).to_have_text("23 GB")
    quotas = summary.locator(".quota")
    expect(quotas).to_have_count(2)
    expect(quotas.nth(0).locator("strong")).to_have_text("Cluster quota")
    expect(quotas.nth(1).locator("strong")).to_have_text("Namespace quota shop")
    # the list's own column, with the binding quota where it needs a person
    payments = page.locator('tbody[data-subject="shop/payments"] td[data-label=Stored]')
    expect(payments).to_contain_text("17 GB")
    expect(payments.locator(".badge")).to_have_text("Quota 92 %")
    # largest first
    page.get_by_role("columnheader", name="Stored").get_by_role("button").click()
    expect(page.locator("tbody[data-record]").first).to_have_attribute("data-subject", "shop/orders")


def test_the_fleets_list_shows_each_clusters_storage(page: Page) -> None:
    page.goto("/datasets")
    summaries = page.locator("details.storage-summary")
    expect(summaries).to_have_count(2)
    east = page.locator('details.storage-summary[data-storage="east"]')
    expect(east.locator(":scope > summary")).to_contain_text("48 GB stored")
    # on the fleet a namespace's quota shows only because it needs a person
    expect(east.locator(".quota")).to_have_count(2)
    west = page.locator('details.storage-summary[data-storage="west"]')
    expect(west.locator("summary")).to_contain_text("Not measured yet")
    expect(west).not_to_have_attribute("open", "")


@pytest.mark.parametrize("width", [390, 1920, 2560, 3440])
def test_fleet_storage_comparison_layout(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto("/datasets")
    east = page.locator('details.storage-summary[data-storage="east"]')
    west = page.locator('details.storage-summary[data-storage="west"]')
    east.get_by_text("Storage by location and repository", exact=True).click()
    expect(east.locator("table.storage-places")).to_be_visible()
    first = east.bounding_box()
    second = west.bounding_box()
    assert first is not None
    assert second is not None
    if width >= 2560:
        assert second["x"] >= first["x"] + first["width"]
        assert second["y"] == first["y"]
    else:
        assert second["y"] >= first["y"] + first["height"]
    assert fits(page)


def test_the_overview_shows_only_the_quotas_that_need_a_person(page: Page, console: Console) -> None:
    page.goto("/")
    attention = page.locator(".storage-attention")
    expect(attention).to_have_count(1)
    expect(attention.get_by_role("heading")).to_have_text("Storage quotas · east")
    expect(attention.locator(".quota")).to_have_count(1)
    expect(attention.locator(".quota strong")).to_have_text("Namespace quota shop")
    expect(attention.get_by_role("link")).to_have_attribute("href", "/datasets?cluster=east")
    # once every quota is within its limit, the overview says nothing about storage
    cluster = console.clusters["east"]
    for name in ("payments", "orders", "carts"):
        status: dict[str, Any] = copy.deepcopy(cluster.find("DataSet", "shop", name)["status"])
        for quota in status["storage"]["quotas"]:
            if quota["level"] == "Namespace":
                quota.update(usedBytes=20_000_000_000, projectedBytes=30_000_000_000, state="Ok")
        cluster.update("DataSet", "shop", name, {"status": status})
    page.goto("/")
    expect(page.locator(".storage-attention")).to_have_count(0)


def test_a_quota_that_refuses_backups_fails_the_data_set_and_says_why(page: Page, console: Console) -> None:
    refuse(console)
    page.goto(CARTS)
    state = page.locator("#state")
    expect(state.locator("h2")).to_have_text("Backups refused")
    expect(state).to_contain_text("Namespace shop's quota shop is exceeded")
    expect(state).to_contain_text(REFUSAL[1:])
    page.goto(CARTS + "?tab=storage")
    storage = page.locator("#storage")
    namespace = storage.locator(".quota").nth(1)
    expect(namespace).to_have_class("quota fail")
    expect(namespace.locator(".badge")).to_have_text("Exceeded")
    expect(namespace.locator(".quota-use")).to_have_text("52 GB of 50 GB · 104 %")
    expect(namespace.locator("progress")).to_have_attribute("value", "100")
    expect(namespace.locator(".reason")).to_contain_text("It refuses new backups of every data set of namespace shop")
    # the list counts it among the failed
    page.goto("/datasets?cluster=east&namespace=shop")
    carts = page.locator('tbody[data-subject="shop/carts"]')
    expect(carts.locator("td[data-label=State] .badge")).to_have_text("Backups refused")
    expect(carts.locator("td[data-label=Stored] .badge")).to_have_text("Quota 104 %")


def test_the_storage_views_fit_a_phone(phone: Page, console: Console) -> None:
    refuse(console)
    for path in (
        PAYMENTS,
        PAYMENTS + "?tab=storage",
        CARTS,
        NEWEST,
        PAYMENTS + "?tab=points",
        "/datasets?cluster=east&namespace=shop",
        "/datasets",
        "/",
    ):
        phone.goto(path)
        assert fits(phone), f"{path} scrolls sideways on a phone"
    phone.goto(PAYMENTS + "?tab=storage")
    expect(phone.locator("#storage .quota").nth(1).locator("progress")).to_be_visible()


@pytest.mark.parametrize("width", [390, 1280, 1920, 3440])
def test_storage_usage_and_quotas_share_wide_screens(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto(PAYMENTS + "?tab=storage")
    usage = page.locator("#storage dl").bounding_box()
    sites = page.locator("#storage .table-wrap").bounding_box()
    quotas = page.locator("#storage .quotas").bounding_box()
    assert usage is not None
    assert sites is not None
    assert quotas is not None
    if width >= 1920:
        assert quotas["x"] >= sites["x"] + sites["width"]
        assert quotas["y"] < sites["y"] + sites["height"]
        assert usage["x"] == sites["x"]
    else:
        assert quotas["y"] >= sites["y"] + sites["height"]
    assert fits(page)


@pytest.mark.parametrize("width", [390, 1280, 1920, 3440])
def test_namespace_storage_breakdown_layout(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto("/datasets?cluster=east&namespace=shop")
    summary = page.locator("details.storage-summary")
    summary.get_by_text("Storage by location and repository", exact=True).click()
    quotas = summary.locator(".quotas").bounding_box()
    places = summary.locator("table.storage-places").bounding_box()
    assert quotas is not None
    assert places is not None
    if width >= 1920:
        assert places["x"] >= quotas["x"] + quotas["width"]
        assert places["y"] < quotas["y"] + quotas["height"]
    else:
        assert places["y"] >= quotas["y"] + quotas["height"]
    assert fits(page)


def test_print_includes_closed_storage_summary_and_repository_breakdown(page: Page) -> None:
    page.goto("/datasets?cluster=east&namespace=shop")
    summary = page.locator("details.storage-summary")
    summary.locator(":scope > summary").click()
    quota = summary.get_by_text("Namespace quota shop", exact=True)
    location = summary.locator("table.storage-places tbody tr").first
    expect(quota).to_be_hidden()
    expect(location).to_be_hidden()
    page.emulate_media(media="print")
    expect(quota).to_be_visible()
    expect(location).to_be_visible()
    expect(location).to_contain_text("23 GB")
    page.emulate_media(media="screen")
    expect(quota).to_be_hidden()
    expect(location).to_be_hidden()
