#!/usr/bin/env python3
"""Build yoink: a static binary for each platform, named `yoink_<version>_<os>_<arch>` (`.exe` on Windows), and a
SHA256SUMS file. The build is the same every time: no cgo, no build paths, no VCS stamp, so that a build again from the same
source with the same Go is the same bytes. The release image's Dockerfile runs this very script for linux/amd64, so the image
holds the binary the release publishes.

The version is `--version`, else the release tag's (CI_COMMIT_TAG, `vX.Y.Z`), else that of the commit it builds
(`--commit`): `0.0.0-main.g<short commit>`, whichever pipeline builds it, so that every pipeline that builds a commit builds
the same bytes; `0.0.0-ci` only without any of them.

Usage: scripts/build_release.py [--version X.Y.Z] [--commit <sha>] [--output dist] [--only os/arch]
"""

from __future__ import annotations

import argparse
import hashlib
import os
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
PROGRAM = "yoink"
# the operators' workstations, and the clusters' and CI's images (linux amd64)
PLATFORMS = (
    ("linux", "amd64"),
    ("linux", "arm64"),
    ("darwin", "amd64"),
    ("darwin", "arm64"),
    ("windows", "amd64"),
    ("windows", "arm64"),
)
SEMVER = re.compile(r"^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$")
# a snapshot build of main, which is no release: 0.0.0-main.g<short commit>, the g keeping the identifier
# alphanumeric, since SemVer refuses a numeric one with a leading 0, which a short commit can be (docs/releasing.md)
SNAPSHOT = re.compile(r"^0\.0\.0-main\.g[0-9a-f]{7,40}$")
UNRELEASED = "0.0.0-ci"


def binary_name(version: str, goos: str, goarch: str) -> str:
    return f"{PROGRAM}_{version}_{goos}_{goarch}" + (".exe" if goos == "windows" else "")


def sums_name(version: str) -> str:
    return f"{PROGRAM}_{version}_SHA256SUMS"


COMMIT = re.compile(r"^[0-9a-f]{7,40}$")


def release_version(tag: str | None, explicit: str | None, commit: str | None = None) -> str:
    """The version to build: the explicit one, else the tag's, else the commit's snapshot, else the unreleased one."""
    if commit and not COMMIT.match(commit):
        raise ValueError(f"{commit!r} is no commit")
    snapshot = f"0.0.0-main.g{commit[:7]}" if commit else None
    version = explicit or (tag.removeprefix("v") if tag else snapshot or UNRELEASED)
    if version != UNRELEASED and not SEMVER.match(version) and not ((explicit or snapshot) and SNAPSHOT.match(version)):
        raise ValueError(f"{version!r} is no X.Y.Z version")
    return version


def build(version: str, goos: str, goarch: str, binary: Path) -> None:
    """The program for one platform, with its version in main.version."""
    environment = {**os.environ, "GOOS": goos, "GOARCH": goarch, "CGO_ENABLED": "0"}
    command = [
        "go",
        "build",
        "-trimpath",
        "-buildvcs=false",
        "-ldflags",
        f"-s -w -X main.version={version}",
        "-o",
        str(binary),
        "./cmd/yoink",
    ]
    subprocess.run(command, cwd=ROOT, env=environment, check=True)


def checksum_line(path: Path) -> str:
    return f"{hashlib.sha256(path.read_bytes()).hexdigest()}  {path.name}"


def platforms(only: str | None) -> tuple[tuple[str, str], ...]:
    if only is None:
        return PLATFORMS
    chosen = tuple(platform for platform in PLATFORMS if "/".join(platform) == only)
    if not chosen:
        raise ValueError(f"{only!r} is none of " + ", ".join("/".join(platform) for platform in PLATFORMS))
    return chosen


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=(__doc__ or "").split("\n\n", maxsplit=1)[0])
    parser.add_argument("--version", help="the version to build, X.Y.Z (default: the tag's)")
    parser.add_argument("--commit", help="the commit it builds, which names a build that is no release")
    parser.add_argument("--output", type=Path, default=ROOT / "dist", help="where the binaries go")
    parser.add_argument("--only", help="build one platform, os/arch, and write no checksum file")
    args = parser.parse_args(argv)
    try:
        version = release_version(os.environ.get("CI_COMMIT_TAG"), args.version, args.commit)
        chosen = platforms(args.only)
    except ValueError as error:
        print(f"ERROR {error}", file=sys.stderr)
        return 1
    args.output.mkdir(parents=True, exist_ok=True)
    lines = []
    for goos, goarch in chosen:
        binary = args.output / binary_name(version, goos, goarch)
        build(version, goos, goarch, binary)
        lines.append(checksum_line(binary))
        print(f"built {binary.name}")
    if args.only is None:
        (args.output / sums_name(version)).write_text("\n".join(lines) + "\n", encoding="utf-8")
    return 0


if __name__ == "__main__":
    sys.exit(main())
