"""The scope controls: the cluster and namespace a page shows, chosen on the fleet overview, the runs and a cluster's page, and
the main navigation that keeps them."""

from __future__ import annotations

import re
from urllib.parse import parse_qs, urlsplit

from conftest import KEYCLOAK_ONLY, Console, open_context, pick
from playwright.sync_api import Browser, Page, expect


def query(page: Page) -> dict[str, list[str]]:
    return parse_qs(urlsplit(page.url).query)


def test_the_console_shows_the_fixtures_of_both_clusters(page: Page) -> None:
    page.goto("/datasets")
    expect(page.locator("#datasets tbody[data-record]")).to_have_count(10)
    page.goto("/datasets?cluster=east")
    expect(page.locator("#datasets tbody[data-record]")).to_have_count(8)
    page.goto("/runs")
    expect(page.locator("#runs .run-name", has_text="postgresql-backup-29929436")).to_be_visible()
    expect(page.locator("#runs td[data-label='Data set']", has_text="translator-db")).not_to_have_count(0)


def test_choosing_a_namespace_applies_it(page: Page) -> None:
    page.goto("/datasets?cluster=east")
    pick(page.get_by_role("combobox", name="Namespace"), "signin")
    page.wait_for_url(re.compile(r"namespace=signin"))
    assert query(page) == {"cluster": ["east"], "namespace": ["signin"]}
    expect(page.locator("#datasets tbody[data-record]")).to_have_count(1)
    expect(page.get_by_role("combobox", name="Namespace")).to_have_value("signin")


def test_choosing_a_cluster_on_the_fleet_overview_applies_it(page: Page) -> None:
    page.goto("/?namespace=signin")
    pick(page.get_by_role("combobox", name="Cluster"), "west")
    page.wait_for_url(re.compile(r"cluster=west"))
    # namespaces differ between clusters: a new cluster starts with all of its own
    assert query(page) == {"cluster": ["west"]}


def test_opening_the_namespace_select_leaves_its_options_alone(page: Page) -> None:
    """Replacing the options of an open select closes its dropdown in Chromium, so the choices of the wider scope must be
    there before anyone opens it, and opening it must change nothing."""
    page.goto("/?cluster=east&namespace=signin")
    picker = page.get_by_role("combobox", name="Namespace")
    # every namespace of the cluster, not only the one in scope, and the current choice stays selected
    expect(picker.locator("option")).to_have_text(
        ["All namespaces", "artifact-keeper", "gitlab", "signin", "relay-engine", "shop", "wiki"]
    )
    expect(picker).to_have_value("signin")
    picker.evaluate("""select => {
        window.mutations = 0;
        new MutationObserver(records => { window.mutations += records.length; }).observe(select, {childList: true, subtree: true, attributes: true});
    }""")
    picker.focus()
    picker.click()
    page.wait_for_timeout(1000)
    assert page.evaluate("window.mutations") == 0


def test_the_scope_of_a_cluster_page_widens_to_all_namespaces(page: Page) -> None:
    page.goto("/datasets?cluster=east&namespace=signin")
    expect(page.locator("#datasets tbody[data-record]")).to_have_count(1)
    picker = page.get_by_role("combobox", name="Namespace")
    expect(picker.locator("option", has_text="All namespaces")).to_be_enabled()
    pick(picker, "")
    page.wait_for_url(re.compile(r"/datasets\?cluster=east$"))
    expect(page.locator("#datasets tbody[data-record]")).to_have_count(8)


def test_an_empty_namespace_means_every_namespace(page: Page) -> None:
    """The scope form's own submission, without JavaScript, sends the empty choice."""
    response = page.goto("/datasets?cluster=east&namespace=")
    assert response is not None
    assert response.status == 200
    expect(page.locator("#datasets tbody[data-record]")).to_have_count(8)


