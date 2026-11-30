#!/usr/bin/env python3
"""Check that the program's linux/amd64 binary is reproducible: the same commit builds the same bytes wherever it is built,
so the binary a hosting's own pipeline puts into its image is the one this project's pipeline attests, and anyone can
check one against the other by its SHA-256.

It builds the commit twice with scripts/build_release.py in the Go image the Dockerfile pins, in two checkouts at
different paths with separate module and build caches and different users' umasks (--rebuild), takes `/yoink` out of an
image (--image, through docker), adds any further binaries (--binary), and fails unless all of them are the same bytes.

Usage: scripts/check_reproducible.py [--rebuild --commit <sha>] [--image <ref>] [--binary <file>]...
"""

from __future__ import annotations

import argparse
import hashlib
import os
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
GO_IMAGE = re.compile(r"^FROM \$DOCKER_HUB_MIRROR/(library/golang:\S+@sha256:[0-9a-f]{64}) AS build$", re.MULTILINE)
# what a checkout needs for the build, the Dockerfile's COPY lines
# docker, from PATH like every tool of the jobs
DOCKER = shutil.which("docker") or "docker"
# a check compares at least two builds
MINIMUM = 2
SOURCES = ("go.mod", "go.sum", "internal", "deploy/charts/yoink/files/crds", "scripts/build_release.py", "LICENSE", "NOTICE")


def go_image(dockerfile: str) -> str:
    """The Go image the Dockerfile builds the program in, by digest."""
    found = GO_IMAGE.search(dockerfile)
    if not found:
        raise ValueError("the Dockerfile names no golang image by digest for its build stage")
    return "docker.io/" + found.group(1)


def digest(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def same(binaries: dict[str, Path]) -> tuple[bool, list[str]]:
    """Whether every binary is the same bytes, and a line per binary with its SHA-256."""
    sums = {name: digest(path) for name, path in binaries.items()}
    return len(set(sums.values())) == 1, [f"{sums[name]}  {name}" for name in binaries]


def copy_checkout(target: Path) -> None:
    """The files the build reads, as the Dockerfile copies them."""
    for name in SOURCES:
        source = ROOT / name
        if source.is_dir():
            shutil.copytree(source, target / name)
        else:
            (target / name).parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(source, target / name)
    for go_file in ROOT.glob("*.go"):
        shutil.copy2(go_file, target / go_file.name)


def rebuild(image: str, commit: str, work: Path, name: str, umask: str) -> Path:
    """Build the commit in a checkout of its own below work, with caches of its own, and return the binary."""
    checkout = work / name / "deep" / "src"
    copy_checkout(checkout)
    out = work / name / "out"
    out.mkdir(parents=True)
    script = (
        f"umask {umask} && export GOPATH=/build/{name}/gopath GOCACHE=/build/{name}/cache GOFLAGS=-mod=readonly GOTOOLCHAIN=local"
        f" && cd /build/{name}/deep/src && python3 scripts/build_release.py --only linux/amd64 --commit {commit} --output /build/{name}/out"
    )
    user = f"{os.getuid()}:{os.getgid()}"
    command = [
        "docker",
        "run",
        "--rm",
        "--user",
        user,
        "-e",
        f"HOME=/build/{name}",
        "-v",
        f"{work}:/build",
        image,
        "sh",
        "-c",
        script,
    ]
    subprocess.run(command, check=True)
    (binary,) = out.glob("yoink_*_linux_amd64")
    return binary


def image_binary(image: str, work: Path) -> Path:
    """The image's /yoink."""
    container = subprocess.run([DOCKER, "create", image], check=True, capture_output=True, text=True).stdout.strip()
    try:
        target = work / "image-yoink"
        subprocess.run([DOCKER, "cp", f"{container}:/yoink", str(target)], check=True)
        return target
    finally:
        subprocess.run([DOCKER, "rm", container], check=True, capture_output=True)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=(__doc__ or "").split("\n\n", maxsplit=1)[0])
    parser.add_argument("--rebuild", action="store_true", help="build the commit twice in different places")
    parser.add_argument("--commit", help="the commit to build, which names the version")
    parser.add_argument("--image", help="an image whose /yoink must be the same bytes")
    parser.add_argument("--binary", action="append", default=[], type=Path, help="a further binary that must be the same bytes")
    args = parser.parse_args(argv)
    if args.rebuild and not args.commit:
        parser.error("--rebuild needs --commit")
    with tempfile.TemporaryDirectory() as directory:
        work = Path(directory)
        binaries: dict[str, Path] = {str(path): path for path in args.binary}
        if args.rebuild:
            image = go_image((ROOT / "Dockerfile").read_text(encoding="utf-8"))
            binaries["build a"] = rebuild(image, args.commit, work, "a", "022")
            binaries["build b"] = rebuild(image, args.commit, work, "b", "077")
        if args.image:
            binaries[f"{args.image}:/yoink"] = image_binary(args.image, work)
        if len(binaries) < MINIMUM:
            parser.error("name at least two binaries to compare: --rebuild, --image, --binary")
        ok, lines = same(binaries)
        print("\n".join(lines))
    if not ok:
        print("ERROR the builds differ: the binary is not reproducible", file=sys.stderr)
        return 1
    print("the builds are the same bytes")
    return 0


if __name__ == "__main__":
    sys.exit(main())
