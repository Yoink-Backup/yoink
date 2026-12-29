"""The Data sets list: one row per protected data set with its state in the design's words, tier, last and next backup,
last restore test and newest point; state chips, a tier and a kind filter and the search, all in the URL; problems
first. A row opens the data set's page, which holds its details and actions."""

from __future__ import annotations

import re
from typing import TYPE_CHECKING

import pytest
from conftest import following, pick
from playwright.sync_api import Locator, Page, expect

if TYPE_CHECKING:
    from conftest import Console


def rows(page: Page) -> list[str]:
    found = page.locator("#datasets tbody[data-record]:visible").evaluate_all("rows => rows.map(row => row.dataset.subject)")
    return [str(subject) for subject in found]


def cell(page: Page, subject: str, label: str) -> Locator:
    return page.locator(f'tbody[data-subject="{subject}"] td[data-label="{label}"]')


def chip(page: Page, name: str) -> Locator:
    return page.get_by_role("group", name="State").get_by_role("button", name=re.compile(rf"^{name}\b"))


def test_a_row_says_the_state_and_the_runs_of_its_data_set(page: Page) -> None:
    page.goto("/datasets?cluster=east")
    expect(page.locator("#datasets thead th")).to_have_text(
        ["Data set", "State", "Tier", "Last backup", "Next backup", "Last restore test", "Newest point", "Stored"]
    )
    payments = page.locator('tbody[data-subject="shop/payments"] th')
    expect(payments).to_contain_text("PostgreSQLDatabase · shop")
    expect(payments.get_by_role("link", name="payments")).to_have_attribute(
        "href", "/clusters/east/namespaces/shop/datasets/payments"
    )
    expect(cell(page, "shop/payments", "State")).to_have_text("Backup failed")
    expect(cell(page, "shop/payments", "Last backup").get_by_role("link")).to_have_attribute(
        "href", "/clusters/east/namespaces/shop/runs/payments-20261127t1100z"
    )
    expect(cell(page, "shop/payments", "Next backup")).to_contain_text("in ")
    expect(cell(page, "shop/payments", "Last restore test")).to_have_text("None yet")
    expect(cell(page, "shop/payments", "Newest point")).to_contain_text("5.2 MB")
    expect(cell(page, "shop/orders", "State")).to_have_text("Protected")
    expect(cell(page, "shop/orders", "Last restore test")).to_contain_text("Passed")
    expect(cell(page, "shop/carts", "State")).to_have_text("No backup yet")
    expect(cell(page, "gitlab/tofu-state", "State")).to_have_text("Protected")
    expect(cell(page, "wiki/postgresql", "State")).to_have_text("Restore test failed")
    # a run in progress is activity in its run column, never a state
    expect(cell(page, "relay-engine/relay", "Last backup")).to_contain_text("Running")
    expect(cell(page, "relay-engine/relay", "State")).to_have_text("Protected")


@pytest.mark.parametrize(
    ("path", "label"),
    [
        ("/datasets", "PostgreSQLDatabase · shop · east"),
        ("/datasets?cluster=east", "PostgreSQLDatabase · shop"),
        ("/datasets?cluster=east&namespace=shop", "PostgreSQLDatabase"),
    ],
)
def test_data_set_row_names_its_kind_and_unselected_location(page: Page, path: str, label: str) -> None:
    page.goto(path)
    row = page.get_by_role("rowheader").filter(has=page.locator('a[href="/clusters/east/namespaces/shop/datasets/payments"]'))
    expect(row.locator(".reason")).to_have_text(label)
    expect(row.get_by_role("link", name="payments")).to_have_attribute("href", "/clusters/east/namespaces/shop/datasets/payments")


def test_the_state_chips_filter_and_live_in_the_url(page: Page) -> None:
    page.goto("/datasets")
    failing = chip(page, "Failing")
    expect(failing).to_contain_text("4")
    failing.click()
    expect(failing).to_have_attribute("aria-pressed", "true")
    expect(page).to_have_url(re.compile(r"status=fail"))
    assert sorted(rows(page)) == ["idp/postgresql", "product/translator-db", "shop/payments", "wiki/postgresql"]
    expect(page.get_by_role("status").filter(has_text="4 of 11 data sets")).to_have_count(1)
    failing.click()
    expect(failing).to_have_attribute("aria-pressed", "false")
    assert len(rows(page)) == 11
    chip(page, "Running now").click()
    assert rows(page) == ["relay-engine/relay"]


def test_the_tier_and_kind_filters_apply_at_once(page: Page) -> None:
    page.goto("/datasets?cluster=east")
    pick(page.get_by_role("combobox", name="Tier"), "T2")
    expect(page).to_have_url(re.compile(r"tier=T2"))
    assert sorted(rows(page)) == ["shop/carts", "shop/orders", "shop/payments"]
    pick(page.get_by_role("combobox", name="Tier"), "")
    pick(page.get_by_role("combobox", name="Kind"), "ExternalSecret")
    assert rows(page) == ["gitlab/tofu-state"]
    page.goto("/datasets?cluster=east&tier=T9&status=bogus")
    notice = page.get_by_role("region", name="Scope").locator(".state-notice")
    expect(notice).to_contain_text("T9")
    expect(notice).to_contain_text("bogus")
    expect(page.get_by_role("combobox", name="Tier")).to_have_value("T9")


