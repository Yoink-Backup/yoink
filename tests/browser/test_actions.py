"""A data set's actions: Back up now and Test a restore are forms with their own URL (?do=) on its page. Each says what
will happen, whether the person may do it and, when not, which right is missing and which group holds it; what the
platform does not take yet (a reason); the same from the command line, kubectl and MCP; and one named button, after which
the console opens the new run. Stop is on a running run's page."""

from __future__ import annotations

import re
from datetime import UTC, datetime
from typing import TYPE_CHECKING
from urllib.parse import parse_qs, urlsplit

import pytest
from conftest import BACKUP_OPERATOR, OPERATOR, RUN_CREATOR, STORE_UPDATER, open_context, submitting
from playwright.sync_api import Browser, Page, expect

if TYPE_CHECKING:
    from conftest import Console

PAYMENTS = "/clusters/east/namespaces/shop/datasets/payments"
KEYCLOAK = "/clusters/east/namespaces/idp/datasets/postgresql"
NEWEST_POINT = "sha256:4f1d0c2a9b8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6c5b4a392817065f4e"


def as_person(browser: Browser, console: Console, token: str) -> Page:
    page = open_context(browser, console, token).new_page()
    submitting(page)
    return page


def test_back_up_now_starts_a_backup_and_opens_its_run(browser: Browser, console: Console) -> None:
    page = as_person(browser, console, BACKUP_OPERATOR)
    page.goto(PAYMENTS)
    page.locator(".heading .actions").get_by_role("link", name="Back up now").click()
    page.wait_for_url(re.compile(r"\?do=backup$"))
    form = page.get_by_role("dialog", name="Back up payments now")
    expect(form).to_be_visible()
    expect(form).to_contain_text("Starts one extra backup of shop/payments on east, with the same steps as a scheduled one.")
    expect(form.locator(".rights")).to_have_text("You may do this. It needs: create backups in namespace shop.")
    form.get_by_role("textbox", name="Reason").fill("before the schema migration")
    expect(form.locator(".equivalent")).to_contain_text('trigger: "request"')
    expect(form.locator(".equivalent")).to_contain_text("yoink backup shop/payments --cluster east --reason '<why>'")
    expect(form.locator(".equivalent")).to_contain_text(
        'start_backup {"namespace": "shop", "dataSet": "payments", "reason": "<why>"}'
    )
    form.get_by_role("button", name="Start backup").click()
    page.wait_for_url(re.compile(r"/clusters/east/namespaces/shop/runs/payments-\w+$"))
    created = [o for o in console.clusters["east"].objects if o["kind"] == "Backup" and o["spec"].get("trigger") == "request"]
    assert [o["spec"] for o in created] == [
        {
            "dataSetRef": {"name": "payments"},
            "trigger": "request",
            "reason": "before the schema migration",
            "requestedBy": "oidc:backup-operator",
        }
    ]
    expect(page.get_by_role("heading", level=1)).to_have_text(created[0]["metadata"]["name"])
    expect(page.locator("#why-title + p")).to_contain_text("oidc:backup-operator requested it")
    expect(page.locator(".card .reason-given")).to_have_text("Their reason: “before the schema migration”")
    page.context.close()


def test_without_the_right_the_form_says_which_and_who_has_it(browser: Browser, console: Console) -> None:
    page = as_person(browser, console, OPERATOR)
    page.goto(PAYMENTS)
    button = page.locator(".heading .actions").get_by_role("link", name="Back up now")
    expect(button).to_have_attribute("aria-disabled", "true")
    # locked, yet focusable and followed: it opens the form that says why
    button.focus()
    page.keyboard.press("Enter")
    page.wait_for_url(re.compile(r"\?do=backup$"))
    form = page.get_by_role("dialog", name="Back up payments now")
    expect(form.locator(".rights")).to_have_text(
        "You may not do this. It needs: create backups in namespace shop. Your sign-in oidc:operator"
        " (groups operators) does not have it. The group backup-operators has it:"
        " ask to join it, or send this link to someone in it; the form opens as you see it."
    )
    expect(form.get_by_role("button", name="Start backup")).to_be_disabled()
    page.context.close()


