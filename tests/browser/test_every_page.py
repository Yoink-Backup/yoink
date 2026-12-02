"""Every page the console links to renders: a crawl from the overview follows each link of each page (every list, data
set, tab, form, run, point and switchover of the fixtures) and fails on any page the console could not build. A template
fails only when it executes with the data that trips it, such as a typed value passed to a function that takes a string,
so the fixtures hold every optional field: conditions of each status, failures, empty and long lists."""

from __future__ import annotations

import urllib.error
import urllib.request
from html.parser import HTMLParser
from typing import TYPE_CHECKING
from urllib.parse import urldefrag, urlsplit

import pytest
from conftest import BACKUP_OPERATOR, OPERATOR

if TYPE_CHECKING:
    from conftest import Console

# what is no page: the scripts and styles, the live stream, the JSON API and the MCP endpoint
NO_PAGE = ("/assets/", "/events", "/api/", "/mcp", "/restore-request.json")
# far more than the fixtures link to: a crawl that runs away fails instead of running on
MOST_PAGES = 2000


class Links(HTMLParser):
    """The targets of a page's links."""

    def __init__(self) -> None:
        super().__init__()
        self.found: list[str] = []

    def handle_starttag(self, tag: str, attrs: list[tuple[str, str | None]]) -> None:
        href = dict(attrs).get("href")
        if tag == "a" and href:
            self.found.append(href)


def internal(href: str) -> str | None:
    """A link's page on the console, without its fragment; None for one elsewhere or no page."""
    path = urldefrag(href).url
    parts = urlsplit(path)
    if parts.scheme or parts.netloc or not path.startswith("/") or path.startswith(NO_PAGE) or "/events?" in path:
        return None
    return path


def fetch(console: Console, token: str, path: str) -> tuple[int, str]:
    request = urllib.request.Request(console.url + path, headers={"Authorization": f"Bearer {token}"})  # noqa: S310 - the test's own console
    try:
        with urllib.request.urlopen(request, timeout=30) as response:  # noqa: S310 - the test's own console
            return response.status, response.read().decode()
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode(errors="replace")


@pytest.mark.parametrize("token", [OPERATOR, BACKUP_OPERATOR])
def test_every_linked_page_renders(console: Console, token: str) -> None:
    seen = {"/"}
    queue = ["/"]
    failed: list[str] = []
    while queue:
        path = queue.pop()
        status, body = fetch(console, token, path)
        if status >= 500:  # the console could not build the page
            failed.append(f"{path}: {status} {body[:300]}")
            continue
        links = Links()
        links.feed(body)
        for href in links.found:
            target = internal(href)
            if target is not None and target not in seen:
                seen.add(target)
                queue.append(target)
        assert len(seen) < MOST_PAGES, "the crawl does not end"
    assert not failed, "\n".join(failed)
    # the crawl reached every kind of page, also each data set's every tab
    for kind in (
        "/datasets/",
        "/runs/",
        "/points/",
        "/switchovers/",
        "?tab=events",
        "?tab=runs",
        "?tab=points",
        "?do=",
        "?logs=raw",
    ):
        assert any(kind in path for path in seen), f"the crawl reached no {kind} page"
