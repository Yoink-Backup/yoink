#!/usr/bin/env python3
"""Check that no tracked file names a term of the hosting's forbidden list, in its content or in its path, so that the
repository stays free of the names of any one operator, provider or site.

The lists are the hosting's, not the repository's: one regular expression per line, matched regardless of case. The
forbidden terms, which the repository names nowhere, come from the CI variable FORBIDDEN_TERMS or a file given with
--terms-file; the reported terms, which it still names and which are only listed, from REPORTED_TERMS or
--reported-terms-file. Blank lines and lines starting with # are ignored. Without forbidden terms the check fails, since a
check that passes for want of terms proves nothing.

Every finding is printed as <path>:<line>: <term> (line 0: the path itself), a reported term's with " (reported)", followed
by the count per term. The exit code is 1 when a forbidden term was found, 2 when there is no forbidden list or a list is
no list of patterns, 0 otherwise.

Usage: scripts/check_terms.py [--root <dir>] [--terms-file <file>] [--reported-terms-file <file>]
"""

from __future__ import annotations

import argparse
import collections
import os
import re
import shutil
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from collections.abc import Mapping

ROOT = Path(__file__).resolve().parent.parent
VARIABLE = "FORBIDDEN_TERMS"
REPORTED_VARIABLE = "REPORTED_TERMS"


@dataclass(frozen=True)
class Finding:
    """One occurrence of a term: the file, its line (0: in the file's path) and the term as listed."""

    path: str
    line: int
    term: str


def parse_terms(text: str) -> list[re.Pattern[bytes]]:
    """The list's patterns, compiled for bytes and to match regardless of case."""
    terms = []
    for number, raw in enumerate(text.splitlines(), start=1):
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        try:
            terms.append(re.compile(line.encode(), re.IGNORECASE))
        except re.error as error:
            msg = f"line {number}: {line!r} is no regular expression ({error})"
            raise ValueError(msg) from error
    return terms


def tracked(root: Path) -> list[str]:
    """The files Git tracks below root, as paths relative to it."""
    git = shutil.which("git")
    if git is None:
        msg = "git is not installed"
        raise FileNotFoundError(msg)
    out = subprocess.run([git, "-C", str(root), "ls-files", "-z"], capture_output=True, check=True).stdout
    return [name.decode() for name in out.split(b"\0") if name]


def findings(root: Path, terms: list[re.Pattern[bytes]]) -> list[Finding]:
    """Every occurrence of every term in the tracked files' paths and contents, in path order."""
    found = []
    for name in sorted(tracked(root)):
        found += [Finding(name, 0, term.pattern.decode()) for term in terms if term.search(name.encode())]
        path = root / name
        if not path.is_file():
            continue
        for number, line in enumerate(path.read_bytes().splitlines(), start=1):
            for term in terms:
                found += [Finding(name, number, term.pattern.decode())] * len(term.findall(line))
    return found


def report(found: list[Finding], terms: list[re.Pattern[bytes]], kind: str) -> None:
    """The count per term of the findings, and in how many files they are."""
    counts = collections.Counter(finding.term for finding in found)
    files = collections.Counter(finding.path for finding in found)
    print(f"{len(found)} occurrences of {kind} terms in {len(files)} files:")
    for term in (pattern.pattern.decode() for pattern in terms):
        print(f"{counts[term]:6} {term}")


def read_terms(file: Path | None, env: Mapping[str, str], variable: str) -> list[re.Pattern[bytes]]:
    """The terms of file, or else of the environment's variable; a ValueError names the variable."""
    text = file.read_text(encoding="utf-8") if file else env.get(variable, "")
    try:
        return parse_terms(text)
    except ValueError as error:
        msg = f"{variable}: {error}"
        raise ValueError(msg) from error


def main(argv: list[str] | None = None, environ: Mapping[str, str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0] if __doc__ else None)
    parser.add_argument("--root", type=Path, default=ROOT)
    parser.add_argument("--terms-file", type=Path)
    parser.add_argument("--reported-terms-file", type=Path)
    arguments = parser.parse_args(argv)
    env = os.environ if environ is None else environ
    try:
        terms = read_terms(arguments.terms_file, env, VARIABLE)
        reported_terms = read_terms(arguments.reported_terms_file, env, REPORTED_VARIABLE)
    except ValueError as error:
        print(f"ERROR {error}", file=sys.stderr)
        return 2
    if not terms:
        print(f"ERROR no forbidden terms: set the CI variable {VARIABLE} or pass --terms-file", file=sys.stderr)
        return 2
    found = findings(arguments.root, terms)
    reported = findings(arguments.root, reported_terms) if reported_terms else []
    for finding in found:
        print(f"{finding.path}:{finding.line}: {finding.term}", file=sys.stderr)
    for finding in reported:
        print(f"{finding.path}:{finding.line}: {finding.term} (reported)", file=sys.stderr)
    if reported:
        report(reported, reported_terms, "reported")
    if not found:
        print(f"no forbidden term in {len(tracked(arguments.root))} files")
        return 0
    report(found, terms, "forbidden")
    return 1


if __name__ == "__main__":
    sys.exit(main())
