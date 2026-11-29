#!/usr/bin/env python3
"""Check the licence of every Go module the shipped programs are built from, and write their notices.

The programs (`yoink` and `yoink-api`) are distributed under Apache-2.0 as binaries and images, so every module compiled
into them must carry a licence that allows that: one of ALLOWED. The script lists the modules with `go list -deps` (the
packages the programs import, not the tests'), finds each module's licence file, tells its licence from the text, and
fails on a module without a licence file or with a licence it does not know or allow. With --notices it writes every
module's licence and NOTICE texts into one file, which the releases and the images ship (the permissive licences ask for
their text to go with a binary).

Every module is printed as <licence> <module> <version>. The exit code is 1 when a module's licence is missing, unknown or
not allowed, 0 otherwise.

Usage: scripts/check_licenses.py [--root <dir>] [--notices <file>] [--packages <package>...]
"""

from __future__ import annotations

import argparse
import json
import re
import shutil
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
# compatible with distributing the programs under Apache-2.0
ALLOWED = frozenset({"Apache-2.0", "MIT", "BSD-2-Clause", "BSD-3-Clause", "ISC", "MPL-2.0"})
LICENSE_FILE = re.compile(r"(?i)^(licen[cs]e|copying)([.-].*)?$")
NOTICE_FILE = re.compile(r"(?i)^notice([.-].*)?$")


@dataclass(frozen=True)
class Module:
    """A Go module the programs are built from, with the directory of its source."""

    path: str
    version: str
    directory: Path


# the licences by the phrases of their texts, the first match wins: GPL before the permissive ones, whose phrases a GPL
# text may quote, and BSD-3-Clause (its non-endorsement clause) before BSD-2-Clause
PHRASES: tuple[tuple[str, tuple[str, ...]], ...] = (
    ("Apache-2.0", ("Apache License", "Version 2.0")),
    ("MPL-2.0", ("Mozilla Public License", "2.0")),
    ("GPL-family", ("GNU", "General Public License")),
    ("BSD-3-Clause", ("Redistribution and use in source and binary forms", "endorse or promote products")),
    ("BSD-2-Clause", ("Redistribution and use in source and binary forms",)),
    ("MIT", ("Permission is hereby granted, free of charge",)),
    ("ISC", ("Permission to use, copy, modify, and/or distribute this software",)),
    ("ISC", ("Permission to use, copy, modify, and distribute this software", "ISC")),
)


def classify(text: str) -> str:
    """The SPDX identifier of a licence text, or "unknown"."""
    flat = " ".join(text.split())
    return next((kind for kind, phrases in PHRASES if all(phrase in flat for phrase in phrases)), "unknown")


def parse_go_list(output: str) -> list[Module]:
    """The modules of `go list -deps -json` output, without the main module, each once, by path."""
    modules: dict[str, Module] = {}
    decoder = json.JSONDecoder()
    position = 0
    text = output.strip()
    while position < len(text):
        package, end = decoder.raw_decode(text, position)
        position = end
        while position < len(text) and text[position].isspace():
            position += 1
        module = package.get("Module")
        if not module or module.get("Main") or package.get("Standard"):
            continue
        replaced = module.get("Replace") or module
        modules[module["Path"]] = Module(module["Path"], replaced.get("Version", ""), Path(replaced["Dir"]))
    return [modules[path] for path in sorted(modules)]


def files(directory: Path, pattern: re.Pattern[str]) -> list[Path]:
    """The files of directory (not below it) whose names match pattern, by name."""
    return sorted(path for path in directory.iterdir() if path.is_file() and pattern.match(path.name))


def licence(module: Module) -> tuple[str, list[Path]]:
    """The module's licence and its licence files; "missing" without one. A module whose files carry several licences
    (code ported from another project) is under all of them, joined with AND, and each must be allowed."""
    found = files(module.directory, LICENSE_FILE)
    if not found:
        return "missing", []
    kinds = sorted({classify(path.read_text(encoding="utf-8", errors="replace")) for path in found})
    return " AND ".join(kinds), found


def allowed(kind: str) -> bool:
    """Whether every licence of a module's licence expression is allowed."""
    return all(part in ALLOWED for part in kind.split(" AND "))


def notices(entries: list[tuple[Module, str, list[Path]]]) -> str:
    """The notices file: for each module its name, version and licence, then its licence and NOTICE texts."""
    parts = [
        (
            "Third-party software in the yoink programs\n\n"
            "The yoink programs are built from the Go modules below. Each is listed with its version and licence, followed by\n"
            "the texts of its licence and NOTICE files.\n"
        )
    ]
    for module, kind, licence_files in entries:
        parts.append(f"\n{'=' * 100}\n{module.path} {module.version} ({kind})\n{'=' * 100}\n")
        parts.extend(
            f"\n--- {path.name} ---\n\n{path.read_text(encoding='utf-8', errors='replace').rstrip()}\n"
            for path in [*licence_files, *files(module.directory, NOTICE_FILE)]
        )
    return "".join(parts)


def go_list(root: Path, packages: list[str]) -> str:
    go = shutil.which("go")
    if go is None:
        msg = "go is not installed"
        raise FileNotFoundError(msg)
    return subprocess.run([go, "list", "-deps", "-json", *packages], cwd=root, capture_output=True, check=True, text=True).stdout


def main(argv: list[str] | None = None, listing: str | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0] if __doc__ else None)
    parser.add_argument("--root", type=Path, default=ROOT)
    parser.add_argument("--notices", type=Path)
    parser.add_argument("--packages", nargs="+", default=["./..."], help="the packages of the programs (default: all)")
    arguments = parser.parse_args(argv)
    modules = parse_go_list(go_list(arguments.root, arguments.packages) if listing is None else listing)
    entries = []
    refused = 0
    for module in modules:
        kind, licence_files = licence(module)
        ok = allowed(kind)
        refused += not ok
        print(f"{kind} {module.path} {module.version}" + ("" if ok else "  REFUSED"))
        entries.append((module, kind, licence_files))
    if refused:
        print(f"ERROR {refused} modules without an allowed licence ({', '.join(sorted(ALLOWED))})", file=sys.stderr)
        return 1
    if arguments.notices:
        arguments.notices.parent.mkdir(parents=True, exist_ok=True)
        arguments.notices.write_text(notices(entries), encoding="utf-8")
    print(f"{len(modules)} modules, every licence allowed")
    return 0


if __name__ == "__main__":
    sys.exit(main())
