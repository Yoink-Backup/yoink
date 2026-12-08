#!/usr/bin/env python3
"""Build the project's website (https://yoink-backup.github.io/): the landing page (site/index.md) and the documentation,
which is the repository's own Markdown, unchanged, wherever it lives. pages() names every page's source: docs/ as it
is with its figures (docs/figures/*.svg), every recipe's README.md (procedures/<recipe>/README.md, the page docs/recipes/<recipe>.md), the project's files in
.github, the changelog with its pending fragments (scripts/changelog.py) and the chart's values. No page is written for the site alone but the landing page, so what a
reader finds on the site is what a reader of the repository finds.

The build has three steps. It stages the pages (dist/site/pages) and points every relative link at the staged page it
means, or, where the target is no page (a manifest, a script, a directory), at the file in the public repository; a
link to a file the repository does not hold is an error. It then runs the generator (zensical, of
tools/python/requirements-site.txt) with zensical.toml into dist/site/html. Last it reads every built page: an
internal link must lead to a page and, with a fragment, to an anchor of that page, and no page may load a stylesheet, a
script, a font or an image from another host, since the site promises its readers that it loads nothing from third
parties.

The exit code is 1 when a link is broken, a page is missing from the navigation or the generator fails, 0 otherwise.

Usage: scripts/build_site.py [--no-build]
"""

from __future__ import annotations

import argparse
import posixpath
import re
import shutil
import subprocess
import sys
import tomllib
from html.parser import HTMLParser
from pathlib import Path, PurePosixPath
from urllib.parse import unquote, urlsplit

sys.path.insert(0, str(Path(__file__).resolve().parent))
import changelog

ROOT = Path(__file__).resolve().parent.parent
REPOSITORY = "https://github.com/Yoink-Backup/yoink"
CONFIG = PurePosixPath("zensical.toml")
# where the pages are staged and where the generator writes, both as zensical.toml names them
STAGE = PurePosixPath("dist/site/pages")
OUTPUT = PurePosixPath("dist/site/html")
# what the theme needs beside the pages, copied below the staged pages as it is
ASSETS = PurePosixPath("site/assets")

LANDING = PurePosixPath("site/index.md")
CHANGELOG = PurePosixPath("CHANGELOG.md")
VALUES = PurePosixPath("deploy/charts/yoink/values.yaml")
# the project's files that are pages of the site, by the page each becomes
PROJECT = {
    PurePosixPath(".github/CONTRIBUTING.md"): PurePosixPath("docs/project/contributing.md"),
    PurePosixPath(".github/GOVERNANCE.md"): PurePosixPath("docs/project/governance.md"),
    PurePosixPath(".github/SECURITY.md"): PurePosixPath("docs/project/security-policy.md"),
    PurePosixPath(".github/CODE_OF_CONDUCT.md"): PurePosixPath("docs/project/code-of-conduct.md"),
    CHANGELOG: PurePosixPath("docs/project/changelog.md"),
    VALUES: PurePosixPath("docs/chart-values.md"),
    LANDING: PurePosixPath("index.md"),
}
# pages the navigation need not name: the generated page of each kind, which the resources' index lists
UNLISTED = PurePosixPath("docs/resources")

# the pages' figures below docs/, staged beside the pages as they are, so a page shows them from the site itself
FIGURES = {".svg"}

LINK = re.compile(r"(?<=\]\()(<[^>\n]*>|[^)\s]+)(?=[)\s])")
FENCE = re.compile(r"^\s*(```|~~~)")
SCHEME = re.compile(r"^[A-Za-z][A-Za-z0-9+.-]*:")


def pages(root: Path = ROOT) -> dict[PurePosixPath, PurePosixPath]:
    """Every page's source in the repository and the page it becomes, both relative: all of docs/, every recipe's
    README.md below procedures/ as docs/recipes/<its directory>.md, and the project's files."""
    found = dict(PROJECT)
    for path in sorted((root / "docs").rglob("*")):
        if path.suffix in {".md", *FIGURES}:
            source = PurePosixPath(path.relative_to(root).as_posix())
            found[source] = source
    for path in sorted((root / "procedures").rglob("README.md")):
        source = PurePosixPath(path.relative_to(root).as_posix())
        found[source] = PurePosixPath("docs", "recipes", source.parent.relative_to("procedures").with_suffix(".md"))
    return found


def relative(target: PurePosixPath, page: PurePosixPath) -> str:
    """The link from a staged page to another."""
    return posixpath.relpath(target.as_posix(), page.parent.as_posix())


def relink(text: str, source: PurePosixPath, staged: dict[PurePosixPath, PurePosixPath], root: Path) -> tuple[str, list[str]]:
    """The page's text with every relative link outside its code blocks pointing where it leads on the site, and the
    links that lead to nothing in the repository."""
    errors = []

    def point(match: re.Match[str]) -> str:
        link = match[0].strip("<>")
        if SCHEME.match(link) or link.startswith(("#", "//")):
            return match[0]
        path, mark, fragment = link.partition("#")
        target = PurePosixPath(posixpath.normpath((source.parent / unquote(path)).as_posix()))
        if target.is_absolute() or ".." in target.parts or not (root / target).exists():
            errors.append(f"{source}: the link {link} leads to no file of the repository")
            return match[0]
        if target in staged:
            return relative(staged[target], staged[source]) + mark + fragment
        kind = "tree" if (root / target).is_dir() else "blob"
        return f"{REPOSITORY}/{kind}/main/{target}{mark}{fragment}"

    lines, fenced = [], False
    for line in text.split("\n"):
        if FENCE.match(line):
            fenced = not fenced
        lines.append(line if fenced else LINK.sub(point, line))
    return "\n".join(lines), errors


