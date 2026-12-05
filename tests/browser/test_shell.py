"""The console's frame on every page: the sidebar with the main menu (a drawer below 860 px), one sticky scope bar of cluster,
namespace, the interruption of live updates and the person menu, breadcrumbs on an object's page only, and one visual
system for light and dark mode."""

from __future__ import annotations

import re

import pytest
from conftest import OPERATOR, Console, open_context, pick
from playwright.sync_api import Browser, Page, expect

RUN = "/clusters/east/namespaces/idp/runs/postgresql-backup-29929436"

# every kind of page, with the cluster and namespace its scope bar shows
PAGES = [
    ("/", "", ""),
    ("/?cluster=east&namespace=idp", "east", "idp"),
    ("/datasets?cluster=west", "west", ""),
    ("/runs", "", ""),
    ("/runs?cluster=east", "east", ""),
    (RUN, "east", "idp"),
    ("/switchovers?cluster=east", "east", ""),
]


def contrast(page: Page, selector: str) -> float:
    """The WCAG contrast ratio of the element's text against the first opaque background behind it."""
    return float(
        page.locator(selector).first.evaluate("""element => {
        const rgb = value => value.match(/[\\d.]+/g).map(Number);
        const luminance = ([r, g, b]) => [r, g, b].map(c => c / 255).map(c => c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4)
            .reduce((sum, c, i) => sum + c * [0.2126, 0.7152, 0.0722][i], 0);
        let node = element, background;
        while (node) {
            const color = rgb(getComputedStyle(node).backgroundColor);
            if (color.length < 4 || color[3] === 1) { if (color.length >= 3 && !(color.length === 4 && color[3] === 0)) { background = color; break; } }
            node = node.parentElement;
        }
        background ??= [255, 255, 255];
        const [a, b] = [luminance(rgb(getComputedStyle(element).color)), luminance(background)].sort((x, y) => y - x);
        return (a + 0.05) / (b + 0.05);
    }""")
    )


@pytest.mark.parametrize(("path", "cluster", "namespace"), PAGES)
def test_every_page_has_the_sidebar_and_one_sticky_scope_bar(page: Page, path: str, cluster: str, namespace: str) -> None:
    page.goto(path)
    menu = page.get_by_role("navigation", name="Main navigation")
    # only the sections that exist
    expect(menu.get_by_role("link")).to_have_text(["Overview", "Data sets", "Runs", "Recovery points", "Switchovers"])
    scope = page.get_by_role("region", name="Scope")
    expect(scope).to_have_count(1)
    assert scope.evaluate("element => getComputedStyle(element).position") == "sticky"
    assert scope.evaluate("element => !element.closest('main')"), "the scope bar is the frame's, not the content's"
    expect(scope.get_by_role("combobox", name="Cluster")).to_have_value(cluster)
    namespace_picker = scope.get_by_role("combobox", name="Namespace")
    if path.startswith("/switchovers"):
        expect(namespace_picker).to_have_count(0)
    else:
        expect(namespace_picker).to_have_value(namespace)


def test_a_clusters_lists_are_the_fleets_lists_in_its_scope(page: Page) -> None:
    page.goto("/datasets?cluster=east&namespace=idp")
    expect(page.locator("#datasets tbody[data-record]")).to_have_count(1)
    # a link from before keeps working, fragment included
    page.goto("/clusters/west/datasets#datasets")
    expect(page).to_have_url(re.compile(r"/datasets\?cluster=west#datasets$"))
    page.goto("/clusters/east/?namespace=idp")
    expect(page).to_have_url(re.compile(r"/\?cluster=east&namespace=idp$"))


def test_the_namespace_waits_for_a_cluster(page: Page) -> None:
    page.goto("/datasets")
    namespace = page.get_by_role("combobox", name="Namespace")
    expect(namespace).to_be_disabled()
    expect(namespace.locator("option:checked")).to_have_text("All namespaces")
    expect(namespace).to_have_attribute("title", "Pick a cluster to choose one of its namespaces")
    pick(page.get_by_role("combobox", name="Cluster"), "east")
    page.wait_for_url(re.compile(r"/datasets\?cluster=east$"))
    expect(page.get_by_role("combobox", name="Namespace")).to_be_enabled()


