"""The console's views: the overview with what needs attention, the data sets and the restores, each a page of its own on the
fleet console and on a cluster's page, in the same scope, with links from before the views that still open their record."""

from __future__ import annotations

import re
from copy import deepcopy
from datetime import UTC, datetime, timedelta
from typing import TYPE_CHECKING
from urllib.parse import parse_qs, urlsplit

import pytest
from conftest import OPERATOR, following, open_context, pick, set_backup_phase
from playwright.sync_api import Browser, Locator, Page, expect

if TYPE_CHECKING:
    from conftest import Console

# east's data sets with a problem (failed, overdue, copy issue) and its failed restores; a run that runs is activity,
# no problem
INFRA_ATTENTION = [
    "idp/postgresql",
    "shop/payments",
    "wiki/postgresql",
]


def add_independent_failed_drill(console: Console) -> None:
    cluster = console.clusters["east"]
    run = deepcopy(
        next(
            obj for obj in cluster.objects if obj["kind"] == "Restore" and obj["metadata"]["name"] == "postgresql-drill-20261126"
        )
    )
    run["metadata"]["name"] = "manual-drill"
    run["metadata"].pop("uid")
    run["spec"].pop("schedule")
    cluster.add(run)


def attention(page: Page, kind: str) -> list[str]:
    found = page.locator(f'#attention [data-records="{kind}"] [data-record]:visible').evaluate_all(
        "items => items.map(item => item.dataset.subject)"
    )
    return sorted(str(subject) for subject in found)


def menu_link(page: Page, name: str) -> Locator:
    return page.get_by_role("navigation", name="Main navigation").get_by_role("link", name=name, exact=True)


@pytest.mark.parametrize(("path", "scope"), [("/", ""), ("/?cluster=east", "?cluster=east")])
def test_the_menu_items_data_sets_and_runs_open_views_of_their_own(page: Page, path: str, scope: str) -> None:
    page.goto(path)
    menu = page.get_by_role("navigation", name="Main navigation")
    menu.get_by_role("link", name="Data sets").click()
    expect(page).to_have_url(re.compile(re.escape("/datasets" + scope) + r"$"))
    expect(page.locator("#datasets")).to_be_visible()
    expect(page.locator("#runs")).to_have_count(0)
    expect(page.locator("#attention")).to_have_count(0)
    expect(page.get_by_role("heading", level=1)).to_have_text("Data sets")
    expect(menu.get_by_role("link", name="Data sets")).to_have_attribute("aria-current", "page")
    menu.get_by_role("link", name="Runs").click()
    expect(page).to_have_url(re.compile(re.escape("/runs" + scope) + r"$"))
    expect(page.locator("#runs")).to_be_visible()
    expect(page.locator("#datasets")).to_have_count(0)
    expect(page.get_by_role("heading", level=1)).to_have_text("Runs")
    expect(menu.get_by_role("link", name="Runs")).to_have_attribute("aria-current", "page")
    menu.get_by_role("link", name="Overview").click()
    expect(page).to_have_url(re.compile(re.escape("/" + scope) + r"$"))
    expect(page.locator("#datasets, #runs")).to_have_count(0)
    expect(menu.get_by_role("link", name="Overview")).to_have_attribute("aria-current", "page")


def test_the_overview_lists_only_the_data_sets_and_restores_that_need_attention(page: Page) -> None:
    page.goto("/?cluster=east")
    expect(page.get_by_role("region", name="Health")).to_be_visible()
    expect(page.get_by_role("region", name="Live activity")).to_be_visible()
    assert attention(page, "datasets") == INFRA_ATTENTION
    assert attention(page, "restores") == []
    expect(page.locator("table")).to_have_count(0)


def test_the_fleet_overview_lists_what_needs_attention_in_every_cluster(page: Page) -> None:
    page.goto("/")
    assert attention(page, "datasets") == sorted([*INFRA_ATTENTION, "product/translator-db"])
    item = page.locator('#attention [data-subject="product/translator-db"]')
    expect(item).to_contain_text("west")
    item.get_by_role("link", name="product · west translator-db", exact=True).click()
    expect(page).to_have_url(re.compile(r"/clusters/west/namespaces/product/datasets/translator-db$"))


def test_an_overview_with_nothing_to_attend_to_says_so_in_one_line(page: Page) -> None:
    page.goto("/?cluster=east&namespace=artifact-keeper")
    section = page.locator("#attention")
    expect(section.locator("[data-record]")).to_have_count(0)
    expect(section.locator("p:visible")).to_have_count(1)
    expect(section.locator("p:visible")).to_contain_text("No data set or restore needs attention.")


