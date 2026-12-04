"""The Runs list and a run's page: every backup, restore test and restore in scope, filtered by the URL, and one layout for
a run of either engine with its outcome, why it started, what it backs up or restores, its steps with their Jobs,
attempts and logs, the same from a terminal and its object. Where the platform lacks a fact the page says so."""

from __future__ import annotations

import re
from datetime import UTC, datetime
from typing import TYPE_CHECKING
from urllib.parse import parse_qs, urlsplit

import pytest
from conftest import KEYCLOAK_ONLY, OPERATOR, following, open_context, pick
from playwright.sync_api import Browser, Page, expect

if TYPE_CHECKING:
    from conftest import Console

FAILED_BACKUP = "/clusters/east/namespaces/shop/runs/payments-20261127t1100z"
PASSED_TEST = "/clusters/east/namespaces/shop/runs/orders-test-latest-20261127t1000z"
FAILED_DRILL = "/clusters/east/namespaces/wiki/runs/postgresql-drill-20261126"
RUNNING_RESTORE = "/clusters/east/namespaces/idp/runs/postgresql-beside-20261127"
EARLIER_BACKUP = "/clusters/east/namespaces/idp/runs/postgresql-backup-29929436"


def runs(page: Page) -> list[str]:
    names = page.locator("#runs tbody th .run-name").all_text_contents()
    return [name.strip() for name in names]


def query(page: Page) -> dict[str, list[str]]:
    return parse_qs(urlsplit(page.url).query)


@pytest.mark.parametrize(
    ("query", "location"),
    [("", "shop · east"), ("?cluster=east", "shop"), ("?cluster=east&namespace=shop", "")],
)
def test_run_rows_show_only_the_unselected_location(page: Page, query: str, location: str) -> None:
    page.goto("/runs" + query)
    row = page.locator("#runs tr", has=page.locator(f'a[href="{FAILED_BACKUP}"]'))
    cell = row.locator("td[data-label='Data set']")
    expect(cell.get_by_role("link", name="payments")).to_have_attribute(
        "href", "/clusters/east/namespaces/shop/datasets/payments"
    )
    expect(cell.locator("small")).to_have_text([location] if location else [])


