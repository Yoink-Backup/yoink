#!/usr/bin/env python3
"""Regenerate the lock files of the Python tools, every package pinned with its hashes, resolved through PyPI (or the mirror
UV_INDEX_URL names) for the image's Python and platform, wheels only, all in tools/python (LOCK_DIR): requirements-dev.txt from
requirements-dev.in (the style checks, types and tests of the repository's scripts) and requirements-browser.txt from
requirements-browser.in (the console's browser tests, which run in the Playwright image and its Python: PYTHONS) and requirements-site.txt from
requirements-site.in (the website's generator, which scripts/build_site.py runs). The
scripts themselves use the standard library only.

uv takes its settings from pyproject.toml's [tool.uv.pip]: the index, hashes, wheels only, the image's Python and
platform, and only releases at least 14 days old (exclude-newer), as AGENTS.md asks of every release here, so a
compromised fresh upload has time to be noticed and yanked first. The lock's header is then just `uv pip compile <source> --output-file=<lock>`, which Renovate's
pip-compile manager re-runs when it moves a pin and once a week to refresh the transitive dependencies
(scripts/check_lock.py checks the header). Needs uv and the index.
Usage: scripts/lock.py
"""

from __future__ import annotations

import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
# the directory of the locks and their sources, below the root, where uv runs; the locks' headers name the files
# relative to it
LOCK_DIR = Path("tools", "python")
LOCKS = {
    "requirements-dev.txt": "requirements-dev.in",
    "requirements-browser.txt": "requirements-browser.in",
    "requirements-site.txt": "requirements-site.in",
}
# a lock for another Python than pyproject.toml's [tool.uv.pip] (scripts/check_lock.py compares it with the image that installs it)
PYTHONS = {"requirements-browser.txt": "3.12"}


def command(source: str, output: str) -> list[str]:
    """The command as the lock's header records it, so Renovate runs the same."""
    python = [f"--python-version={PYTHONS[output]}"] if output in PYTHONS else []
    return ["uv", "pip", "compile", source, f"--output-file={output}", *python]


def main() -> int:
    for output, source in LOCKS.items():
        done = subprocess.run([*command(source, output), "--quiet"], cwd=ROOT / LOCK_DIR, check=False)
        if done.returncode:
            print(f"locking {output} from {source} failed", file=sys.stderr)
            return done.returncode
        print(f"{output}: locked from {source}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
