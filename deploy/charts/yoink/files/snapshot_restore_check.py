#!/usr/bin/env python3
"""The engine's half of a snapshot repository's restore test (the chart's copier.snapshotRepositories restoreTest).

yoink point-files wrote the newest copied point's repository metadata and the files of its smallest index into the
repository directory; a throwaway single-node search engine with a snapshot API of the OpenSearch and Elasticsearch
kind, in the same pod and listening on its loopback only, has that directory as its path.repo. This registers it
read-only, restores the index from the newest snapshot that holds it under a new name, waits for the copy to be green and
counts its documents. It writes its checks into the result file, whose details are counts or short words only, never a
name, a message or a document; yoink point-record records them. It always exits 0 once the result is written: a failed
check is the drill's result, not the step's.

Usage: snapshot_restore_check.py --repository <dir> --result <file> [--url http://127.0.0.1:9200] [--timeout <s>]
"""

from __future__ import annotations

import argparse
import json
import struct
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Any

PREFIX = "drill-"


class CheckError(Exception):
    """A check failed; its message is a short word or a count, never data."""


class Engine:
    """The throwaway engine's REST API."""

    def __init__(self, url: str) -> None:
        self.url = url.rstrip("/")

    def call(self, method: str, path: str, body: object | None = None, timeout: float = 60) -> Any:
        data = None if body is None else json.dumps(body).encode()
        request = urllib.request.Request(  # noqa: S310 - the loopback's URL, from the pod's own arguments
            self.url + path, data=data, method=method, headers={"Content-Type": "application/json"}
        )
        try:
            with urllib.request.urlopen(request, timeout=timeout) as response:  # noqa: S310
                return json.loads(response.read() or b"null")
        except urllib.error.HTTPError as error:
            raise CheckError(f"answered {error.code}") from None
        except (urllib.error.URLError, OSError):
            raise CheckError("unreachable") from None

    def wait(self, deadline: float) -> None:
        while True:
            try:
                self.call("GET", "/_cluster/health", timeout=10)
            except CheckError:
                if time.monotonic() > deadline:
                    raise
                time.sleep(5)
            else:
                return


def require(ok: bool, detail: str) -> None:  # noqa: FBT001 - a condition
    """Fail the current check with detail unless ok."""
    if not ok:
        raise CheckError(detail)


def repository_data(repository: Path) -> dict[str, Any]:
    """The repository's newest generation, index-<n> of index.latest (a big-endian 64-bit number)."""
    latest = (repository / "index.latest").read_bytes()
    if len(latest) != 8:  # noqa: PLR2004 - a long
        raise CheckError("no generation")
    (generation,) = struct.unpack(">q", latest)
    data: dict[str, Any] = json.loads((repository / f"index-{generation}").read_text())
    return data


def restored_index(repository: Path, data: dict[str, Any]) -> tuple[str, str]:
    """The one index whose files were fetched, and the newest snapshot that holds it: (index, snapshot)."""
    fetched = [p.name for p in (repository / "indices").iterdir() if p.is_dir()] if (repository / "indices").is_dir() else []
    if len(fetched) != 1:
        raise CheckError(f"{len(fetched)} indices fetched")
    names = {uuid["uuid"]: uuid["name"] for uuid in data.get("snapshots", [])}
    for name, index in data.get("indices", {}).items():
        if index.get("id") == fetched[0]:
            holding = [names[u] for u in index.get("snapshots", []) if u in names]
            if not holding:
                raise CheckError("no snapshot holds it")
            return name, holding[-1]
    raise CheckError("the index is unknown")


def check(engine: Engine, repository: Path, deadline: float) -> list[dict[str, str]]:
    checks: list[dict[str, str]] = []

    def passed(name: str, detail: str) -> None:
        checks.append({"name": name, "result": "PASS", "detail": detail})

    try:
        data = repository_data(repository)
        index, snapshot = restored_index(repository, data)
        passed("repository", f"{len(data.get('snapshots', []))} snapshots")
        engine.wait(deadline)
        engine.call("PUT", "/_snapshot/drill", {"type": "fs", "settings": {"location": str(repository), "readonly": True}})
        restore = {
            "indices": index,
            "rename_pattern": "(.+)",
            "rename_replacement": PREFIX + "$1",
            "include_global_state": False,
            "include_aliases": False,
            "index_settings": {"index.number_of_replicas": 0},
        }
        path = f"/_snapshot/drill/{urllib.parse.quote(snapshot, safe='')}/_restore?wait_for_completion=true"
        answer = engine.call("POST", path, restore, timeout=900)
        shards = answer.get("snapshot", {}).get("shards", {})
        require(shards.get("failed", 1) == 0 and shards.get("successful", 0) >= 1, f"{shards.get('failed', 'no')} shards failed")
        passed("restore", f"{shards['successful']} shards")
        copy = urllib.parse.quote(PREFIX + index, safe="")
        health = engine.call("GET", f"/_cluster/health/{copy}?wait_for_status=green&timeout=300s", timeout=330)
        require(health.get("status") == "green", str(health.get("status", "no status")))
        passed("health", "green")
        count = int(engine.call("GET", f"/{copy}/_count").get("count", 0))
        require(count >= 1, "0")
        passed("documents", str(count))
    except CheckError as error:
        checks.append(
            {"name": ["repository", "restore", "health", "documents"][len(checks)], "result": "FAIL", "detail": str(error)}
        )
    except (OSError, ValueError, KeyError, TypeError):
        checks.append(
            {"name": ["repository", "restore", "health", "documents"][len(checks)], "result": "FAIL", "detail": "unreadable"}
        )
    return checks


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--repository", type=Path, required=True)
    parser.add_argument("--result", type=Path, required=True)
    parser.add_argument("--url", default="http://127.0.0.1:9200")
    parser.add_argument("--timeout", type=float, default=600, help="how long the engine may take to start, in seconds")
    args = parser.parse_args(argv)
    checks = check(Engine(args.url), args.repository, time.monotonic() + args.timeout)
    args.result.write_text(json.dumps({"checks": checks}))
    for c in checks:
        print(f"{c['name']}: {c['result']} {c['detail']}")  # counts and short words only
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
