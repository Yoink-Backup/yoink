"""Procedure-bound DataSets: their newest Backup and scheduled restore test, their tier's cadence, a Backup as a run with
its steps' Jobs, and what an operator who may not read Backups sees."""

from __future__ import annotations

import re
from typing import TYPE_CHECKING

from conftest import NO_BACKUPS, following, open_context
from playwright.sync_api import Browser, Locator, Page, expect

if TYPE_CHECKING:
    from conftest import Console


def record(page: Page, subject: str) -> Locator:
    return page.locator(f'tbody[data-subject="{subject}"]')


def cell(page: Page, subject: str, label: str) -> Locator:
    return record(page, subject).locator(f'td[data-label="{label}"]')


def test_a_sealed_point_and_a_verified_drill_are_a_healthy_data_set(page: Page) -> None:
    page.goto("/datasets?cluster=east")
    expect(cell(page, "shop/orders", "Last backup")).to_contain_text("Succeeded")
    expect(cell(page, "shop/orders", "Last restore test")).to_contain_text("Passed")
    expect(cell(page, "shop/orders", "State")).to_have_text("Protected")
    expect(cell(page, "shop/orders", "Tier")).to_have_text("T2")
    record(page, "shop/orders").get_by_role("link", name="orders", exact=True).click()
    backups = page.locator("#backups")
    expect(backups.get_by_role("link", name=re.compile(r"^Point of "))).to_have_attribute(
        "href", "/clusters/east/namespaces/shop/datasets/orders/points/20261127t110108z"
    )
    expect(page.locator("#state")).to_contain_text("every hour")
    backups.get_by_role("link", name="orders-20261127t1100z").click()
    expect(page.get_by_role("heading", level=1)).to_have_text("orders-20261127t1100z")
    expect(page.locator(".sub")).to_contain_text("Backup of orders")
    expect(page.locator("main")).to_contain_text("point sealed in the repository")
    expect(page.locator("main")).to_contain_text("sha256:82769ab69273feed51af01f6072ccace6a6598804f966c5a94d84aeb04dc122b")


def test_a_failed_newest_backup_is_failed_and_overdue_at_its_tiers_cadence(page: Page) -> None:
    page.goto("/datasets?cluster=east")
    expect(cell(page, "shop/payments", "Last backup")).to_contain_text("Failed")
    expect(cell(page, "shop/payments", "Last restore test")).to_have_text("None yet")
    state = cell(page, "shop/payments", "State")
    expect(state).to_have_text("Backup failed")
    # overdue as well, which the state's sentence says
    expect(state.locator(".badge")).to_have_attribute(
        "title", re.compile(r"Its newest complete backup is .+ old\. Tier T2 backs up every hour\.")
    )


def test_a_data_set_without_results_is_neither_ok_nor_a_failure(page: Page) -> None:
    page.goto("/datasets?cluster=east")
    expect(cell(page, "shop/carts", "State")).to_have_text("No backup yet")
    expect(cell(page, "shop/carts", "Last backup")).to_have_text("None yet")
    order = page.locator("#datasets tbody[data-record]").evaluate_all("rows => rows.map(row => row.dataset.subject)")
    assert order.index("shop/carts") > order.index("relay-engine/relay"), "after the problems"
    assert order.index("shop/carts") < order.index("shop/orders"), "before the healthy data sets"


def test_a_failed_backup_opens_with_its_step_and_the_failing_jobs_log(page: Page) -> None:
    page.goto("/runs?cluster=east&namespace=shop")
    page.locator("#runs tr", has=page.locator(".run-name", has_text="payments-20261127t1100z")).get_by_role(
        "link", name="Backup"
    ).click()
    expect(page.locator("main")).to_contain_text("capture step 1 failed: pg_dump: error: connection to server failed")
    step = page.locator("#step-1")
    expect(step).to_contain_text("yk-backup-p11-c1-a1")
    expect(step).to_contain_text("pg_dump")
    expect(step.locator("pre.log")).to_contain_text("password authentication failed")


def test_a_step_job_is_no_run_of_its_own(page: Page) -> None:
    response = page.goto("/clusters/east/namespaces/shop/runs/yk-backup-p11-c1-a1")
    assert response is not None
    assert response.status == 404


def test_a_new_backup_reaches_the_page_live(page: Page, console: Console) -> None:
    page.goto("/datasets?cluster=east&namespace=shop")
    following(page)
    expect(cell(page, "shop/carts", "Last backup")).to_have_text("None yet")
    console.clusters["east"].add(
        {
            "apiVersion": "backup.yoink-backup.org/v1alpha2",
            "kind": "Backup",
            "metadata": {"name": "carts-new", "namespace": "shop", "creationTimestamp": "2026-11-27T12:00:00Z"},
            "spec": {"dataSetRef": {"name": "carts"}},
            "status": {"phase": "Running", "startedAt": page.evaluate("new Date().toISOString().slice(0, 19) + 'Z'")},
        }
    )
    expect(cell(page, "shop/carts", "Last backup")).to_contain_text("Running")
    # activity, never a state
    expect(cell(page, "shop/carts", "State")).to_have_text("No backup yet")


def test_an_operator_who_may_not_read_backups_sees_them_as_unreadable(browser: Browser, console: Console) -> None:
    context = open_context(browser, console, NO_BACKUPS)
    page = context.new_page()
    page.goto("/?cluster=east&namespace=shop")
    other = page.get_by_role("link", name="Not readable 3")
    expect(other).to_be_visible()
    other.click()
    expect(page.locator("#datasets tbody[data-record]:visible")).to_have_count(3)
    expect(page.get_by_role("button", name="Other states 3")).to_have_attribute("aria-pressed", "true")
    page.goto("/datasets?cluster=east")
    expect(cell(page, "shop/orders", "Last backup")).to_have_text("Not readable")
    expect(cell(page, "shop/orders", "State")).to_have_text("Not readable")
    context.close()


def test_a_data_sets_events_are_on_its_page_newest_first_and_live(page: Page, console: Console) -> None:
    page.goto("/clusters/east/namespaces/shop/datasets/payments?tab=events")
    following(page)
    events = page.locator("#events tbody tr")
    expect(events).to_have_count(1)
    expect(events.first).to_contain_text("BackupFailed")
    expect(events.first).to_contain_text("backup payments-20261127t1100z failed: AuthenticationFailed")
    now = page.evaluate("new Date().toISOString().slice(0, 19) + 'Z'")
    console.clusters["east"].add(
        {
            "apiVersion": "v1",
            "kind": "Event",
            "metadata": {"name": "payments.9", "namespace": "shop", "creationTimestamp": now},
            "involvedObject": {
                "apiVersion": "backup.yoink-backup.org/v1alpha2",
                "kind": "DataSet",
                "name": "payments",
                "namespace": "shop",
            },
            "type": "Normal",
            "reason": "BackupStarted",
            "message": "backup payments-now started",
            "firstTimestamp": now,
            "lastTimestamp": now,
            "count": 1,
        }
    )
    expect(events).to_have_count(2)
    expect(events.first).to_contain_text("backup payments-now started")
