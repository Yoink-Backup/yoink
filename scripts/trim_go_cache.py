#!/usr/bin/env python3
"""Trim a CI job's Go build cache (GOCACHE) to what the job used or wrote, before the runner saves it.

A job restores main's build cache, adds the entries of the commit it builds and saves the whole again, so the cache grows
with every commit until Go's own trim drops entries unused for five days; vet's grew until archiving it outgrew its pod's
ephemeral storage. Go refreshes an entry's modification time when it uses it and that time is more than an hour old, so
an entry this job used or wrote is at most an hour and a little more old. This removes every entry older than
--keep-minutes (default 90) and keeps Go's own files of the cache (README, trim.txt). Standard library only.

Usage: scripts/trim_go_cache.py [--keep-minutes 90]
"""

from __future__ import annotations

import argparse
import os
import sys
import time
from pathlib import Path

# Go's own files at the cache's top, which it never refreshes
KEEP = frozenset({"README", "trim.txt"})


def trim(cache: Path, keep_minutes: float) -> tuple[int, int]:
    """Remove the cache's entries older than keep_minutes; returns how many it removed and kept."""
    if not cache.is_dir():
        return 0, 0
    cutoff = time.time() - keep_minutes * 60
    removed = kept = 0
    for path in cache.rglob("*"):
        if not path.is_file() or (path.parent == cache and path.name in KEEP):
            continue
        if path.stat().st_mtime < cutoff:
            path.unlink()
            removed += 1
        else:
            kept += 1
    return removed, kept


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=(__doc__ or "").split("\n\n", maxsplit=1)[0])
    parser.add_argument("--keep-minutes", type=float, default=90, help="keep the entries used or written this long ago")
    args = parser.parse_args(argv)
    cache = os.environ.get("GOCACHE", "")
    if not cache:
        print("GOCACHE names no cache: nothing to trim")
        return 0
    removed, kept = trim(Path(cache), args.keep_minutes)
    print(f"trimmed the Go build cache: {removed} entries removed, {kept} kept")
    return 0


if __name__ == "__main__":
    sys.exit(main())
