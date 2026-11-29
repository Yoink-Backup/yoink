#!/usr/bin/env python3
"""Check that the Go files are formatted (`gofmt -l` lists none) and that go.mod and go.sum are what `go mod tidy` writes, and
that the modules in the cache are the ones go.sum records (`go mod verify`).

Usage: scripts/check_format.py
"""

from __future__ import annotations

import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent


def run(*command: str) -> subprocess.CompletedProcess[str]:
    return subprocess.run(command, cwd=ROOT, capture_output=True, text=True, check=False)


def main() -> int:
    errors = []
    # the repository's own sources only: the job's module cache lives below .cache, inside the project directory
    unformatted = run("gofmt", "-l", "main.go", "main_test.go", "internal").stdout.split()
    if unformatted:
        errors.append("not formatted, run `gofmt -w .`: " + ", ".join(unformatted))
    tidy = run("go", "mod", "tidy", "-diff")
    if tidy.returncode:
        errors.append("go.mod or go.sum is not what `go mod tidy` writes, run it:\n" + tidy.stdout[:2000] + tidy.stderr[:500])
    verify = run("go", "mod", "verify")
    if verify.returncode:
        errors.append("go mod verify: " + (verify.stdout + verify.stderr)[:500])
    for error in errors:
        print(f"ERROR {error}", file=sys.stderr)
    if not errors:
        print("formatted, tidy and verified")
    return 1 if errors else 0


if __name__ == "__main__":
    sys.exit(main())
