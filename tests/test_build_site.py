"""scripts/build_site.py: the repository's own Markdown staged as the website's pages, and the built site's links."""

from __future__ import annotations

from pathlib import Path, PurePosixPath

import build_site


def tree(root: Path, files: dict[str, str]) -> None:
    for name, text in files.items():
        (root / name).parent.mkdir(parents=True, exist_ok=True)
        (root / name).write_text(text, encoding="utf-8")


CONFIG = """
[project]
nav = [
  "index.md",
  { "Docs" = ["docs/a.md", { "Recipes" = ["docs/recipes/thing.md"] }] },
  { "Project" = ["docs/project/contributing.md", "docs/project/governance.md", "docs/project/security-policy.md"] },
  { "More" = ["docs/project/code-of-conduct.md", "docs/project/changelog.md", "docs/chart-values.md"] },
]
"""

FILES = {
    "zensical.toml": CONFIG,
    "site/index.md": "# Home\n",
    "site/assets/site.css": "body {}\n",
    "docs/a.md": "# A\n\n[thing](../procedures/thing/README.md#use) [values](../deploy/charts/yoink/values.yaml) [b](resources/b.md)\n",
    "docs/resources/b.md": "# B\n\n[a](../a.md) [out](https://example.com/x.md)\n",
    "procedures/thing/README.md": "# Thing\n\n[file](./run.py) [dir](.) [a](../../docs/a.md#top)\n\n```md\n[kept](nowhere.md)\n```\n",
    "procedures/thing/run.py": "",
    ".github/CONTRIBUTING.md": "# Contributing\n\n[governance](GOVERNANCE.md)\n",
    ".github/GOVERNANCE.md": "# Governance\n",
    ".github/SECURITY.md": "# Security\n",
    ".github/CODE_OF_CONDUCT.md": "# Conduct\n",
    "CHANGELOG.md": "# Changelog\n\n## [Unreleased]\n\n## [1.0.0] - 2026-01-01\n\n- Old.\n",
    "changelog.d/new.md": "- New.\n",
    "deploy/charts/yoink/values.yaml": "# the key\nkey: value\n",
}


def test_every_page_is_staged_with_its_links_pointed(tmp_path: Path) -> None:
    tree(tmp_path, FILES)
    assert build_site.stage(tmp_path) == []
    out = tmp_path / build_site.STAGE
    blob = f"{build_site.REPOSITORY}/blob/main"
    # a page of docs/ keeps its place; a link to another page leads to the staged page, with its fragment
    assert (out / "docs/a.md").read_text(encoding="utf-8") == (
        "# A\n\n[thing](recipes/thing.md#use) [values](chart-values.md) [b](resources/b.md)\n"
    )
    # a recipe's README.md (procedures/) is the page of its directory's name below docs/recipes; what is no page is the
    # repository's file, a link in a code block is text, and a link to another site stays
    assert (out / "docs/recipes/thing.md").read_text(encoding="utf-8") == (
        f"# Thing\n\n[file]({blob}/procedures/thing/run.py) [dir]({build_site.REPOSITORY}/tree/main/procedures/thing)"
        " [a](../a.md#top)\n\n```md\n[kept](nowhere.md)\n```\n"
    )
    assert "[out](https://example.com/x.md)" in (out / "docs/resources/b.md").read_text(encoding="utf-8")
    assert "[governance](governance.md)" in (out / "docs/project/contributing.md").read_text(encoding="utf-8")
    assert (out / "index.md").read_text(encoding="utf-8") == "# Home\n"
    assert (out / "assets/site.css").is_file()


def test_the_changelog_holds_the_pending_entries_and_the_values_page_the_file(tmp_path: Path) -> None:
    tree(tmp_path, FILES)
    assert build_site.stage(tmp_path) == []
    out = tmp_path / build_site.STAGE
    assert (out / "docs/project/changelog.md").read_text(encoding="utf-8") == (
        "# Changelog\n\n## [Unreleased]\n\n- New.\n\n## [1.0.0] - 2026-01-01\n\n- Old.\n"
    )
    values = (out / "docs/chart-values.md").read_text(encoding="utf-8")
    assert values.startswith("# Chart values\n")
    assert "```yaml\n# the key\nkey: value\n```\n" in values
    assert f"({build_site.REPOSITORY}/blob/main/deploy/charts/yoink/values.yaml)" in values


def test_a_link_to_no_file_and_a_page_outside_the_navigation_are_errors(tmp_path: Path) -> None:
    tree(tmp_path, FILES | {"docs/new.md": "# New\n\n[gone](gone.md) [out](../../outside.md)\n"})
    assert build_site.stage(tmp_path) == [
        "docs/new.md: the link gone.md leads to no file of the repository",
        "docs/new.md: the link ../../outside.md leads to no file of the repository",
        "zensical.toml: the navigation lacks the page docs/new.md",
    ]
    (tmp_path / "docs/new.md").unlink()
    (tmp_path / "docs/a.md").unlink()
    assert "zensical.toml: the navigation names docs/a.md, which no source makes" in build_site.stage(tmp_path)


def test_the_built_sites_links_and_loads_are_checked(tmp_path: Path) -> None:
    tree(
        tmp_path,
        {
            "index.html": '<link rel="stylesheet" href="assets/a.css"><a href="docs/">docs</a> <a href="docs/#top">top</a>'
            ' <a href="https://example.com/">out</a> <a href="/docs/#none">none</a> <a href="gone/">gone</a>',
            "assets/a.css": "",
            "docs/index.html": '<h1 id="top">Docs</h1><a href="#top">up</a> <a href="..">home</a>'
            ' <script src="https://example.com/a.js"></script><img src="../assets/none.png">',
        },
    )
    assert build_site.check(tmp_path) == [
        "docs/index.html: loads https://example.com/a.js from another host",
        "docs/index.html: the link ../assets/none.png leads to no file of the site",
        "index.html: the link /docs/#none leads to no anchor of its page",
        "index.html: the link gone/ leads to no file of the site",
    ]


def test_the_repositorys_pages_are_staged_and_named() -> None:
    staged = build_site.pages()
    assert staged[PurePosixPath("procedures/switchover/argo-cd/README.md")] == PurePosixPath("docs/recipes/switchover/argo-cd.md")
    assert staged[PurePosixPath("docs/concepts.md")] == PurePosixPath("docs/concepts.md")
    listed = {
        page for page in staged.values() if build_site.UNLISTED not in page.parents and page.suffix not in build_site.FIGURES
    }
    assert listed == build_site.navigation()


def test_a_pages_figure_is_staged_beside_it_and_shown_from_the_site(tmp_path: Path) -> None:
    tree(tmp_path, FILES | {"docs/figures/flow.svg": "<svg/>", "docs/a.md": "# A\n\n![the flow](figures/flow.svg)\n"})
    assert build_site.stage(tmp_path) == []
    out = tmp_path / build_site.STAGE
    assert (out / "docs/figures/flow.svg").read_text(encoding="utf-8") == "<svg/>"
    assert "![the flow](figures/flow.svg)" in (out / "docs/a.md").read_text(encoding="utf-8")
