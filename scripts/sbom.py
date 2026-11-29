#!/usr/bin/env python3
"""Write the software bill of materials of a built Go binary: a CycloneDX 1.6 JSON document of exactly the modules
compiled into it, read from the build information Go embeds in every binary (`go version -m`), so the bill describes what
ships, not what the source might pull in.

Each module is a component with its package URL (`pkg:golang/<path>@<version>`), its go.sum hash as the property go:h1 and,
where its source is in the module cache, its licence (check_licenses.py). The binary itself is the document's subject,
with its own SHA-256; the Go toolchain is a component too. The document carries no time stamp and its serial number
derives from the binary's digest, so the same binary always gets the same bill.

Usage: scripts/sbom.py <binary> --output <file> [--name <name>] [--version <version>] [--modcache <dir>]
"""

from __future__ import annotations

import argparse
import hashlib
import json
import re
import shutil
import subprocess
import sys
import uuid
from dataclasses import dataclass
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_licenses

SPEC_VERSION = "1.6"
# the namespace of the serial numbers, which are UUIDv5 of the binary's digest in it
SERIAL_NAMESPACE = uuid.uuid5(uuid.NAMESPACE_URL, "https://cyclonedx.org/bom/serial")


@dataclass(frozen=True)
class BuildInfo:
    """What `go version -m` reports of a binary: its Go, main module and dependencies."""

    go: str
    path: str
    main: str
    deps: tuple[tuple[str, str, str], ...]  # module path, version, h1 hash ("" when none)


def parse_build_info(text: str) -> BuildInfo:
    """The build information of `go version -m` output; a replaced module (=>) is listed with its replacement."""
    lines = text.splitlines()
    if not lines or ": " not in lines[0]:
        msg = "no build information"
        raise ValueError(msg)
    go = lines[0].rsplit(": ", 1)[1].strip()
    path = main = ""
    deps: list[tuple[str, str, str]] = []
    for line in lines[1:]:
        fields = line.strip("\n").split("\t")[1:]
        if not fields:
            continue
        kind, rest = fields[0], fields[1:]
        if kind == "path":
            path = rest[0]
        elif kind == "mod":
            main = rest[0]
        elif kind == "dep":
            deps.append((rest[0], rest[1], rest[2] if len(rest) > 2 else ""))  # noqa: PLR2004
        elif kind == "=>" and deps:
            deps[-1] = (rest[0], rest[1], rest[2] if len(rest) > 2 else "")  # noqa: PLR2004
    return BuildInfo(go, path, main or path, tuple(deps))


def purl(path: str, version: str) -> str:
    """The package URL of a Go module."""
    return f"pkg:golang/{path}@{version}"


def escape(path: str) -> str:
    """A module path as the module cache spells it: every upper-case letter as ! and its lower case."""
    return re.sub(r"[A-Z]", lambda m: "!" + m.group(0).lower(), path)


def module_licence(modcache: Path | None, path: str, version: str) -> str | None:
    """The module's licence from its source in the module cache, or None when it is not there or has no known one."""
    if modcache is None:
        return None
    directory = modcache / f"{escape(path)}@{escape(version)}"
    if not directory.is_dir():
        return None
    kind, _ = check_licenses.licence(check_licenses.Module(path, version, directory))
    return kind if check_licenses.allowed(kind) else None


def licences(kind: str | None) -> list[dict[str, object]]:
    if kind is None:
        return []
    if " AND " in kind:
        return [{"expression": kind}]
    return [{"license": {"id": kind}}]


def document(info: BuildInfo, binary_sha256: str, name: str, version: str, modcache: Path | None) -> dict[str, object]:
    """The CycloneDX document of a binary."""
    subject_ref = purl(info.main, version)
    components: list[dict[str, object]] = []
    for path, dep_version, h1 in info.deps:
        component: dict[str, object] = {
            "type": "library",
            "bom-ref": purl(path, dep_version),
            "name": path,
            "version": dep_version,
            "purl": purl(path, dep_version),
        }
        # go.sum's h1 is the SHA-256 of the module's file-hash summary, which no consumer can check as a hash of the
        # module's content: it goes as a property
        if h1.startswith("h1:"):
            component["properties"] = [{"name": "go:h1", "value": h1}]
        found = licences(module_licence(modcache, path, dep_version))
        if found:
            component["licenses"] = found
        components.append(component)
    go_version = info.go.removeprefix("go")
    components.append(
        {
            "type": "library",
            "bom-ref": purl("std", go_version),
            "name": "std",
            "version": go_version,
            "purl": purl("std", go_version),
        }
    )
    return {
        "bomFormat": "CycloneDX",
        "specVersion": SPEC_VERSION,
        "serialNumber": f"urn:uuid:{uuid.uuid5(SERIAL_NAMESPACE, binary_sha256)}",
        "version": 1,
        "metadata": {
            "tools": {"components": [{"type": "application", "name": "sbom.py"}]},
            "component": {
                "type": "application",
                "bom-ref": subject_ref,
                "name": name,
                "version": version,
                "purl": subject_ref,
                "hashes": [{"alg": "SHA-256", "content": binary_sha256}],
                "licenses": [{"license": {"id": "Apache-2.0"}}],
            },
        },
        "components": components,
        "dependencies": [{"ref": subject_ref, "dependsOn": [c["bom-ref"] for c in components]}],
    }


def go_tool(*arguments: str) -> str:
    go = shutil.which("go")
    if go is None:
        msg = "go is not installed"
        raise FileNotFoundError(msg)
    return subprocess.run([go, *arguments], capture_output=True, check=True, text=True).stdout


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0] if __doc__ else None)
    parser.add_argument("binary", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--name", help="the program's name (default: the binary's file name up to the first _)")
    parser.add_argument("--version", default="0.0.0-ci")
    parser.add_argument("--modcache", type=Path, help="the module cache (default: go env GOMODCACHE)")
    arguments = parser.parse_args(argv)
    info = parse_build_info(go_tool("version", "-m", str(arguments.binary)))
    modcache = arguments.modcache or Path(go_tool("env", "GOMODCACHE").strip())
    name = arguments.name or arguments.binary.name.split("_", 1)[0]
    sha = hashlib.sha256(arguments.binary.read_bytes()).hexdigest()
    bom = document(info, sha, name, arguments.version, modcache)
    arguments.output.parent.mkdir(parents=True, exist_ok=True)
    arguments.output.write_text(json.dumps(bom, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    print(f"{arguments.output}: {len(info.deps)} modules of {name} {arguments.version}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