def test_namespace_with_only_a_backup_run_is_selectable(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    backup = cluster.find("Backup", "shop", "payments-20261127t1100z")
    cluster.add({**backup, "metadata": {**backup["metadata"], "namespace": "former-store", "uid": "former-store-backup"}})
    page.goto("/runs?cluster=east")
    picker = page.get_by_role("combobox", name="Namespace")
    expect(picker.locator('option[value="former-store"]')).to_have_count(1)
    pick(picker, "former-store")
    expect(page.locator("#runs .run-name")).to_have_text("payments-20261127t1100z")
    expect(picker.locator("option:checked")).to_have_text("former-store")
    expect(page.get_by_role("region", name="Scope")).not_to_contain_text("holds no records")


def test_a_retained_run_links_to_points_after_its_data_set_is_gone(page: Page, console: Console) -> None:
    console.clusters["east"].remove("DataSet", "shop", "orders")
    page.goto("/runs?cluster=east&namespace=shop")
    row = page.locator("#runs tr", has=page.locator(f'a[href="{PASSED_TEST}"]'))
    cell = row.locator("td[data-label='Data set']")
    expect(cell).to_have_text("orders")
    expect(cell.get_by_role("link")).to_have_count(0)
    row.get_by_role("rowheader").get_by_role("link").click()
    expect(page.locator(".heading .sub")).to_contain_text("orders")
    expect(page.locator(".heading .sub a")).to_have_count(0)
    page.get_by_role("link", name="the recovery points of orders").click()
    expect(page).to_have_url(re.compile(r"/points\?"))
    assert query(page) == {"cluster": ["east"], "namespace": ["shop"], "dataset": ["orders"]}
    expect(page.get_by_role("table", name="Recovery points of shop/orders in east")).to_be_visible()


def test_the_runs_list_every_kind_with_its_outcome_and_why(page: Page) -> None:
    page.goto("/runs?cluster=east")
    names = runs(page)
    for name in (
        "payments-20261127t1100z",
        "orders-test-latest-20261127t1000z",
        "postgresql-drill-20261126",
        "postgresql-beside-20261127",
        "postgresql-backup-29929436",
    ):
        assert name in names
    failed = page.locator("#runs tr", has=page.locator(".run-name", has_text="payments-20261127t1100z"))
    expect(failed.get_by_role("link", name="Backup")).to_have_attribute("href", FAILED_BACKUP)
    expect(failed.locator("td[data-label=Outcome]")).to_contain_text("The step could not sign in to the data store.")
    expect(failed.locator("td[data-label=Why]")).to_contain_text("Schedule, slot")
    expect(failed).to_have_class(re.compile(r"\bproblem\b"))
    test = page.locator("#runs tr", has=page.locator(".run-name", has_text="orders-test-latest"))
    expect(test.get_by_role("link")).to_contain_text(["Restore test"])
    expect(test.locator(".badge")).to_have_text("Passed")
    running = page.locator("#runs tr", has=page.locator(".run-name", has_text="postgresql-beside-20261127"))
    expect(running.locator(".badge")).to_have_text("Running · step 2 of 3")
    expect(running.locator("td[data-label=Why]")).to_have_text("oidc:anna: check the migration of 26 Nov")


@pytest.mark.parametrize("path", ["/runs?cluster=east", "/clusters/east/namespaces/shop/datasets/payments?tab=runs"])
def test_a_run_link_names_and_opens_the_individual_run(page: Page, path: str) -> None:
    page.goto(path)
    name = "payments-20261127t1100z"
    link = page.get_by_role("link", name=f"Backup {name}", exact=True)
    expect(link.get_by_text(name, exact=True)).to_be_visible()
    link.focus()
    page.keyboard.press("Enter")
    page.wait_for_url(re.compile(re.escape(FAILED_BACKUP) + "$"))


def test_the_runs_filters_live_in_the_url_and_apply_at_once(page: Page, browser: Browser, console: Console) -> None:
    page.goto("/runs?cluster=east")
    pick(page.get_by_role("combobox", name="Kind"), "backup")
    page.wait_for_url(re.compile(r"kind=backup"))
    pick(page.get_by_role("combobox", name="Outcome"), "failed")
    page.wait_for_url(re.compile(r"outcome=failed"))
    assert query(page) == {"cluster": ["east"], "kind": ["backup"], "outcome": ["failed"]}
    assert sorted(runs(page)) == ["payments-20261127t1100z", "postgresql-backup-29929436"]
    other = open_context(browser, console, OPERATOR).new_page()
    other.goto(page.url)
    expect(other.get_by_role("combobox", name="Kind")).to_have_value("backup")
    assert sorted(runs(other)) == sorted(runs(page))
    other.context.close()


def test_runs_filter_by_starter_and_date(page: Page) -> None:
    page.goto("/runs?cluster=east&by=person")
    names = runs(page)
    assert "postgresql-beside-20261127" in names
    assert "payments-20261127t1100z" not in names
    page.goto("/runs?cluster=east&from=2099-01-01")
    expect(page.locator("#runs")).to_have_count(0)
    expect(page.locator(".empty-state")).to_contain_text("No run matches the filters")


def test_an_unknown_filter_value_is_shown_not_replaced(page: Page) -> None:
    page.goto("/runs?cluster=east&kind=nightly&from=yesterday")
    expect(page.get_by_role("combobox", name="Kind")).to_have_value("nightly")
    expect(page.get_by_role("combobox", name="Kind").locator("option:checked")).to_have_text("nightly (unknown)")
    expect(page.locator("main")).to_contain_text("“nightly”, which this page does not know")
    expect(page.locator("main")).to_contain_text("“yesterday”")


def test_the_runs_of_a_data_set_name_it_and_widen_again(page: Page) -> None:
    page.goto("/runs?cluster=east&namespace=shop&dataset=payments")
    assert sorted(runs(page)) == ["payments-20261127t0800z", "payments-20261127t1100z"]
    page.get_by_role("link", name=re.compile("Data set: payments")).click()
    expect(page).to_have_url(re.compile(r"/runs\?cluster=east&namespace=shop$"))


def test_removing_the_data_set_filter_keeps_the_other_run_choices(page: Page) -> None:
    page.goto("/runs?cluster=east&namespace=shop&dataset=payments&kind=backup&sort=oldest&from=2000-01-01")
    original = query(page)
    original.pop("dataset")
    payments = runs(page)
    page.get_by_role("link", name=re.compile("Data set: payments")).click()
    assert query(page) == original
    assert set(payments) < set(runs(page))
    expect(page.get_by_role("combobox", name="Kind")).to_have_value("backup")
    expect(page.get_by_role("combobox", name="Order")).to_have_value("oldest")


@pytest.mark.parametrize(
    ("old", "new"),
    [
        ("/restores?cluster=east", r"/runs\?cluster=east$"),
        ("/clusters/east/restores?namespace=idp", r"/runs\?cluster=east&namespace=idp$"),
        ("/restores?cluster=east#restore-wiki/postgresql-drill-20261126", re.escape(FAILED_DRILL) + "$"),
        ("/restores#restore-east/idp/postgresql-beside-20261127", re.escape(RUNNING_RESTORE) + "$"),
        (
            "/clusters/east/runs/detail?namespace=shop&dataset=payments&backup=payments-20261127t1100z",
            re.escape(FAILED_BACKUP) + "$",
        ),
        (
            "/clusters/east/runs/detail?namespace=idp&dataset=postgresql&job=postgresql-backup-29929436&uid=job-kc-backup",
            re.escape(EARLIER_BACKUP) + "$",
        ),
    ],
)
def test_links_from_before_open_the_runs(page: Page, old: str, new: str) -> None:
    page.goto(old)
    expect(page).to_have_url(re.compile(new))


def test_a_failed_procedure_backup_says_where_and_why(page: Page) -> None:
    page.goto(FAILED_BACKUP)
    expect(page).to_have_title("Failed · Run payments-20261127t1100z · Yoink!")
    expect(page.get_by_role("heading", level=1)).to_have_text("payments-20261127t1100z")
    expect(page.locator(".breadcrumbs li")).to_have_text(
        ["Runs", "Cluster east", "Namespace shop", "Run payments-20261127t1100z"]
    )
    expect(page.locator("#main-menu [aria-current=page]")).to_have_text("Runs")
    expect(page.locator(".heading .sub")).to_have_text("Backup of payments")
    banner = page.locator(".banner.fail")
    expect(banner).to_contain_text("at step 1, “Capture step 1”")
    expect(banner.locator("pre")).to_contain_text("capture step 1 failed: pg_dump: error: connection to server failed")
    step = page.locator("#step-1")
    expect(step).to_have_attribute("open", "")
    expect(step).to_contain_text('"pg_dump" "--format=custom" "--file=/point/database.dump"')
    expect(step.locator("table.attempts")).to_contain_text("yk-backup-p11-c1-a1-7xq2z")
    expect(step.locator("td[data-label=Exit]")).to_contain_text("1 from capture")
    expect(step.locator("td[data-label=Node]")).to_have_text("node-a")
    expect(step.locator("summary").first).to_contain_text("4 s")
    expect(step.locator("pre.log")).to_contain_text("password authentication failed")
    # the tier rule the scheduler recorded on the run
    expect(page.locator("#why-title + p")).to_contain_text("The schedule started it, for the slot of")
    expect(page.locator("#why-title + p")).to_contain_text("of tier T2, which backs up every hour.")
    expect(page.locator("main")).to_contain_text("The copies to the other sites happen after the backup")


def test_a_run_page_ends_with_the_terminal_and_its_object(page: Page) -> None:
    page.goto(FAILED_BACKUP)
    terminal = page.locator("details", has_text="The same from a terminal")
    expect(terminal).not_to_have_attribute("open", "")
    terminal.locator("summary").click()
    expect(terminal).to_contain_text("kubectl --context east-admin -n shop get backup payments-20261127t1100z -o yaml")
    raw = page.locator("details", has_text="Raw object")
    raw.locator("summary").click()
    expect(raw.locator("pre")).to_contain_text("kind: Backup")
    expect(raw.locator("pre")).not_to_contain_text("managedFields")


def test_a_passed_restore_test_groups_its_steps_by_phase(page: Page) -> None:
    page.goto(PASSED_TEST)
    expect(page).to_have_title("Passed · Run orders-test-latest-20261127t1000z · Yoink!")
    expect(page.locator(".banner.ok")).to_contain_text("passed its checks")
    expect(page.locator("h3.phase")).to_have_text(["Fetch", "Target", "Restore", "Verify"])
    expect(page.locator("details.step summary .step-title")).to_have_text(
        ["Fetch and check the point", "Start the target", "Restore step 1", "Verify step 1"]
    )
    expect(page.locator("details.step[open]")).to_have_count(0)
    expect(page.locator("#why-title + p")).to_contain_text("Rule 1 of tier T2 started it, for the slot of")
    expect(page.locator("#why-title + p")).to_contain_text(": it tests a restore of the newest point every day.")


def test_a_running_restore_opens_its_running_step(page: Page) -> None:
    page.goto(RUNNING_RESTORE)
    expect(page).to_have_title(re.compile(r"^Running · step 2 of 3 · Run postgresql-beside-20261127"))
    expect(page.locator(".banner.run")).to_contain_text("Running · step 2 of 3")
    expect(page.locator("#step-2")).to_have_attribute("open", "")
    expect(page.locator("#step-3 .badge")).to_have_text("Waiting")
    expect(page.locator("#why-title + p")).to_contain_text("oidc:anna requested it")
    expect(page.locator(".card .reason-given")).to_have_text("Their reason: “check the migration of 26 Nov”")


def test_a_link_to_a_step_opens_it(page: Page) -> None:
    page.goto(PASSED_TEST + "#step-2")
    expect(page.locator("#step-2")).to_have_attribute("open", "")
    expect(page.locator("#step-2")).to_be_in_viewport()


def test_a_run_that_is_gone_keeps_its_name(page: Page) -> None:
    response = page.goto("/clusters/east/namespaces/shop/runs/long-gone")
    assert response is not None
    assert response.status == 404
    expect(page.get_by_role("heading", level=1)).to_have_text("long-gone")
    expect(page.locator(".banner")).to_contain_text("This run is not here")
    expect(page.locator("#main-menu [aria-current=page]")).to_have_text("Runs")


def test_a_change_patches_the_run_in_place_and_keeps_a_step_the_person_opened(page: Page, console: Console) -> None:
    page.goto(RUNNING_RESTORE)
    following(page)
    first = page.locator("#step-1")
    first.locator("summary").click()
    expect(first).to_have_attribute("open", "")
    current = page.locator(".banner.run h2 a")
    expect(current).to_have_attribute("href", "#step-2")
    restore = console.clusters["east"].find("Restore", "idp", "postgresql-beside-20261127")
    steps = restore["status"]["steps"]
    steps[1] = {**steps[1], "state": "Succeeded", "finished": steps[1]["started"]}
    steps[2] = {**steps[2], "state": "Running", "started": steps[1]["started"]}
    console.clusters["east"].update(
        "Restore", "idp", "postgresql-beside-20261127", {"status": {**restore["status"], "steps": steps}}
    )
    expect(page.locator("#step-2 .badge")).to_have_text("Succeeded")
    expect(page.locator("#step-3")).to_have_attribute("open", "")
    expect(first).to_have_attribute("open", "")
    expect(page).to_have_title(re.compile(r"^Running · step 3"))
    expect(current).to_have_attribute("href", "#step-3")
    current.click()
    expect(page.locator("#step-3 summary")).to_be_in_viewport()


def test_a_namespace_only_operator_reads_the_runs_of_their_namespace(browser: Browser, console: Console) -> None:
    context = open_context(browser, console, KEYCLOAK_ONLY)
    page = context.new_page()
    page.goto(RUNNING_RESTORE)
    expect(page.get_by_role("heading", level=1)).to_have_text("postgresql-beside-20261127")
    response = page.goto(FAILED_BACKUP)
    assert response is not None
    assert response.status == 403
    expect(page.locator(".banner")).to_contain_text("You may not read this run")
    context.close()


@pytest.mark.parametrize("path", ["/runs?cluster=east", FAILED_BACKUP, RUNNING_RESTORE])
def test_the_runs_fit_a_phone(phone: Page, path: str) -> None:
    phone.goto(path)
    assert phone.evaluate("document.documentElement.scrollWidth") <= 390


def test_a_classified_failure_says_it_in_plain_words_and_what_to_do(page: Page) -> None:
    page.goto(FAILED_BACKUP)
    banner = page.locator(".banner.fail")
    expect(banner).to_contain_text("In plain words: The step could not sign in to the data store.")
    expect(banner).to_contain_text(
        "What to do: Check the credential the step's grant provides and whether the data store accepts it."
    )
    expect(banner.locator("pre")).to_contain_text("password authentication failed")
    expect(banner).not_to_contain_text("no classification")
    said = banner.locator("pre").text_content() or ""
    assert said.count("password authentication failed") == 1, "the tool's line once"
    step = page.locator("#step-1")
    expect(step).to_contain_text("The step could not sign in to the data store.")
    expect(step).to_contain_text("AuthenticationFailed")
    page.goto("/runs?cluster=east&kind=backup&outcome=failed")
    row = page.locator("#runs tr", has=page.locator(".run-name", has_text="payments-20261127t1100z"))
    expect(row.locator("td[data-label=Outcome]")).to_contain_text("The step could not sign in to the data store.")


def test_an_unclassified_failure_says_its_reason_in_words_once(page: Page) -> None:
    page.goto(FAILED_DRILL)
    # no class of the failure catalog: the reason code's words, with the code beside them
    expect(page.locator(".banner.fail")).to_contain_text("In plain words: The checks of the restored data failed. VerifyFailed")
    expect(page.locator("#step-3")).not_to_contain_text("In plain words")


def test_a_runs_events_are_listed_newest_first_and_verbatim(page: Page, console: Console) -> None:
    page.goto(FAILED_BACKUP)
    following(page)
    events = page.locator("#events tbody tr")
    expect(events).to_have_count(3)
    expect(events.first).to_contain_text("CaptureFailed")
    expect(events.first).to_contain_text("failed: AuthenticationFailed: pg_dump: error: connection to server failed")
    expect(events.last).to_contain_text("BackupStarted")
    expect(page.locator("#events")).not_to_contain_text("BackupFailed")  # the data set's Events belong to the data set
    failure = events.filter(has_text="CaptureFailed")
    message = console.clusters["east"].find("Event", "shop", "payments-1100.3")["message"]
    disclosure = failure.locator("summary")
    expect(disclosure).to_have_text(message[:120] + "…", use_inner_text=True)
    disclosure.focus()
    page.keyboard.press("Enter")
    expect(failure.locator("pre")).to_have_text(message)
    now = page.evaluate("new Date().toISOString().slice(0, 19) + 'Z'")
    console.clusters["east"].add(
        {
            "apiVersion": "v1",
            "kind": "Event",
            "metadata": {"name": "payments-1100.9", "namespace": "shop", "creationTimestamp": now},
            "involvedObject": {
                "apiVersion": "backup.yoink-backup.org/v1alpha2",
                "kind": "Backup",
                "name": "payments-20261127t1100z",
                "namespace": "shop",
            },
            "type": "Normal",
            "reason": "Noted",
            "message": "a later word",
            "firstTimestamp": now,
            "lastTimestamp": now,
            "count": 1,
        }
    )
    expect(events).to_have_count(4)
    expect(events.first).to_contain_text("a later word")
    expect(disclosure).to_be_focused()
    expect(failure.locator("pre")).to_be_visible()
    page.keyboard.press("Enter")
    expect(failure.locator("pre")).to_be_hidden()
    page.emulate_media(media="print")
    expect(failure.locator("pre")).to_be_visible()


def test_a_run_shows_events_only_to_who_may_list_them(browser: Browser, console: Console) -> None:
    # the person's right to list Events decides, asked before any Event is read: no table, no error
    console.clusters["east"].denied[OPERATOR] = frozenset({"events"})
    context = open_context(browser, console, OPERATOR)
    page = context.new_page()
    events: list[str] = []
    page.on("request", lambda request: events.append(request.url) if "events=" in request.url else None)
    page.goto(FAILED_BACKUP)
    expect(page.locator("#events .gap")).to_have_text(
        "Events need the right to list Events in shop; the steps above carry the same facts from the run's status."
    )
    expect(page.locator("#events table")).to_have_count(0)
    following(page)
    assert not [url for url in events if "events=Backup" in url], "the page follows no Events it may not read"
    page.goto("/clusters/east/namespaces/shop/datasets/payments?tab=events")
    expect(page.locator("#events .gap")).to_have_text(
        "Events need the right to list Events in shop; the conditions above carry the same facts."
    )
    context.close()


@pytest.mark.parametrize("width", [390, 3440])
def test_a_steps_job_configuration_and_preparation_open_on_demand(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto(FAILED_BACKUP)
    step = page.locator("#step-1")
    command = step.locator("dd > code.argv").first
    expect(command).to_be_hidden()
    expect(step.locator(".attempts")).to_be_visible()
    expect(step.get_by_role("log")).to_be_visible()
    toggle = step.get_by_text("Job configuration", exact=True)
    toggle.focus()
    page.keyboard.press("Enter")
    expect(command).to_be_visible()
    expect(command).to_contain_text('"pg_dump"')
    preparation = step.locator("details.preparation")
    expect(preparation.locator("summary")).to_have_text("2 containers run before it: claim, install")
    expect(preparation).not_to_have_attribute("open", "")
    expect(preparation).to_contain_text('"/yoink" "install" "/tools/yoink"')


def test_the_next_slot_is_never_in_the_past(page: Page) -> None:
    page.goto(FAILED_BACKUP)
    stamp = page.locator(".why", has_text="Next:").locator("time").get_attribute("datetime")
    assert stamp is not None
    assert datetime.fromisoformat(stamp) > datetime.now(UTC)


def test_a_run_without_events_says_why_without_naming_an_engine(page: Page) -> None:
    page.goto(PASSED_TEST)
    expect(page.locator("#events .gap")).to_have_text("No Events are on this run: the cluster keeps Events for an hour.")


SEALED_BACKUP = "/clusters/east/namespaces/shop/runs/payments-20261127t0800z"


def test_a_steps_kept_log_shows_once_its_pod_is_gone(page: Page) -> None:
    page.goto(SEALED_BACKUP)
    step = page.locator("#step-1")
    expect(step.locator("h4", has_text="Log")).to_have_text("Kept log of yk-backup-p08-c1-a1-k2m4p / step")
    expect(step.locator("pre.log")).to_contain_text("pg_dump: dumped 12 tables of payments")
    expect(step).to_contain_text("The platform kept this log when the attempt ended; it stays as long as the run.")
    expect(step).to_contain_text(
        "This Job is no longer in the cluster, so its command and attempts are not shown; the platform kept its log, below."
    )


def test_a_kept_log_needs_the_right_to_read_pod_logs(browser: Browser, console: Console) -> None:
    console.clusters["east"].denied[OPERATOR] = frozenset({"steplogs"})
    page = open_context(browser, console, OPERATOR).new_page()
    page.goto(SEALED_BACKUP)
    expect(page.locator("#step-1 .gap").last).to_have_text("Kept logs need the right to read pod logs in shop.")
    page.context.close()


def test_a_kept_log_says_when_the_archive_does_not_answer(page: Page, console: Console) -> None:
    console.clusters["east"].unavailable.add("steplogs")
    page.goto(SEALED_BACKUP)
    expect(page.locator("#step-1 .gap").last).to_have_text(
        "The archive of step logs does not answer, so this step's kept log is not shown."
    )


def test_a_running_step_never_shows_an_earlier_attempts_kept_log(page: Page, console: Console) -> None:
    now = datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")
    cluster = console.clusters["east"]
    cluster.add(
        {
            "apiVersion": "backup.yoink-backup.org/v1alpha2",
            "kind": "Backup",
            "metadata": {"name": "orders-retry", "namespace": "shop", "uid": "backup-orders-retry", "creationTimestamp": now},
            "spec": {"dataSetRef": {"name": "orders"}, "trigger": "request"},
            "status": {
                "phase": "Running",
                "startedAt": now,
                "steps": [{"index": 1, "phase": "capture", "state": "Running", "job": "yk-o-r-c1-a2", "attempt": 2}],
            },
        }
    )
    cluster.add(
        {
            "apiVersion": "archive.yoink-backup.org/v1alpha1",
            "kind": "StepLog",
            "metadata": {
                "name": "backup-orders-retry.capture-1.yk-o-r-c1-a1-x",
                "namespace": "shop",
                "creationTimestamp": now,
                "labels": {"yoink-backup.org/run": "backup-orders-retry", "yoink-backup.org/step": "capture-1"},
            },
            "spec": {
                "run": {"kind": "Backup", "name": "orders-retry", "uid": "backup-orders-retry"},
                "step": "capture-1",
                "pod": "yk-o-r-c1-a1-x",
                "container": "step",
                "bytes": 20,
                "original": 20,
            },
            "log": "the first attempt's\n",
        }
    )
    page.goto("/clusters/east/namespaces/shop/runs/orders-retry")
    expect(page.locator("#step-1")).not_to_contain_text("Kept log")
    expect(page.locator("#step-1")).not_to_contain_text("the first attempt's")


def test_an_empty_kept_log_says_so(page: Page, console: Console) -> None:
    kept = console.clusters["east"].find("StepLog", "shop", "backup-payments-0800.capture-1.yk-backup-p08-c1-a1-k2m4p")
    console.clusters["east"].update(
        "StepLog", "shop", kept["metadata"]["name"], {"log": "", "spec": {**kept["spec"], "bytes": 0, "original": 0}}
    )
    page.goto(SEALED_BACKUP)
    step = page.locator("#step-1")
    expect(step.locator("pre.log")).to_have_count(0)
    expect(step).to_contain_text("The platform kept this step's log; its container wrote nothing to it.")


def test_open_run_page_starts_following_a_step_as_it_runs(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    name = "payments-20261127t1100z"
    step = {"index": 1, "phase": "capture", "state": "Pending"}
    cluster.update("Backup", "shop", name, {"status": {"phase": "Pending", "steps": [step]}})
    page.goto(FAILED_BACKUP)
    following(page)
    pod = "yk-backup-p11-c1-a1-7xq2z"
    with page.expect_request(lambda r: parse_qs(urlsplit(r.url).query).get("log") == [pod + "/capture"], timeout=10000):
        cluster.update("Backup", "shop", name, {"status": {"phase": "Running", "steps": [{**step, "state": "Running"}]}})
    stamp = datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")
    cluster.append_log("shop", pod, "capture", f"{stamp} copying table orders")
    expect(page.locator("#step-1 pre.log")).to_contain_text("copying table orders")


def test_grouped_step_shows_its_own_command_and_live_attempt(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    name = "payments-20261127t1100z"
    job = "yk-backup-p11-c1-a1"
    pod = job + "-7xq2z"
    steps = [{"index": n, "phase": "capture", "state": state} for n, state in [(1, "Succeeded"), (2, "Failed")]]
    cluster.update("Backup", "shop", name, {"status": {"phase": "Failed", "steps": steps}})
    spec = {
        "initContainers": [
            {"name": "install", "image": "installer"},
            {"name": "capture-1", "image": "extractor", "args": ["procedure-step", "--digest", "first"]},
            {"name": "capture-2", "image": "verifier", "args": ["procedure-step", "--digest", "second"]},
        ],
        "containers": [{"name": "complete", "image": "finisher"}],
        "nodeName": "node-a",
    }
    cluster.update("Job", "shop", job, {"spec": {"template": {"spec": spec}}})
    cluster.update(
        "Pod",
        "shop",
        pod,
        {
            "spec": spec,
            "status": {
                "phase": "Failed",
                "initContainerStatuses": [
                    {"name": "capture-2", "state": {"terminated": {"exitCode": 7, "reason": "Error"}}},
                    {"name": "capture-1", "state": {"terminated": {"exitCode": 0, "reason": "Completed"}}},
                ],
            },
        },
    )
    page.goto(FAILED_BACKUP)
    for n, image, outcome, code in [(1, "extractor", "Succeeded", "0"), (2, "verifier", "Failed", "7")]:
        step = page.locator(f"#step-{n}")
        expect(step.locator("dt", has_text="Image").first.locator("+ dd")).to_have_text(image)
        expect(step.locator("td[data-label=Outcome]")).to_have_text(outcome)
        expect(step.locator("td[data-label=Exit]")).to_contain_text(f"{code} from capture-{n}")
        prep = "1 container runs before it: install" if n == 1 else "2 containers run before it: install, capture-1"
        expect(step.locator(".preparation summary")).to_have_text(prep)
        expect(step.locator("td[data-label=Node]")).to_have_text("node-a")


def test_completed_runs_and_attempts_report_missing_timing(page: Page, console: Console) -> None:
    name = "payments-20261127t1100z"
    start = "2026-11-27T11:00:07Z"
    console.clusters["east"].update(
        "Backup",
        "shop",
        name,
        {
            "status": {
                "phase": "Failed",
                "startedAt": start,
                "steps": [
                    {
                        "index": 1,
                        "phase": "capture",
                        "state": "Failed",
                        "attempts": [
                            {"pod": "first-attempt", "finishedAt": start},
                            {"pod": "yk-backup-p11-c1-a1-7xq2z", "startedAt": start, "exitCode": 1},
                        ],
                    }
                ],
            }
        },
    )
    page.goto("/runs?cluster=east")
    run = page.locator("#runs tbody tr").filter(has_text=name)
    expect(run.locator("td[data-label=Took]")).to_have_text("Not recorded")
    page.goto(FAILED_BACKUP)
    attempts = page.locator("#step-1 table.attempts tbody tr")
    expect(attempts.locator("td[data-label=Took]")).to_have_text(["Not recorded", "Not recorded"])
    expect(attempts.first.locator("td[data-label=Started]")).to_have_text("Not recorded")
    expect(attempts.first.locator("td[data-label=Exit]")).to_have_text("Not recorded")


def test_failed_attempt_keeps_exit_reason_visible_beside_expandable_message(phone: Page, console: Console) -> None:
    message = "Connection closed during capture\nRetry exhausted after reading the catalog"
    attempt = {"pod": "capture-attempt", "exitCode": 1, "reason": "Error", "message": message}
    step = {"index": 1, "phase": "capture", "state": "Failed", "attempts": [attempt]}
    console.clusters["east"].update("Backup", "shop", "payments-20261127t1100z", {"status": {"phase": "Failed", "steps": [step]}})
    phone.goto(FAILED_BACKUP)
    row = phone.locator("#step-1 .attempts tr").filter(has_text="capture-attempt")
    cell = row.locator("td[data-label=Exit]")
    expect(cell).to_contain_text("1 Error")
    expect(cell.locator("summary")).to_have_text("Connection closed during capture…", use_inner_text=True)
    expect(cell.locator("pre")).to_be_hidden()
    cell.locator("summary").focus()
    phone.keyboard.press("Enter")
    expect(cell.locator("pre")).to_be_visible()
    expect(cell.locator("pre")).to_have_text(message)


@pytest.mark.parametrize("width", [390, 1280, 1920, 3440])
def test_run_steps_and_events_can_be_compared_on_wide_screens(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto(FAILED_BACKUP)
    steps = page.get_by_role("region", name="Steps").bounding_box()
    events = page.get_by_role("region", name="Events").bounding_box()
    assert steps is not None
    assert events is not None
    if width >= 1920:
        assert abs(steps["y"] - events["y"]) <= 1
        assert events["x"] >= steps["x"] + steps["width"]
        assert page.locator("#events .table-wrap").evaluate("el => el.scrollWidth <= el.clientWidth + 1")
    else:
        assert events["y"] >= steps["y"] + steps["height"]
    assert page.evaluate("document.documentElement.scrollWidth") <= width


def test_unreadable_backups_preserve_visible_runs_and_explain_missing_results(page: Page, console: Console) -> None:
    console.clusters["east"].denied[OPERATOR] = frozenset({"backups"})
    page.goto("/runs?cluster=east&namespace=shop")
    expect(page.locator("main")).to_contain_text("Backup runs could not be listed.")
    expect(page.get_by_role("link", name="Restore test orders-test-latest-20261127t1000z")).to_be_visible()
    page.goto("/runs?cluster=east&namespace=shop&kind=backup")
    expect(page.locator("main [role=status]")).to_contain_text("0 runs shown")
    expect(page.get_by_text("No run matches the filters.")).to_have_count(0)
    expect(page.get_by_role("link", name="Show every run")).to_have_attribute("href", "/runs?cluster=east&namespace=shop")
    page.goto("/clusters/east/namespaces/shop/datasets/payments?tab=runs")
    region = page.get_by_role("region", name="Runs of payments")
    expect(region).to_contain_text("Backup runs could not be listed.")
    expect(region.locator(".empty-state")).to_have_count(0)


def test_an_unavailable_cluster_does_not_claim_there_are_no_runs(page: Page, console: Console) -> None:
    console.clusters["east"].unavailable.add("datasets")
    page.goto("/runs?cluster=east")
    expect(page.locator("main .banner")).to_contain_text("Unavailable")
    expect(page.locator("main [role=status]")).to_contain_text("0 runs shown")
    expect(page.locator(".empty-state")).to_have_count(0)


def test_stopped_runs_can_be_filtered(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    stopped = "payments-20261127t0800z"
    status = cluster.find("Backup", "shop", stopped)["status"]
    cluster.update("Backup", "shop", stopped, {"status": {**status, "phase": "Stopped"}})
    page.goto("/runs?cluster=east&outcome=stopped")
    expect(page.get_by_label("Outcome").locator("option:checked")).to_have_text("Stopped")
    assert runs(page) == [stopped]
    expect(page.locator("#runs .badge")).to_have_text("Stopped")


@pytest.mark.parametrize("phase", ["Stopped", "SubjectNotReady"])
def test_problems_first_puts_failures_before_other_outcomes(page: Page, console: Console, phase: str) -> None:
    cluster = console.clusters["east"]
    name = "payments-20261127t0800z"
    status = cluster.find("Backup", "shop", name)["status"]
    cluster.update("Backup", "shop", name, {"status": {**status, "phase": phase}})
    page.goto("/runs?cluster=east&sort=problems")
    names = runs(page)
    assert names.index("payments-20261127t1100z") < names.index(name)


def test_reversed_run_dates_explain_how_to_correct_the_range(page: Page) -> None:
    page.goto("/runs?cluster=east&kind=backup&from=2099-01-01&to=2000-01-01")
    start = page.get_by_label("From (UTC)", exact=True)
    end = page.get_by_label("To (UTC)", exact=True)
    explanation = "Choose a From date on or before the To date."
    expect(page.get_by_text(explanation, exact=True)).to_be_visible()
    for field in (start, end):
        expect(field).to_have_accessible_description(explanation)
        expect(field).to_have_attribute("aria-invalid", "true")
    expect(page.locator("main")).not_to_contain_text("No run matches the filters")
    start.fill("2000-01-01")
    start.press("Tab")
    expect(page.get_by_text(explanation, exact=True)).to_have_count(0)
    expect(page.locator(".empty-state")).to_contain_text("No run matches the filters")
    assert query(page) == {"cluster": ["east"], "kind": ["backup"], "from": ["2000-01-01"], "to": ["2000-01-01"]}


def test_phone_run_filters_open_on_demand_and_stay_visible_after_selection(phone: Page) -> None:
    phone.goto("/runs?cluster=east")
    kind = phone.get_by_label("Kind", exact=True)
    expect(kind).to_be_hidden()
    first = phone.locator("#runs tbody tr").first
    collapsed = first.bounding_box()
    assert collapsed is not None
    toggle = phone.locator("#run-filters > summary")
    expect(toggle).to_have_accessible_name("Filter runs")
    toggle.focus()
    phone.keyboard.press("Enter")
    expect(kind).to_be_visible()
    expanded = first.bounding_box()
    assert expanded is not None
    assert expanded["y"] > collapsed["y"] + 100
    pick(kind, "backup")
    phone.wait_for_url(re.compile("kind=backup"))
    expect(kind).to_be_visible()
    expect(kind).to_have_value("backup")
    toggle.click()
    phone.set_viewport_size({"width": 1280, "height": 900})
    expect(phone.get_by_role("navigation", name="Main navigation")).to_be_visible()
    expect(kind).to_be_hidden()


def test_long_run_errors_link_to_the_full_diagnostic(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    name = "postgresql-drill-20261126"
    status = cluster.find("Restore", "wiki", name)["status"]
    message = "Verification timed out\nLast completed check: restored indexes"
    condition = {**status["conditions"][0], "message": message}
    cluster.update("Restore", "wiki", name, {"status": {**status, "conditions": [condition]}})
    page.goto("/runs?cluster=east&namespace=wiki")
    outcome = page.locator("tr", has_text=name).locator("td[data-label=Outcome]")
    expect(outcome).not_to_contain_text("restored indexes")
    preview = outcome.get_by_role("link", name="Verification timed out…")
    expect(preview).to_have_attribute("href", FAILED_DRILL)
    preview.click()
    expect(page.locator(".banner pre.cause")).to_have_text(message)


@pytest.mark.parametrize("filters", ["kind=backup&dataset=payments", "kind=backup&from=2099-01-01", "kind=unrecognized"])
def test_clear_run_filters_keeps_scope_and_order(phone: Page, filters: str) -> None:
    phone.goto(f"/runs?cluster=east&namespace=shop&sort=oldest&{filters}")
    reset = phone.get_by_role("link", name="Show every run")
    expect(reset).to_have_attribute("href", "/runs?cluster=east&namespace=shop&sort=oldest")
    reset.click()
    expect(phone.get_by_label("Order", exact=True)).to_have_value("oldest")
    expect(reset).to_have_count(0)
    expect(phone.locator("#runs tbody tr").first).to_be_visible()
    phone.go_back()
    expect(reset).to_be_visible()


def test_recurring_event_uses_its_latest_occurrence_and_count(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    now = datetime.now(UTC)
    latest = now.strftime("%Y-%m-%dT%H:%M:%S.%fZ")
    cluster.update("Event", "shop", "payments-1100.1", {"series": {"count": 37, "lastObservedTime": latest}})
    page.goto(FAILED_BACKUP)
    row = page.locator("#events tbody tr").first
    expect(row).to_contain_text("BackupStarted")
    expect(row.get_by_role("rowheader")).to_contain_text("37 times")
    expect(row.locator("time")).to_have_attribute("datetime", now.strftime("%Y-%m-%dT%H:%M:%SZ"))


def test_collapsed_run_filters_describe_the_applied_selection(phone: Page) -> None:
    phone.goto(
        "/runs?cluster=east&namespace=shop&dataset=payments&kind=backup&outcome=failed&by=person"
        "&from=2026-11-01&to=2026-11-30&sort=oldest"
    )
    toggle = phone.locator("#run-filters > summary")
    expect(toggle).to_have_accessible_name("Filter runs")
    toggle.click()
    expect(toggle).to_have_accessible_name(
        "Filter runs · Data set: payments · Backup · Failed · A person · From 2026-11-01 UTC · To 2026-11-30 UTC · Oldest first"
    )
    phone.get_by_role("link", name="Show every run").click()
    toggle.click()
    expect(toggle).to_have_accessible_name("Filter runs · Oldest first")


def test_phone_event_message_uses_the_card_width_and_long_reason_wraps(phone: Page, console: Console) -> None:
    reason = "RecoveryPointManifestVerificationFailedAfterRetry"
    console.clusters["east"].update("Event", "shop", "payments-1100.3", {"reason": reason})
    phone.goto(FAILED_BACKUP)
    row = phone.locator("#events tr").filter(has_text=reason)
    code = row.locator("td[data-label=Reason]")
    assert code.evaluate("cell => cell.scrollWidth <= cell.clientWidth")
    preview = row.locator("td[data-label=Message] summary")
    preview_box = preview.bounding_box()
    heading_box = row.get_by_role("rowheader").bounding_box()
    assert preview_box is not None
    assert heading_box is not None
    assert preview_box["width"] >= heading_box["width"] - 1
    preview.click()
    expect(row.locator("pre")).to_be_visible()
    assert phone.locator("#events .table-wrap").evaluate("box => box.scrollWidth <= box.clientWidth")


@pytest.mark.parametrize("width", [390, 3440])
def test_failed_run_keeps_guidance_in_view_before_the_full_diagnostic(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto(FAILED_BACKUP)
    banner = page.locator(".banner.fail")
    guidance = banner.locator("p", has_text="What to do:")
    message = banner.locator("pre")
    action_box = guidance.bounding_box()
    message_box = message.bounding_box()
    assert action_box is not None
    assert message_box is not None
    if width == 3440:
        assert action_box["x"] + action_box["width"] <= message_box["x"]
    else:
        assert action_box["y"] + action_box["height"] <= message_box["y"]
    expect(message).to_contain_text("password authentication failed")
    guidance.get_by_role("link", name="Step 1").click()
    expect(page).to_have_url(re.compile(r"#step-1$"))


def test_running_backup_previews_a_long_platform_message(phone: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    name = "relay-backup-29929558"
    status = cluster.find("Backup", "relay-engine", name)["status"]
    message = "Waiting for capture storage.\nThe volume claim is pending."
    cluster.update("Backup", "relay-engine", name, {"status": {**status, "message": message}})
    phone.goto(f"/clusters/east/namespaces/relay-engine/runs/{name}")
    banner = phone.locator(".banner.run")
    summary = banner.locator("summary")
    expect(summary).to_have_text("Waiting for capture storage.…", use_inner_text=True)
    full = banner.locator("pre")
    expect(full).to_be_hidden()
    summary.focus()
    phone.keyboard.press("Enter")
    expect(full).to_have_text(message, use_inner_text=True)


def test_long_request_reasons_expand_in_runs_and_finished_history(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    reason = "Verify the migration. " * 25 + "Check the final invoice."
    restore = cluster.find("Restore", "idp", "postgresql-beside-20261127")
    cluster.update("Restore", "idp", restore["metadata"]["name"], {"spec": {**restore["spec"], "reason": reason}})
    status = cluster.find("DataSet", "shop", "orders")["status"]
    restores = [{**entry, "reason": reason} if entry.get("requestedBy") else entry for entry in status["restores"]]
    cluster.update("DataSet", "shop", "orders", {"status": {**status, "restores": restores}})

    for url, label in [
        ("/runs?cluster=east&namespace=idp", "Why"),
        ("/clusters/east/namespaces/shop/datasets/orders", "Asked by"),
    ]:
        page.goto(url)
        cell = page.locator(f'td[data-label="{label}"]').filter(has_text="oidc:anna").filter(has_text=reason)
        summary = cell.locator("summary")
        expect(summary).to_be_visible()
        expect(cell).not_to_contain_text("final invoice", use_inner_text=True)
        summary.focus()
        page.keyboard.press("Enter")
        expect(cell).to_contain_text(reason, use_inner_text=True)
        page.keyboard.press("Enter")
        page.emulate_media(media="print")
        expect(cell.locator("pre")).to_be_visible()
        expect(cell.locator("pre")).to_contain_text(reason)
        page.emulate_media(media="screen")


@pytest.mark.parametrize("path", ["/runs?cluster=east", "/clusters/east/namespaces/shop/datasets/orders?tab=runs"])
def test_a_departed_run_is_identified_while_its_link_has_focus(page: Page, console: Console, path: str) -> None:
    name = "orders-20261127t1100z"
    page.goto(path)
    following(page)
    link = page.get_by_role("link", name=f"Backup {name}", exact=True)
    row = page.get_by_role("row").filter(has=link)
    note = row.get_by_text("No longer in this view")
    expect(note).to_be_hidden()
    link.focus()
    console.clusters["east"].remove("Backup", "shop", name)
    expect(row).to_have_class(re.compile(r"\bgone\b"))
    expect(note).to_be_visible()
    expect(link).to_be_focused()
    page.locator("main").focus()
    expect(row).to_have_count(0)


def test_departed_run_duration_stops_while_current_runs_keep_counting(page: Page, console: Console) -> None:
    page.clock.install()
    page.goto("/runs?cluster=east")
    following(page)
    name = "postgresql-beside-20261127"
    row = page.get_by_role("row").filter(has=page.locator(".run-name", has_text=name))
    elapsed = row.locator("time[data-elapsed]")
    other = page.get_by_role("row").filter(has_text="relay-backup-29929558").locator("time[data-elapsed]")
    row.locator("th a").focus()
    console.clusters["east"].remove("Restore", "idp", name)
    expect(row.get_by_text("No longer in this view")).to_be_visible()
    last_seen = elapsed.inner_text()
    current = other.inner_text()
    page.clock.fast_forward(120_000)
    expect(other).not_to_have_text(current)
    expect(elapsed).to_have_text(last_seen)