@pytest.mark.parametrize("width", [1920, 3440])
@pytest.mark.parametrize(
    ("namespace", "idle", "busy"), [("wiki", "#activity", "#attention"), ("relay-engine", "#attention", "#activity")]
)
def test_wide_overview_gives_the_populated_panel_more_room(page: Page, width: int, namespace: str, idle: str, busy: str) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto(f"/?cluster=east&namespace={namespace}")
    expect(page.locator(f"{idle} .idle")).to_be_visible()
    expect(page.locator(f"{busy} .operation").first).to_be_visible()
    empty_panel = page.locator(idle).bounding_box()
    populated_panel = page.locator(busy).bounding_box()
    assert empty_panel is not None
    assert populated_panel is not None
    assert abs(empty_panel["y"] - populated_panel["y"]) <= 1
    assert populated_panel["width"] > 2 * empty_panel["width"]


@pytest.mark.parametrize(
    ("scope", "wiki", "relay"),
    [
        ("", "wiki · east", "relay-engine · east"),
        ("?cluster=east", "wiki", "relay-engine"),
        ("?namespace=wiki", "east", None),
        ("?cluster=east&namespace=wiki", "", None),
        ("?cluster=east&namespace=relay-engine", None, ""),
    ],
)
def test_overview_cards_name_only_the_location_outside_the_selected_scope(
    page: Page, console: Console, scope: str, wiki: str | None, relay: str | None
) -> None:
    add_independent_failed_drill(console)
    page.goto("/" + scope)
    cards = [
        ('#attention [data-subject="wiki/postgresql"]', wiki),
        ('#attention [data-subject="wiki/manual-drill"]', wiki),
        ('#activity a[href$="/relay-backup-29929558"]', relay),
    ]
    for selector, label in cards:
        if label is None:
            continue
        name = page.locator(selector).locator(".op-name")
        expect(name.locator("strong")).to_be_visible()
        if label:
            expect(name.locator("small")).to_have_text(label)
        else:
            expect(name.locator("small")).to_have_count(0)


def test_an_attention_item_opens_its_record(page: Page, console: Console) -> None:
    add_independent_failed_drill(console)
    page.goto("/?cluster=east&namespace=wiki")
    page.locator('#attention [data-subject="wiki/manual-drill"]').get_by_role("link").click()
    expect(page).to_have_url(re.compile(r"/clusters/east/namespaces/wiki/runs/manual-drill$"))
    page.goto("/?cluster=east&namespace=idp")
    page.locator('#attention [data-subject="idp/postgresql"]').get_by_role("link", name="postgresql", exact=True).click()
    expect(page).to_have_url(re.compile(r"/clusters/east/namespaces/idp/datasets/postgresql$"))


def test_a_live_activity_card_opens_its_run(page: Page) -> None:
    page.goto("/?cluster=east")
    page.locator("#activity a.operation", has_text="relay").click()
    expect(page).to_have_url(re.compile(r"/clusters/east/namespaces/relay-engine/runs/relay-backup-29929558$"))


@pytest.mark.parametrize(
    ("old", "new", "subject"),
    [
        ("/?cluster=east#datasets", "/datasets?cluster=east", None),
        ("/?cluster=east#restores", "/runs?cluster=east", None),
        (
            "/?cluster=east&namespace=idp#dataset-idp/postgresql",
            "/clusters/east/namespaces/idp/datasets/postgresql",
            "postgresql",
        ),
        (
            "/?cluster=east#restore-wiki/postgresql-drill-20261126",
            "/clusters/east/namespaces/wiki/runs/postgresql-drill-20261126",
            None,
        ),
        ("/#datasets", "/datasets", None),
        ("/clusters/east/#restores", "/runs?cluster=east", None),
        ("/#dataset-east/idp/postgresql", "/clusters/east/namespaces/idp/datasets/postgresql", "postgresql"),
    ],
)
def test_a_link_from_before_the_views_opens_its_view_and_record(page: Page, old: str, new: str, subject: str | None) -> None:
    page.goto(old)
    expect(page).to_have_url(re.compile(re.escape(new) + "$"))
    if subject:
        # a data set's row became its page
        expect(page.get_by_role("heading", level=1)).to_have_text(subject)


