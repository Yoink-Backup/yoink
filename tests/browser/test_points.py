"""Recovery points, as the archive API (yoink-api) reads them from the repositories: a data set's points on its page, every
point of a scope in Recovery points with the points of data sets that no longer exist apart, and a point's own page with
what it holds, where its copies lie and until when they are locked, how it was made, and its restore test and restore, or
why it cannot be restored now."""

from __future__ import annotations

import re
from datetime import UTC, datetime
from typing import TYPE_CHECKING, Any

import pytest
from conftest import BACKUP_OPERATOR, OPERATOR, open_context, pick, submitting
from playwright.sync_api import Browser, Page, expect

if TYPE_CHECKING:
    from conftest import Console

PAYMENTS = "/clusters/east/namespaces/shop/datasets/payments"
NEWEST = PAYMENTS + "/points/20261127t080130z"
NEWEST_ID = "sha256:4f1d0c2a9b8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6c5b4a392817065f4e"
OLDER = PAYMENTS + "/points/20261120t080110z"
INVOICES = "/clusters/east/namespaces/shop/datasets/invoices/points/20261101t020050z"
CARTS = "/clusters/east/namespaces/shop/datasets/carts/points/20261020t030015z"
ORDERS_UNREGISTERED = "/clusters/east/namespaces/shop/datasets/orders/points/20261126t110030z"


def shown(stamp: str, layout: str = "%-d %b %Y %H:%M") -> str:
    """A fixture's time, as the fake API serves it, the way the page shows it: "27 Nov 2026 08:01"."""
    return datetime.strptime(stamp, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=UTC).strftime(layout)


def spec(console: Console, name: str) -> dict[str, Any]:
    """A RecoveryPoint's spec as the fake API serves it, its times moved to the test's day."""
    found: dict[str, Any] = console.clusters["east"].find("RecoveryPoint", "shop", name)["spec"]
    return found


def test_a_data_sets_points_are_a_tab_of_its_page(page: Page, console: Console) -> None:
    newest_point = spec(console, "payments.20261127t080130z")
    page.goto(PAYMENTS)
    page.get_by_role("navigation", name="payments").get_by_role("link", name="Recovery points").click()
    page.wait_for_url(re.compile(re.escape(PAYMENTS) + r"\?tab=points$"))
    rows = page.locator("#points tbody tr")
    expect(rows).to_have_count(2)
    newest = rows.first
    expect(newest.locator("th a")).to_have_attribute("href", NEWEST)
    # what it captured, what the repositories hold for it in all copies, and each copy's share
    expect(newest.locator("td[data-label=Captured]")).to_have_text("7.3 GB")
    expect(newest.locator("td[data-label=Stored]")).to_have_text("7.8 GB")
    expect(newest.locator("td[data-label=Copies]")).to_contain_text("region-a")
    expect(newest.locator("td[data-label=Copies] li").first).to_contain_text("3.9 GB stored")
    copies = newest.locator("ul.copies")
    expect(copies.get_by_text("locked until", exact=False)).to_have_count(1)
    expect(copies).to_contain_text("region-a, region-b")
    expect(copies).to_contain_text("3.9 GB stored per copy")
    expect(copies).to_contain_text("2 complete copies")
    expect(rows.last.locator("ul.copies li")).to_have_count(2)
    locked = shown(newest_point["copies"][0]["lockedUntil"], "%-d %b %Y")
    expect(newest.locator("td[data-label=Copies]")).to_contain_text("locked until " + locked)
    expect(newest.locator("td[data-label='Made by'] a")).to_have_attribute(
        "href", "/clusters/east/namespaces/shop/runs/payments-20261127t0800z"
    )
    expect(rows.last.locator("td[data-label=Copies]")).to_contain_text("Parts missing")
    # the summary's newest point leads to the same list
    page.goto(PAYMENTS)
    expect(page.get_by_role("link", name="Every recovery point and where its copies lie")).to_have_attribute(
        "href", PAYMENTS + "?tab=points"
    )


def test_matching_complete_copies_share_a_line_beside_a_damaged_copy(page: Page, console: Console) -> None:
    name = "payments.20261127t080130z"
    point = spec(console, name)
    point["copies"].insert(1, {**point["copies"][0], "site": "region-c", "state": "MissingParts"})
    console.clusters["east"].update("RecoveryPoint", "shop", name, {"spec": point})
    page.goto("/points?cluster=east&namespace=shop&dataset=payments")
    entries = page.locator(".points-table tbody tr").first.locator("ul.copies li")
    expect(entries).to_have_count(2)
    expect(entries.first).to_contain_text("region-a, region-b")
    expect(entries.first).to_contain_text("2 complete copies")
    expect(entries.first).to_contain_text("3.9 GB stored per copy")
    expect(entries.last).to_contain_text("region-c")
    expect(entries.last).to_contain_text("Parts missing")