def test_a_new_cluster_opens_the_sections_list_in_it_with_every_namespace(page: Page) -> None:
    page.goto("/datasets?cluster=east&namespace=idp")
    pick(page.get_by_role("combobox", name="Cluster"), "west")
    page.wait_for_url(re.compile(r"/datasets\?cluster=west$"))
    expect(page.locator("#datasets tbody[data-record]")).to_have_count(3)
    pick(page.get_by_role("combobox", name="Cluster"), "")
    page.wait_for_url(re.compile(r"/datasets$"))


def test_a_scope_chosen_on_an_object_page_opens_its_sections_list(page: Page) -> None:
    page.goto(RUN)
    pick(page.get_by_role("combobox", name="Namespace"), "artifact-keeper")
    page.wait_for_url(re.compile(r"/runs\?"))
    assert page.url.endswith("/runs?cluster=east&namespace=artifact-keeper")


def test_a_cluster_the_console_does_not_have_is_shown_not_replaced(page: Page) -> None:
    page.goto("/datasets?cluster=nowhere")
    expect(page.get_by_role("combobox", name="Cluster")).to_have_value("nowhere")
    expect(page.get_by_role("region", name="Scope")).to_contain_text("which this console does not have")
    expect(page.locator("#datasets tbody[data-record]")).to_have_count(0)


@pytest.mark.parametrize(
    ("path", "count", "empty"),
    [
        ("/runs", "0 runs shown", "No runs in this scope"),
        ("/points", "0 recovery points shown", "No recovery points in this scope"),
    ],
)
def test_a_removed_cluster_is_not_reported_as_an_empty_inventory(page: Page, path: str, count: str, empty: str) -> None:
    page.goto(path + "?cluster=nowhere")
    expect(page.get_by_role("region", name="Scope")).to_contain_text("which this console does not have")
    main = page.get_by_role("main")
    expect(main.get_by_role("status")).to_contain_text(count)
    expect(main).not_to_contain_text(empty)


@pytest.mark.parametrize("path", ["/", "/datasets?cluster=east", "/runs", RUN])
def test_the_menu_marks_the_section_of_every_page(page: Page, path: str) -> None:
    page.goto(path)
    current = page.locator("#main-menu [aria-current=page]")
    expect(current).to_have_count(1)
    expect(current).to_have_text("Runs" if "runs" in path else "Data sets" if "datasets" in path else "Overview")


def test_the_scope_bar_stays_in_view_while_scrolling(page: Page) -> None:
    page.goto("/datasets?cluster=east")
    for toggle in page.locator("#datasets button.expand").all():
        toggle.click()
    page.mouse.wheel(0, 2000)
    page.wait_for_timeout(200)
    box = page.get_by_role("region", name="Scope").bounding_box()
    assert box is not None
    assert abs(box["y"]) < 1


def test_the_sidebar_spans_the_viewport_at_the_bottom_of_a_long_page(page: Page) -> None:
    page.set_viewport_size({"width": 1280, "height": 400})
    page.goto("/datasets?cluster=east")
    page.evaluate("window.scrollTo(0, document.documentElement.scrollHeight)")
    page.wait_for_timeout(200)
    assert page.evaluate("window.scrollY") > 300, "the page is long enough to scroll"
    box = page.locator(".sidebar").bounding_box()
    assert box is not None
    assert abs(box["y"]) < 1
    assert abs(box["height"] - 400) < 1


def test_headings_render_in_a_bold_face(page: Page) -> None:
    """The font the platform actually draws with, not only the CSS weight: a missing bold face renders regular."""
    page.goto("/?cluster=east")
    session = page.context.new_cdp_session(page)
    session.send("DOM.enable")
    session.send("CSS.enable")
    root = session.send("DOM.getDocument")["root"]["nodeId"]
    for selector in ("h1", "#attention h2", ".global-menu a[aria-current]"):
        node = session.send("DOM.querySelector", {"nodeId": root, "selector": selector})["nodeId"]
        fonts = session.send("CSS.getPlatformFontsForNode", {"nodeId": node})["fonts"]
        names = [font["postScriptName"] for font in fonts]
        assert any("Bold" in name for name in names), (selector, names)