def test_an_empty_search_hides_the_table_until_a_match_returns(page: Page, console: Console) -> None:
    page.goto("/datasets?q=no-such-data-set")
    table = page.locator("#datasets table")
    expect(page.locator("#filter-result")).to_have_text("No matching data sets.")
    expect(table).to_be_hidden()
    expect(page.locator("#datasets .empty")).to_be_hidden()
    page.get_by_role("button", name="Clear filters").click()
    expect(table).to_be_visible()
    expect(page.locator("#filter-result")).to_be_empty()
    assert len(rows(page)) == 11

    page.goto("/datasets?cluster=east&q=newly-enrolled")
    following(page)
    expect(table).to_be_hidden()
    east = console.clusters["east"]
    dataset = east.find("DataSet", "shop", "orders")
    east.add({**dataset, "metadata": {"name": "newly-enrolled", "namespace": "shop"}})
    expect(table.get_by_role("link", name="newly-enrolled")).to_be_visible()
    assert rows(page) == ["shop/newly-enrolled"]


def test_live_tier_choices_follow_enrollment_changes(page: Page, console: Console) -> None:
    page.goto("/datasets?cluster=east&tier=T9")
    following(page)
    tier = page.get_by_role("combobox", name="Tier")
    notice = page.locator(".state-notice")
    expect(notice).to_contain_text("T9")
    east = console.clusters["east"]
    status = east.find("DataSet", "shop", "carts")["status"]

    def set_tier(name: str) -> None:
        east.update("DataSet", "shop", "carts", {"status": {**status, "enrollment": {**status["enrollment"], "tier": name}}})

    set_tier("t9")
    expect(cell(page, "shop/carts", "Tier")).to_have_text("T9")
    expect(notice).to_be_hidden()
    expect(tier.locator("option:checked")).to_have_text("T9")
    assert rows(page) == ["shop/carts"]

    tier.focus()
    set_tier("t2")
    expect(cell(page, "shop/carts", "Tier")).to_have_text("T2")
    expect(tier).to_be_focused()
    expect(tier.locator("option:checked")).to_have_text("T9")
    tier.press("Tab")
    expect(notice).to_contain_text("T9")
    expect(tier.locator("option:checked")).to_have_text("T9 (unknown)")
    expect(page).to_have_url(re.compile("tier=T9"))


def test_problems_come_first_and_columns_sort(page: Page) -> None:
    page.goto("/datasets?cluster=east")
    order = rows(page)
    healthy = order.index("artifact-keeper/postgresql")
    for problem in ("idp/postgresql", "wiki/postgresql", "shop/payments"):
        assert order.index(problem) < healthy, problem
    header = page.locator("#datasets thead th", has_text="Data set")
    header.get_by_role("button").click()
    expect(header).to_have_attribute("aria-sort", "ascending")
    assert rows(page) == sorted(rows(page))


def test_what_the_list_does_not_hold_yet_is_said(page: Page) -> None:
    page.goto("/datasets?cluster=east")
    expect(page.locator("#datasets .gap")).to_have_text("Stores without a data set are not listed here: Coverage lists them.")


@pytest.mark.parametrize(
    ("link", "page_path"),
    [
        ("/datasets?cluster=east#dataset-idp/postgresql", "/clusters/east/namespaces/idp/datasets/postgresql"),
        ("/datasets#dataset-west/product/translator-db", "/clusters/west/namespaces/product/datasets/translator-db"),
    ],
)
def test_a_link_to_a_row_opens_the_data_sets_page(page: Page, link: str, page_path: str) -> None:
    page.goto(link)
    expect(page).to_have_url(re.compile(re.escape(page_path) + "$"))


@pytest.mark.parametrize(("query", "remaining"), [("unrelated", ""), ("shop", "shop")])
def test_a_source_link_reveals_its_dataset(page: Page, query: str, remaining: str) -> None:
    page.goto("/datasets?cluster=east")
    record = page.locator('#datasets [data-subject="shop/payments"]')
    source = record.locator('[id^="source-"]').get_attribute("id")
    assert source
    page.goto(f"/datasets?cluster=east&q={query}#{source}")
    expect(record).to_be_visible()
    expect(page.get_by_role("searchbox", name="Search")).to_have_value(remaining)
    expect(record.get_by_role("link", name="payments", exact=True)).to_be_focused()
    page.keyboard.press("Enter")
    expect(page).to_have_url(re.compile(r"/clusters/east/namespaces/shop/datasets/payments$"))


