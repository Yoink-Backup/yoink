#!/usr/bin/env python3
"""Check that every commit of a range carries the Developer Certificate of Origin: a `Signed-off-by` trailer with its
author's address (`git commit -s`), as CONTRIBUTING.md asks of every contribution. Merge commits, which add no authored
content, and the commits of the forge's automation accounts (BOTS: dependency updates, workflow commits) need none.

Every commit without one is printed with its short hash and subject. The exit code is 1 when a commit lacks it, 0
otherwise.

Usage: scripts/check_dco.py [--root <dir>] <range>
"""

from __future__ import annotations

import argparse
import shutil
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
SEPARATOR = "\x1e"
# the forge's automation accounts, by name and their fixed address; no person signs off their commits
BOTS = frozenset(
    {
        ("dependabot[bot]", "49699333+dependabot[bot]@users.noreply.github.com"),
        ("github-actions[bot]", "41898282+github-actions[bot]@users.noreply.github.com"),
    }
)


def git(root: Path, *arguments: str) -> str:
    executable = shutil.which("git")
    if executable is None:
        msg = "git is not installed"
        raise FileNotFoundError(msg)
    return subprocess.run([executable, *arguments], cwd=root, capture_output=True, check=True, text=True).stdout


def unsigned(root: Path, revisions: str) -> list[str]:
    """The commits of the range without their author's sign-off, as `<short hash> <subject>`."""
    log = git(
        root,
        "log",
        "--no-merges",
        f"--format=%H%x1f%an%x1f%ae%x1f%s%x1f%(trailers:key=Signed-off-by,valueonly,separator=%x1d){SEPARATOR}",
        revisions,
    )
    missing = []
    for raw in log.split(SEPARATOR):
        record = raw.strip("\n")
        if not record:
            continue
        sha, name, email, subject, trailers = record.split("\x1f")
        if (name, email) in BOTS:
            continue
        addresses = [value.strip().rpartition("<")[2].rstrip(">").strip() for value in trailers.split("\x1d") if value.strip()]
        if email not in addresses:
            missing.append(f"{sha[:12]} {subject}")
    return missing


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0] if __doc__ else None)
    parser.add_argument("--root", type=Path, default=ROOT)
    parser.add_argument("revisions", help="the commits to check, such as <base>..HEAD")
    arguments = parser.parse_args(argv)
    missing = unsigned(arguments.root, arguments.revisions)
    for commit in missing:
        print(f"ERROR {commit}: no Signed-off-by of its author (git commit -s, CONTRIBUTING.md)", file=sys.stderr)
    if missing:
        return 1
    count = git(arguments.root, "rev-list", "--count", "--no-merges", arguments.revisions).strip()
    print(f"{count} commits signed off")
    return 0


if __name__ == "__main__":
    sys.exit(main())