@pytest.mark.parametrize("width", [390, 859])
def test_below_860_px_the_sidebar_is_a_drawer(browser: Browser, console: Console, width: int) -> None:
    context = open_context(browser, console, OPERATOR, width, 844)
    view = context.new_page()
    view.goto("/?cluster=east")
    menu = view.get_by_role("navigation", name="Main navigation")
    toggle = view.get_by_role("button", name="Menu")
    expect(menu).to_be_hidden()
    expect(toggle).to_have_attribute("aria-expanded", "false")
    toggle.click()
    expect(menu).to_be_visible()
    expect(menu.get_by_role("link", name="Overview")).to_be_focused()
    view.keyboard.press("Escape")
    expect(menu).to_be_hidden()
    expect(toggle).to_be_focused()
    toggle.click()
    backdrop = view.locator(".drawer-backdrop")
    expect(backdrop).to_be_visible()
    view.mouse.wheel(0, 1500)
    view.wait_for_timeout(200)
    assert view.evaluate("window.scrollY") == 0, "the page behind holds still"
    menu.get_by_role("link", name="Runs").click()
    expect(view).to_have_url(re.compile(r"/runs\?cluster=east$"))
    expect(menu).to_be_hidden()
    context.close()


def test_opening_the_drawer_brings_the_current_destination_into_view(phone: Page) -> None:
    phone.set_viewport_size({"width": 740, "height": 260})
    phone.goto("/switchovers?cluster=east")
    toggle = phone.get_by_role("button", name="Menu", exact=True)
    toggle.focus()
    phone.keyboard.press("Enter")
    current = phone.get_by_role("navigation", name="Main navigation").get_by_role("link", name="Switchovers")
    expect(current).to_be_focused()
    expect(current).to_be_in_viewport(ratio=1)
    phone.keyboard.press("Escape")
    expect(toggle).to_be_focused()


def test_open_drawer_keeps_the_background_out_of_keyboard_navigation(phone: Page) -> None:
    phone.goto("/?cluster=east")
    toggle = phone.get_by_role("button", name="Menu", exact=True)
    toggle.click()
    drawer = phone.locator("#sidebar")
    drawer.get_by_role("link").last.focus()
    phone.keyboard.press("Tab")
    expect(drawer.get_by_role("link").first).to_be_focused()
    phone.keyboard.press("Shift+Tab")
    expect(drawer.get_by_role("link").last).to_be_focused()
    main = phone.locator("main")
    main.focus()
    expect(drawer.get_by_role("link").last).to_be_focused()
    drawer.get_by_role("button", name="Close menu").click()
    expect(toggle).to_be_focused()
    expect(phone.get_by_role("main")).to_be_visible()
    toggle.click()
    phone.locator(".drawer-backdrop").click(position={"x": 350, "y": 120})
    expect(toggle).to_be_focused()
    toggle.click()
    phone.set_viewport_size({"width": 1000, "height": 900})
    expect(main).to_have_js_property("inert", False)
    main.focus()
    expect(main).to_be_focused()
    expect(drawer.get_by_role("button", name="Close menu")).to_be_hidden()


def test_at_860_px_the_sidebar_is_fixed(browser: Browser, console: Console) -> None:
    context = open_context(browser, console, OPERATOR, 860, 900)
    view = context.new_page()
    view.goto("/")
    expect(view.get_by_role("navigation", name="Main navigation")).to_be_visible()
    expect(view.get_by_role("button", name="Menu")).to_be_hidden()
    context.close()


def test_on_a_phone_the_scope_selects_keep_their_names_but_not_their_labels(phone: Page) -> None:
    phone.goto("/?cluster=east&namespace=idp")
    scope = phone.get_by_role("region", name="Scope")
    for name in ("Cluster", "Namespace"):
        select = scope.get_by_role("combobox", name=name)
        box = select.bounding_box()
        assert box is not None
        assert box["x"] >= 0
        assert box["x"] + box["width"] <= 390
        assert box["height"] >= 44
    expect(scope.locator("label", has_text="Cluster")).not_to_be_in_viewport()


@pytest.mark.parametrize("path", [p for p, _, _ in PAGES])
def test_no_page_scrolls_sideways_on_a_phone(phone: Page, path: str) -> None:
    phone.goto(path)
    assert phone.evaluate("document.documentElement.scrollWidth") <= 390


def test_a_table_is_a_card_per_row_on_a_phone_with_each_values_label(phone: Page) -> None:
    phone.goto("/datasets?cluster=east")
    cell = phone.locator("#datasets .record-row td[data-label=Tier]").first
    assert cell.evaluate("element => getComputedStyle(element, '::before').content") == '"Tier"'
    assert cell.evaluate("element => getComputedStyle(element).display") == "block"


