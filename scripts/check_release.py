#!/usr/bin/env python3
"""Check that a release is consistent: CHANGELOG.md's top entry is an X.Y.Z version with a date (or, before the first
release, the heading `## [Unreleased]` alone) and every changelog fragment
(changelog.d/<short-slug>.md) is one bullet, and with --tag that CHANGELOG.md holds the section of the tag vX.Y.Z; a
fragment the tag's commit still holds came after the release merge request moved the others into CHANGELOG.md
(scripts/changelog.py) and is the next release's. With --notes, print that version's changelog entry (the GitLab
release's description) instead.

The program's version is the tag's: the release build puts it into the binary (main.version), so no other file holds it.

With --release, the pipeline is a release merge request's (branch release/X.Y.Z): no fragment may be left either, so one merged
while the release waited fails the merge request once it rebases, not the tag.

Usage: scripts/check_release.py [--tag vX.Y.Z | --release] [--notes]
"""

from __future__ import annotations

import argparse
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import changelog

ROOT = changelog.ROOT


def problems(root: Path, tag: str | None, *, release: bool = False) -> list[str]:
    """What keeps root's changelog from being a release; with tag, from being the release of tag; with release, from
    being a release merge request's, which leaves no fragment either."""
    errors = []
    version = changelog.top_version(root)
    heading = changelog.top_heading(root)
    first = (
        heading is not None
        and heading.group() == changelog.UNRELEASED
        and not changelog.ENTRY.search((root / changelog.CHANGELOG).read_text(encoding="utf-8"))
    )
    if first and tag is None and not release:
        # no release yet: the fragments wait for the first
        pass
    elif not changelog.SEMVER.match(version):
        top = heading.group() if heading else "missing"
        errors.append(f"CHANGELOG.md's top entry is {top!r}, not a dated `## [X.Y.Z] - YYYY-MM-DD`")
    elif tag is not None and not (tag.startswith("v") and notes(tag[1:], root)):
        errors.append(f"the tag {tag} names no release section of CHANGELOG.md")
    left = changelog.fragments(root)
    # a tag's commit may hold fragments merged after the release merge request moved the others: they are the next
    # release's. A release merge request leaves none (release), so it moved every fragment it had when it merges.
    if release and left:
        names = ", ".join(fragment.name for fragment in left)
        errors.append(
            f"{changelog.FRAGMENTS} holds {names}: a release merge request moves every fragment into CHANGELOG.md "
            "(scripts/changelog.py)"
        )
    elif not release:
        errors += changelog.problems(root)
    return errors


def notes(version: str, root: Path = ROOT) -> str:
    """The changelog entry of version, without its heading."""
    text = (root / changelog.CHANGELOG).read_text(encoding="utf-8")
    entries = list(changelog.ENTRY.finditer(text))
    for i, entry in enumerate(entries):
        if entry.group("version") == version:
            end = entries[i + 1].start() if i + 1 < len(entries) else len(text)
            return text[entry.end() : end].strip()
    return ""


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("--tag", help="the release tag the pipeline runs for")
    parser.add_argument("--notes", action="store_true", help="print the release's changelog entry")
    parser.add_argument("--release", action="store_true", help="the pipeline is a release merge request's")
    args = parser.parse_args(argv)
    errors = problems(ROOT, args.tag, release=args.release)
    if errors:
        for error in errors:
            print(f"ERROR {error}", file=sys.stderr)
        return 1
    version = changelog.top_version(ROOT)
    if args.notes:
        text = notes(version)
        if not text:
            print(f"ERROR CHANGELOG.md has no text for {version}", file=sys.stderr)
            return 1
        print(text)
        return 0
    print(
        f"release {version}: CHANGELOG.md's top entry"
        + (f" is the tag {args.tag} and no fragment is left" if args.tag else " is a version and the fragments are bullets")
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