def test_a_restore_test_of_the_newest_or_a_chosen_point(browser: Browser, console: Console) -> None:
    page = as_person(browser, console, BACKUP_OPERATOR)
    page.goto(PAYMENTS)
    page.locator(".heading .actions").get_by_role("link", name="Test a restore").click()
    page.wait_for_url(re.compile(r"\?do=test$"))
    form = page.get_by_role("dialog", name="Test a restore of payments")
    point = form.get_by_role("combobox", name="Recovery point")
    expect(point).to_have_value(NEWEST_POINT)
    expect(form).to_contain_text("into a throwaway target without a network address, checks it and deletes it")
    # the newest point of the fixture has no restore test in the cluster
    expect(point.locator("option").first).to_have_text(
        re.compile(r"^\d+ \w+ \d{4} \d\d:\d\d UTC · 5\.2 MB · newest · no restore test on record$")
    )
    expect(form.get_by_role("textbox", name="Reason")).not_to_have_attribute("required", "")
    expect(form.locator("label[for=action-reason] .field-flag")).to_have_text("optional")
    expect(form.locator(".rights")).to_have_text(
        "You may do this. It needs: create restores in namespace shop, and update postgresqldatabases/payments in namespace shop (its store)."
    )
    expect(form.locator(".equivalent")).to_contain_text(
        f"yoink restore shop/payments --cluster east --mode drill --point {NEWEST_POINT} --request-name payments-test-"
    )
    form.get_by_role("textbox", name="Reason").fill("after the restore drill review")
    form.get_by_role("button", name="Start restore test").click()
    page.wait_for_url(re.compile(r"/clusters/east/namespaces/shop/runs/payments-test-\w+$"))
    created = [
        o
        for o in console.clusters["east"].objects
        if o["kind"] == "Restore" and o["metadata"]["name"].startswith("payments-test-")
    ]
    assert [(o["spec"]["mode"], o["spec"]["recoveryPointRef"]["id"], o["spec"]["reason"]) for o in created] == [
        ("drill", NEWEST_POINT, "after the restore drill review")
    ]
    other = "sha256:" + "0" * 64
    page.goto(PAYMENTS + "?do=test&point=" + other)
    form = page.get_by_role("dialog", name="Test a restore of payments")
    point = form.get_by_role("combobox", name="Recovery point")
    expect(point).to_have_value(other)
    warning = form.get_by_text(f"This link names the point {other}, which is not among this data set's sealed points.")
    expect(warning).to_be_visible()
    point.select_option(NEWEST_POINT)
    expect(warning).to_be_hidden()
    point.select_option(other)
    expect(warning).to_be_visible()
    # a point that is no point's ID never reaches the page, nor the commands it offers to copy
    response = page.goto(PAYMENTS + "?do=test&point=x%0AEOF%0Arm%20-rf%20%2F%0A")
    assert response is not None
    assert response.status == 400
    page.context.close()


def test_the_restore_form_says_what_each_restore_does_and_asks_for_a_reason_when_it_needs_one(
    browser: Browser, console: Console
) -> None:
    page = as_person(browser, console, BACKUP_OPERATOR)
    older = "sha256:" + "3c" * 32
    page.goto(PAYMENTS + "?do=test&show=all&tab=runs")
    form = page.get_by_role("dialog", name="Test a restore of payments")
    form.get_by_role("combobox", name="Recovery point").select_option(older)
    assert parse_qs(urlsplit(page.url).query)["point"] == [older]
    choices = form.get_by_role("group", name="What to do").get_by_role("link")
    expect(choices).to_have_count(2)
    expect(choices.nth(0)).to_have_attribute("aria-current", "true")
    expect(choices.nth(0)).to_contain_text("Test a restore")
    expect(choices.nth(0)).to_contain_text("Live data and the app are not touched.")
    expect(choices.nth(1)).not_to_have_attribute("aria-current", "true")
    expect(choices.nth(1)).to_contain_text("Restore a separate copy")
    expect(choices.nth(1)).to_contain_text("The app keeps using the live store. Needs a reason.")
    # every field has its label above it and its hint below: nothing shares a line
    for field in form.locator(".field").all():
        boxes = [part.bounding_box() for part in field.locator(":scope > *").all()]
        assert all(box is not None for box in boxes)
        tops = [box["y"] for box in boxes if box is not None]
        assert tops == sorted(set(tops)), tops
    expect(form.locator("#action-reason-hint")).to_have_text(
        "Why you ask, in your words. The run shows it to everyone who may read it."
    )
    # switching restore modes keeps the point the operator picked, the tab, and the expanded history
    choices.nth(1).click()
    page.wait_for_url(re.compile(r"\?do=beside"))
    assert parse_qs(urlsplit(page.url).query) == {"do": ["beside"], "point": [older], "show": ["all"], "tab": ["runs"]}
    form = page.get_by_role("dialog", name="Restore a separate copy of payments")
    expect(form.get_by_role("combobox", name="Recovery point")).to_have_value(older)
    expect(form.get_by_role("textbox", name="Reason")).to_have_attribute("required", "")
    expect(form.locator("label[for=action-reason] .field-flag")).to_have_text("required")
    expect(form.get_by_role("group", name="What to do").get_by_role("link").nth(1)).to_have_attribute("aria-current", "true")
    # a raw ID is never asked for: the form has no text box but the reason's
    expect(form.get_by_role("textbox")).to_have_count(1)
    page.context.close()