def test_choosing_a_namespace_on_the_runs_applies_it_and_keeps_the_cluster(page: Page) -> None:
    page.goto("/runs?cluster=east")
    pick(page.get_by_role("combobox", name="Namespace"), "signin")
    page.wait_for_url(re.compile(r"namespace=signin"))
    assert query(page) == {"cluster": ["east"], "namespace": ["signin"]}
    expect(page.locator("#runs .run-name", has_text="postgresql-backup-29929436")).to_be_visible()
    expect(page.locator("#runs .run-name", has_text="postgresql-backup-29929426")).to_have_count(0)


def test_the_scope_applies_without_a_button(page: Page) -> None:
    for path in ("/", "/runs", "/?cluster=east"):
        page.goto(path)
        expect(page.locator("form:has([data-namespace-picker]) button")).to_be_hidden()


def test_the_menu_of_a_cluster_page_stays_in_the_cluster_and_namespace(page: Page) -> None:
    page.goto("/?cluster=east&namespace=signin")
    menu = page.get_by_role("navigation", name="Main navigation")
    expect(menu.get_by_role("link", name="Data sets")).to_have_attribute("href", "/datasets?cluster=east&namespace=signin")
    expect(menu.get_by_role("link", name="Runs")).to_have_attribute("href", "/runs?cluster=east&namespace=signin")
    menu.get_by_role("link", name="Runs").click()
    expect(page).to_have_url(re.compile(r"/runs\?cluster=east&namespace=signin$"))
    expect(menu.get_by_role("link", name="Runs")).to_have_attribute("aria-current", "page")


def test_the_menu_of_the_fleet_overview_keeps_its_filters(page: Page) -> None:
    page.goto("/?cluster=east&namespace=signin")
    menu = page.get_by_role("navigation", name="Main navigation")
    expect(menu.get_by_role("link", name="Data sets")).to_have_attribute("href", "/datasets?cluster=east&namespace=signin")
    expect(menu.get_by_role("link", name="Runs")).to_have_attribute("href", "/runs?cluster=east&namespace=signin")
    page.goto("/runs?cluster=east")
    expect(menu.get_by_role("link", name="Runs")).to_have_attribute("aria-current", "page")


def test_a_namespace_only_operator_opens_their_namespace(browser: Browser, console: Console) -> None:
    context = open_context(browser, console, KEYCLOAK_ONLY)
    page = context.new_page()
    page.goto("/datasets")
    expect(page.locator(".fleet-cluster", has_text="east")).to_contain_text("Access denied")
    page.get_by_text("Open a known namespace").click()
    page.get_by_role("textbox", name="Namespace").fill("signin")
    page.get_by_role("button", name="Open namespace").click()
    page.wait_for_url(re.compile(r"namespace=signin"))
    expect(page.locator("#datasets tbody[data-record]")).to_have_count(1)
    context.close()


def test_arrowing_through_a_closed_select_with_the_keyboard_applies_nothing_until_enter(page: Page) -> None:
    """WCAG 3.2.2 On Input: a keyboard user moves through the choices without leaving the page."""
    page.goto("/?cluster=east")
    picker = page.get_by_role("combobox", name="Namespace")
    picker.focus()
    page.keyboard.press("ArrowDown")
    page.keyboard.press("ArrowDown")
    page.wait_for_timeout(500)
    expect(picker).to_have_value("gitlab")
    assert query(page) == {"cluster": ["east"]}
    page.keyboard.press("Enter")
    page.wait_for_url(re.compile(r"namespace=gitlab"))


def test_leaving_a_select_after_a_keyboard_change_applies_it(page: Page) -> None:
    page.goto("/?cluster=east")
    page.get_by_role("combobox", name="Namespace").focus()
    page.keyboard.press("ArrowDown")
    page.wait_for_timeout(300)
    assert query(page) == {"cluster": ["east"]}
    page.keyboard.press("Tab")
    page.wait_for_url(re.compile(r"namespace=artifact-keeper"))


def test_tabbing_through_an_unchanged_select_applies_nothing(page: Page) -> None:
    page.goto("/?cluster=east")
    page.get_by_role("combobox", name="Namespace").focus()
    page.keyboard.press("Tab")
    page.wait_for_timeout(500)
    assert query(page) == {"cluster": ["east"]}
