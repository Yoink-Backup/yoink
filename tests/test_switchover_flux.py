"""The switchover actions of procedures/switchover/flux (flux.py with kube.py): when a Kustomization counts as ready, the
IDs of its inventory, and the diff gate, which fails on a protected object that releasing the Kustomization would
create anew, recreate or might prune, and lists the rest. An in-memory API server (kube_fake) stands in for the
cluster Flux runs in.

Usage: pytest tests/test_switchover_flux.py"""

from __future__ import annotations

import json
import sys
from typing import TYPE_CHECKING, Any

import pytest

from kube_fake import CORE_RESOURCES, FakeAPI, load_script, serve

if TYPE_CHECKING:
    from collections.abc import Iterator
    from pathlib import Path

flux = load_script("procedures/switchover/flux/flux.py", "switchover_flux")
kube = sys.modules["kube"]

RESOURCES = [
    *CORE_RESOURCES,
    ("kustomize.toolkit.fluxcd.io", "v1", "kustomizations", "Kustomization", True, []),
    ("source.toolkit.fluxcd.io", "v1", "gitrepositories", "GitRepository", True, []),
    ("example.org", "v1", "buckets", "Bucket", False, ["crossplane", "managed"]),
]
READY = [{"type": "Ready", "status": "True", "reason": "ReconciliationSucceeded"}]


@pytest.fixture
def api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Iterator[FakeAPI]:
    monkeypatch.setattr(kube, "SUMMARY", tmp_path / "out/summary.json")
    yield from serve(RESOURCES, tmp_path / "binding")


def summary(tmp_path: Path) -> dict[str, Any]:
    result: dict[str, Any] = json.loads((tmp_path / "out/summary.json").read_text())
    return result


def kustomization(name: str, spec: dict[str, Any], status: dict[str, Any]) -> dict[str, Any]:
    return {
        "apiVersion": "kustomize.toolkit.fluxcd.io/v1",
        "kind": "Kustomization",
        "metadata": {"name": name, "namespace": "flux-system", "generation": 1},
        "spec": {"sourceRef": {"kind": "GitRepository", "name": "config"}} | spec,
        "status": {"observedGeneration": 1} | status,
    }


@pytest.mark.parametrize(
    ("spec", "status", "revision", "want"),
    [
        ({}, {"conditions": READY, "lastAppliedRevision": "main@sha1:abc"}, "abc", None),
        ({"suspend": True}, {"conditions": READY}, "", "suspended"),
        ({}, {"conditions": READY, "observedGeneration": 0}, "", "generation 1 not observed yet"),
        ({}, {"conditions": [{"type": "Ready", "status": "False", "reason": "BuildFailed"}]}, "", "not Ready: BuildFailed"),
        ({}, {"conditions": READY, "lastAppliedRevision": "main@sha1:abc"}, "def", "applied main@sha1:abc, not def"),
    ],
)
def test_a_kustomization_is_ready_for_its_generation_and_revision(
    spec: dict[str, Any], status: dict[str, Any], revision: str, want: str | None
) -> None:
    assert flux.not_ready(kustomization("k", spec, status), revision) == want


def test_await_ready_names_an_absent_kustomization(api: FakeAPI, tmp_path: Path) -> None:
    assert flux.main(["await-ready", "--credentials", str(api.binding), "--name", "absent", "--timeout", "0s"]) == 1
    assert summary(tmp_path)["kustomizations"] == {"flux-system/absent": "no such Kustomization"}


@pytest.mark.parametrize(
    ("entry", "want"),
    [
        ("app_web_apps_Deployment", ("app", "web", "apps", "Deployment")),
        ("_data_example.org_Bucket", ("", "data", "example.org", "Bucket")),
        ("app_my_config__ConfigMap", ("app", "my_config", "", "ConfigMap")),
    ],
)
def test_inventory_ids_name_namespace_name_group_and_kind(entry: str, want: tuple[str, str, str, str]) -> None:
    assert flux.parse_entry(entry) == want


def gate(api: FakeAPI, name: str) -> int:
    args = ["diff-gate", "--credentials", str(api.binding), "--name", name, "--stamp-label", "example.org/run"]
    code: int = flux.main([*args, "--protected-category", "managed", "--protected-kind", "core/PersistentVolume"])
    return code


def source(api: FakeAPI, revision: str) -> None:
    api.store.add(
        {
            "apiVersion": "source.toolkit.fluxcd.io/v1",
            "kind": "GitRepository",
            "metadata": {"name": "config", "namespace": "flux-system"},
            "status": {"artifact": {"revision": revision}},
        }
    )


INVENTORY = {
    "entries": [
        {"id": "_data_example.org_Bucket", "v": "v1"},
        {"id": "_gone_example.org_Bucket", "v": "v1"},
        {"id": "app_carried__ConfigMap", "v": "v1"},
        {"id": "app_plain__ConfigMap", "v": "v1"},
    ]
}


@pytest.fixture
def objects(api: FakeAPI) -> FakeAPI:
    api.store.add({"apiVersion": "example.org/v1", "kind": "Bucket", "metadata": {"name": "data"}})
    api.store.add(
        {
            "apiVersion": "v1",
            "kind": "ConfigMap",
            "metadata": {"name": "carried", "namespace": "app", "labels": {"example.org/run": "r"}},
        }
    )
    api.store.add({"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "plain", "namespace": "app"}})
    return api


def test_a_pending_revision_with_prune_on_blocks_protected_objects(objects: FakeAPI, tmp_path: Path) -> None:
    source(objects, "main@sha1:new")
    objects.store.add(kustomization("stores", {"prune": True}, {"lastAppliedRevision": "main@sha1:old", "inventory": INVENTORY}))
    assert gate(objects, "stores") == 1
    got = summary(tmp_path)
    assert got["blocked"]["flux-system/stores"] == {
        "example.org/Bucket data": "would be pruned, if revision main@sha1:new, not applied yet, drops it, protected by category managed",
        "example.org/Bucket gone": "would be created anew (it is gone), protected by category managed",
        "core/ConfigMap app/carried": "would be pruned, if revision main@sha1:new, not applied yet, drops it, protected by stamped example.org/run",
    }
    assert got["differences"]["flux-system/stores"] == {
        "core/ConfigMap app/plain": "would be pruned, if revision main@sha1:new, not applied yet, drops it",
        "(source)": "revision main@sha1:new is not applied yet",
    }


def test_at_the_applied_revision_only_what_is_gone_is_made_anew(objects: FakeAPI, tmp_path: Path) -> None:
    source(objects, "main@sha1:old")
    objects.store.add(kustomization("stores", {"prune": True}, {"lastAppliedRevision": "main@sha1:old", "inventory": INVENTORY}))
    assert gate(objects, "stores") == 1
    assert list(summary(tmp_path)["blocked"]["flux-system/stores"]) == ["example.org/Bucket gone"]


def test_force_recreates_and_an_empty_inventory_is_safe(objects: FakeAPI, tmp_path: Path) -> None:
    source(objects, "main@sha1:new")
    entries = {"entries": [{"id": "_data_example.org_Bucket", "v": "v1"}]}
    objects.store.add(kustomization("forced", {"prune": False, "force": True}, {"inventory": entries}))
    assert gate(objects, "forced") == 1
    assert "spec.force" in summary(tmp_path)["blocked"]["flux-system/forced"]["example.org/Bucket data"]
    objects.store.add(kustomization("restored", {"prune": True, "suspend": True}, {}))
    assert gate(objects, "restored") == 0