def test_a_restore_is_offered_only_to_who_the_clusters_admission_lets_restore(browser: Browser, console: Console) -> None:
    """Admission refuses a person's restore of a store they may not update, and a separate copy without the right to
    create a store of its kind. The forms ask the cluster for those rights too, lock what it would refuse and say which
    right is missing: the right to create Restores alone restores nothing."""
    page = as_person(browser, console, RUN_CREATOR)
    page.goto(PAYMENTS)
    actions = page.locator(".heading .actions")
    expect(actions.get_by_role("link", name="Back up now")).not_to_have_attribute("aria-disabled", "true")
    for name in ("Test a restore", "Restore a separate copy"):
        expect(actions.get_by_role("link", name=name)).to_have_attribute("aria-disabled", "true")
        expect(page.locator("#restore").get_by_role("link", name=name)).to_have_attribute("aria-disabled", "true")
    page.goto(PAYMENTS + "?do=beside")
    form = page.get_by_role("dialog", name="Restore a separate copy of payments")
    expect(form.locator(".rights")).to_have_text(
        "You may not do this. It needs: create restores in namespace shop, and update postgresqldatabases/payments in namespace shop (its store),"
        " and create postgresqldatabases in namespace shop (the copy's store)."
        " Your sign-in oidc:run-creator (groups operators) lacks: update postgresqldatabases/payments in namespace shop (its store),"
        " and create postgresqldatabases in namespace shop (the copy's store)."
        " The console is not told which group holds this right."
    )
    expect(form.get_by_role("button", name="Restore a separate copy")).to_be_disabled()
    page.goto(PAYMENTS + "?do=test")
    form = page.get_by_role("dialog", name="Test a restore of payments")
    expect(form.locator(".rights")).to_contain_text(
        "lacks: update postgresqldatabases/payments in namespace shop (its store). The console"
    )
    expect(form.get_by_role("button", name="Start restore test")).to_be_disabled()
    page.context.close()
    # who may update the store but create none tests a restore, and gets no separate copy
    page = as_person(browser, console, STORE_UPDATER)
    page.goto(PAYMENTS)
    actions = page.locator(".heading .actions")
    expect(actions.get_by_role("link", name="Test a restore")).not_to_have_attribute("aria-disabled", "true")
    expect(actions.get_by_role("link", name="Restore a separate copy")).to_have_attribute("aria-disabled", "true")
    page.goto(PAYMENTS + "?do=beside")
    form = page.get_by_role("dialog", name="Restore a separate copy of payments")
    expect(form.locator(".rights")).to_contain_text(
        "lacks: create postgresqldatabases in namespace shop (the copy's store). The console"
    )
    expect(form.get_by_role("button", name="Restore a separate copy")).to_be_disabled()
    page.goto(PAYMENTS + "?do=test")
    expect(page.get_by_role("dialog").get_by_role("button", name="Start restore test")).to_be_enabled()
    page.context.close()


