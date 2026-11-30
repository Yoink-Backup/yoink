"""The switchover actions of procedures/switchover/crossplane (crossplane.py with kube.py): selections by category or
resource, readiness, the external names the gates compare, and the observe check, which fails on an object that is not
Synced, bound another name, is new or gone, or whose provider started or recorded a create. An in-memory API server
(kube_fake) stands in for the cluster.

Usage: pytest tests/test_switchover_crossplane.py"""

from __future__ import annotations

import json
import sys
from typing import TYPE_CHECKING, Any

import pytest

from kube_fake import CORE_RESOURCES, FakeAPI, load_script, serve

if TYPE_CHECKING:
    from collections.abc import Iterator
    from pathlib import Path

xp = load_script("procedures/switchover/crossplane/crossplane.py", "switchover_crossplane")
kube = sys.modules["kube"]

RESOURCES = [
    *CORE_RESOURCES,
    ("example.org", "v1", "buckets", "Bucket", False, ["crossplane", "managed"]),
    ("example.org", "v1", "databases", "Database", True, ["crossplane", "managed"]),
    ("example.org", "v1", "stores", "Store", False, ["crossplane", "composite"]),
]
READY = {"conditions": [{"type": "Synced", "status": "True"}, {"type": "Ready", "status": "True"}]}


@pytest.fixture
def api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Iterator[FakeAPI]:
    monkeypatch.setattr(kube, "SUMMARY", tmp_path / "out/summary.json")
    monkeypatch.setattr(xp, "NAMES", tmp_path / "out/external-names.json")
    yield from serve(RESOURCES, tmp_path / "binding")


def summary(tmp_path: Path) -> dict[str, Any]:
    result: dict[str, Any] = json.loads((tmp_path / "out/summary.json").read_text())
    return result


def managed(api: FakeAPI, kind: str, name: str, external: str, status: dict[str, Any], namespace: str = "") -> None:
    meta: dict[str, Any] = {"name": name, "annotations": {"crossplane.io/external-name": external}}
    if namespace:
        meta["namespace"] = namespace
    api.store.add({"apiVersion": "example.org/v1", "kind": kind, "metadata": meta, "status": status})


def run(api: FakeAPI, *args: str) -> int:
    code: int = xp.main([args[0], "--credentials", str(api.binding), *args[1:]])
    return code


def test_await_ready_selects_the_managed_category_and_waits_for_synced_and_ready(api: FakeAPI, tmp_path: Path) -> None:
    managed(api, "Bucket", "data", "b-1", READY)
    managed(
        api,
        "Database",
        "db",
        "d-1",
        {"conditions": [{"type": "Synced", "status": "True"}, {"type": "Ready", "status": "False", "reason": "Creating"}]},
        "app",
    )
    managed(api, "Store", "store", "", {})  # a composite: not of the default category
    assert run(api, "await-ready", "--timeout", "0s") == 1
    assert summary(tmp_path)["objects"] == {
        "example.org/Bucket data": "ready",
        "example.org/Database app/db": "not Ready: Creating",
    }
    assert run(api, "await-ready", "--resource", "example.org/buckets", "--timeout", "0s") == 0


def test_external_names_are_written_for_the_gates(api: FakeAPI, tmp_path: Path) -> None:
    managed(api, "Bucket", "data", "b-1", READY)
    api.store.add({"apiVersion": "example.org/v1", "kind": "Bucket", "metadata": {"name": "unnamed"}})
    assert run(api, "external-names") == 0
    names = json.loads((tmp_path / "out/external-names.json").read_text())
    assert names == {"example.org/Bucket data": "b-1", "example.org/Bucket unnamed": None}
    assert summary(tmp_path)["unnamed"] == ["example.org/Bucket unnamed"]


def test_the_observe_check_passes_when_nothing_was_made_anew(api: FakeAPI) -> None:
    managed(api, "Bucket", "data", "b-1", READY)
    assert run(api, "observe-check", "--expected", json.dumps({"example.org/Bucket data": "b-1"})) == 0


def test_the_observe_check_fails_on_every_sign_of_a_create(api: FakeAPI, tmp_path: Path) -> None:
    managed(api, "Bucket", "renamed", "b-2", READY)
    managed(api, "Bucket", "pending", "b-3", READY)
    pending = api.store.get("example.org", "buckets", "", "pending")
    assert pending is not None
    pending["metadata"]["annotations"]["crossplane.io/external-create-pending"] = "2026-01-01T00:00:00Z"
    managed(api, "Bucket", "created", "b-4", READY)
    api.store.add(
        {
            "apiVersion": "v1",
            "kind": "Event",
            "metadata": {"name": "e", "namespace": "default"},
            "reason": "CreatedExternalResource",
            "involvedObject": {"kind": "Bucket", "name": "created"},
        }
    )
    managed(api, "Bucket", "unsynced", "b-5", {"conditions": [{"type": "Synced", "status": "False", "reason": "ReconcileError"}]})
    managed(api, "Bucket", "new", "b-6", READY)
    expected = {
        f"example.org/Bucket {n}": f"b-{i}" for i, n in enumerate(["", "", "renamed", "pending", "created", "unsynced"]) if n
    }
    expected["example.org/Bucket renamed"] = "b-1"
    expected["example.org/Bucket gone"] = "b-0"
    assert run(api, "observe-check", "--expected", json.dumps(expected)) == 1
    got = summary(tmp_path)
    assert got["missing"] == ["example.org/Bucket gone"]
    problems = got["problems"]
    assert problems["example.org/Bucket renamed"] == ["external name 'b-2', expected 'b-1'"]
    assert problems["example.org/Bucket pending"] == [
        "annotation crossplane.io/external-create-pending: its provider started a create"
    ]
    assert problems["example.org/Bucket created"] == ["an event says its provider created an external resource"]
    assert problems["example.org/Bucket unsynced"] == ["not Synced: ReconcileError"]
    assert problems["example.org/Bucket new"] == ["not in the expected list: a new object"]


def test_the_expected_list_is_a_json_object(api: FakeAPI) -> None:
    with pytest.raises(SystemExit, match="JSON object"):
        run(api, "observe-check", "--expected", "[]")
