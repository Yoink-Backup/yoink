"""Switchovers, the record each switchover run writes into its target cluster: the list, newest first with each outcome,
reached from the menu, and a switchover's page with every phase and step, read with the viewer's own sign-in."""

from __future__ import annotations

import re
from datetime import UTC, datetime, timedelta
from typing import TYPE_CHECKING, Any

import pytest
from conftest import KEYCLOAK_ONLY, OPERATOR, following, open_context
from playwright.sync_api import Browser, Page, expect

if TYPE_CHECKING:
    from conftest import Console

ROLLED_BACK = "/clusters/east/switchovers/20261127t090000z-m4x2"


def test_cluster_wide_switchovers_preserve_namespace_on_return_to_runs(page: Page) -> None:
    page.goto("/runs?cluster=east&namespace=shop")
    menu = page.get_by_role("navigation", name="Main navigation")
    menu.get_by_role("link", name="Switchovers").click()
    scope = page.get_by_role("region", name="Scope")
    expect(scope.get_by_role("combobox", name="Namespace")).to_have_count(0)
    expect(scope.get_by_role("combobox", name="Cluster")).to_have_value("east")
    expect(page.get_by_role("main").get_by_role("status")).to_contain_text("shop")
    expect(page.locator("#switchovers tbody tr")).to_have_count(2)
    menu.get_by_role("link", name="Runs").click()
    expect(scope.get_by_role("combobox", name="Namespace")).to_have_value("shop")
    page.goto(ROLLED_BACK)
    expect(scope.get_by_role("combobox", name="Namespace")).to_have_count(0)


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
    failure = newest.get_by_role("link", name=re.compile("payments"))
    expect(failure).to_have_attribute("href", ROLLED_BACK + "#step-restore.payments")
    expect(newest).not_to_contain_text("the target's store did not become ready")
    expect(newest.locator("td[data-label='From → to']")).to_have_text("west → east")
    expect(newest.locator("td[data-label=Took]")).to_have_text("40 min")
    expect(rows.last.locator("td[data-label=Outcome]")).to_have_text("Succeeded")
    # every cluster's: west holds none
    page.goto("/switchovers")
    expect(page.locator("#switchovers tbody tr")).to_have_count(2)


@pytest.mark.parametrize("target", ["east", "recovery"])
def test_switchover_location_is_shown_separately_only_when_it_differs_from_the_target(
    page: Page, console: Console, target: str
) -> None:
    console.clusters["east"].add(
        {
            "apiVersion": "backup.yoink-backup.org/v1alpha2",
            "kind": "Switchover",
            "metadata": {"name": "location-check"},
            "spec": {"mode": "fresh", "plan": "move", "source": "west", "target": target},
        }
    )
    page.goto("/switchovers")
    row = page.get_by_role("row", name=re.compile("location-check"))
    expect(row.get_by_role("rowheader").locator("small")).to_have_text("plan move")
    route = row.locator("td[data-label='From → to']")
    expect(route).to_contain_text(f"west → {target}")
    location = "record in cluster east"
    if target == "east":
        expect(row).not_to_contain_text("record in")
    else:
        expect(route).to_contain_text(location)
    row.get_by_role("link").click()
    heading = page.locator(".heading .sub")
    expect(heading).to_contain_text(f"from cluster west to cluster {target}")
    if target == "east":
        expect(heading).not_to_contain_text("record in")
    else:
        expect(heading).to_contain_text(location)


def test_a_switchovers_page_shows_every_phase_and_step_at_its_own_url(page: Page) -> None:
    page.goto("/switchovers?cluster=east")
    page.get_by_role("link", name="20261127t090000z-m4x2").click()
    page.wait_for_url(re.compile(re.escape(ROLLED_BACK) + "$"))
    expect(page.get_by_role("heading", level=1)).to_have_text("20261127t090000z-m4x2")
    expect(page).to_have_title("Switchover 20261127t090000z-m4x2 · Yoink!")
    crumbs = page.get_by_role("navigation", name="Breadcrumb")
    expect(crumbs.get_by_role("link", name="east")).to_have_attribute("href", "/switchovers?cluster=east")
    outcome = page.locator("#outcome")
    expect(outcome).to_contain_text("Rolled back")
    expect(outcome).to_contain_text("restore of shop/payments: connection refused…")
    expect(outcome).not_to_contain_text("the target's store did not become ready within 10m")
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
    expect(created.locator(".step-body")).to_be_visible()
    succeeded = page.locator("[id='step-restore.cluster-state']")
    expect(succeeded.locator("summary")).to_contain_text("Succeeded")
    expect(succeeded.locator(".step-body")).to_be_hidden()
    page.emulate_media(media="print")
    expect(succeeded.locator("summary")).to_be_visible()
    expect(succeeded.locator("dt", has_text="Attempts").locator("+ dd")).to_be_visible()
    page.emulate_media(media="screen")
    expect(succeeded.locator(".step-body")).to_be_hidden()
    succeeded.locator("summary").focus()
    page.keyboard.press("Enter")
    expect(succeeded.locator(".step-body")).to_be_visible()
    expect(succeeded.locator("dt", has_text="Attempts").locator("+ dd")).to_have_text("1")
    expect(page.locator("details.step")).to_have_count(3)
    # the outcome's failed step leads to it
    outcome.get_by_role("link", name="payments").click()
    expect(page).to_have_url(re.compile(r"#step-restore\.payments$"))
    expect(page.locator("[id='step-restore.payments'] pre")).to_be_visible()
    expect(page.locator("[id='step-restore.payments'] pre")).to_have_text(
        "restore of shop/payments: connection refused\nthe target's store did not become ready within 10m"
    )