@pytest.mark.parametrize(
    ("path", "heading", "table"),
    [
        ("/datasets?cluster=east", "Data sets", "#datasets"),
        ("/runs?cluster=east", "Runs", "#runs"),
        ("/datasets", "Data sets", "#datasets"),
        ("/runs", "Runs", "#runs"),
    ],
)
def test_a_view_works_without_scripts(browser: Browser, console: Console, path: str, heading: str, table: str) -> None:
    context = open_context(browser, console, OPERATOR, scripts=False)
    page = context.new_page()
    response = page.goto(path)
    assert response is not None
    assert response.status == 200
    expect(page.get_by_role("heading", level=1)).to_have_text(heading)
    expect(page.locator(table + " tbody tr").first).to_be_visible()
    expect(menu_link(page, heading)).to_have_attribute("aria-current", "page")
    assert page.title().startswith(heading + " · ")
    context.close()


def test_the_scope_carries_across_the_views(page: Page) -> None:
    page.goto("/datasets?cluster=east&namespace=idp")
    menu_link(page, "Runs").click()
    expect(page).to_have_url(re.compile(r"/runs\?cluster=east&namespace=idp$"))
    menu_link(page, "Overview").click()
    expect(page).to_have_url(re.compile(r"/\?cluster=east&namespace=idp$"))
    page.goto("/datasets?cluster=east&namespace=idp")
    pick(page.get_by_role("combobox", name="Cluster"), "west")
    page.wait_for_url(re.compile(r"/datasets\?cluster=west$"))
    expect(page.get_by_role("heading", level=1)).to_have_text("Data sets")
    page.goto("/runs?cluster=east&kind=restore")
    pick(page.get_by_role("combobox", name="Namespace"), "idp")
    page.wait_for_url(re.compile(r"/runs\?.*namespace=idp"))
    assert parse_qs(urlsplit(page.url).query) == {"cluster": ["east"], "namespace": ["idp"], "kind": ["restore"]}
    expect(page.locator("#runs tbody tr")).to_have_count(1)


def test_a_health_tile_filters_the_overviews_attention_list(page: Page) -> None:
    page.goto("/?cluster=east")
    page.get_by_role("region", name="Health").get_by_role("button", name=re.compile("^Overdue")).click()
    assert parse_qs(urlsplit(page.url).query) == {"cluster": ["east"], "health": ["overdue"]}
    assert attention(page, "datasets") == ["shop/payments", "wiki/postgresql"]


@pytest.mark.parametrize("path", ["/", "/?cluster=east"])
def test_the_running_tile_counts_the_running_runs_it_opens(page: Page, path: str) -> None:
    page.goto(path)
    running = page.get_by_role("region", name="Health").get_by_role("link", name=re.compile("^Running now"))
    shown = running.locator("strong").text_content()
    expect(page.locator("#activity .operation .badge.run")).to_have_count(int(shown or "-1"))
    running.click()
    expect(page).to_have_url(re.compile(r"/runs\?.*outcome=running"))
    expect(page.locator("#runs tbody tr")).to_have_count(int(shown or "-1"))


def test_a_health_tile_filters_only_the_data_sets_it_counts(page: Page, console: Console) -> None:
    add_independent_failed_drill(console)
    # the tiles count data sets, so the restores in the attention list stay as they are
    page.goto("/?cluster=east&health=overdue")
    assert attention(page, "restores") == ["wiki/manual-drill"]


def test_a_health_filter_applies_to_the_view_it_is_on(page: Page, browser: Browser, console: Console) -> None:
    page.goto("/datasets?status=fail")
    expect(page.locator("#datasets tbody[data-record]:visible")).to_have_count(4)
    other = open_context(browser, console, OPERATOR).new_page()
    other.goto("/?health=failed")
    assert attention(other, "datasets") == [
        "idp/postgresql",
        "product/translator-db",
        "shop/payments",
        "wiki/postgresql",
    ]
    other.context.close()


def test_the_overview_follows_live_updates(page: Page, console: Console) -> None:
    page.goto("/?cluster=east")
    following(page)
    set_backup_phase(console.clusters["east"], "relay-engine", "relay", "Failed")
    expect(page.locator('#attention [data-subject="relay-engine/relay"]')).to_have_count(1)
    following(page)


def test_the_fleet_overview_follows_live_updates(page: Page, console: Console) -> None:
    page.goto("/")
    following(page)
    set_backup_phase(console.clusters["east"], "relay-engine", "relay", "Succeeded")
    expect(page.locator("#activity .operation", has_text="relay")).to_have_count(0, timeout=15000)
    expect(page.get_by_role("region", name="Health").get_by_role("link", name=re.compile("^Running now"))).to_contain_text("1")


