"""The switchover actions of procedures/switchover/argo-cd (argo_cd.py with kube.py): when an Application counts as synced,
pending prunes, the diff gate's protected classes (kinds, categories, the stamp) and what a sync would destroy or make
anew, and a cluster registered as Argo CD documents declarative clusters, with an undo that takes back exactly what
the run changed. An in-memory API server (kube_fake) stands in for the cluster Argo CD runs in.

Usage: pytest tests/test_switchover_argo_cd.py"""

from __future__ import annotations

import base64
import json
import sys
from typing import TYPE_CHECKING, Any

import pytest

from kube_fake import CORE_RESOURCES, FakeAPI, load_script, serve

if TYPE_CHECKING:
    from collections.abc import Iterator
    from pathlib import Path

argo = load_script("procedures/switchover/argo-cd/argo_cd.py", "switchover_argo_cd")
kube = sys.modules["kube"]

RESOURCES = [
    *CORE_RESOURCES,
    ("argoproj.io", "v1alpha1", "applications", "Application", True, []),
    ("example.org", "v1", "buckets", "Bucket", False, ["crossplane", "managed"]),
]


@pytest.fixture
def api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Iterator[FakeAPI]:
    monkeypatch.setattr(kube, "SUMMARY", tmp_path / "out/summary.json")
    monkeypatch.setattr(kube, "RECORD", tmp_path / "record.json")
    yield from serve(RESOURCES, tmp_path / "binding")


def summary(tmp_path: Path) -> dict[str, Any]:
    result: dict[str, Any] = json.loads((tmp_path / "out/summary.json").read_text())
    return result


def app(name: str, status: dict[str, Any], **spec: Any) -> dict[str, Any]:
    return {
        "apiVersion": "argoproj.io/v1alpha1",
        "kind": "Application",
        "metadata": {"name": name, "namespace": "argocd", "labels": {"tier": "web"}},
        "spec": spec,
        "status": status,
    }


SYNCED = {"sync": {"status": "Synced", "revision": "abc123"}, "health": {"status": "Healthy"}}


@pytest.mark.parametrize(
    ("status", "revision", "want"),
    [
        (SYNCED, "abc", None),
        (SYNCED, "fff", "synced to abc123, not fff"),
        (SYNCED | {"health": {"status": "Degraded"}}, "", "health Degraded"),
        (SYNCED | {"operationState": {"phase": "Running"}}, "", "an operation is running"),
        ({"sync": {"status": "OutOfSync"}}, "", "sync status OutOfSync"),
    ],
)
def test_an_application_is_synced_at_its_revision_healthy_and_idle(
    status: dict[str, Any], revision: str, want: str | None
) -> None:
    assert argo.app_state(app("a", status), revision, "Healthy") == want


def test_await_synced_fails_at_once_on_a_pending_prune(api: FakeAPI, tmp_path: Path) -> None:
    prune = {"version": "v1", "kind": "ConfigMap", "namespace": "app", "name": "old", "requiresPruning": True}
    api.store.add(app("web", SYNCED | {"resources": [prune]}))
    base = ["await-synced", "--credentials", str(api.binding), "--selector", "tier=web"]
    assert argo.main([*base, "--timeout", "0s"]) == 0
    assert argo.main([*base, "--fail-on", "pendingPrune", "--timeout", "1h"]) == 1
    assert summary(tmp_path)["pendingPrune"] == {"web": ["core/ConfigMap app/old"]}


def test_await_synced_names_an_absent_application(api: FakeAPI, tmp_path: Path) -> None:
    assert argo.main(["await-synced", "--credentials", str(api.binding), "--application", "absent", "--timeout", "0s"]) == 1
    assert summary(tmp_path)["applications"] == {"absent": "no such Application"}


def gate(api: FakeAPI, *names: str) -> int:
    code: int = argo.main(
        [
            "diff-gate",
            "--credentials",
            str(api.binding),
            "--application",
            *names,
            "--stamp-label",
            "example.org/run",
            "--protected-category",
            "managed",
            "--protected-kind",
            "core/PersistentVolume",
        ]
    )
    return code