def test_a_successful_step_keeps_its_retries_or_recorded_error_in_view(page: Page, console: Console) -> None:
    step = {"type": "action", "state": "Succeeded", "attempts": 1}
    console.clusters["east"].add(
        {
            "apiVersion": "backup.yoink-backup.org/v1alpha2",
            "kind": "Switchover",
            "metadata": {"name": "retried"},
            "spec": {
                "outcome": "Succeeded",
                "phases": [
                    {
                        "name": "verify",
                        "state": "Succeeded",
                        "steps": [
                            {**step, "name": "retried", "attempts": 2},
                            {**step, "name": "check", "error": "diagnostic from the run"},
                        ],
                    }
                ],
            },
        }
    )
    page.goto("/clusters/east/switchovers/retried")
    expect(page.locator("[id='step-verify.retried'] .step-body")).to_be_visible()
    expect(page.get_by_text("diagnostic from the run", exact=True)).to_be_visible()


def test_a_viewer_who_may_not_list_switchovers_is_told_so(browser: Browser, console: Console) -> None:
    context = open_context(browser, console, KEYCLOAK_ONLY)
    page = context.new_page()
    page.goto("/switchovers?cluster=east")
    expect(page.locator(".banner.warn")).to_contain_text("Switchovers need the right to list switchovers")
    expect(page.locator("main [role=status]")).to_contain_text("0 switchovers shown")
    expect(page.locator(".empty-state")).to_have_count(0)
    response = page.goto(ROLLED_BACK)
    assert response is not None
    assert response.status == 403
    expect(page.get_by_role("heading", level=2)).to_have_text("You may not read this switchover")
    context.close()


