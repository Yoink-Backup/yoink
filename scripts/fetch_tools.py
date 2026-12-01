#!/usr/bin/env python3
"""Fetch the chart tests' tools, each pinned by version and checksum: the envtest binaries kube-apiserver and etcd,
against which internal/chart applies every rendered CRD (KUBEBUILDER_ASSETS), and promtool, which runs the tests of
the chart's alert rules (PROMTOOL, or on the PATH). helm, which renders the chart, is built from its Go module
instead (tools/helm: go install -C tools/helm helm.sh/helm/v3/cmd/helm).

Each tool comes from its project's download site, or from a mirror of it that the hosting names: ENVTEST_BASE_URL for
the release downloads of controller-tools, PROMETHEUS_BASE_URL for those of Prometheus. An archive whose checksum
differs from the pinned one is refused before anything of it is unpacked. With --mirrored-only a tool whose mirror
the hosting does not name is left out, for a hosting that reaches no download site; the tests that need it are
skipped there.

The tools land in --dir: envtest/ with kube-apiserver and etcd, and promtool. The exit code is 1 when a download
fails or a checksum differs, 0 otherwise.

Usage: scripts/fetch_tools.py [--dir .cache/tools] [--mirrored-only]
"""

from __future__ import annotations

import argparse
import hashlib
import io
import os
import stat
import sys
import tarfile
import urllib.request
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from collections.abc import Callable, Mapping

ROOT = Path(__file__).resolve().parent.parent


@dataclass(frozen=True)
class Tool:
    """A tool's archive below its base URL, its checksum, and the members to unpack with the names they get."""

    variable: str
    base: str
    path: str
    algorithm: str
    digest: str
    members: Mapping[str, str]


TOOLS = (
    Tool(
        "ENVTEST_BASE_URL",
        "https://github.com/kubernetes-sigs/controller-tools/releases/download",
        "envtest-v1.37.0/envtest-v1.37.0-linux-amd64.tar.gz",
        "sha512",
        "1d1c453633b72c161a5d5a886cde7ac850be1a2ac796a9e1d4ffacacc64868295bdd2d57aa66cd0c158f5ce510f5dfe3fbc61ac21bd3dcfb875bd70658aa663a",
        {"controller-tools/envtest/kube-apiserver": "envtest/kube-apiserver", "controller-tools/envtest/etcd": "envtest/etcd"},
    ),
    Tool(
        "PROMETHEUS_BASE_URL",
        "https://github.com/prometheus/prometheus/releases/download",
        "v3.5.0/prometheus-3.5.0.linux-amd64.tar.gz",
        "sha256",
        "e811827af26d822afb09a4f28314f61b618b12cff5369835a67f674d8b46f39a",
        {"prometheus-3.5.0.linux-amd64/promtool": "promtool"},
    ),
)


class FetchError(Exception):
    """A tool that could not be fetched or whose checksum differs."""


def url(tool: Tool, environ: Mapping[str, str]) -> str:
    """The tool's archive at its base URL, or at the mirror its variable names."""
    return f"{(environ.get(tool.variable) or tool.base).rstrip('/')}/{tool.path}"


def download(address: str) -> bytes:
    with urllib.request.urlopen(address, timeout=120) as response:
        data: bytes = response.read()
        return data


def fetch(tool: Tool, target: Path, environ: Mapping[str, str], get: Callable[[str], bytes] = download) -> list[Path]:
    """Download the tool's archive, check its checksum and unpack its members into target; return their paths."""
    address = url(tool, environ)
    try:
        data = get(address)
    except OSError as error:
        msg = f"{address}: {error}"
        raise FetchError(msg) from error
    actual = hashlib.new(tool.algorithm, data).hexdigest()
    if actual != tool.digest:
        msg = f"{address}: {tool.algorithm} {actual}, pinned {tool.digest}"
        raise FetchError(msg)
    written = []
    with tarfile.open(fileobj=io.BytesIO(data)) as archive:
        for member, name in tool.members.items():
            try:
                source = archive.extractfile(member)
            except KeyError:
                source = None
            if source is None:
                msg = f"{address}: no file {member}"
                raise FetchError(msg)
            path = target / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(source.read())
            path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)
            written.append(path)
    return written


def main(argv: list[str] | None = None, environ: Mapping[str, str] | None = None, get: Callable[[str], bytes] = download) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0] if __doc__ else None)
    parser.add_argument("--dir", type=Path, default=ROOT / ".cache" / "tools")
    parser.add_argument("--mirrored-only", action="store_true", help="leave out a tool whose mirror the hosting does not name")
    arguments = parser.parse_args(argv)
    env = os.environ if environ is None else environ
    try:
        for tool in TOOLS:
            if arguments.mirrored_only and not env.get(tool.variable):
                print(f"left out, {tool.variable} names no mirror: {tool.path}")
                continue
            for path in fetch(tool, arguments.dir, env, get):
                print(path)
    except FetchError as error:
        print(f"ERROR {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
