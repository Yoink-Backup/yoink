"""The records: the overview's health tiles, and the Data sets list across the fleet's clusters, live."""

from __future__ import annotations

import re
from typing import TYPE_CHECKING

import pytest
from conftest import following, set_backup_phase
from playwright.sync_api import Locator, Page, expect

if TYPE_CHECKING:
    from conftest import Console

# the fixtures' data sets with a problem: idp's backup and wiki's and translator-db's restore tests failed,
# wiki's newest backup is 30 h old at a 4 h interval, and relay's backup runs
# shop/payments' newest Backup failed and its last sealed point is 4 h old at its tier's 1 h cadence
FLEET_TILES = {"Failed": 4, "Overdue": 2}
INFRA_TILES = {"Failed": 3, "Overdue": 2}


def rows(page: Page) -> list[str]:
    """The data sets in the table's order, as namespace/name."""
    subjects = page.locator("#datasets tbody[data-record]:visible").evaluate_all("rows => rows.map(row => row.dataset.subject)")
    return [str(subject) for subject in subjects]


def chip(page: Page, name: str) -> Locator:
    return page.get_by_role("group", name="State").get_by_role("button", name=re.compile(rf"^{name}\b"))


def tile(page: Page, name: str) -> Locator:
    return page.get_by_role("region", name="Health").get_by_role("button", name=re.compile(rf"^{name}\b"))


@pytest.mark.parametrize(("path", "counts"), [("/", FLEET_TILES), ("/?cluster=east", INFRA_TILES)])
def test_the_health_tiles_count_the_problems(page: Page, path: str, counts: dict[str, int]) -> None:
    page.goto(path)
    for name, count in counts.items():
        expect(tile(page, name)).to_contain_text(str(count))


def test_a_fleet_row_links_to_its_data_sets_page(page: Page) -> None:
    page.goto("/datasets")
    page.locator('tbody[data-subject="idp/postgresql"]').get_by_role("link", name="postgresql").click()
    expect(page).to_have_url(re.compile(r"/clusters/east/namespaces/idp/datasets/postgresql$"))
    expect(page.get_by_role("heading", level=1)).to_have_text("postgresql")


def test_a_live_update_keeps_focus_and_counts(page: Page, console: Console) -> None:
    page.goto("/datasets?cluster=east")
    link = page.locator('tbody[data-subject="idp/postgresql"]').get_by_role("link", name="postgresql")
    link.focus()
    following(page)
    set_backup_phase(console.clusters["east"], "relay-engine", "relay", "Succeeded")
    expect(chip(page, "Running now")).to_contain_text("0")
    expect(link).to_be_focused()


def test_a_live_update_of_the_fleet_keeps_the_filter(page: Page, console: Console) -> None:
    page.goto("/datasets")
    chip(page, "Failing").click()
    record = page.locator('tbody[data-subject="idp/postgresql"]')
    following(page)
    set_backup_phase(console.clusters["east"], "idp", "postgresql", "Succeeded")
    expect(chip(page, "Failing")).to_contain_text("3")
    expect(chip(page, "Failing")).to_have_attribute("aria-pressed", "true")
    # the row the filter no longer matches stays, dimmed, until the filter changes
    assert sorted(rows(page)) == ["idp/postgresql", "product/translator-db", "shop/payments", "wiki/postgresql"]
    expect(record).to_have_class(re.compile(r"\bunmatched\b"))
    status = page.locator("#filter-result")
    expect(status).to_have_text("3 of 11 data sets. 1 previous match is still shown.")
    chip(page, "Failing").click()
    chip(page, "Failing").click()
    expect(status).to_have_text("3 of 11 data sets")
    expect(record).to_be_hidden()


def test_a_cluster_whose_access_ends_leaves_the_fleets_counts(page: Page, console: Console) -> None:
    page.goto("/datasets")
    following(page)
    expect(page.locator('tbody[data-cluster="west"]')).not_to_have_count(0)
    # the operator's role in west ends; the next change there shows it, with nothing stale left as current
    west = console.clusters["west"]
    west.tokens["operator-token"] = frozenset()
    west.update("DataSet", "product", "glossary-db", {"metadata": {**west.find("DataSet", "product", "glossary-db")["metadata"]}})
    expect(page.locator('tbody[data-cluster="west"]')).to_have_count(0, timeout=15000)
    expect(page.locator('.fleet-cluster[data-cluster="west"]')).to_contain_text("Access denied")
    expect(chip(page, "Failing")).to_contain_text("3")


