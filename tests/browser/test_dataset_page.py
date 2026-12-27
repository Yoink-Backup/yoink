"""A data set's page: its state in plain words with the run that decided it, its backups and restore tests with when the
next ones are due and why then, where its copies lie and the tasks it supports; its runs; and its conditions and Events,
the Events only to who may list them. Its tab lives in the URL; a tab the page does not have is shown as such."""

from __future__ import annotations

import re
from datetime import UTC, datetime, timedelta
from typing import TYPE_CHECKING

import pytest
from conftest import KEYCLOAK_ONLY, OPERATOR, following, open_context
from playwright.sync_api import Browser, Page, expect

if TYPE_CHECKING:
    from conftest import Console

PAYMENTS = "/clusters/east/namespaces/shop/datasets/payments"
KEYCLOAK = "/clusters/east/namespaces/idp/datasets/postgresql"
FAILED_BACKUP = "/clusters/east/namespaces/shop/runs/payments-20261127t1100z"


def next_slot(every: timedelta) -> str:
    """The start of the slot after the current one, as the coordinator counts slots: from midnight UTC of 1 Jan 1970."""
    now = datetime.now(UTC).timestamp()
    step = every.total_seconds()
    return datetime.fromtimestamp((now // step + 1) * step, UTC).strftime("%-d %b %H:%M")


def utc(stamp: str) -> str:
    """A fixture's time as the page shows it: "27 Nov 13:00 UTC"."""
    return datetime.strptime(stamp, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=UTC).strftime("%-d %b %H:%M") + " UTC"


def test_a_data_set_has_its_own_page_with_one_name(page: Page) -> None:
    page.goto("/datasets?cluster=east&namespace=shop")
    page.locator('tbody[data-subject="shop/payments"]').get_by_role("link", name="payments", exact=True).click()
    page.wait_for_url(re.compile(re.escape(PAYMENTS) + "$"))
    expect(page.get_by_role("heading", level=1)).to_have_text("payments")
    expect(page).to_have_title("Data set payments · Yoink!")
    crumbs = page.get_by_role("navigation", name="Breadcrumb")
    expect(crumbs.get_by_role("link", name="Data sets")).to_have_attribute("href", "/datasets")
    expect(crumbs.get_by_role("link", name="east")).to_have_attribute("href", "/datasets?cluster=east")
    expect(crumbs.get_by_role("link", name="shop")).to_have_attribute("href", "/datasets?cluster=east&namespace=shop")
    expect(crumbs.locator("[aria-current=page]")).to_have_text("payments")
    expect(page.get_by_role("navigation", name="Main").get_by_role("link", name="Data sets")).to_have_attribute(
        "aria-current", "page"
    )
    expect(page.locator(".heading .sub")).to_have_text("PostgreSQLDatabase payments · tier T2")


def test_a_long_running_backup_name_fits_the_state_banner_on_a_phone(page: Page, console: Console) -> None:
    name = "w" * 63
    now = datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")
    console.clusters["east"].add(
        {
            "apiVersion": "backup.yoink-backup.org/v1alpha2",
            "kind": "Backup",
            "metadata": {"name": name, "namespace": "shop", "creationTimestamp": now},
            "spec": {"dataSetRef": {"name": "payments"}},
            "status": {"phase": "Running", "startedAt": now},
        }
    )
    page.set_viewport_size({"width": 390, "height": 844})
    page.goto(PAYMENTS)
    banner = page.locator("#state")
    link = banner.get_by_role("link", name=name, exact=True)
    expect(link).to_be_visible()
    assert banner.evaluate("el => el.scrollWidth <= el.clientWidth + 1")
    link.click()
    page.wait_for_url(f"**/runs/{name}")


def test_the_summary_says_the_state_and_what_comes_next(page: Page, console: Console) -> None:
    status = console.clusters["east"].find("DataSet", "shop", "payments")["status"]
    page.goto(PAYMENTS)
    state = page.locator("#state")
    expect(state.locator("h2")).to_have_text("Backup failed")
    expect(state).to_contain_text("The step could not sign in to the data store.")
    expect(state.get_by_role("link", name="The run and its log")).to_have_attribute("href", FAILED_BACKUP)
    backups = page.locator("#backups")
    expect(backups.locator("dd").nth(0)).to_contain_text("Failed")
    expect(backups.locator("dd").nth(0).get_by_role("link")).to_have_attribute("href", FAILED_BACKUP)
    expect(backups.locator("dd").nth(0)).to_contain_text("The schedule started it, for the slot of")
    # as the coordinator's scheduler recorded it on the data set
    expect(backups.locator("dd").nth(1)).to_contain_text(utc(status["nextBackup"]["at"]))
    expect(backups.locator(".why")).to_be_hidden()
    expect(backups.locator(".skipped")).to_be_visible()
    backups.get_by_text("Schedule details", exact=True).focus()
    page.keyboard.press("Enter")
    expect(backups.locator(".why")).to_be_visible()
    expect(backups.locator("dd").nth(1).locator(".why")).to_have_text(
        "Why then: tier T2 backs up every hour, at fixed slots counted from midnight UTC."
    )
    expect(backups.locator("dd").nth(1).locator(".skipped")).to_have_text(
        f"The slot of {utc(status['skippedSlot']['slot'])} passed without a backup: payments-20261127t0800z had not finished."
    )
    expect(backups.locator("dd").nth(1).locator(".skipped").get_by_role("link")).to_have_attribute(
        "href", "/clusters/east/namespaces/shop/runs/payments-20261127t0800z"
    )
    # the newest point by its name, which opens its page; its ID is there
    expect(backups.locator("dd").nth(2)).not_to_contain_text("sha256:")
    expect(backups.locator("dd").nth(2).get_by_role("link").first).to_have_text(
        re.compile(r"^Point of \d+ \w+ \d{4} \d\d:\d\d UTC$")
    )
    expect(backups.locator("dd").nth(2).get_by_role("link").first).to_have_attribute(
        "href", PAYMENTS + "/points/20261127t080130z"
    )
    expect(backups.locator("dd").nth(2).get_by_role("link", name="payments-20261127t0800z")).to_have_attribute(
        "href", "/clusters/east/namespaces/shop/runs/payments-20261127t0800z"
    )
    tests = page.locator("#restore-tests")
    expect(tests.locator("dd").nth(0)).to_have_text("No restore test has run yet.")
    # the scheduler recorded no next restore test here: the console counts it from the tier's rule
    expect(tests.locator("dd").nth(1)).to_contain_text(next_slot(timedelta(days=1)) + " UTC")
    expect(tests.locator(".why")).to_be_hidden()
    tests.get_by_text("Schedule details", exact=True).click()
    expect(tests.locator(".why")).to_be_visible()
    expect(tests.locator("dd").nth(1).locator(".why")).to_have_text(
        "Why then: tier T2 tests a restore of the newest point every day and the oldest kept point every 7 days, at fixed "
        "slots counted from midnight UTC."
    )
    # the page explains itself where each thing is: it has no block of questions and answers
    expect(page.locator("main").get_by_role("complementary")).to_have_count(0)
    expect(page.locator("main")).not_to_contain_text("How do I")
    restore = page.locator("#restore").get_by_role("link")
    expect(restore).to_have_count(2)
    expect(restore.nth(0)).to_contain_text("Test a restore")
    expect(restore.nth(0)).to_have_attribute("href", PAYMENTS + "?do=test")
    expect(restore.nth(1)).to_contain_text("Restore a separate copy")
    expect(restore.nth(1)).to_have_attribute("href", PAYMENTS + "?do=beside")


def test_an_explanation_is_never_colored_as_a_warning(page: Page) -> None:
    """Amber is for what needs a person, red for what failed, green for what worked: why a run is due when it is due is
    plain information, in the page's muted text color on no colored ground."""
    page.goto(PAYMENTS)
    tokens = page.evaluate(
        """() => {
          const probe = document.createElement("span");
          document.body.append(probe);
          const colors = {};
          for (const name of ["warn", "warn-soft", "fail", "fail-soft", "ok", "ok-soft", "muted"]) {
            probe.style.color = `var(--${name})`;
            colors[name] = getComputedStyle(probe).color;
          }
          probe.remove();
          return colors;
        }"""
    )
    severity = {color for name, color in tokens.items() if name != "muted"}
    explanations = page.locator(".why, .hint, .note, .gap, .reason")
    assert explanations.count() >= 4
    for explanation in explanations.all():
        style = explanation.evaluate(
            "node => { const s = getComputedStyle(node); return [s.color, s.backgroundColor, s.borderLeftColor]; }"
        )
        assert not severity & set(style), (explanation.text_content(), style)
    why = page.locator("#backups .why")
    assert why.evaluate("node => getComputedStyle(node).color") == tokens["muted"]
    # what needs a person keeps its tone: the slot that passed without a backup
    skipped = page.locator("#backups .skipped")
    assert skipped.evaluate("node => getComputedStyle(node).color") == tokens["warn"]


def test_a_restore_test_and_the_running_backup_are_on_the_summary(page: Page, console: Console) -> None:
    page.goto("/clusters/east/namespaces/shop/datasets/orders")
    following(page)
    expect(page.locator("#state h2")).to_have_text("Protected")
    tests = page.locator("#restore-tests")
    expect(tests.locator("dd").nth(0).get_by_role("link")).to_have_attribute(
        "href", "/clusters/east/namespaces/shop/runs/orders-test-latest-20261127t1000z"
    )
    expect(tests.locator("dd").nth(0)).to_contain_text("Passed")
    expect(tests.locator("dd").nth(0)).to_contain_text("Rule 1 of tier T2 started it")
    status = console.clusters["east"].find("DataSet", "shop", "orders")["status"]
    expect(tests.locator("dd").nth(1)).to_contain_text(utc(status["nextRestoreTest"]["at"]))
    expect(tests.locator("dd").nth(1).locator(".why")).to_have_text(
        "Why then: rule 1 of tier T2 tests a restore of the newest point every day, at fixed slots counted from midnight UTC."
    )
    now = datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")
    console.clusters["east"].add(
        {
            "apiVersion": "backup.yoink-backup.org/v1alpha2",
            "kind": "Backup",
            "metadata": {"name": "orders-manual", "namespace": "shop", "creationTimestamp": now},
            "spec": {"dataSetRef": {"name": "orders"}, "trigger": "request"},
            "status": {
                "phase": "Running",
                "startedAt": now,
                "steps": [{"index": 1, "phase": "capture", "state": "Running", "job": "yk-o-m-c1-a1", "attempt": 1}],
            },
        }
    )
    running = page.locator("#state .running")
    expect(running).to_contain_text("Running · step 1")
    expect(running.get_by_role("link")).to_have_attribute("href", "/clusters/east/namespaces/shop/runs/orders-manual")
    expect(page.locator("#state h2")).to_have_text("Protected")  # activity is no health state
    waiting = {"slot": status["nextBackup"]["at"], "blockedBy": "orders-manual"}
    console.clusters["east"].update("DataSet", "shop", "orders", {"status": {**status, "waitingSlot": waiting}})
    expect(page.locator("#backups dd").nth(1).locator(".waiting")).to_have_text(
        f"The backup of the slot of {utc(waiting['slot'])} waits for orders-manual, which has not finished; it starts once that one ends."
    )
    # a restore test the cluster refused to create: its slot, class and refusal, and what to do
    refused = {
        "slot": status["nextBackup"]["at"],
        "rule": 1,
        "class": "AdmissionRefused",
        "message": "denied the request: a right is missing",
    }
    console.clusters["east"].update("DataSet", "shop", "orders", {"status": {**status, "refusedRestoreTest": refused}})
    refusal = page.locator("#restore-tests .refused")
    expect(refusal).to_contain_text(
        f"The restore test of the slot of {utc(refused['slot'])} did not start: the cluster refused to create it (AdmissionRefused), rule 1 of its tier."
    )
    expect(refusal).to_contain_text("The refusal said: denied the request: a right is missing")
    expect(refusal).to_contain_text("Tell the platform's operators.")


def test_the_tabs_live_in_the_url(page: Page) -> None:
    page.goto(PAYMENTS)
    tabs = page.get_by_role("navigation", name="payments")
    expect(tabs.get_by_role("link")).to_have_text(["Summary", "Recovery points", "Runs", "Storage", "Conditions and events"])
    expect(tabs.get_by_role("link", name="Summary")).to_have_attribute("aria-current", "page")
    tabs.get_by_role("link", name="Runs").click()
    page.wait_for_url(re.compile(r"\?tab=runs$"))
    expect(tabs.get_by_role("link", name="Runs")).to_have_attribute("aria-current", "page")
    expect(page.locator("#runs tbody .run-name")).to_have_text(["payments-20261127t1100z", "payments-20261127t0800z"])
    tabs.get_by_role("link", name="Conditions and events").click()
    page.wait_for_url(re.compile(r"\?tab=events$"))
    expect(page.locator("#conditions")).to_contain_text("Registered")
    events = page.locator("#events tbody tr")
    expect(events).to_have_count(1)
    expect(events.first).to_contain_text("BackupFailed")
    expect(page.locator("#events")).to_contain_text("Each run's own Events are on its page.")


@pytest.mark.parametrize("width", [390, 1280, 1920, 3440])
def test_conditions_and_events_can_be_compared_on_wide_screens(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto(PAYMENTS + "?tab=events")
    conditions = page.locator("#conditions").bounding_box()
    events = page.locator("#events").bounding_box()
    assert conditions is not None
    assert events is not None
    if width >= 1920:
        assert abs(conditions["y"] - events["y"]) <= 1
        assert events["x"] >= conditions["x"] + conditions["width"]
        for table in page.locator("#conditions .table-wrap, #events .table-wrap").all():
            assert table.evaluate("el => el.scrollWidth <= el.clientWidth + 1")
    else:
        assert events["y"] >= conditions["y"] + conditions["height"]


def test_a_tab_the_page_does_not_have_is_shown_as_such(page: Page) -> None:
    page.goto(PAYMENTS + "?tab=definition")
    expect(page.locator(".banner.warn")).to_have_text(
        "This link names the tab “definition”, which this page does not have; it shows the summary."
    )
    expect(page.locator("#backups")).to_be_visible()
    expect(page.get_by_role("navigation", name="payments").locator("[aria-current]")).to_have_count(0)


def test_a_data_sets_events_only_to_who_may_list_them(browser: Browser, console: Console) -> None:
    console.clusters["east"].denied[OPERATOR] = frozenset({"events"})
    page = open_context(browser, console, OPERATOR).new_page()
    page.goto(PAYMENTS + "?tab=events")
    expect(page.locator("#events .gap")).to_have_text(
        "Events need the right to list Events in shop; the conditions above carry the same facts."
    )
    expect(page.locator("#events table")).to_have_count(0)
    page.context.close()


def test_a_data_set_that_is_not_there_keeps_its_name(page: Page) -> None:
    response = page.goto("/clusters/east/namespaces/shop/datasets/gone")
    assert response is not None
    assert response.status == 404
    expect(page.get_by_role("heading", level=1)).to_have_text("gone")
    expect(page.locator(".banner")).to_contain_text("Cluster east has no data set gone in namespace shop.")
    expect(page.get_by_role("link", name="The data sets of shop")).to_have_attribute(
        "href", "/datasets?cluster=east&namespace=shop"
    )


def test_a_data_set_the_person_may_not_read_says_so(browser: Browser, console: Console) -> None:
    page = open_context(browser, console, KEYCLOAK_ONLY).new_page()
    response = page.goto(PAYMENTS)
    assert response is not None
    assert response.status == 403
    expect(page.get_by_role("heading", level=1)).to_have_text("payments")
    expect(page.locator(".banner")).to_contain_text("answered forbidden")
    page.context.close()


def test_no_protection_is_claimed_before_a_backup_completes(page: Page, console: Console) -> None:
    now = datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")
    console.clusters["east"].add(
        {
            "apiVersion": "backup.yoink-backup.org/v1alpha2",
            "kind": "Backup",
            "metadata": {"name": "carts-first", "namespace": "shop", "creationTimestamp": now},
            "spec": {"dataSetRef": {"name": "carts"}, "trigger": "schedule"},
            "status": {"phase": "Running", "startedAt": now},
        }
    )
    page.goto("/clusters/east/namespaces/shop/datasets/carts")
    expect(page.locator("#state h2")).to_have_text("No backup yet")
    expect(page.locator("#state")).to_contain_text("Its first backup runs now.")


def test_a_data_set_that_is_not_registered_gets_no_next_run(page: Page, console: Console) -> None:
    carts = console.clusters["east"].find("DataSet", "shop", "carts")
    enrollment = {**carts["status"]["enrollment"], "state": "Conflict"}
    console.clusters["east"].update("DataSet", "shop", "carts", {"status": {**carts["status"], "enrollment": enrollment}})
    page.goto("/clusters/east/namespaces/shop/datasets/carts")
    expect(page.locator("#state h2")).to_have_text("Registration problem")
    expect(page.locator("#backups dd").nth(1)).to_have_text(
        "None: the platform schedules no backup of a data set that is not registered."
    )
    expect(page.locator("#restore-tests dd").nth(1)).to_have_text(
        "None: the platform schedules no restore test of a data set that is not registered."
    )


def test_long_condition_messages_expand_in_place_and_print_in_full(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    status = cluster.find("DataSet", "shop", "payments")["status"]
    message = "A capture image is missing.\nThe repository has no matching digest."
    conditions = [{**status["conditions"][0], "message": message}]
    cluster.update("DataSet", "shop", "payments", {"status": {**status, "conditions": conditions}})
    page.set_viewport_size({"width": 390, "height": 844})
    page.goto(PAYMENTS + "?tab=events")
    row = page.locator("#conditions tr").filter(has_text="RecoveryBundle")
    summary = row.locator("summary")
    expect(summary).to_have_text("A capture image is missing.…", use_inner_text=True)
    expect(row.get_by_text("ImagesMissing", exact=True)).to_be_visible()
    preview_box = summary.bounding_box()
    heading_box = row.get_by_role("rowheader").bounding_box()
    assert preview_box is not None
    assert heading_box is not None
    assert preview_box["width"] >= heading_box["width"] - 1
    summary.focus()
    page.keyboard.press("Enter")
    expect(row.locator("pre")).to_have_text(message, use_inner_text=True)
    assert page.locator("#conditions .table-wrap").evaluate("box => box.scrollWidth <= box.clientWidth")
    page.keyboard.press("Enter")
    expect(row.locator("pre")).to_be_hidden()
    page.emulate_media(media="print")
    expect(row.locator("pre")).to_be_visible()