@pytest.mark.parametrize("width", [390, 1280, 1920, 3440])
def test_wide_switchover_shows_the_phase_history_beside_the_run_record(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto(ROLLED_BACK)
    run = page.locator("#run").bounding_box()
    points = page.locator("#points").bounding_box()
    phases = page.locator("#phases").bounding_box()
    assert run is not None
    assert points is not None
    assert phases is not None
    if width >= 1920:
        assert abs(run["y"] - phases["y"]) <= 1
        assert phases["x"] >= max(run["x"] + run["width"], points["x"] + points["width"])
    else:
        assert phases["y"] >= max(run["y"] + run["height"], points["y"] + points["height"])
    assert page.evaluate("document.documentElement.scrollWidth") <= width


@pytest.mark.parametrize("width", [390, 3440])
def test_full_point_ids_are_available_even_after_the_point_is_gone(page: Page, console: Console, width: int) -> None:
    cluster = console.clusters["east"]
    current = cluster.find("RecoveryPoint", "shop", "payments.20261127t080130z")["spec"]["id"]
    missing = "sha256:" + "ab" * 32
    cluster.add(
        {
            "apiVersion": "backup.yoink-backup.org/v1alpha2",
            "kind": "Switchover",
            "metadata": {"name": "recorded-points"},
            "spec": {"points": {"shop/payments": current, "shop/removed": missing}},
        }
    )
    page.set_viewport_size({"width": width, "height": 900})
    page.goto("/clusters/east/switchovers/recorded-points")
    region = page.locator("#points")
    toggle = region.get_by_role("checkbox", name="Show full point IDs")
    expect(toggle).not_to_be_checked()
    expect(region.get_by_role("link")).to_have_text("sha256:4f1d0c2a9b8e", use_inner_text=True)
    toggle.focus()
    page.keyboard.press("Space")
    expect(region.get_by_role("link")).to_have_text(current, use_inner_text=True)
    expect(region.get_by_text(missing, exact=True)).to_be_visible()
    expect(region.get_by_text("no longer listed in this cluster")).to_be_visible()
    assert region.locator(".table-wrap").evaluate("el => el.scrollWidth <= el.clientWidth + 1")


@pytest.mark.parametrize("denied", [True, False], ids=["permission", "outage"])
def test_failed_point_lookups_keep_recorded_ids(page: Page, console: Console, denied: bool) -> None:
    cluster = console.clusters["east"]
    if denied:
        cluster.denied[OPERATOR] = frozenset({"recoverypoints"})
        notice = "Recovery points need the right to list recoverypoints in shop."
    else:
        cluster.unavailable.add("recoverypoints")
        notice = "The archive API does not answer"
    page.goto(ROLLED_BACK)
    region = page.locator("#points")
    expect(region).to_contain_text(notice)
    expect(region).not_to_contain_text("no longer listed")
    expect(region.get_by_role("link")).to_have_count(0)
    region.get_by_role("checkbox").check()
    expect(region).to_contain_text(cluster.find("RecoveryPoint", "shop", "payments.20261127t080130z")["spec"]["id"])


def test_clusters_with_the_same_switchover_outage_share_a_notice(page: Page, console: Console) -> None:
    for cluster in console.clusters.values():
        cluster.unavailable.add("switchovers")
    page.goto("/switchovers")
    notices = page.locator("main .banner")
    expect(notices).to_have_count(1)
    expect(notices).to_contain_text("east")
    expect(notices).to_contain_text("west")
    expect(notices).to_contain_text("does not answer")
    expect(page.locator("main [role=status]")).to_contain_text("0 switchovers shown")


@pytest.mark.parametrize(("unavailable", "count"), [("west", 2), ("east", 0)])
def test_partial_switchover_counts(page: Page, console: Console, unavailable: str, count: int) -> None:
    console.clusters[unavailable].unavailable.add("switchovers")
    page.goto("/switchovers")
    expect(page.locator("main .banner")).to_contain_text(f"Cluster {unavailable}: The Kubernetes API does not answer")
    expect(page.locator("main [role=status]")).to_contain_text(f"{count} switchovers shown")
    expect(page.locator("#switchovers tbody tr")).to_have_count(count)
    expect(page.locator("main")).not_to_contain_text("did not let you list")
    page.goto("/switchovers?cluster=west" if unavailable == "east" else "/switchovers?cluster=east")
    expect(page.locator("main .banner")).to_have_count(0)
    if count == 0:
        expect(page.locator("main [role=status]")).to_contain_text("No switchover has written its record into cluster west")


def test_long_switchover_route_fits_the_phone_card(phone: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    source = "source-" + "a" * 50
    target = "target-" + "b" * 50
    cluster.add(
        {
            "apiVersion": "backup.yoink-backup.org/v1alpha2",
            "kind": "Switchover",
            "metadata": {"name": "long-route"},
            "spec": {"source": source, "target": target, "outcome": "Succeeded"},
        }
    )
    phone.goto("/switchovers?cluster=east")
    route = phone.get_by_role("row", name=re.compile("long-route")).locator('td[data-label="From → to"]')
    expect(route).to_have_text(f"{source} → {target} record in cluster east")
    assert route.evaluate("cell => cell.scrollWidth <= cell.clientWidth")
    table = phone.locator(".table-wrap", has=route)
    assert table.evaluate("box => box.scrollWidth <= box.clientWidth")


def test_switchover_list_and_detail_keep_the_first_failure_and_group_the_rest(phone: Page, console: Console) -> None:
    steps = [{"name": name, "state": "Failed", "error": f"{name} unavailable"} for name in ("catalog", "orders", "payments")]
    console.clusters["east"].add(
        {
            "apiVersion": "backup.yoink-backup.org/v1alpha2",
            "kind": "Switchover",
            "metadata": {"name": "failed-steps"},
            "spec": {"outcome": "RolledBack", "phases": [{"name": "restore", "state": "Failed", "steps": steps}]},
        }
    )
    phone.goto("/switchovers?cluster=east")
    outcome = phone.get_by_role("row", name=re.compile("failed-steps")).locator('td[data-label="Outcome"]')
    expect(outcome.get_by_role("link", name="restore · catalog")).to_be_visible()
    expect(outcome.get_by_text("restore · payments", exact=True)).to_be_hidden()
    toggle = outcome.get_by_text("2 more failed steps", exact=True)
    toggle.focus()
    phone.keyboard.press("Enter")
    expect(outcome.get_by_role("link", name="restore · orders")).to_be_visible()
    outcome.get_by_role("link", name="restore · payments").click()
    expect(phone.locator('[id="step-restore.payments"] pre')).to_have_text("payments unavailable")
    banner = phone.locator("#outcome")
    expect(banner.get_by_role("link", name="catalog")).to_be_visible()
    expect(banner.get_by_text("payments", exact=True)).to_be_hidden()
    more = banner.get_by_text("2 more failed steps", exact=True)
    more.focus()
    phone.keyboard.press("Enter")
    expect(banner.get_by_role("link", name="orders")).to_be_visible()
    banner.get_by_role("link", name="orders").click()
    expect(phone).to_have_url(re.compile(r"#step-restore\.orders$"))
    expect(phone.locator('[id="step-restore.orders"] pre')).to_have_text("orders unavailable")
    more.click()
    phone.emulate_media(media="print")
    expect(banner.get_by_text("payments", exact=True)).to_be_visible()


def instant(at: datetime) -> str:
    return at.strftime("%Y-%m-%dT%H:%M:%SZ")


def running_record(where: str, step: str = "provision.create", updated: datetime | None = None) -> dict[str, Any]:
    """A run's record as the run writes it while one of its steps runs: the earlier steps with their times, the running
    one with its start and the time it may take."""
    now = updated or datetime.now(UTC)
    phase = step.split(".", maxsplit=1)[0]
    steps = {
        "provision": [{"name": "create", "type": "action", "state": "Running", "attempts": 1}],
        "restore": [{"name": "copy", "type": "action", "state": "Running", "attempts": 1}],
    }
    phases = [{"name": "provision", "state": "Running", "steps": steps["provision"]}]
    steps[phase][0].update({"started": instant(now - timedelta(seconds=90)), "timeout": "30m0s"})
    if phase == "restore":
        steps["provision"][0].update(
            {"state": "Succeeded", "started": instant(now - timedelta(minutes=5)), "ended": instant(now - timedelta(seconds=90))}
        )
        phases = [{"name": "provision", "state": "Succeeded", "steps": steps["provision"]}]
        phases.append({"name": "restore", "state": "Running", "steps": steps["restore"]})
    return {
        "apiVersion": "backup.yoink-backup.org/v1alpha2",
        "kind": "Switchover",
        "metadata": {"name": "sw-live"},
        "spec": {
            "runID": "sw-live",
            "mode": "fresh",
            "plan": "drill",
            "source": "west",
            "target": "east",
            "outcome": "Running",
            "started": instant(now - timedelta(minutes=6)),
            "phase": phase,
            "step": step,
            "updated": instant(now),
            "recordedIn": where,
            "phases": phases,
        },
    }


def test_a_running_switchover_is_followed_live(page: Page, console: Console) -> None:
    east = console.clusters["east"]
    east.add(running_record("target"))
    page.goto("/clusters/east/switchovers/sw-live")
    following(page)
    outcome = page.locator("#outcome")
    expect(outcome).to_contain_text("Running")
    expect(outcome.get_by_role("link", name="provision · create")).to_have_attribute("href", "#step-provision.create")
    create = page.locator("[id='step-provision.create']")
    expect(create.locator(".step-body")).to_be_visible()
    expect(create).to_contain_text(re.compile(r"Running for 1 min 3\d s of 30 min allowed"))
    # the run writes its record again as its next step starts: the page follows without a reload
    page.evaluate("document.querySelector('#outcome').marked = true")
    east.update("Switchover", None, "sw-live", {"spec": running_record("target", "restore.copy")["spec"]})
    expect(outcome.get_by_role("link", name="restore · copy")).to_be_visible()
    assert page.evaluate("document.querySelector('#outcome').marked === true"), "the banner is the same element, patched"
    expect(create.locator("summary")).to_contain_text("took 3 min 30 s")
    expect(create.locator("summary .badge")).to_have_text("Succeeded")


def test_a_run_whose_record_went_quiet_says_so(page: Page, console: Console) -> None:
    console.clusters["east"].add(running_record("target", updated=datetime.now(UTC) - timedelta(minutes=10)))
    page.goto("/clusters/east/switchovers/sw-live")
    outcome = page.locator("#outcome")
    expect(outcome).to_have_class(re.compile(r"\bwarn\b"))
    expect(outcome).to_contain_text("the run has written nothing since 10 minutes ago")


def test_a_run_recorded_in_its_source_and_target_is_listed_once(page: Page, console: Console) -> None:
    now = datetime.now(UTC)
    console.clusters["west"].add(running_record("source", "restore.copy", now))
    console.clusters["east"].add(running_record("target", "provision.create", now - timedelta(seconds=40)))
    page.goto("/switchovers")
    rows = page.get_by_role("row", name=re.compile("sw-live"))
    expect(rows).to_have_count(1)
    expect(rows.locator("td[data-label='From → to']")).to_contain_text("records in clusters west (source) and east (target)")
    # the copy written last, the source's, says where the run stands
    expect(rows.get_by_role("link", name="restore · copy")).to_have_attribute(
        "href", "/clusters/west/switchovers/sw-live#step-restore.copy"
    )
    expect(rows.locator("td[data-label=Took]")).to_contain_text(re.compile(r"^6 min( \d+ s)? so far$"))
