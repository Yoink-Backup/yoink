#!/usr/bin/env python3
"""Write the build's CRDs as one plain manifest, crds.yaml: every file controller-gen generated from
internal/api/v1alpha2 into deploy/charts/yoink/files/crds, unchanged, in the order of their names, each its own
document. Whoever applies the CRDs apart from the chart (`kubectl apply --server-side -f crds.yaml`, then the chart with
crds.install off) takes this file of the build they deploy.

The exit code is 1 when the directory holds no CRD, 0 otherwise.

Usage: scripts/bundle_crds.py [--crds <dir>] --output <file>
"""

from __future__ import annotations

import argparse
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
CRDS = ROOT / "deploy" / "charts" / "yoink" / "files" / "crds"


def bundle(crds: Path) -> str:
    """The CRDs of the directory as one stream of YAML documents."""
    documents = []
    for path in sorted(crds.glob("*.yaml")):
        text = path.read_text(encoding="utf-8").removeprefix("---\n")
        documents.append("---\n" + text.rstrip("\n") + "\n")
    return "".join(documents)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("--crds", type=Path, default=CRDS, help="the generated CRDs' directory")
    parser.add_argument("--output", type=Path, required=True, help="the manifest to write")
    args = parser.parse_args(argv)
    manifest = bundle(args.crds)
    if not manifest:
        print(f"no CRD in {args.crds}", file=sys.stderr)
        return 1
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(manifest, encoding="utf-8")
    print(f"{manifest.count(chr(10) + 'kind: CustomResourceDefinition')} CRDs in {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