def test_complete_copies_with_different_sizes_stay_separate(page: Page, console: Console) -> None:
    name = "payments.20261127t080130z"
    point = spec(console, name)
    copies = point["copies"]
    copies[1]["size"]["storedBytes"] = 1_000_000_000
    console.clusters["east"].update("RecoveryPoint", "shop", name, {"spec": point})
    page.goto("/points?cluster=east&namespace=shop&dataset=payments")
    entries = page.locator(".points-table tbody tr").first.locator("ul.copies li")
    expect(entries).to_have_count(2)
    expect(entries.first).to_contain_text("3.9 GB stored")
    expect(entries.last).to_contain_text("1.0 GB stored")


@pytest.mark.parametrize(
    ("query", "heading"),
    [("", "payments shop · east"), ("?cluster=east", "payments shop"), ("?cluster=east&namespace=shop", "payments")],
)
def test_point_group_heading_names_the_unselected_scope(page: Page, query: str, heading: str) -> None:
    page.goto("/points" + query)
    group = page.locator(".point-group").filter(has=page.locator(f'h3 a[href="{PAYMENTS}"]'))
    expect(group.get_by_role("heading")).to_have_text(heading)
    expect(group.get_by_role("table")).to_have_accessible_name("Recovery points of shop/payments in east")