def test_the_restore_form_fits_a_phone(browser: Browser, console: Console) -> None:
    context = open_context(browser, console, BACKUP_OPERATOR, 390, 844)
    page = context.new_page()
    page.goto(PAYMENTS + "?do=beside")
    form = page.get_by_role("dialog", name="Restore a separate copy of payments")
    assert page.evaluate("document.documentElement.scrollWidth <= document.documentElement.clientWidth")
    frame = form.bounding_box()
    assert frame is not None
    assert frame["x"] >= 0
    assert frame["x"] + frame["width"] <= 390
    for control in form.locator("select, input:not([type=hidden]), .choice, .hint").all():
        box = control.bounding_box()
        assert box is not None
        assert box["x"] >= frame["x"]
        assert box["x"] + box["width"] <= frame["x"] + frame["width"]
    rights = form.locator(".rights")
    requirements = rights.get_by_text(re.compile("It needs:"))
    expect(requirements).to_be_hidden()
    summary = rights.get_by_text("You may do this.", exact=True)
    summary.focus()
    page.keyboard.press("Enter")
    expect(requirements).to_be_visible()
    expect(requirements).to_contain_text("create postgresqldatabases in namespace shop")
    # the form's button stays in reach, however long the form is
    expect(form.get_by_role("button", name="Restore a separate copy")).to_be_in_viewport()
    context.close()


def test_an_action_the_page_does_not_have_is_shown_as_such(page: Page) -> None:
    page.goto(PAYMENTS + "?do=restore")
    expect(page.locator(".banner.warn")).to_have_text(
        "This link names the action “restore”, which this page does not have yet; it shows no form."
    )
    expect(page.get_by_role("dialog")).to_have_count(0)


def test_cancel_closes_the_form_and_its_url(page: Page) -> None:
    page.goto(PAYMENTS + "?do=backup")
    page.get_by_role("dialog").get_by_role("link", name="Cancel").click()
    page.wait_for_url(re.compile(re.escape(PAYMENTS) + "$"))
    page.goto(PAYMENTS + "?do=backup")
    page.keyboard.press("Escape")
    page.wait_for_url(re.compile(re.escape(PAYMENTS) + "$"))
    expect(page.get_by_role("dialog")).to_have_count(0)


def running_backup(console: Console) -> str:
    """A backup of shop/orders that runs now, and its page."""
    now = datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")
    console.clusters["east"].add(
        {
            "apiVersion": "backup.yoink-backup.org/v1alpha2",
            "kind": "Backup",
            "metadata": {"name": "orders-manual", "namespace": "shop", "creationTimestamp": now},
            "spec": {"dataSetRef": {"name": "orders"}, "trigger": "request", "requestedBy": "oidc:anna"},
            "status": {
                "phase": "Running",
                "startedAt": now,
                "steps": [{"index": 1, "phase": "capture", "state": "Running", "job": "yk-o-m-c1-a1", "attempt": 1}],
            },
        }
    )
    return "/clusters/east/namespaces/shop/runs/orders-manual"


def test_stop_asks_the_platform_to_stop_a_running_run(browser: Browser, console: Console) -> None:
    run = running_backup(console)
    page = as_person(browser, console, BACKUP_OPERATOR)
    page.goto(run)
    page.locator(".heading .actions").get_by_role("link", name="Stop").click()
    page.wait_for_url(re.compile(r"\?do=stop$"))
    form = page.get_by_role("dialog", name="Stop orders-manual")
    expect(form.locator(".rights")).to_have_text("You may do this. It needs: patch backups in namespace shop.")
    expect(form.locator(".equivalent")).to_contain_text("yoink stop shop/orders-manual --cluster east")
    form.get_by_role("textbox", name="Reason").fill("wrong slot")
    form.get_by_role("button", name="Stop run").click()
    page.wait_for_url(re.compile(re.escape(run) + "$"))
    stop = console.clusters["east"].find("Backup", "shop", "orders-manual")["spec"]["stop"]
    assert stop == {"reason": "wrong slot", "requestedBy": "oidc:backup-operator"}
    expect(page.locator(".banner.run .stopping")).to_have_text(
        "Stopping. oidc:backup-operator asked for it: “wrong slot”; the platform ends its running step now."
    )
    status = console.clusters["east"].find("Backup", "shop", "orders-manual")["status"]
    console.clusters["east"].update("Backup", "shop", "orders-manual", {"status": {**status, "phase": "Stopped"}})
    expect(page.locator(".banner.off")).to_contain_text("Stopped by oidc:backup-operator: wrong slot.")
    page.context.close()