def render(source: PurePosixPath, root: Path) -> str:
    """A page's Markdown: the source's text, the changelog with the entries of its pending fragments below its first
    heading of a release, and the chart's values as one block of YAML under a heading."""
    text = (root / source).read_text(encoding="utf-8")
    if source == CHANGELOG:
        entries = "\n".join(changelog.entry(fragment) for fragment in changelog.fragments(root))
        head, mark, rest = text.partition("## [Unreleased]\n")
        return head + mark + ("\n" + entries + "\n" if entries else "") + rest if mark else text
    if source == VALUES:
        return (
            "# Chart values\n\n## Overview\n\n"
            f"This page shows the chart's default values, [`{source}`]({REPOSITORY}/blob/main/{source}) as it is. Its comments describe every key.\n\n"
            f"```yaml\n{text.rstrip()}\n```\n"
        )
    return text


def navigation(root: Path = ROOT) -> set[PurePosixPath]:
    """The pages zensical.toml's navigation names."""
    config = tomllib.loads((root / CONFIG).read_text(encoding="utf-8"))
    named: set[PurePosixPath] = set()

    def walk(entry: object) -> None:
        if isinstance(entry, str):
            named.add(PurePosixPath(entry))
        elif isinstance(entry, list):
            for item in entry:
                walk(item)
        elif isinstance(entry, dict):
            for item in entry.values():
                walk(item)

    walk(config["project"]["nav"])
    return named


def stage(root: Path = ROOT) -> list[str]:
    """Write every page below STAGE with its links pointed, and the theme's assets beside them; return what is wrong:
    broken links, and pages the navigation lacks or names without a source."""
    staged = pages(root)
    out = root / STAGE
    shutil.rmtree(out, ignore_errors=True)
    errors = []
    for source, page in staged.items():
        (out / page).parent.mkdir(parents=True, exist_ok=True)
        if source.suffix in FIGURES:
            shutil.copyfile(root / source, out / page)
            continue
        text, broken = relink(render(source, root), source, staged, root)
        errors += broken
        (out / page).write_text(text, encoding="utf-8")
    if (root / ASSETS).is_dir():
        shutil.copytree(root / ASSETS, out / "assets")
    listed = {page for page in staged.values() if UNLISTED not in page.parents and page.suffix not in FIGURES}
    named = navigation(root)
    errors += [f"{CONFIG}: the navigation lacks the page {page}" for page in sorted(listed - named)]
    errors += [f"{CONFIG}: the navigation names {page}, which no source makes" for page in sorted(named - set(staged.values()))]
    return errors


class Page(HTMLParser):
    """What one built page links to, what it loads and which anchors it has."""

    def __init__(self) -> None:
        super().__init__()
        self.anchors: set[str] = set()
        self.links: list[str] = []
        self.loads: list[str] = []

    def handle_starttag(self, tag: str, attrs: list[tuple[str, str | None]]) -> None:
        given = {name: value for name, value in attrs if value}
        self.anchors.update(given[name] for name in ("id", "name") if name in given)
        if tag == "a" and "href" in given:
            self.links.append(given["href"])
        elif tag == "link" and "href" in given and given.get("rel") not in {"canonical", "alternate", "edit"}:
            self.loads.append(given["href"])
        elif tag in {"script", "img", "source", "video", "audio", "iframe"} and "src" in given:
            self.loads.append(given["src"])


def broken(link: str, path: Path, output: Path, parsed: dict[Path, Page]) -> str:
    """Why a built page's internal link leads nowhere, or an empty string: it leads to a file of the site and, with a
    fragment, to an anchor of that page."""
    url = urlsplit(link)
    if url.scheme or url.netloc:
        return ""
    target = path
    if url.path:
        base = output if url.path.startswith("/") else path.parent
        target = (base / unquote(url.path).lstrip("/")).resolve()
        if target.is_dir():
            target /= "index.html"
    if not target.is_file():
        return "leads to no file of the site"
    if url.fragment and target in parsed and unquote(url.fragment) not in parsed[target].anchors:
        return "leads to no anchor of its page"
    return ""


def check(output: Path) -> list[str]:
    """What is wrong with the built site: internal links that lead to no page or to no anchor of it, and files loaded
    from another host."""
    output = output.resolve()
    parsed: dict[Path, Page] = {}
    for path in sorted(output.rglob("*.html")):
        page = Page()
        page.feed(path.read_text(encoding="utf-8"))
        parsed[path] = page
    errors = []
    for path, page in parsed.items():
        name = path.relative_to(output).as_posix()
        errors += [f"{name}: loads {load} from another host" for load in page.loads if urlsplit(load).netloc]
        for link in page.links + page.loads:
            if why := broken(link, path, output, parsed):
                errors.append(f"{name}: the link {link} {why}")
    return errors


def main(argv: list[str] | None = None, root: Path = ROOT) -> int:
    parser = argparse.ArgumentParser(description=(__doc__ or "").split("\n\n", maxsplit=1)[0])
    parser.add_argument("--no-build", action="store_true", help="stage the pages and check their links only")
    args = parser.parse_args(argv)
    errors = stage(root)
    if not errors and not args.no_build:
        shutil.rmtree(root / OUTPUT, ignore_errors=True)
        built = subprocess.run(
            [sys.executable, "-m", "zensical", "build", "--strict", "--config-file", str(root / CONFIG)], check=False
        )
        if built.returncode:
            print("the generator failed", file=sys.stderr)
            return 1
        errors = check(root / OUTPUT)
    for error in errors:
        print(error, file=sys.stderr)
    if errors:
        return 1
    print(f"{len(pages(root))} pages staged in {STAGE}" + ("" if args.no_build else f", the site built in {OUTPUT}"))
    return 0


if __name__ == "__main__":
    sys.exit(main())