def test_without_scripts_the_phone_menu_stays_reachable(browser: Browser, console: Console) -> None:
    context = open_context(browser, console, OPERATOR, 390, 844, scripts=False)
    page = context.new_page()
    page.goto("/?cluster=east")
    expect(page.get_by_role("navigation", name="Main navigation").get_by_role("link", name="Overview")).to_be_visible()
    expect(page.get_by_role("button", name="Apply")).to_be_visible()
    context.close()


@pytest.mark.parametrize("scheme", ["light", "dark"])
def test_text_keeps_its_contrast_in_both_color_schemes(page: Page, dark: Page, scheme: str) -> None:
    view = dark if scheme == "dark" else page
    view.goto("/datasets?cluster=east")
    lightness = view.evaluate(
        "getComputedStyle(document.body).backgroundColor.match(/\\d+/g).slice(0, 3).map(Number).reduce((a, b) => a + b) / 765"
    )
    assert lightness < 0.2 if scheme == "dark" else lightness > 0.9
    for selector in (
        "h1",
        ".global-menu a",
        ".global-menu a[aria-current]",
        ".record-name .reason",
        ".records thead th",
        ".state-chip",
        ".state-chip strong",
        ".badge.ok",
        ".badge.fail",
        ".person-button",
    ):
        assert contrast(view, selector) >= 4.5, selector
    view.goto("/?cluster=east")
    for selector in ("#attention h2", ".operation .op-type", ".operation .op-name small", ".operation .badge.fail", ".badge.run"):
        assert contrast(view, selector) >= 4.5, selector
    view.goto(RUN)
    assert contrast(view, ".breadcrumbs a") >= 4.5


def test_a_pill_says_its_state_with_an_icon_and_a_word(page: Page) -> None:
    page.goto("/datasets?cluster=east")
    pill = page.locator("#datasets .badge.fail").first
    expect(pill).not_to_be_empty()
    assert pill.evaluate("element => getComputedStyle(element, '::before').clipPath") != "none", "the cross"


def test_the_running_pill_holds_still_under_reduced_motion(browser: Browser, console: Console) -> None:
    context = open_context(browser, console, OPERATOR)
    view = context.new_page()
    view.emulate_media(reduced_motion="reduce")
    view.goto("/?cluster=east")
    ring = view.locator(".badge.run").first
    assert ring.evaluate("element => getComputedStyle(element, '::before').animationName") == "none"
    context.close()


def test_the_person_menu_names_the_signed_in_person_and_their_groups(page: Page) -> None:
    page.goto("/?cluster=east")
    person = page.locator(".person-button")
    expect(person).to_have_text(re.compile("oidc:operator"))
    person.click()
    menu = page.locator(".person-menu")
    expect(menu).to_be_visible()
    expect(menu).to_contain_text("operators")
    expect(menu).not_to_contain_text("system:authenticated")
    page.keyboard.press("Escape")
    expect(menu).to_be_hidden()
    expect(person).to_be_focused()


@pytest.mark.parametrize("width", [390, 1280])
def test_tabbing_out_of_the_person_menu_closes_it_and_keeps_focus_on_the_page(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 900})
    page.goto("/?cluster=east")
    person = page.locator(".person-button")
    person.focus()
    page.keyboard.press("Enter")
    page.keyboard.press("Tab")
    expect(page.get_by_text("What may I do?", exact=True)).to_be_focused()
    page.keyboard.press("Tab")
    expect(page.get_by_label("Appearance")).to_be_focused()
    page.keyboard.press("Tab")
    expect(page.locator(".person-menu")).to_be_hidden()
    assert page.get_by_role("main").evaluate("main => main.contains(document.activeElement)")


def test_what_may_i_do_asks_the_pages_cluster(page: Page) -> None:
    page.goto("/datasets?cluster=east&namespace=idp")
    page.locator(".person-button").click()
    page.get_by_text("What may I do?").click()
    rights = page.locator(".rights-list")
    expect(rights.locator("li", has_text="See data sets")).to_contain_text("Yes")
    expect(rights.locator("li", has_text="Start a backup")).to_contain_text("No")
    page.goto("/")
    page.locator(".person-button").click()
    page.get_by_text("What may I do?").click()
    expect(page.locator(".rights")).to_contain_text("Choose a cluster")


