#!/usr/bin/env python3
"""Move the changelog's fragments into a new release section at the top of CHANGELOG.md and delete them.

Every merge request adds its entry as a fragment, one file changelog.d/<short-slug>.md that holds one bullet line, and leaves
CHANGELOG.md as it is, so merge requests that run side by side never conflict there. The release merge request runs this
script: it writes `## [X.Y.Z] - <date>` with every fragment's entry, in the order of their names, above the newest release and
deletes the fragments. It refuses a version that is no X.Y.Z or not newer than the newest release, a release without
fragments and a fragment that is not one bullet, and then changes nothing.

Usage: scripts/changelog.py X.Y.Z [--date YYYY-MM-DD]
"""

from __future__ import annotations

import argparse
import datetime as dt
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
CHANGELOG = "CHANGELOG.md"
FRAGMENTS = "changelog.d"
SEMVER = re.compile(r"^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$")
HEADING = re.compile(r"^## .*$", re.MULTILINE)
ENTRY = re.compile(r"^## \[(?P<version>[^\]]+)\] - (?P<date>\d{4}-\d{2}-\d{2})$", re.MULTILINE)
FRAGMENT_NAME = re.compile(r"^[a-z0-9]+(-[a-z0-9]+)*\.md$")
# the heading of a changelog that has no release yet, which the first release's section takes the place of
UNRELEASED = "## [Unreleased]"
FRAGMENT_ENTRY = re.compile(r"^- \S.*$")


class ReleaseError(Exception):
    """A release the changelog cannot take."""


def top_heading(root: Path = ROOT) -> re.Match[str] | None:
    """CHANGELOG.md's first `## ` heading, the newest release's."""
    return HEADING.search((root / CHANGELOG).read_text(encoding="utf-8"))


def top_version(root: Path = ROOT) -> str:
    """The version of CHANGELOG.md's first entry, or an empty string when that entry is no dated `## [version] - date`."""
    heading = top_heading(root)
    entry = ENTRY.fullmatch(heading.group()) if heading else None
    return entry.group("version") if entry else ""


def fragments(root: Path = ROOT) -> list[Path]:
    """The files in changelog.d, in the order of their names."""
    directory = root / FRAGMENTS
    return sorted(path for path in directory.iterdir() if path.is_file()) if directory.is_dir() else []


def entry(fragment: Path) -> str:
    """A fragment's entry: its text without the surrounding blank space."""
    return fragment.read_text(encoding="utf-8").strip()


def problems(root: Path = ROOT) -> list[str]:
    """What is wrong with the fragments: each is a file <short-slug>.md that holds one bullet line."""
    errors = []
    for fragment in fragments(root):
        name = f"{FRAGMENTS}/{fragment.name}"
        if not FRAGMENT_NAME.match(fragment.name):
            errors.append(f"{name}: a fragment is named <short-slug>.md, lowercase letters, digits and hyphens")
        elif not FRAGMENT_ENTRY.fullmatch(entry(fragment)):
            errors.append(f"{name}: an entry is one line that starts with `- `, as in CHANGELOG.md")
    return errors


def release(version: str, date: str, root: Path = ROOT) -> int:
    """Write the release section of version with every fragment's entry and delete the fragments; return their number."""
    if not SEMVER.match(version):
        raise ReleaseError(f"{version!r} is no X.Y.Z version")
    newest = top_version(root)
    if newest and SEMVER.match(newest) and _key(version) <= _key(newest):
        raise ReleaseError(f"{version} is not newer than CHANGELOG.md's top entry {newest}")
    errors = problems(root)
    if errors:
        raise ReleaseError("; ".join(errors))
    files = fragments(root)
    if not files:
        raise ReleaseError(f"no fragment in {FRAGMENTS}: a release needs at least one entry")
    section = f"## [{version}] - {date}\n\n" + "".join(entry(fragment) + "\n" for fragment in files)
    path = root / CHANGELOG
    text = path.read_text(encoding="utf-8")
    heading = top_heading(root)
    if heading and heading.group() == UNRELEASED:
        # the first release takes the place of the heading of a changelog without one
        text = f"{text[: heading.start()]}{section}{text[heading.end() :].lstrip()}"
    elif heading:
        # above the newest release
        text = f"{text[: heading.start()]}{section}\n{text[heading.start() :]}"
    else:
        # below the title of a changelog without a release
        text = f"{text.rstrip()}\n\n{section}"
    path.write_text(text, encoding="utf-8")
    for fragment in files:
        fragment.unlink()
    return len(files)


def _key(version: str) -> tuple[int, ...]:
    return tuple(int(part) for part in version.split("."))


def main(argv: list[str] | None = None, root: Path = ROOT) -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("version", help="the release's version X.Y.Z, without the tag's v")
    parser.add_argument("--date", default=dt.datetime.now(dt.UTC).date().isoformat(), help="default: today (UTC)")
    args = parser.parse_args(argv)
    try:
        moved = release(args.version, args.date, root)
    except ReleaseError as error:
        print(f"ERROR {error}", file=sys.stderr)
        return 1
    print(f"CHANGELOG.md: release {args.version} - {args.date} with {moved} fragment{'s' if moved != 1 else ''} of {FRAGMENTS}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