def test_the_diff_gate_blocks_what_a_sync_would_destroy_in_the_protected_classes(api: FakeAPI, tmp_path: Path) -> None:
    api.store.add(
        {
            "apiVersion": "v1",
            "kind": "ConfigMap",
            "metadata": {"name": "carried", "namespace": "app", "labels": {"example.org/run": "r1"}},
        }
    )
    api.store.add(
        {
            "apiVersion": "v1",
            "kind": "ConfigMap",
            "metadata": {
                "name": "replaced",
                "namespace": "app",
                "annotations": {"argocd.argoproj.io/sync-options": "Replace=true"},
            },
        }
    )
    resources = [
        {"group": "example.org", "kind": "Bucket", "name": "data", "status": "OutOfSync", "health": {"status": "Missing"}},
        {"kind": "PersistentVolume", "name": "pv-1", "status": "Synced", "requiresPruning": True},
        {"kind": "ConfigMap", "namespace": "app", "name": "carried", "status": "OutOfSync", "requiresPruning": True},
        {"kind": "ConfigMap", "namespace": "app", "name": "replaced", "status": "OutOfSync"},
        {"kind": "ConfigMap", "namespace": "app", "name": "plain", "status": "OutOfSync", "requiresPruning": True},
        {
            "group": "apps",
            "kind": "Deployment",
            "namespace": "app",
            "name": "web",
            "status": "OutOfSync",
            "health": {"status": "Healthy"},
        },
        {"group": "example.org", "kind": "Bucket", "name": "synced", "status": "Synced"},
    ]
    api.store.add(app("stores", {"resources": resources}))
    assert gate(api, "stores") == 1
    got = summary(tmp_path)
    assert got["blocked"] == {
        "stores": {
            "example.org/Bucket data": "would be created anew, protected by category managed",
            "core/PersistentVolume pv-1": "would be pruned, protected by kind core/PersistentVolume",
            "core/ConfigMap app/carried": "would be pruned, protected by stamped example.org/run",
        }
    }
    assert got["differences"] == {
        "stores": {
            "core/ConfigMap app/replaced": "would be recreated (Replace or Force)",
            "core/ConfigMap app/plain": "would be pruned",
            "apps/Deployment app/web": "out of sync",
        }
    }


def test_the_diff_gate_honours_an_applications_replace_option(api: FakeAPI, tmp_path: Path) -> None:
    resources = [
        {"group": "example.org", "kind": "Bucket", "name": "data", "status": "OutOfSync", "health": {"status": "Healthy"}}
    ]
    api.store.add(app("forced", {"resources": resources}, syncPolicy={"syncOptions": ["Replace=true"]}))
    assert gate(api, "forced") == 1
    assert summary(tmp_path)["blocked"]["forced"] == {
        "example.org/Bucket data": "would be recreated (Replace or Force), protected by category managed"
    }
    api.store.add(app("clean", SYNCED))
    assert gate(api, "clean") == 0


@pytest.fixture
def target(tmp_path: Path) -> Path:
    d = tmp_path / "target"
    d.mkdir()
    (d / "server").write_text("https://api.target.example.org:6443\n")
    (d / "token").write_text("target-token\n")
    (d / "ca.crt").write_text("target CA\n")
    return d


def register(api: FakeAPI, target: Path, mode: str) -> int:
    code: int = argo.main(
        [
            "register-cluster",
            mode,
            "--credentials",
            str(api.binding),
            "--cluster",
            str(target),
            "--name",
            "target",
            "--label",
            "stage=dr",
        ]
    )
    return code


def decoded(secret: dict[str, Any]) -> dict[str, str]:
    return {k: base64.b64decode(v).decode() for k, v in secret["data"].items()}


def test_a_cluster_is_registered_as_a_declarative_cluster_secret(api: FakeAPI, target: Path, tmp_path: Path) -> None:
    assert register(api, target, "check") == 1
    assert register(api, target, "run") == 0
    secret = api.store.get("", "secrets", "argocd", "cluster-target")
    assert secret is not None
    assert secret["metadata"]["labels"] == {"argocd.argoproj.io/secret-type": "cluster", "stage": "dr"}
    data = decoded(secret)
    assert data["name"] == "target"
    assert data["server"] == "https://api.target.example.org:6443"
    assert json.loads(data["config"]) == {
        "bearerToken": "target-token",
        "tlsClientConfig": {"caData": base64.b64encode(b"target CA\n").decode()},
    }
    assert "target-token" not in (tmp_path / "out/summary.json").read_text()
    assert register(api, target, "run") == 0
    assert register(api, target, "check") == 0
    assert register(api, target, "undo") == 0
    assert api.store.get("", "secrets", "argocd", "cluster-target") is None


def test_registering_over_a_secret_puts_it_back_on_undo(api: FakeAPI, target: Path) -> None:
    api.store.add(
        {
            "apiVersion": "v1",
            "kind": "Secret",
            "metadata": {"name": "cluster-target", "namespace": "argocd"},
            "data": {"name": "b2xk"},
        }
    )
    assert register(api, target, "run") == 0
    assert register(api, target, "undo") == 0
    secret = api.store.get("", "secrets", "argocd", "cluster-target")
    assert secret is not None
    assert secret["data"] == {"name": "b2xk"}


def test_registering_refuses_a_secret_a_configuration_manager_tracks(api: FakeAPI, target: Path, tmp_path: Path) -> None:
    tracked = {"argocd.argoproj.io/tracking-id": "hub:/Secret:argocd/cluster-target"}
    api.store.add(
        {
            "apiVersion": "v1",
            "kind": "Secret",
            "metadata": {"name": "cluster-target", "namespace": "argocd", "annotations": tracked},
        }
    )
    assert register(api, target, "run") == 1
    assert summary(tmp_path)["trackedBy"] == ["argocd.argoproj.io/tracking-id"]
    assert not (tmp_path / "record.json").exists()


def test_register_cluster_refuses_a_token_that_expires(api: FakeAPI, target: Path) -> None:
    (target / "expires").write_text("2027-01-14T09:20:00Z")
    with pytest.raises(SystemExit, match="lasting token"):
        register(api, target, "run")