def test_expanded_account_permissions_fit_a_short_viewport(page: Page) -> None:
    page.set_viewport_size({"width": 844, "height": 390})
    page.goto("/datasets?cluster=east&namespace=idp")
    page.locator(".person-button").click()
    page.get_by_text("What may I do?").click()
    expect(page.locator(".rights-list")).to_contain_text("Start a backup")
    menu = page.locator(".person-menu")
    assert menu.evaluate("menu => menu.getBoundingClientRect().bottom <= innerHeight")
    appearance = page.get_by_label("Appearance")
    appearance.scroll_into_view_if_needed()
    expect(appearance).to_be_in_viewport(ratio=1)
    appearance.select_option("dark")
    expect(appearance).to_have_value("dark")


def test_the_appearance_is_the_viewers_and_outlasts_the_page(page: Page) -> None:
    page.goto("/")
    page.locator(".person-button").click()
    page.get_by_label("Appearance").select_option("dark")
    dark = page.evaluate("getComputedStyle(document.body).backgroundColor")
    page.goto("/datasets")
    assert page.evaluate("getComputedStyle(document.body).backgroundColor") == dark
    assert "theme" not in page.url, "the appearance is no part of a link"
    page.locator(".person-button").click()
    expect(page.get_by_label("Appearance")).to_have_value("dark")


# every kind of page with its breadcrumbs: lists have none, an object's page leads through its section's lists
NAMED_PAGES = [
    ("/", None),
    ("/?cluster=east&namespace=idp", None),
    ("/datasets", None),
    ("/runs?cluster=west", None),
    ("/runs", None),
    (RUN, ["Runs", "Cluster east", "Namespace idp", "Run postgresql-backup-29929436"]),
]


@pytest.mark.parametrize("viewport", ["page", "phone"])
@pytest.mark.parametrize(("path", "trail"), NAMED_PAGES)
def test_a_page_has_one_name_in_the_menu_heading_title_and_breadcrumbs(
    request: pytest.FixtureRequest, viewport: str, path: str, trail: list[str] | None
) -> None:
    view: Page = request.getfixturevalue(viewport)
    view.goto(path)
    name = (view.locator("h1").text_content() or "").strip()
    expect(view.locator("h1")).to_have_count(1)
    # an object's page leads its title with its state, so that a background tab tells it, and names the object with its
    # kind as its breadcrumb does
    assert view.title() == name + " · Yoink!" if trail is None else view.title().endswith(" · " + trail[-1] + " · Yoink!")
    current = (view.locator("#main-menu [aria-current]").text_content() or "").strip()
    if trail is None:
        expect(view.locator(".breadcrumbs")).to_have_count(0)
        assert current == name
        return
    crumbs = [text.strip() for text in view.locator(".breadcrumbs li").all_text_contents()]
    assert crumbs == trail
    assert current == crumbs[0], "the menu marks the object's section"
    # every step after the section's list names its object's kind before the name, and the page's is its heading
    expect(view.locator(".breadcrumbs li .crumb-kind")).to_have_text([step.split(" ")[0] for step in trail[1:]])
    expect(view.locator(".breadcrumbs [aria-current=page]")).to_have_text(name)
    # each part leads to the section's list in that scope
    links = view.locator(".breadcrumbs a")
    expect(links.nth(1)).to_have_attribute("href", "/runs?cluster=east")
    expect(links.nth(2)).to_have_attribute("href", "/runs?cluster=east&namespace=idp")


@pytest.mark.parametrize("path", ["/", "/datasets?cluster=east", "/runs?cluster=east", RUN])
def test_no_page_has_redundant_chrome(page: Page, path: str) -> None:
    page.goto(path)
    page.wait_for_timeout(1500)
    scope = page.get_by_role("region", name="Scope")
    expect(
        scope.get_by_text(re.compile("Live updates|Snapshot|Auto-refresh|Reconnecting")).and_(page.locator(":visible"))
    ).to_have_count(0)
    expect(page.get_by_role("button", name=re.compile("Refresh|Apply"))).to_have_count(0)
    expect(page.get_by_text(re.compile(r"^Updated "))).to_have_count(0)
    expect(page.locator(".sidebar")).not_to_contain_text(re.compile("console", re.IGNORECASE))


