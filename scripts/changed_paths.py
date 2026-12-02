#!/usr/bin/env python3
"""Say whether a change touches any of the named paths, so that a CI job runs a costly check only for the changes it
covers: `run=true` when a file the change adds, changes or removes begins with one of the prefixes, else `run=false`,
appended to --output (the job's $GITHUB_OUTPUT) or printed.

The change is the base's merge base with HEAD up to HEAD. Without a base (the first push of a branch, an all-zero
commit) or when the base is unknown to the clone, the answer is `run=true`: a check runs rather than being skipped by
mistake.

Usage: scripts/changed_paths.py [--root <dir>] [--output <file>] <base> <prefix>...
"""

from __future__ import annotations

import argparse
import os
import shutil
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent


def changed(root: Path, base: str) -> list[str] | None:
    """The files that changed between the base's merge base with HEAD and HEAD, or None when the base is unknown."""
    if not base.strip("0"):
        return None
    executable = shutil.which("git")
    if executable is None:
        msg = "git is not installed"
        raise FileNotFoundError(msg)
    result = subprocess.run(
        [executable, "diff", "--name-only", "-z", "--no-renames", f"{base}...HEAD"],
        cwd=root,
        capture_output=True,
        check=False,
    )
    if result.returncode != 0:
        return None
    return [os.fsdecode(path) for path in result.stdout.split(b"\0") if path]


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0] if __doc__ else None)
    parser.add_argument("--root", type=Path, default=ROOT)
    parser.add_argument("--output", type=Path, help="the file to append run=true|false to; standard output without it")
    parser.add_argument("base", help="the commit the change is based on; empty or all zeros for none")
    parser.add_argument("prefixes", nargs="+", help="paths relative to the repository's root, such as internal/switchover/")
    arguments = parser.parse_args(argv)
    files = changed(arguments.root, arguments.base)
    if files is None:
        run, why = True, f"the base {arguments.base or '(none)'} is unknown"
    else:
        touched = [f for f in files if f.startswith(tuple(arguments.prefixes))]
        run, why = bool(touched), f"{len(touched)} of {len(files)} changed files lie below {', '.join(arguments.prefixes)}"
    line = f"run={'true' if run else 'false'}"
    print(f"{line}: {why}", file=sys.stderr)
    if arguments.output is None:
        print(line)
    else:
        with arguments.output.open("a", encoding="utf-8") as out:
            out.write(line + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