def test_without_the_right_to_stop_the_form_says_who_has_it(browser: Browser, console: Console) -> None:
    run = running_backup(console)
    page = as_person(browser, console, OPERATOR)
    page.goto(run + "?do=stop")
    form = page.get_by_role("dialog", name="Stop orders-manual")
    expect(form.locator(".rights")).to_contain_text("You may not do this. It needs: patch backups in namespace shop.")
    expect(form.locator(".rights")).to_contain_text("The group backup-operators has it")
    expect(form.get_by_role("button", name="Stop run")).to_be_disabled()
    page.context.close()


def test_restore_commands_follow_the_recovery_point_selection(browser: Browser, console: Console) -> None:
    page = as_person(browser, console, BACKUP_OPERATOR)
    older = "sha256:" + "3c" * 32
    for mode in ("test", "beside"):
        page.goto(PAYMENTS + "?do=" + mode)
        form = page.get_by_role("dialog")
        point = form.get_by_role("combobox", name="Recovery point")
        commands = form.locator(".equivalent pre")
        expect(commands).to_have_count(3)
        for selected in (older, NEWEST_POINT):
            point.select_option(selected)
            for command in commands.all():
                expect(command).to_contain_text(selected)
    page.context.close()


def test_phone_restore_picker_shows_the_selected_points_test_result(phone: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    tested_id = cluster.find("RecoveryPoint", "shop", "orders.20261126t110030z")["spec"]["id"]
    name = "orders-test-latest-20261127t1000z"
    drill = cluster.find("Restore", "shop", name)["spec"]
    cluster.update("Restore", "shop", name, {"spec": {**drill, "recoveryPointRef": {"id": tested_id}}})
    phone.goto(f"/clusters/east/namespaces/shop/datasets/orders?do=test&point={tested_id}")
    point = phone.get_by_role("combobox", name="Recovery point")
    hint = phone.locator("#action-point-hint")
    tested = point.locator("option", has_text="restore test passed")
    untested = point.locator("option", has_text="no restore test on record")
    expect(hint).to_contain_text("restore test passed", use_inner_text=True)
    for option, result in ((untested, "no restore test on record"), (tested, "restore test passed")):
        point.select_option(label=option.first.inner_text())
        expect(hint).to_contain_text(result, use_inner_text=True)


@pytest.mark.parametrize("width", [390, 3440])
def test_restore_form_and_expanded_commands_share_wide_screens(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto(PAYMENTS + "?do=test")
    form = page.get_by_role("dialog")
    point = form.get_by_role("combobox", name="Recovery point")
    disclosure = form.locator(".equivalent")
    disclosure.locator("summary").click()
    field = point.bounding_box()
    commands = disclosure.bounding_box()
    assert field is not None
    assert commands is not None
    if width == 3440:
        assert commands["x"] >= field["x"] + field["width"]
        assert commands["y"] <= field["y"] < commands["y"] + commands["height"]
    else:
        assert commands["y"] >= field["y"] + field["height"]
    assert form.evaluate("dialog => dialog.scrollWidth <= dialog.clientWidth")
    expect(form.get_by_role("link", name="Cancel")).to_be_in_viewport()
    disclosure.locator("summary").click()
    expect(disclosure.locator("pre").first).to_be_hidden()


def test_restore_picker_shows_one_choice_per_sealed_point(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    backup = cluster.find("Backup", "shop", "payments-20261127t0800z")
    status = backup["status"]
    cluster.add(
        {
            **backup,
            "metadata": {"name": "payments-second-record", "namespace": "shop"},
            "status": {**status, "finishedAt": "2025-01-01T01:00:00Z"},
        }
    )
    page.goto(PAYMENTS + "?do=test")
    picker = page.get_by_role("combobox", name="Recovery point")
    newest = picker.locator(f'option[value="{NEWEST_POINT}"]')
    expect(newest).to_have_count(1)
    expect(newest).to_contain_text("newest")
    expect(newest).not_to_contain_text("1 Jan 2025")
    expect(picker).to_have_value(NEWEST_POINT)
    expect(picker.get_by_role("option")).to_have_count(2)