@pytest.mark.parametrize("width", [390, 1280, 1920, 3440])
def test_content_uses_the_available_width(page: Page, width: int) -> None:
    page.set_viewport_size({"width": width, "height": 1440})
    page.goto("/datasets?cluster=east")
    main = page.get_by_role("main").bounding_box()
    assert main is not None
    available = page.evaluate("document.documentElement.clientWidth")
    assert abs(main["x"] + main["width"] - available) <= 1
    assert page.evaluate("document.documentElement.scrollWidth") == available
    if width >= 860:
        table = page.locator("#datasets table").bounding_box()
        assert table is not None
        assert available - (table["x"] + table["width"]) < 40


def test_ultrawide_overview_places_activity_beside_attention(page: Page) -> None:
    page.set_viewport_size({"width": 3440, "height": 1440})
    page.goto("/")
    activity = page.locator("#activity").bounding_box()
    attention = page.locator("#attention").bounding_box()
    assert activity is not None
    assert attention is not None
    assert abs(activity["y"] - attention["y"]) <= 1
    assert attention["x"] >= activity["x"] + activity["width"]
    storage = page.locator(".storage-attention").first.bounding_box()
    assert storage is not None
    assert abs(storage["y"] - attention["y"]) <= 1
    assert storage["x"] >= attention["x"] + attention["width"]


@pytest.mark.parametrize("width", [390, 1920, 3440])
def test_long_dataset_name_fits_the_records_panel(page: Page, console: Console, width: int) -> None:
    east = console.clusters["east"]
    name = ".".join(["a" * 63, "b" * 63, "c" * 63, "d" * 61])
    dataset = {**east.find("DataSet", "shop", "orders"), "metadata": {"name": name, "namespace": "shop"}}
    east.add(dataset)
    page.set_viewport_size({"width": width, "height": 1440})
    page.goto("/datasets?cluster=east")
    expect(page.get_by_role("link", name=name, exact=True)).to_be_visible()
    assert page.locator("#datasets .table-wrap").evaluate("panel => panel.scrollWidth <= panel.clientWidth + 1")


@pytest.mark.parametrize(("path", "control"), [("/runs", "#runs-kind"), ("/datasets", ".state-chip")])
@pytest.mark.parametrize("expanded", [False, True])
def test_widening_the_window_keeps_keyboard_focus_in_filters(phone: Page, path: str, control: str, expanded: bool) -> None:
    phone.goto(path)
    summary = phone.locator(".filter-disclosure > summary")
    summary.focus()
    if expanded:
        phone.keyboard.press("Enter")
        phone.locator(control).first.focus()
    focused = phone.locator(control).first if expanded else summary
    expect(focused).to_be_focused()
    phone.set_viewport_size({"width": 1920, "height": 900})
    expect(focused).to_be_focused()
    expect(summary).to_be_visible()
    phone.set_viewport_size({"width": 390, "height": 844})
    expect(focused).to_be_focused()


@pytest.mark.parametrize(
    ("path", "control", "selection"), [("/runs?kind=backup", "#runs-kind", "Backup"), ("/datasets?tier=T2", "#filter-tier", "T2")]
)
def test_desktop_filter_controls_can_be_folded_away(page: Page, path: str, control: str, selection: str) -> None:
    page.set_viewport_size({"width": 3440, "height": 1440})
    page.goto(path)
    summary = page.locator(".filter-disclosure > summary")
    field = page.locator(control)
    expect(field).to_be_visible()
    expect(summary).to_be_visible()
    summary_box = summary.bounding_box()
    field_box = field.bounding_box()
    assert summary_box is not None
    assert field_box is not None
    assert summary_box["x"] + summary_box["width"] <= field_box["x"]
    assert summary_box["y"] < field_box["y"] + field_box["height"]
    assert field_box["y"] < summary_box["y"] + summary_box["height"]
    summary.focus()
    page.keyboard.press("Enter")
    expect(field).to_be_hidden()
    expect(summary.locator(".filter-summary")).to_contain_text(selection)
    page.set_viewport_size({"width": 390, "height": 844})
    expect(page.get_by_role("button", name="Menu", exact=True)).to_be_visible()
    expect(field).to_be_hidden()
    page.keyboard.press("Space")
    expect(field).to_be_visible()
    expect(summary).to_be_focused()