@pytest.mark.parametrize("path", ["/datasets", "/datasets?cluster=east"])
def test_the_list_fits_a_phone(phone: Page, path: str) -> None:
    phone.goto(path)
    expect(phone.locator("#datasets tbody[data-record]").first).to_be_visible()
    assert phone.evaluate("document.documentElement.scrollWidth") <= 390


def test_a_data_set_that_is_not_registered_has_no_next_backup(page: Page, console: Console) -> None:
    carts = console.clusters["east"].find("DataSet", "shop", "carts")
    enrollment = {**carts["status"]["enrollment"], "state": "Conflict"}
    console.clusters["east"].update("DataSet", "shop", "carts", {"status": {**carts["status"], "enrollment": enrollment}})
    page.goto("/datasets?cluster=east")
    expect(cell(page, "shop/carts", "State")).to_have_text("Registration problem")
    expect(cell(page, "shop/carts", "Next backup")).to_have_text("None: not registered")


def test_the_overdue_chip_counts_what_the_overviews_tile_counts(page: Page) -> None:
    page.goto("/")
    tile = page.get_by_role("region", name="Health").get_by_role("button", name=re.compile(r"^Overdue\b"))
    overdue = tile.locator("strong").text_content()
    page.goto("/datasets")
    late = chip(page, "Overdue")
    # a data set that failed and is overdue as well counts under both chips, as it does on the overview
    expect(late).to_contain_text(overdue or "")
    late.click()
    assert len(rows(page)) == int(overdue or 0)


@pytest.mark.parametrize("column", ["backup", "point", "stored"])
def test_sort_indicator_matches_numeric_row_order(page: Page, column: str) -> None:
    page.goto(f"/datasets?cluster=east&sort={column}")
    header = page.locator(f'th[data-sort="{column}"]')
    records = page.locator("#datasets tbody[data-record]")
    for direction in ("descending", "ascending"):
        raw = records.evaluate_all("(rows, key) => rows.map(row => row.getAttribute(key))", f"data-sort-{column}")
        values = [int(value) for value in raw]
        assert len(set(values)) > 1
        assert values == sorted(values, reverse=direction == "descending")
        expect(header).to_have_attribute("aria-sort", direction)
        header.get_by_role("button").click()


@pytest.mark.parametrize("all_unavailable", [False, True])
def test_fleet_inventory_reports_cluster_coverage(page: Page, console: Console, all_unavailable: bool) -> None:
    console.clusters["east"].unavailable.add("datasets")
    if all_unavailable:
        console.clusters["west"].unavailable.add("datasets")
    page.goto("/datasets")
    access = page.get_by_role("navigation", name="Cluster access")
    expect(access.get_by_role("link", name=re.compile("east"))).to_contain_text("Unavailable")
    if all_unavailable:
        expect(page.get_by_text("No cluster in this scope reported its data sets.")).to_be_visible()
        expect(page.locator("[data-record-count]")).to_be_hidden()
        expect(page.get_by_role("search")).to_have_count(0)
        expect(page.locator("#datasets .empty")).to_be_hidden()
    else:
        expect(page.get_by_text("Data sets from 1 of 2 clusters are shown.")).to_be_visible()
        expect(page.get_by_role("search")).to_be_visible()
        assert "product/translator-db" in rows(page)


def test_phone_search_leaves_state_tier_and_kind_within_reach(page: Page) -> None:
    page.set_viewport_size({"width": 390, "height": 844})
    page.goto("/datasets?cluster=east")
    search = page.get_by_role("searchbox", name="Search")
    expect(search).to_be_visible()
    tier = page.get_by_role("combobox", name="Tier")
    expect(tier).to_be_hidden()
    search.fill("payments")
    assert rows(page) == ["shop/payments"]
    page.get_by_text("More filters", exact=True).click()
    expect(chip(page, "Failing")).to_be_visible()
    pick(tier, "T2")
    page.reload()
    expect(tier).to_be_visible()
    expect(tier).to_have_value("T2")
    expect(search).to_have_value("payments")
    chip(page, "Failing").click()
    pick(page.get_by_role("combobox", name="Kind"), "PostgreSQLDatabase")
    summary = page.locator("#dataset-filters > summary")
    summary.click()
    expect(summary).to_have_accessible_name("More filters · Failing · T2 · PostgreSQLDatabase")
    expect(tier).to_be_hidden()
    page.get_by_role("button", name="Clear filters").click()
    expect(summary).to_have_text("More filters")


def test_coverage_names_the_stores_without_a_backup(page: Page) -> None:
    page.goto("/datasets?cluster=east")
    page.get_by_role("main").get_by_role("link", name="Coverage").click()
    expect(page.get_by_role("heading", level=1)).to_have_text("Coverage")
    gaps = page.get_by_role("table", name="Without a backup in east")
    expect(gaps.get_by_role("row").filter(has_text="reports")).to_contain_text("WouldRegister")
    expect(gaps.get_by_role("row").filter(has_text="orders")).to_have_count(0)
    expect(page.get_by_role("table", name="Opted out on purpose in east")).to_contain_text("scratch")
