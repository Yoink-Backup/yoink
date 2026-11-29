#!/usr/bin/env python3
"""Check that the binaries of a build carry nothing that must stay inside the hosting, because they are published at a public
address (docs/releasing.md "What is public"): no name of the hosting's list and no private key. The program learns its
stores, endpoints and keys at run time, from its arguments, the backups' manifests and the operator, never from its build.

The names are the hosting's, not the repository's: BINARY_FORBIDDEN_NAMES holds one name per line, matched as bytes, and
BINARY_ALLOWED_NAMES the names below them a binary may hold all the same (such as a Kubernetes API group, which is no host),
one per line; an allowed name counts only while no name stands below it (`.<allowed name>`). The names of the
organisations the project came from are refused in every case, as words, by their digests (check_public_tree.py), so the
check never passes for want of names; a hosting adds its own list.

Usage: scripts/check_public_binary.py [dist]
"""

from __future__ import annotations

import os
import re
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import build_release
from check_public_tree import NAME_DIGESTS, digest

# the markers of private keys, which no binary of any hosting carries
PRIVATE_KEYS = (
    b"-----BEGIN PRIVATE KEY",
    b"-----BEGIN RSA PRIVATE KEY",
    b"-----BEGIN EC PRIVATE KEY",
    b"-----BEGIN OPENSSH PRIVATE KEY",
)
FORBIDDEN_VARIABLE = "BINARY_FORBIDDEN_NAMES"
# text in a binary: a run of at least eight printable bytes, as the program's strings lie packed together
TEXT = rb"[\x20-\x7e]{8,}"
ALLOWED_VARIABLE = "BINARY_ALLOWED_NAMES"


def names(text: str) -> tuple[bytes, ...]:
    """The names of a variable: one per line, blank lines and lines starting with # left out."""
    lines = (line.strip() for line in text.splitlines())
    return tuple(line.encode() for line in lines if line and not line.startswith("#"))


def findings(path: Path, forbidden: tuple[bytes, ...], allowed: tuple[bytes, ...]) -> list[str]:
    """The forbidden strings in one file; an allowed name does not count, unless a name stands below it. The longest allowed
    name goes first, so that one allowed below another is taken out whole."""
    data = path.read_bytes()
    for name in sorted(allowed, key=len, reverse=True):
        if b"." + name not in data:
            data = data.replace(name, b"")
    found = [f"{path.name} contains {marker.decode()!r}" for marker in (*forbidden, *PRIVATE_KEYS) if marker in data]
    # a name counts in text: machine code holds every short run of letters somewhere, between bytes that are no text
    words = {word.decode() for text in re.findall(TEXT, data) for word in re.findall(rb"[A-Za-z0-9]+", text)}
    return found + [f"{path.name} contains the name {word!r}" for word in sorted(words) if digest(word) in NAME_DIGESTS]


def main(argv: list[str] | None = None, environment: dict[str, str] | None = None) -> int:
    arguments = sys.argv[1:] if argv is None else argv
    env = dict(os.environ) if environment is None else environment
    forbidden, allowed = names(env.get(FORBIDDEN_VARIABLE, "")), names(env.get(ALLOWED_VARIABLE, ""))
    dist = Path(arguments[0]) if arguments else Path(__file__).resolve().parent.parent / "dist"
    files = sorted(
        path for path in dist.glob(f"{build_release.PROGRAM}_*") if path.is_file() and not path.name.endswith("SHA256SUMS")
    )
    if not files:
        print(f"ERROR no binary in {dist}", file=sys.stderr)
        return 1
    errors = [finding for path in files for finding in findings(path, forbidden, allowed)]
    for error in errors:
        print(f"ERROR {error}", file=sys.stderr)
    if not errors:
        print(f"{len(files)} binaries carry no forbidden name and no private key")
    return 1 if errors else 0


if __name__ == "__main__":
    sys.exit(main())