def test_archive_only_namespace_can_be_selected_from_the_points_list(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    source = cluster.find("RecoveryPoint", "shop", "invoices.20261101t020050z")
    cluster.add({**source, "metadata": {**source["metadata"], "namespace": "former-store"}})
    page.goto("/points?cluster=east")
    picker = page.get_by_role("combobox", name="Namespace")
    expect(picker.locator('option[value="former-store"]')).to_have_count(1)
    pick(picker, "former-store")
    expect(page.get_by_role("table", name="Recovery points of former-store/invoices in east")).to_be_visible()
    expect(picker.locator("option:checked")).to_have_text("former-store")
    expect(page.get_by_role("region", name="Scope")).not_to_contain_text("holds no records")


def test_hyphenated_data_set_names_label_their_own_recovery_point_regions(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    source = cluster.find("RecoveryPoint", "shop", "payments.20261127t080130z")
    groups = [("shop", "west-orders"), ("shop-west", "orders")]
    for namespace, dataset in groups:
        cluster.add(
            {
                **source,
                "metadata": {"namespace": namespace, "name": f"{dataset}.20261127t080130z"},
                "spec": {**source["spec"], "dataSet": {"name": dataset, "exists": False}},
            }
        )
    page.goto("/points?cluster=east")
    for namespace, dataset in groups:
        region = page.get_by_role("region", name=f"{dataset} {namespace}", exact=True)
        expect(region.get_by_role("table", name=f"Recovery points of {namespace}/{dataset} in east")).to_be_visible()


def test_recovery_points_list_every_point_and_the_ones_of_data_sets_that_no_longer_exist(page: Page, console: Console) -> None:
    page.goto("/datasets?cluster=east&namespace=shop")
    page.get_by_role("navigation", name="Main").get_by_role("link", name="Recovery points").click()
    page.wait_for_url(re.compile(r"/points\?cluster=east&namespace=shop$"))
    expect(page.get_by_role("heading", level=1)).to_have_text("Recovery points")
    expect(page.get_by_role("navigation", name="Main").get_by_role("link", name="Recovery points")).to_have_attribute(
        "aria-current", "page"
    )
    current = page.locator("#current")
    expect(current.get_by_role("heading", name="payments")).to_be_visible()
    expect(current.get_by_role("link", name="payments", exact=True)).to_have_attribute("href", PAYMENTS)
    gone = page.locator("#gone")
    count = gone.get_by_role("heading", level=3).count()
    group_label = "data set that no longer exists" if count == 1 else "data sets that no longer exist"
    summary = page.get_by_role("main").get_by_role("status")
    shortcut = summary.get_by_role("link", name=f"points from {count} {group_label}", exact=True)
    shortcut.focus()
    page.keyboard.press("Enter")
    expect(gone.get_by_role("heading", level=2)).to_be_focused()
    expect(gone.get_by_role("heading", level=2)).to_be_in_viewport()
    expect(gone.get_by_role("heading", level=2)).to_have_text("Data sets that no longer exist")
    expect(gone).to_contain_text("invoices")
    invoices = shown(spec(console, "invoices.20261101t020050z")["finished"])
    expect(gone.get_by_role("link", name=invoices)).to_have_attribute("href", INVOICES)
    expect(current).not_to_contain_text("invoices")
    # a data set's filter keeps its scope in the URL
    page.goto("/points?cluster=east&namespace=shop&dataset=orders")
    expect(page.locator("#current tbody tr")).to_have_count(2)
    expect(page.locator("#gone")).to_have_count(0)
    expect(summary.get_by_role("link")).to_have_count(0)


@pytest.mark.parametrize("path", [PAYMENTS + "?tab=points", "/points?cluster=east&namespace=shop&dataset=payments"])
def test_phone_point_cards_compare_sizes_and_use_the_row_for_copies(page: Page, path: str) -> None:
    page.set_viewport_size({"width": 390, "height": 844})
    page.goto(path)
    row = page.locator(".points-table tbody tr").first
    captured = row.locator("td[data-label=Captured]").bounding_box()
    stored = row.locator("td[data-label=Stored]").bounding_box()
    copies = row.locator("ul.copies").bounding_box()
    assert captured is not None
    assert stored is not None
    assert copies is not None
    assert abs(captured["y"] - stored["y"]) <= 1
    assert stored["x"] >= captured["x"] + captured["width"]
    assert abs(copies["x"] - captured["x"]) <= 1
    assert copies["width"] >= stored["x"] + stored["width"] - captured["x"] - 1
    expect(row.get_by_text("region-b", exact=False).first).to_be_visible()
    assert page.evaluate("document.documentElement.scrollWidth <= document.documentElement.clientWidth")


def test_a_points_page_says_what_it_holds_where_it_lies_and_how_it_was_made(page: Page, console: Console) -> None:
    point = spec(console, "payments.20261127t080130z")
    page.goto(NEWEST)
    expect(page.get_by_role("heading", level=1)).to_have_text(f"Point of {shown(point['finished'])} UTC")
    expect(page).to_have_title(f"Point of {shown(point['finished'])} UTC · data set payments · Yoink!")
    crumbs = page.get_by_role("navigation", name="Breadcrumb")
    expect(crumbs.locator("li")).to_have_text(
        [
            "Recovery points",
            "Cluster east",
            "Namespace shop",
            "Data set payments",
            f"Recovery point {shown(point['finished'])} UTC",
        ]
    )
    expect(page.locator(".heading .sub")).to_have_text("Recovery point of data set payments · tier T2")
    expect(crumbs.get_by_role("link", name="Recovery points")).to_have_attribute("href", "/points")
    expect(crumbs.get_by_role("link", name="payments")).to_have_attribute("href", PAYMENTS)
    holds = page.locator("#holds")
    point_id = holds.get_by_text(NEWEST_ID, exact=True)
    digest = holds.get_by_text(point["digest"], exact=True)
    expect(point_id).to_be_hidden()
    expect(digest).to_be_hidden()
    toggle = holds.get_by_text("Point ID and payload digest", exact=True)
    toggle.focus()
    page.keyboard.press("Enter")
    expect(point_id).to_be_visible()
    expect(digest).to_be_visible()
    expect(holds).to_contain_text("PostgreSQLDatabase payments")
    files = page.locator("#files tbody tr")
    expect(files).to_have_count(2)
    expect(files.first).to_contain_text("database.dump")
    expect(files.first).to_contain_text("sha256:" + "1f" * 32)
    copies = page.locator("#copies tbody tr")
    expect(copies).to_have_count(2)
    expect(copies.first).to_contain_text("region-a")
    expect(copies.first).to_contain_text("Complete")
    expect(copies.first).to_contain_text(shown(point["copies"][0]["lockedUntil"]) + " UTC")
    made = page.locator("#made")
    expect(made.get_by_role("link", name="payments-20261127t0800z")).to_have_attribute(
        "href", "/clusters/east/namespaces/shop/runs/payments-20261127t0800z"
    )
    expect(made).to_contain_text("0.24.0")
    expect(made).to_contain_text("pg_dump 17.6")
    restore = page.locator("#restore")
    expect(restore.get_by_role("link", name="Test a restore")).to_have_attribute(
        "href", PAYMENTS + "?do=test&point=" + NEWEST_ID.replace(":", "%3A")
    )
    expect(restore.get_by_role("link", name="Restore a separate copy")).to_have_attribute(
        "href", PAYMENTS + "?do=beside&point=" + NEWEST_ID.replace(":", "%3A")
    )


@pytest.mark.parametrize(("field", "message"), [("id", "None: no copy's manifest could be read."), ("digest", "Not recorded")])
def test_point_shows_missing_identifiers_on_arrival(page: Page, console: Console, field: str, message: str) -> None:
    name = "payments.20261127t080130z"
    console.clusters["east"].update("RecoveryPoint", "shop", name, {"spec": {**spec(console, name), field: ""}})
    page.goto(NEWEST)
    expect(page.locator("#holds details").get_by_text(message, exact=True)).to_be_visible()


def test_a_copy_with_missing_parts_or_an_unread_lock_says_so(page: Page) -> None:
    page.goto(OLDER)
    expect(page.locator("#copies tbody tr").last).to_contain_text("Parts missing")
    expect(page.locator("#copies tbody tr").last).to_contain_text("the store lacks some of the copy's objects")
    page.goto("/clusters/east/namespaces/shop/datasets/orders/points/20261127t110108z")
    unverified = page.locator("#copies tbody tr").last
    expect(unverified).to_contain_text("Not checked")
    # each state that is not complete says what it means where it stands, and what is not known wrong carries no tone
    expect(unverified.locator(".badge")).to_have_class("badge off")
    expect(unverified).to_contain_text("the copy's parts were not checked")
    expect(unverified).to_contain_text("Lock not read")
    # a list carries no files: the point's page reads them
    expect(page.locator("#files")).to_contain_text("The point's file list could not be read.")


def test_a_point_says_why_it_cannot_be_restored_now(page: Page, console: Console) -> None:
    page.goto(INVOICES)
    restore = page.locator("#restore")
    expect(restore).to_contain_text(
        "No DataSet invoices exists in shop now. Recreate the store PostgreSQLDatabase invoices; its DataSet comes back"
        " with it, and this point restores into it."
    )
    expect(restore.get_by_role("link")).to_have_count(0)
    page.goto(CARTS)
    expect(page.locator("#restore")).to_contain_text(
        "The DataSet carts now protects another store, PostgreSQLDatabase carts; this point is of PostgreSQLDatabase"
        " carts-legacy."
    )
    page.goto(ORDERS_UNREGISTERED)
    expect(page.locator("#restore")).to_contain_text(
        "The point records no store, so the console cannot tell whether the DataSet orders protects the one it was taken of."
    )
    dataset = console.clusters["east"].find("DataSet", "shop", "payments")
    status = dict(dataset["status"])
    status["enrollment"] = {**status["enrollment"], "state": "Pending"}
    console.clusters["east"].update("DataSet", "shop", "payments", {"status": status})
    page.goto(NEWEST)
    expect(page.locator("#restore")).to_contain_text("The DataSet payments is not registered now (Pending)")
    expect(page.locator("#restore").get_by_role("link", name="Restore a separate copy")).to_have_count(0)


def test_restore_beside_from_a_point_asks_for_a_reason_and_opens_the_run(browser: Browser, console: Console) -> None:
    page = open_context(browser, console, BACKUP_OPERATOR).new_page()
    submitting(page)
    page.goto(OLDER)
    older_id = "sha256:" + "3c" * 32
    page.locator("#restore").get_by_role("link", name="Restore a separate copy").click()
    page.wait_for_url(re.compile(re.escape(PAYMENTS) + r"\?do=beside&point=sha256%3A3c"))
    form = page.get_by_role("dialog", name="Restore a separate copy of payments")
    expect(form.get_by_role("combobox", name="Recovery point")).to_have_value(older_id)
    expect(form).to_contain_text("into a new store of its kind beside the live one")
    expect(form.locator(".rights")).to_have_text(
        "You may do this. It needs: create restores in namespace shop, and update postgresqldatabases/payments in namespace shop (its store),"
        " and create postgresqldatabases in namespace shop (the copy's store)."
    )
    expect(form.locator(".equivalent")).to_contain_text(
        f"yoink restore shop/payments --cluster east --mode beside --point {older_id} --request-name payments-beside-"
    )
    reason = form.get_by_role("textbox", name="Reason")
    expect(reason).to_have_attribute("required", "")
    reason.fill("check last week's ledger")
    form.get_by_role("button", name="Restore a separate copy").click()
    page.wait_for_url(re.compile(r"/clusters/east/namespaces/shop/runs/payments-beside-\w+$"))
    created = [o for o in console.clusters["east"].objects if o["metadata"]["name"].startswith("payments-beside-")]
    assert [(o["spec"]["mode"], o["spec"]["recoveryPointRef"]["id"], o["spec"]["reason"]) for o in created] == [
        ("beside", older_id, "check last week's ledger")
    ]
    page.context.close()


def test_a_restore_test_offers_the_points_the_archive_api_reads(page: Page) -> None:
    older_id = "sha256:" + "3c" * 32
    page.goto(PAYMENTS + "?do=test&point=" + older_id)
    form = page.get_by_role("dialog", name="Test a restore of payments")
    expect(form.get_by_role("combobox", name="Recovery point")).to_have_value(older_id)
    expect(form).not_to_contain_text("not among this data set's sealed points")


@pytest.mark.parametrize(
    ("path", "resource", "reason"),
    [("/points", "recoverypoints", "archive API"), ("/runs", "datasets", "Unavailable")],
)
def test_matching_cluster_failures_share_one_notice(page: Page, console: Console, path: str, resource: str, reason: str) -> None:
    for cluster in console.clusters.values():
        cluster.unavailable.add(resource)
    page.goto(path)
    notice = page.locator("main .banner").filter(has_text=reason)
    expect(notice).to_have_count(1)
    expect(notice).to_contain_text("east")
    expect(notice).to_contain_text("west")
    expect(page.get_by_role("main").get_by_role("status")).to_contain_text("shown")


def test_points_need_the_right_to_read_them_and_an_archive_api_that_answers(browser: Browser, console: Console) -> None:
    console.clusters["east"].denied[OPERATOR] = frozenset({"recoverypoints"})
    page = open_context(browser, console, OPERATOR).new_page()
    page.goto(PAYMENTS + "?tab=points")
    expect(page.locator("#points")).to_contain_text("Recovery points need the right to list recoverypoints in shop.")
    page.goto("/points?cluster=east&namespace=shop")
    expect(page.locator("main")).to_contain_text("Recovery points need the right to list recoverypoints in shop.")
    expect(page.get_by_role("status").filter(has_text="recovery points shown")).to_contain_text("0 recovery points shown")
    expect(page.get_by_text("No data set in this scope has a recovery point yet.")).to_have_count(0)
    response = page.goto(NEWEST)
    assert response is not None
    assert response.status == 403
    expect(page.get_by_role("main")).to_contain_text("the right to get recoverypoints in shop")
    del console.clusters["east"].denied[OPERATOR]
    console.clusters["east"].unavailable.add("recoverypoints")
    page.goto(PAYMENTS + "?tab=points")
    expect(page.locator("#points")).to_contain_text("The archive API does not answer, so the points cannot be shown now.")
    response = page.goto(NEWEST)
    assert response is not None
    assert response.status == 503
    expect(page.locator("main")).to_contain_text("The archive API does not answer, so the point cannot be shown now.")
    page.context.close()


def test_archive_list_names_the_cluster_that_rejected_sign_in(page: Page, console: Console) -> None:
    del console.clusters["east"].tokens[OPERATOR]
    page.goto("/points")
    notice = page.locator("main .banner")
    expect(notice).to_contain_text("east")
    expect(notice).to_contain_text("The archive API did not accept your sign-in.")
    expect(notice).not_to_contain_text("does not answer")
    expect(page.get_by_role("main").get_by_role("status")).to_contain_text("shown")


def test_a_point_the_repositories_do_not_hold_is_not_found(page: Page) -> None:
    response = page.goto(PAYMENTS + "/points/20261101t000000z")
    assert response is not None
    assert response.status == 404
    expect(page.locator("main")).to_contain_text("The repositories hold no point 20261101t000000z of payments.")
    response = page.goto(PAYMENTS + "/points/not-a-run")
    assert response is not None
    assert response.status == 400


@pytest.mark.parametrize("denied", [True, False], ids=["permission", "outage"])
def test_a_data_set_the_console_cannot_read_is_never_called_missing(browser: Browser, console: Console, denied: bool) -> None:
    if denied:
        console.clusters["east"].denied[OPERATOR] = frozenset({"datasets"})
    else:
        console.clusters["east"].unavailable.add("datasets")
    page = open_context(browser, console, OPERATOR).new_page()
    page.goto(NEWEST)
    restore = page.locator("#restore")
    expect(restore).to_contain_text(
        "The DataSet payments could not be read now, so the console cannot tell whether this point restores into it."
    )
    expect(restore).not_to_contain_text("Recreate")
    page.get_by_role("navigation", name="Breadcrumb").get_by_role("link", name="payments").click()
    table = page.get_by_role("table", name="Recovery points of shop/payments in east")
    expect(table).to_be_visible()
    expect(table.get_by_role("link").first).to_have_attribute("href", NEWEST)
    expect(page.get_by_role("main")).not_to_contain_text("could not be listed")
    page.goto("/points?cluster=east")
    expect(page.get_by_role("combobox", name="Namespace").locator('option[value="shop"]')).to_have_count(1)
    group = page.locator(".point-group").filter(has=table)
    group.get_by_role("heading").get_by_role("link").click()
    expect(table).to_be_visible()
    page.context.close()


@pytest.mark.parametrize("width", [390, 1280, 1920, 3440])
def test_copy_health_and_restore_options_share_the_first_detail_row_on_wide_screens(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto(NEWEST)
    copies = page.locator("#copies").bounding_box()
    restore = page.locator("#restore").bounding_box()
    files = page.locator("#files").bounding_box()
    assert copies is not None
    assert restore is not None
    assert files is not None
    assert files["y"] >= restore["y"] + restore["height"]
    if width >= 1920:
        assert abs(copies["y"] - restore["y"]) <= 1
        assert restore["x"] >= copies["x"] + copies["width"]
        assert page.locator("#copies .table-wrap").evaluate("el => el.scrollWidth <= el.clientWidth + 1")
    else:
        assert restore["y"] >= copies["y"] + copies["height"]
    assert page.evaluate("document.documentElement.scrollWidth <= document.documentElement.clientWidth")


@pytest.mark.parametrize("width", [390, 3440])
def test_file_checksums_can_be_shown_together(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto(NEWEST)
    files = page.locator("#files")
    expect(files.get_by_role("searchbox")).to_have_count(0)
    digests = files.locator("tbody td[data-label='SHA-256']")
    expect(digests).to_have_count(2)
    expect(digests.first).to_be_hidden()
    expect(files.get_by_text("/point/database.dump", exact=True)).to_be_visible()
    toggle = files.get_by_role("checkbox", name="Show SHA-256 checksums")
    toggle.focus()
    page.keyboard.press("Space")
    expect(digests.first).to_be_visible()
    expect(digests.first).to_have_text("sha256:" + "1f" * 32)
    expect(digests.last).to_be_visible()
    toggle.uncheck()
    expect(digests.last).to_be_hidden()


@pytest.mark.parametrize("download", [True, False])
def test_manifest_paths_with_different_spacing_remain_distinguishable(phone: Page, console: Console, download: bool) -> None:
    cluster = console.clusters["east"]
    name = "payments.20261127t080130z"
    item = cluster.find("RecoveryPoint", "shop", name)["files"][0]
    paths = ["/point/ledger entries.dump", "/point/ledger  entries.dump"]
    cluster.update("RecoveryPoint", "shop", name, {"files": [{**item, "path": path} for path in paths]})
    if not download:
        cluster.denied[OPERATOR] = frozenset({"recoverypoints/download"})
    phone.goto(NEWEST)
    files = phone.locator("#point-files")
    assert sorted(files.locator("th[scope=row] code").all_inner_texts()) == sorted(paths)
    if download:
        expect(files.get_by_role("link")).to_have_count(len(paths))
        for link in files.get_by_role("link").all():
            href = link.get_attribute("href")
            assert href is not None
            response = phone.request.get(href)
            assert response.status == 200
            assert response.body().decode() == link.locator("code").inner_text()
    else:
        expect(files.get_by_role("link")).to_have_count(0)


def test_a_points_files_download_only_for_who_may_download_them(browser: Browser, console: Console) -> None:
    page = open_context(browser, console, OPERATOR).new_page()
    page.goto(NEWEST)
    files = page.locator("#files")
    whole = files.get_by_role("link", name="Download all files (.tar)")
    expect(whole).to_be_visible()
    path = "/point/database.dump"
    one = files.get_by_role("link", name=f"Download {path}", exact=True)
    expect(one.get_by_text(path, exact=True)).to_be_visible()
    expect(files.get_by_role("link", name="Download /point/globals.sql", exact=True)).to_be_visible()
    href = one.get_attribute("href")
    assert href is not None
    assert "/download?path=%2Fpoint%2F" in href
    # the browser's download manager asks without the test's sign-in header, which a real sign-in proxy adds to every
    # request; the link's answer is read with it instead
    answer = page.request.get(href)
    assert answer.status == 200
    assert answer.headers["content-disposition"] == "attachment; filename=" + href.rsplit("%2F", 1)[-1]
    assert answer.body() == path.encode()
    console.clusters["east"].denied[OPERATOR] = frozenset({"recoverypoints/download"})
    page.goto(NEWEST)
    expect(files.get_by_role("link")).to_have_count(0)
    expect(files.get_by_text(path, exact=True)).to_be_visible()
    expect(files).to_contain_text("Downloading this point's files needs the right get recoverypoints/download in namespace shop")
    del console.clusters["east"].denied[OPERATOR]


@pytest.mark.parametrize("dataset", ["invoices", "no-matching-dataset"])
def test_empty_point_message_only_appears_for_a_confirmed_empty_list(page: Page, dataset: str) -> None:
    page.goto(f"/points?cluster=east&namespace=shop&dataset={dataset}")
    if dataset == "invoices":
        expect(page.locator("#gone tbody tr").first).to_be_visible()
        expect(page.get_by_text("No data set in this scope has a recovery point yet.")).to_have_count(0)
    else:
        expect(page.get_by_role("status").filter(has_text="No recovery points in this scope.")).to_be_visible()


@pytest.mark.parametrize("width", [390, 1920, 2560, 3440])
def test_recovery_point_tables_share_an_ultrawide_row(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto("/points?cluster=east&namespace=shop")
    groups = page.locator("#current .point-group")
    first = groups.nth(0).bounding_box()
    second = groups.nth(1).bounding_box()
    assert first is not None
    assert second is not None
    if width >= 2560:
        assert abs(first["y"] - second["y"]) <= 1
        assert second["x"] >= first["x"] + first["width"]
    else:
        assert second["y"] >= first["y"] + first["height"]
    for table in groups.locator(".table-wrap").all():
        assert table.evaluate("el => el.scrollWidth <= el.clientWidth + 1")
    gone = page.locator("#gone").bounding_box()
    assert gone is not None
    assert gone["y"] >= max(first["y"] + first["height"], second["y"] + second["height"])


@pytest.mark.parametrize("width", [390, 3440])
def test_point_tables_name_the_data_set_namespace_and_cluster(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto("/points?cluster=east&namespace=shop")
    for dataset in ("payments", "orders", "invoices"):
        table = page.get_by_role("table", name=f"Recovery points of shop/{dataset} in east", exact=True)
        expect(table).to_be_visible()
        point = table.get_by_role("rowheader").first.get_by_role("link")
        expect(point).to_have_attribute("href", re.compile(f"/{dataset}/points/"))
    page.goto(PAYMENTS + "?tab=points")
    expect(page.get_by_role("table", name="Recovery points of shop/payments in east", exact=True)).to_be_visible()


@pytest.mark.parametrize(("dataset", "sample"), [("payments", "20261127t080130z"), ("invoices", "20261101t020050z")])
def test_long_point_groups_link_to_the_full_history(page: Page, console: Console, dataset: str, sample: str) -> None:
    cluster = console.clusters["east"]
    point = cluster.find("RecoveryPoint", "shop", f"{dataset}.{sample}")
    for day in range(1, 5):
        run = f"2025100{day}t030000z"
        stamp = f"2025-10-0{day}T03:00:00Z"
        cluster.add(
            {
                **point,
                "metadata": {"name": f"{dataset}.{run}", "namespace": "shop", "labels": point["metadata"]["labels"]},
                "spec": {**point["spec"], "id": run, "run": run, "started": stamp, "finished": stamp},
            }
        )
    page.goto("/points?cluster=east&namespace=shop")
    group = page.get_by_role("region", name=re.compile(rf"^{dataset}\b"))
    rows = group.get_by_role("rowheader")
    expect(rows).to_have_count(3)
    expect(rows.first.get_by_role("link")).to_have_attribute("href", re.compile(f"/points/{sample}$"))
    heading = group.get_by_role("heading", name=dataset, exact=True)
    heading_link = heading.get_by_role("link")
    if dataset == "invoices":
        expect(heading_link).to_have_count(0)
    else:
        expect(heading_link).to_have_attribute("href", PAYMENTS)
    total = 6 if dataset == "payments" else 5
    group.get_by_role("link", name=f"Show all {total} recovery points").click()
    expect(heading).to_be_visible()
    if dataset == "invoices":
        expect(heading_link).to_have_count(0)
    else:
        expect(heading_link).to_have_attribute("href", PAYMENTS)
    expect(rows).to_have_count(total)
    expect(rows.last.get_by_role("link")).to_have_attribute("href", re.compile("/points/20251001t030000z$"))
    page.go_back()
    expect(rows).to_have_count(3)


def test_long_file_inventories_leave_the_archive_download_in_reach(browser: Browser, console: Console) -> None:
    cluster = console.clusters["east"]
    name = "payments.20261127t080130z"
    item = cluster.find("RecoveryPoint", "shop", name)["files"][0]
    manifest = [{**item, "path": f"/point/part-{i:02}"} for i in range(11)]
    cluster.update("RecoveryPoint", "shop", name, {"files": manifest})
    page = open_context(browser, console, OPERATOR).new_page()
    page.goto(NEWEST)
    files = page.get_by_role("region", name="Files", exact=True)
    expect(files.get_by_role("link", name="Download all files (.tar)")).to_be_visible()
    path = files.get_by_role("link", name="Download /point/part-10")
    expect(path).to_be_hidden()
    summary = files.get_by_text("Browse 11 files", exact=True)
    summary.focus()
    page.keyboard.press("Enter")
    expect(files.get_by_role("rowheader")).to_have_count(11)
    expect(path).to_be_visible()
    files.get_by_role("checkbox", name="Show SHA-256 checksums").check()
    expect(files.get_by_role("row").last).to_contain_text(item["sha256"])
    search = files.get_by_role("searchbox", name="Filter by file path")
    search.fill("/POINT/part-01")
    expect(files.get_by_role("rowheader")).to_have_count(1)
    expect(files.get_by_role("link", name="Download /point/part-01")).to_be_visible()
    expect(files.get_by_role("status")).to_have_text("1 of 11 files")
    search.fill("missing")
    expect(files.get_by_role("rowheader")).to_have_count(0)
    expect(files.get_by_role("status")).to_have_text("No matching files.")
    expect(files.get_by_role("link", name="Download all files (.tar)")).to_be_visible()
    search.fill("")
    expect(files.get_by_role("rowheader")).to_have_count(11)
    search.fill("part-01")
    summary.click()
    page.emulate_media(media="print")
    expect(files.locator("tbody tr").last.get_by_text("/point/part-10", exact=True)).to_be_visible()
    expect(files.locator("tbody tr").last.get_by_text(item["sha256"], exact=True)).to_be_visible()
    page.context.close()

    plain = open_context(browser, console, OPERATOR, scripts=False).new_page()
    plain.goto(NEWEST)
    plain.get_by_text("Browse 11 files", exact=True).click()
    expect(plain.locator("#files").get_by_role("searchbox")).to_have_count(0)
    expect(plain.locator("#files").get_by_role("rowheader")).to_have_count(11)
    plain.context.close()


def test_points_sealed_in_one_minute_are_distinguishable_in_the_list_and_restore_picker(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    sample = cluster.find("RecoveryPoint", "shop", "payments.20261127t080130z")
    for start, finish in (("01", "12"), ("02", "14"), ("03", "14")):
        run = f"20251001t0300{start}z"
        digest = "sha256:" + start * 32
        cluster.add(
            {
                **sample,
                "metadata": {"name": f"payments.{run}", "namespace": "shop", "labels": sample["metadata"]["labels"]},
                "spec": {**sample["spec"], "id": digest, "run": run, "finished": f"2025-10-01T03:00:{finish}Z"},
            }
        )
    page.goto("/points?cluster=east&namespace=shop&dataset=payments")
    points = page.get_by_role("table").get_by_role("rowheader")
    page_labels = [link.inner_text() for link in points.get_by_role("link").all()]
    page.goto(PAYMENTS + "?do=test")
    picker = page.get_by_role("combobox", name="Recovery point")
    options = picker.get_by_role("option").all_text_contents()
    second_id = "sha256:" + "02" * 32
    third_id = "sha256:" + "03" * 32
    for label in ("03:00:12 UTC", f"03:00:14 UTC · {second_id}", f"03:00:14 UTC · {third_id}"):
        assert sum(label in text for text in page_labels) == 1
        assert sum(label in text for text in options) == 1
    picker.select_option(label=next(text for text in options if second_id in text))
    expect(picker).to_have_value(second_id)


@pytest.mark.parametrize(
    ("ends", "expected"),
    [
        (["2030-01-02T12:00:00Z", "2030-01-02T12:00:00Z"], "2 Jan 2030"),
        (["2030-01-03T12:00:00Z", "2030-01-02T12:00:00Z"], "2 Jan 2030 Earliest copy lock"),
        ([None, "2030-01-02T12:00:00Z"], "2 Jan 2030 Earliest known · 1 of 2 locks read"),
        ([None, None], "Not read"),
    ],
)
def test_point_lock_summary_distinguishes_shared_and_partial_dates(
    page: Page, console: Console, ends: list[str | None], expected: str
) -> None:
    name = "payments.20261127t080130z"
    point = spec(console, name)
    copies = [{**copy, "lockedUntil": end} for copy, end in zip(point["copies"], ends, strict=True)]
    console.clusters["east"].update("RecoveryPoint", "shop", name, {"spec": {**point, "copies": copies}})
    page.goto(NEWEST)
    lock = page.locator("#glance dt", has_text="Locked until").locator("+ dd")
    expect(lock).to_have_text(expected)
    expect(lock.get_by_role("link")).to_have_attribute("href", "#copies")


def test_partially_measured_size_names_its_coverage_in_list_and_detail(page: Page, console: Console) -> None:
    name = "payments.20261127t080130z"
    point = spec(console, name)
    measured, unread = point["copies"]
    copies = [measured, {**unread, "size": None}]
    console.clusters["east"].update(
        "RecoveryPoint", "shop", name, {"spec": {**point, "copies": copies, "storedBytes": measured["size"]["storedBytes"]}}
    )
    page.goto(PAYMENTS + "?tab=points")
    link = page.locator(f'#points a[href="{NEWEST}"]')
    row = page.get_by_role("row").filter(has=page.locator(f'a[href="{NEWEST}"]'))
    expect(row.locator("td[data-label=Stored]")).to_have_text("3.9 GB (1 of 2 copies measured)")
    link.click()
    expect(page.locator("#holds dt", has_text="Stored").locator("+ dd")).to_contain_text("3.9 GB (1 of 2 copies measured)")
    expect(page.locator("#copies tbody tr").nth(1).locator("td[data-label=Stored]")).to_have_text("Not measured")


def test_unread_point_manifest_shows_no_invented_archive_size(page: Page, console: Console) -> None:
    name = "payments.20261127t080130z"
    point = spec(console, name)
    unread = {key: point[key] for key in ("run", "dataSet")}
    unread["copies"] = [{"site": "region-a", "state": "Unverified"}]
    console.clusters["east"].update("RecoveryPoint", "shop", name, {"spec": unread})
    page.goto(NEWEST)
    captured = page.locator("#holds dt", has_text="Captured").locator("+ dd")
    expect(captured).to_have_text("Not recorded")
    expect(page.locator("#copies tbody tr").first).to_contain_text("Not checked")
