"""docs/reference.md: its table names every reference page with the page's sections, so the index never goes stale."""

from __future__ import annotations

import re
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
ROW = re.compile(r"^\| \[[^]]+\]\((reference/[^)]+\.md)\) \| (.*?) \|$")


def sections(page: Path) -> str:
    """The page's second-level headings after its overview, as the index lists them."""
    headings = [line[3:].strip() for line in page.read_text(encoding="utf-8").splitlines() if line.startswith("## ")]
    return ", ".join(h for h in headings if h != "Overview")


def test_the_reference_index_lists_every_page_with_its_sections() -> None:
    rows = {}
    for line in (ROOT / "docs" / "reference.md").read_text(encoding="utf-8").splitlines():
        if match := ROW.match(line):
            rows[match.group(1)] = match.group(2).strip()
    pages = {f"reference/{p.name}" for p in (ROOT / "docs" / "reference").glob("*.md")}
    assert set(rows) == pages
    for path, listed in rows.items():
        assert listed == sections(ROOT / "docs" / path), path
