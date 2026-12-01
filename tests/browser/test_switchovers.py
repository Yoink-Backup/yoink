"""Switchovers, the record each switchover run writes into its target cluster: the list, newest first with each outcome,
reached from the menu, and a switchover's page with every phase and step, read with the viewer's own sign-in."""

from __future__ import annotations

import re
from typing import TYPE_CHECKING

from conftest import KEYCLOAK_ONLY, open_context
from playwright.sync_api import Browser, Page, expect

if TYPE_CHECKING:
    from conftest import Console

ROLLED_BACK = "/clusters/east/switchovers/20261127t090000z-m4x2"


def test_the_switchovers_are_a_section_newest_first_with_their_outcome(page: Page) -> None:
    page.goto("/datasets?cluster=east")
    page.get_by_role("navigation", name="Main").get_by_role("link", name="Switchovers").click()
    page.wait_for_url(re.compile(r"/switchovers\?cluster=east$"))
    expect(page.get_by_role("heading", level=1)).to_have_text("Switchovers")
    expect(page.get_by_role("navigation", name="Main").get_by_role("link", name="Switchovers")).to_have_attribute(
        "aria-current", "page"
    )
    rows = page.locator("#switchovers tbody tr")
    expect(rows).to_have_count(2)
    newest = rows.first
    expect(newest.get_by_role("link", name="20261127t090000z-m4x2")).to_have_attribute("href", ROLLED_BACK)
    expect(newest.locator("td[data-label=Outcome]")).to_contain_text("Rolled back")
    expect(newest.locator("td[data-label=Outcome]")).to_contain_text(
        "restore · payments: restore of shop/payments: connection refused"
    )
    expect(newest.locator("td[data-label='From → to']")).to_have_text("west → east")
    expect(newest.locator("td[data-label=Took]")).to_have_text("40 min")
    expect(rows.last.locator("td[data-label=Outcome]")).to_have_text("Succeeded")
    # every cluster's: west holds none
    page.goto("/switchovers")
    expect(page.locator("#switchovers tbody tr")).to_have_count(2)


def test_a_switchovers_page_shows_every_phase_and_step_at_its_own_url(page: Page) -> None:
    page.goto("/switchovers?cluster=east")
    page.get_by_role("link", name="20261127t090000z-m4x2").click()
    page.wait_for_url(re.compile(re.escape(ROLLED_BACK) + "$"))
    expect(page.get_by_role("heading", level=1)).to_have_text("20261127t090000z-m4x2")
    expect(page).to_have_title("20261127t090000z-m4x2 · Switchovers · Yoink!")
    crumbs = page.get_by_role("navigation", name="Breadcrumb")
    expect(crumbs.get_by_role("link", name="east")).to_have_attribute("href", "/switchovers?cluster=east")
    outcome = page.locator("#outcome")
    expect(outcome).to_contain_text("Rolled back")
    expect(outcome).to_contain_text("the target's store did not become ready within 10m")
    run = page.locator("#run")
    expect(run).to_contain_text("move-to-region-b")
    expect(run).to_contain_text("oidc:operator")
    expect(page.locator("#points")).to_contain_text("shop/payments")
    created = page.locator("[id='step-provision.create-cluster']")
    expect(created).to_contain_text("Undone")
    # what an unusual state means stands at the step that has it, not in a legend, and carries no warning
    expect(created).to_contain_text("Undone: the step ran, and the rollback took it back through its action's undo.")
    expect(created.locator("summary .badge")).to_have_class("badge off")
    expect(page.locator("#phases")).not_to_contain_text("Succeeded: done.")
    expect(created).to_contain_text("https://east.example.com:6443")
    expect(created).to_contain_text("before the step ran by oidc:operator")
    # every step is open: nothing is hidden
    expect(page.locator("details.step:not([open])")).to_have_count(0)
    expect(page.locator("details.step")).to_have_count(3)
    # the outcome's failed step leads to it
    outcome.get_by_role("link", name="payments").click()
    expect(page).to_have_url(re.compile(r"#step-restore\.payments$"))
    expect(page.locator("[id='step-restore.payments'] pre")).to_have_text(
        "restore of shop/payments: connection refused\nthe target's store did not become ready within 10m"
    )


def test_a_viewer_who_may_not_list_switchovers_is_told_so(browser: Browser, console: Console) -> None:
    context = open_context(browser, console, KEYCLOAK_ONLY)
    page = context.new_page()
    page.goto("/switchovers?cluster=east")
    expect(page.locator(".banner.warn")).to_contain_text("Switchovers need the right to list switchovers")
    expect(page.locator(".empty-state")).to_have_text("No switchover is listed: the clusters above did not let you list theirs.")
    response = page.goto(ROLLED_BACK)
    assert response is not None
    assert response.status == 403
    expect(page.get_by_role("heading", level=2)).to_have_text("You may not read this switchover")
    context.close()
