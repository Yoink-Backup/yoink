"""The browser tests' Playwright client, in both locks, is the release of the Playwright image they run in: a client drives
only the browser builds of its own release."""

from __future__ import annotations

import re
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent


def test_the_playwright_client_and_its_browser_image_are_one_release() -> None:
    client = [
        pin
        for lock in ("tools/python/requirements-dev.txt", "tools/python/requirements-browser.txt")
        for pin in re.findall(r"^playwright==(\S+) ", (ROOT / lock).read_text(encoding="utf-8"), re.MULTILINE)
    ]
    images = re.findall(
        r"/playwright/python:v([^-@\s]+)-[a-z]+@sha256:[0-9a-f]{64}", (ROOT / ".gitlab-ci.yml").read_text(encoding="utf-8")
    )
    assert len(client) == 2
    assert images
    assert set(images) == set(client), f"the image carries Playwright {images}, the locks pin {client}"