def test_a_new_run_reaches_the_runs_at_its_place(page: Page, console: Console) -> None:
    page.goto("/runs?cluster=east&namespace=relay-engine")
    following(page)
    console.clusters["east"].add(
        {
            "apiVersion": "backup.yoink-backup.org/v1alpha2",
            "kind": "Restore",
            "metadata": {
                "name": "relay-drill-now",
                "namespace": "relay-engine",
                "creationTimestamp": page.evaluate("new Date().toISOString().slice(0, 19) + 'Z'"),
            },
            "spec": {"dataSetRef": {"name": "relay"}, "recoveryPointRef": {"id": "sha256:" + "e" * 64}, "mode": "drill"},
            "status": {"phase": "Pending"},
        }
    )
    first = page.locator("#runs tbody tr").first
    expect(first.locator(".run-name")).to_have_text("relay-drill-now")
    expect(first.locator(".badge")).to_have_text("Waiting")


@pytest.mark.parametrize("path", ["/datasets?cluster=east", "/runs?cluster=east", "/datasets", "/runs"])
def test_a_view_fits_a_phone(phone: Page, path: str) -> None:
    phone.goto(path)
    expect(phone.get_by_role("heading", level=1)).to_be_visible()
    assert phone.evaluate("document.documentElement.scrollWidth") <= 390


def test_the_data_sets_say_why_a_cell_is_empty(page: Page) -> None:
    page.goto("/datasets?cluster=east")
    carts = page.locator('tbody[data-subject="shop/carts"]')
    for label in ("Last backup", "Last restore test", "Newest point"):
        expect(carts.locator(f'td[data-label="{label}"]')).to_have_text("None yet")
    expect(page.locator("#datasets .record-row td").filter(has_text=re.compile(r"^\s*—\s*$"))).to_have_count(0)


def test_stores_without_a_tier_are_left_out_where_no_inventory_is_configured(page: Page) -> None:
    page.goto("/datasets?cluster=east")
    expect(page.locator("#untiered")).to_have_count(0)


@pytest.mark.parametrize("all_unavailable", [False, True])
def test_fleet_overview_reports_which_clusters_contribute_health(page: Page, console: Console, all_unavailable: bool) -> None:
    console.clusters["east"].unavailable.add("datasets")
    if all_unavailable:
        console.clusters["west"].unavailable.add("datasets")
    page.goto("/")
    access = page.get_by_role("navigation", name="Cluster access")
    expect(access.get_by_role("link", name=re.compile("east"))).to_contain_text("Unavailable")
    if all_unavailable:
        expect(page.get_by_text("No cluster in this scope reported health or activity.")).to_be_visible()
        expect(page.get_by_role("region", name="Health")).to_have_count(0)
        expect(page.get_by_text("No data set or restore needs attention.")).to_be_hidden()
    else:
        expect(page.get_by_text("Health and activity cover 1 of 2 clusters.")).to_be_visible()
        expect(page.get_by_role("region", name="Health")).to_be_visible()
        assert attention(page, "datasets") == ["product/translator-db"]


@pytest.mark.parametrize("width", [390, 3440])
def test_overview_places_related_attention_cards_side_by_side_when_they_fit(page: Page, console: Console, width: int) -> None:
    add_independent_failed_drill(console)
    page.set_viewport_size({"width": width, "height": 900})
    page.goto("/?cluster=east&namespace=wiki")
    panel = page.get_by_role("region", name="Needs attention")
    dataset = panel.get_by_role("list", name="Data sets").locator(".operation").bounding_box()
    restore = panel.get_by_role("list", name="Restores").locator(".operation").bounding_box()
    assert dataset is not None
    assert restore is not None
    if width == 390:
        assert restore["y"] >= dataset["y"] + dataset["height"]
    else:
        assert abs(restore["y"] - dataset["y"]) <= 1
        assert restore["x"] >= dataset["x"] + dataset["width"]


