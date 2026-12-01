#!/usr/bin/env python3
"""Check the lock file of the Python tools (scripts/lock.py): its header is the command scripts/lock.py runs, which Renovate's
pip-compile manager re-runs (it skips a lock whose header it cannot parse, and the lock would never move again), every
locked package carries at least one SHA-256 (pip installs them with --require-hashes), and the lock is resolved for the
Python that runs it: pyproject.toml's uv python-version ([tool.uv.pip]), the floor of its requires-python and the
major.minor of the Python image in .gitlab-ci.yml agree (Renovate moves them in one change and re-locks), and the browser tests' lock is resolved for the Python of the Ubuntu release that the Playwright
image of .gitlab-ci.yml is built on.

Usage: scripts/check_lock.py
"""

from __future__ import annotations

import re
import sys
import tomllib
from pathlib import Path

from lock import LOCK_DIR, LOCKS, PYTHONS, command

ROOT = Path(__file__).resolve().parent.parent
PIN = re.compile(r"^([A-Za-z0-9_.-]+)==(\S+)", re.MULTILINE)
PYTHON_IMAGE = re.compile(r"/library/python(?::(?P<tag>[^@\s]+))?(?:@sha256:[0-9a-f]{64})?")
PLAYWRIGHT_IMAGE = re.compile(r"/playwright/python:v[^-@\s]+-(?P<ubuntu>[a-z]+)@sha256:")
# the Python of each Ubuntu release the Playwright image is built on
UBUNTU_PYTHON = {"jammy": "3.10", "noble": "3.12"}
BROWSER_LOCK = "requirements-browser.txt"
REQUIRES_PYTHON = re.compile(r'^requires-python = ">=(?P<floor>[^"]+)"$', re.MULTILINE)
HASHED = re.compile(r"^([A-Za-z0-9_.-]+)==(\S+) \\\n((?:\s+--hash=sha256:[0-9a-f]{64}(?: \\)?\n)+)", re.MULTILINE)


def problems(root: Path = ROOT) -> list[str]:
    errors = []
    for lock, source in LOCKS.items():
        text = (root / LOCK_DIR / lock).read_text(encoding="utf-8")
        if f"\n#    {' '.join(command(source, lock))}\n" not in text:
            errors.append(f"{lock}: its header is not `{' '.join(command(source, lock))}`: run scripts/lock.py")
        pins, hashed = PIN.findall(text), HASHED.findall(text)
        if not pins:
            errors.append(f"{lock} locks nothing")
        if len(pins) != len(hashed):
            errors.append(f"{lock}: {len(pins) - len(hashed)} locked packages carry no hash: run scripts/lock.py")
    return errors


def python_problems(root: Path = ROOT) -> list[str]:
    """Where the Python the lock is resolved for (pyproject.toml's [tool.uv.pip]) differs from the Python that runs it."""
    pyproject = (root / "pyproject.toml").read_text(encoding="utf-8")
    target = tomllib.loads(pyproject)["tool"]["uv"]["pip"]["python-version"]
    errors = []
    ci = (root / ".gitlab-ci.yml").read_text(encoding="utf-8")
    images = list(PYTHON_IMAGE.finditer(ci))
    if not images:
        errors.append("no Python image in .gitlab-ci.yml to compare with the uv python-version")
    for image in images:
        version = re.match(r"\d+\.\d+", image["tag"] or "")
        if version is None:
            errors.append(f".gitlab-ci.yml: the Python image {image[0]} names no version tag, so its Python is unknown")
        elif version[0] != target:
            errors.append(f".gitlab-ci.yml runs Python {version[0]}, but uv locks for {target}: move them together")
    for image in PLAYWRIGHT_IMAGE.finditer(ci):
        python = UBUNTU_PYTHON.get(image["ubuntu"])
        if python is None:
            errors.append(
                f".gitlab-ci.yml: the Playwright image's Ubuntu {image['ubuntu']} has no known Python: add it to scripts/check_lock.py"
            )
        elif python != PYTHONS[BROWSER_LOCK]:
            errors.append(
                f".gitlab-ci.yml: the Playwright image's Ubuntu {image['ubuntu']} runs Python {python}, but {BROWSER_LOCK} is locked for {PYTHONS[BROWSER_LOCK]}"
            )
    floor = REQUIRES_PYTHON.search(pyproject)
    if floor is None or floor["floor"] != target:
        found = floor["floor"] if floor else "missing"
        errors.append(f"pyproject.toml's requires-python's floor is {found}, but uv locks for {target}")
    return errors


def main() -> int:
    errors = problems() + python_problems()
    for error in errors:
        print(f"ERROR {error}", file=sys.stderr)
    if not errors:
        print("the lock file is complete and hashed")
    return 1 if errors else 0


if __name__ == "__main__":
    sys.exit(main())