def test_fleet_rows_are_unique_across_clusters(page: Page) -> None:
    page.goto("/datasets")
    record = page.locator('tbody[data-subject="idp/postgresql"]')
    expect(record).to_have_attribute("id", "dataset-east/idp/postgresql")
    ids = page.locator("[id]").evaluate_all("nodes => nodes.map(node => node.id)")
    assert len(ids) == len(set(ids))


def test_empty_health_filter_can_be_cleared_from_needs_attention(page: Page) -> None:
    page.goto("/?cluster=east&namespace=idp&health=overdue")
    panel = page.get_by_role("region", name="Needs attention")
    status = panel.get_by_role("status")
    expect(status).to_have_text("No matching data sets.")
    expect(panel.get_by_role("link")).to_have_count(0)
    clear = panel.get_by_role("button", name="Clear health filter")
    clear.focus()
    page.keyboard.press("Enter")
    expect(panel.get_by_role("link", name="postgresql", exact=True)).to_be_visible()
    expect(tile(page, "Overdue")).to_be_focused()
    expect(clear).to_be_hidden()
    expect(status).to_be_empty()
    expect(page).to_have_url(re.compile(r"/\?cluster=east&namespace=idp$"))


def test_a_departed_data_set_keeps_focus_without_counting_as_current(page: Page, console: Console) -> None:
    east = console.clusters["east"]
    dataset = east.find("DataSet", "shop", "orders")
    east.add({**dataset, "metadata": {"name": "temporary", "namespace": "shop"}})
    page.goto("/datasets?cluster=east&namespace=shop&q=temporary")
    following(page)
    row = page.locator('tbody[data-subject="shop/temporary"]')
    link = row.get_by_role("link", name="temporary", exact=True)
    link.focus()
    expect(page.locator("#filter-result")).to_have_text("1 of 4 data sets")
    east.remove("DataSet", "shop", "temporary")
    expect(row).to_have_class(re.compile(r"\bgone\b"))
    expect(page.locator("[data-record-count]")).to_have_text("3 data sets")
    expect(page.locator("#filter-result")).to_have_text("No matching data sets.")
    expect(row.get_by_text("No longer in this view")).to_be_visible()
    expect(link).to_be_focused()
    page.get_by_role("searchbox").focus()
    expect(row).to_have_count(0)


def test_overview_protection_links_to_the_same_scope(page: Page) -> None:
    page.goto("/?cluster=east&namespace=shop")
    protected = page.get_by_role("link", name=re.compile("^Protected"))
    expect(protected).to_contain_text("1 of 3")
    protected.click()
    expect(page).to_have_url(re.compile(r"/datasets\?cluster=east&namespace=shop&status=ok$"))
    assert rows(page) == ["shop/orders"]


def test_overview_distinguishes_backup_and_restore_test_failures(phone: Page) -> None:
    phone.goto("/")
    attention = phone.locator("#attention")
    expect(attention.locator('[data-subject="shop/payments"]')).to_contain_text("Backup failed")
    expect(attention.locator('[data-subject="wiki/postgresql"]')).to_contain_text("Restore test failed")
    assert attention.evaluate("panel => panel.offsetTop < document.querySelector('#activity').offsetTop")


def test_overview_explains_a_failed_backup_before_opening_it(page: Page) -> None:
    page.goto("/?cluster=east")
    payments = page.locator('#attention [data-subject="shop/payments"]')
    expect(payments).to_contain_text("The step could not sign in to the data store.")
    expect(payments).to_contain_text("Last good backup")


def test_overview_updates_protection_without_counting_a_failure_twice(page: Page, console: Console) -> None:
    page.goto("/?cluster=east&namespace=shop")
    following(page)
    protected = page.get_by_role("link", name=re.compile("^Protected"))
    expect(protected).to_contain_text("1 of 3")
    expect(tile(page, "Failed")).to_contain_text("1")
    expect(tile(page, "Overdue")).to_contain_text("1")
    set_backup_phase(console.clusters["east"], "shop", "payments", "Succeeded")
    expect(protected).to_contain_text("2 of 3")
    expect(protected.locator("meter")).to_have_attribute("value", "2")
    expect(tile(page, "Failed")).to_contain_text("0")
    expect(tile(page, "Overdue")).to_contain_text("0")