@pytest.mark.parametrize("hours", [1, 24 * 365])
def test_restore_attention_shows_the_failure_time_and_opens_the_run(page: Page, console: Console, hours: int) -> None:
    add_independent_failed_drill(console)
    cluster = console.clusters["east"]
    failed = datetime.now(UTC) - timedelta(hours=hours, minutes=5)
    stamp = failed.strftime("%Y-%m-%dT%H:%M:%SZ")
    for run in ("manual-drill", "postgresql-drill-20261126"):
        status = deepcopy(cluster.find("Restore", "wiki", run)["status"])
        status["conditions"][0]["lastTransitionTime"] = stamp
        cluster.update("Restore", "wiki", run, {"status": status})
    page.goto("/?cluster=east&namespace=wiki")
    for subject, run in (("manual-drill", "manual-drill"), ("postgresql", "postgresql-drill-20261126")):
        row = page.locator(f'#attention [data-subject="wiki/{subject}"]')
        when = row.locator(".op-failure-time time[data-rel]")
        expect(when).to_have_attribute("datetime", stamp)
        expect(when).to_have_text("1 hour ago" if hours == 1 else f"{failed.day} {failed:%b %Y}")
        expect(when).to_have_attribute("title", failed.strftime("%Y-%m-%d %H:%M:%S UTC"))
        expect(row).to_contain_text("The checks of the restored data failed.")
        action = row.get_by_role("link", name="Inspect restore test")
        expect(action).to_have_attribute("href", f"/clusters/east/namespaces/wiki/runs/{run}")
    page.locator('#attention [data-subject="wiki/postgresql"]').get_by_role("link", name="Inspect restore test").click()
    expect(page.locator(".run-failure")).to_be_visible()


def test_restore_attention_never_dates_a_failure_by_a_successful_step(phone: Page, console: Console) -> None:
    add_independent_failed_drill(console)
    cluster = console.clusters["east"]
    status = deepcopy(cluster.find("Restore", "wiki", "manual-drill")["status"])
    status["conditions"][0].pop("lastTransitionTime")
    status["steps"].pop()
    cluster.update("Restore", "wiki", "manual-drill", {"status": status})
    phone.goto("/")
    row = phone.locator('#attention [data-subject="wiki/manual-drill"]')
    expect(row).to_contain_text("Failure time unknown")
    expect(row).to_contain_text("Requested")
    expect(row.get_by_role("link", name="Inspect restore test")).to_be_visible()
    assert phone.evaluate("document.documentElement.scrollWidth <= innerWidth")


def test_failed_backup_does_not_hide_the_failed_restore_test(page: Page, console: Console) -> None:
    set_backup_phase(console.clusters["east"], "wiki", "postgresql", "Failed")
    page.goto("/?cluster=east&namespace=wiki")
    attention_panel = page.locator("#attention")
    expect(attention_panel.get_by_role("link", name="Inspect backup")).to_be_visible()
    expect(attention_panel.get_by_role("link", name="Inspect restore test")).to_have_attribute(
        "href", "/clusters/east/namespaces/wiki/runs/postgresql-drill-20261126"
    )


def test_a_failed_step_is_labelled_as_such_if_the_restore_has_no_outcome_time(page: Page, console: Console) -> None:
    add_independent_failed_drill(console)
    cluster = console.clusters["east"]
    status = deepcopy(cluster.find("Restore", "wiki", "manual-drill")["status"])
    status["conditions"][0].pop("lastTransitionTime")
    cluster.update("Restore", "wiki", "manual-drill", {"status": status})
    page.goto("/")
    row = page.locator('#attention [data-subject="wiki/manual-drill"]')
    expect(row).to_contain_text("Step failed")
    expect(row.locator("time")).to_have_attribute("datetime", status["steps"][-1]["finished"])


def test_failed_backup_offers_the_catalog_advice_and_run_link(page: Page) -> None:
    page.goto("/")
    row = page.locator('#attention [data-subject="shop/payments"]')
    expect(row).to_contain_text("Check the credential")
    row.get_by_role("link", name="Inspect backup").click()
    expect(page).to_have_url(re.compile("/clusters/east/namespaces/shop/runs/payments-20261127t1100z$"))


def test_a_failed_restore_links_to_its_own_run_and_keeps_its_time(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    restore = cluster.find("Restore", "idp", "postgresql-beside-20261127")
    status = deepcopy(restore["status"])
    stamp = datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")
    status["phase"] = "Failed"
    status["conditions"] = [
        {"type": "Succeeded", "status": "False", "lastTransitionTime": stamp, "message": "Target unavailable"}
    ]
    cluster.update("Restore", "idp", restore["metadata"]["name"], {"status": status})
    page.goto("/")
    row = page.locator('#attention [data-subject="idp/postgresql-beside-20261127"]')
    expect(row.locator("time")).to_have_attribute("datetime", stamp)
    expect(row).to_contain_text("Target unavailable")
    expect(row.get_by_role("link", name="Inspect separate copy")).to_have_attribute(
        "href", "/clusters/east/namespaces/idp/runs/postgresql-beside-20261127"
    )
