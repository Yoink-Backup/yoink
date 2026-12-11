"""The switchover actions of procedures/switchover/argo-cd (argo_cd.py with kube.py): when an Application counts as synced,
pending prunes, the diff gate's protected classes (kinds, categories, the stamp) and what a sync would destroy or make
anew, and a cluster registered as Argo CD documents declarative clusters, with an undo that takes back exactly what
the run changed. An in-memory API server (kube_fake) stands in for the cluster Argo CD runs in.

Usage: pytest tests/test_switchover_argo_cd.py"""

from __future__ import annotations

import base64
import json
import sys
import threading
import time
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
    # a finished hook stays until its delete policy removes it: Argo CD flags it but never prunes it
    hook = {"group": "batch", "kind": "Job", "namespace": "app", "name": "seed", "requiresPruning": True, "hook": True}
    api.store.add(app("web", SYNCED | {"resources": [prune, hook]}))
    api.store.add(app("hooked", SYNCED | {"resources": [hook]}))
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
        {"kind": "PersistentVolume", "name": "pv-hook", "status": "Synced", "requiresPruning": True, "hook": True},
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


def held(name: str, namespace: str, status: dict[str, Any]) -> dict[str, Any]:
    """An Application of a namespace, with its own sync options and retry."""
    return app(
        name,
        status,
        destination={"server": "https://kubernetes.default.svc", "namespace": namespace},
        syncPolicy={"automated": {"prune": True}, "syncOptions": ["ServerSideApply=true"], "retry": {"limit": 5}},
    )


FAILED = {"sync": {"status": "OutOfSync"}, "health": {"status": "Missing"}, "operationState": {"phase": "Failed"}}


def test_await_synced_leaves_out_the_applications_of_held_namespaces(api: FakeAPI) -> None:
    api.store.add(held("web", "web", SYNCED))
    api.store.add(held("shop", "shop", FAILED))
    base = ["await-synced", "--credentials", str(api.binding), "--timeout", "0s"]
    assert argo.main(base) == 1
    assert argo.main([*base, "--except-namespace", "shop"]) == 0


def controller(
    api: FakeAPI, outcome: dict[str, Any] | list[dict[str, Any]], seen: list[dict[str, Any]], delay: float = 0
) -> threading.Thread:
    """Argo CD's controller for the test: delay after an Application's operation is requested it takes it, records it,
    runs it and ends it with outcome, keeping the operation in status.operationState as Argo CD does. Given a list of
    outcomes, it runs that many operations, one after the other, each ending with the next outcome."""
    outcomes = outcome if isinstance(outcome, list) else [outcome]

    def run() -> None:
        deadline = time.monotonic() + 10
        while outcomes and time.monotonic() < deadline:
            for key in list(api.store.objects):
                if key[1] == "applications" and api.store.objects[key].get("operation"):
                    time.sleep(delay)
                    obj = api.store.objects[key]
                    seen.append(obj | {"metadata": obj["metadata"]})
                    operation = obj["operation"]
                    taken = {k: v for k, v in obj.items() if k != "operation"}
                    status = taken.get("status") or {}
                    running = {"operation": operation, "phase": "Running", "startedAt": "2026-12-08T10:00:00Z"}
                    api.store.add(taken | {"status": status | {"operationState": running}})
                    time.sleep(0.2)
                    end = outcomes.pop(0)
                    ended = running | {"phase": "Succeeded", "finishedAt": "2026-12-08T10:00:01Z"} | end.get("operationState", {})
                    api.store.add(taken | {"status": end | {"operationState": ended}})
                    break
            time.sleep(0.02)

    thread = threading.Thread(target=run, daemon=True)
    thread.start()
    return thread


def test_sync_requests_a_sync_of_the_held_namespaces_with_each_applications_own_options(
    api: FakeAPI, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(argo, "POLL", 0.05)
    api.store.add(held("shop", "shop", FAILED))
    api.store.add(held("web", "web", {"sync": {"status": "OutOfSync"}}))
    seen: list[dict[str, Any]] = []
    thread = controller(api, SYNCED, seen)
    assert argo.main(["sync", "--credentials", str(api.binding), "--destination-namespace", "shop", "--timeout", "10s"]) == 0
    thread.join()
    assert [s["metadata"]["name"] for s in seen] == ["shop"]
    operation = seen[0]["operation"]
    assert operation["sync"]["syncOptions"] == ["ServerSideApply=true"]
    assert operation["sync"]["prune"] is True
    assert operation["retry"] == {"limit": 5}
    assert operation["initiatedBy"]["username"]
    assert "operation" not in (api.store.get("argoproj.io", "applications", "argocd", "web") or {})


def test_sync_of_synced_applications_requests_nothing(api: FakeAPI) -> None:
    api.store.add(held("shop", "shop", SYNCED))
    assert argo.main(["sync", "--credentials", str(api.binding), "--destination-namespace", "shop", "--timeout", "0s"]) == 0
    assert "operation" not in (api.store.get("argoproj.io", "applications", "argocd", "shop") or {})
    assert not any(c.startswith("PATCH") for c in api.store.calls)


def test_sync_fails_when_the_requested_sync_fails(api: FakeAPI, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(argo, "POLL", 0.05)
    api.store.add(held("shop", "shop", FAILED))
    thread = controller(api, FAILED | {"operationState": {"phase": "Failed", "message": "refused"}}, [])
    started = time.monotonic()
    sync = ["sync", "--credentials", str(api.binding), "--destination-namespace", "shop", "--attempts", "1"]
    assert argo.main([*sync, "--timeout", "1h"]) == 1
    thread.join()
    assert time.monotonic() - started < 10
    assert "refused" in summary(tmp_path)["applications"]["shop"]


def test_await_synced_fails_at_once_on_an_out_of_sync_application(api: FakeAPI, tmp_path: Path) -> None:
    api.store.add(held("web", "web", SYNCED))
    api.store.add(held("drifted", "shop", {"sync": {"status": "OutOfSync"}, "health": {"status": "Healthy"}}))
    base = ["await-synced", "--credentials", str(api.binding)]
    started = time.monotonic()
    assert argo.main([*base, "--fail-on", "pendingPrune", "outOfSync", "--timeout", "1h"]) == 1
    assert time.monotonic() - started < 10
    assert summary(tmp_path)["outOfSync"] == ["drifted"]
    # without it the step waits for the Application to sync (here: its timeout)
    assert argo.main([*base, "--timeout", "0s"]) == 1
    assert "outOfSync" not in summary(tmp_path)
    # an excepted namespace's Application is not looked at, and Synced ones pass
    assert argo.main([*base, "--fail-on", "outOfSync", "--except-namespace", "shop", "--timeout", "1h"]) == 0


def test_an_application_whose_sync_runs_is_no_drift_and_is_waited_for(api: FakeAPI, tmp_path: Path) -> None:
    """An OutOfSync Application whose sync operation runs is rolling out a change of its source, not drifting from it
    (an exercise's precheck met a release rolling out that had nothing to do with the restore): --fail-on outOfSync
    waits for it like any Application that is not synced yet, and its timeout still ends the wait."""
    api.store.add(held("web", "web", SYNCED))
    api.store.add(
        held(
            "rolling",
            "edge",
            {"sync": {"status": "OutOfSync"}, "health": {"status": "Healthy"}, "operationState": {"phase": "Running"}},
        )
    )
    base = ["await-synced", "--credentials", str(api.binding)]
    assert argo.main([*base, "--fail-on", "outOfSync", "--timeout", "0s"]) == 1
    got = summary(tmp_path)
    assert "outOfSync" not in got
    assert got["applications"]["rolling"] == "an operation is running"


def test_sync_does_not_count_a_state_from_before_its_request(
    api: FakeAPI, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A synced and healthy Application whose last operation failed is synced again; until that sync has run, the
    Application's Synced status and the earlier operation's state are no answer."""
    monkeypatch.setattr(argo, "POLL", 0.05)
    api.store.add(held("shop", "shop", SYNCED | {"operationState": {"phase": "Failed", "message": "earlier"}}))
    assert argo.main(["sync", "--credentials", str(api.binding), "--destination-namespace", "shop", "--timeout", "1s"]) == 1
    assert summary(tmp_path)["applications"]["shop"] == "the requested sync has not run yet"


def test_sync_waits_past_an_earlier_succeeded_operation(api: FakeAPI, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    """An earlier operation's Succeeded and a Synced status that a refresh writes before the requested sync runs do not
    end the wait: only the requested operation does, once it has finished."""
    monkeypatch.setattr(argo, "POLL", 0.05)
    earlier = {"operation": {"initiatedBy": {"automated": True}}, "phase": "Succeeded", "startedAt": "2026-12-07T10:00:00Z"}
    api.store.add(
        held("shop", "shop", {"sync": {"status": "OutOfSync"}, "health": {"status": "Healthy"}, "operationState": earlier})
    )

    def refresh() -> None:
        # Argo CD's refresh finds the live state matching before the controller takes the operation
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            obj = api.store.get("argoproj.io", "applications", "argocd", "shop") or {}
            if obj.get("operation"):
                api.store.add(obj | {"status": SYNCED | {"operationState": earlier}})
                return
            time.sleep(0.01)

    refresher = threading.Thread(target=refresh, daemon=True)
    refresher.start()
    seen: list[dict[str, Any]] = []
    thread = controller(api, SYNCED, seen, delay=0.5)
    assert argo.main(["sync", "--credentials", str(api.binding), "--destination-namespace", "shop", "--timeout", "10s"]) == 0
    # the action returned only once the controller had run the requested operation to its end
    after = api.store.get("argoproj.io", "applications", "argocd", "shop") or {}
    assert "operation" not in after
    assert after["status"]["operationState"]["phase"] == "Succeeded"
    refresher.join()
    thread.join()
    assert [s["metadata"]["name"] for s in seen] == ["shop"]
    assert summary(tmp_path)["applications"] == {"shop": "synced"}


def test_sync_fails_on_its_own_failed_operation_not_an_earlier_one(
    api: FakeAPI, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The requested operation's own failure fails the action, even when it reads like the earlier one."""
    monkeypatch.setattr(argo, "POLL", 0.05)
    api.store.add(held("shop", "shop", FAILED))
    thread = controller(api, FAILED, [])
    sync = ["sync", "--credentials", str(api.binding), "--destination-namespace", "shop", "--attempts", "1"]
    assert argo.main([*sync, "--timeout", "10s"]) == 1
    thread.join()
    assert summary(tmp_path)["applications"]["shop"].startswith("the requested sync failed")


def sync_shop(api: FakeAPI, *extra: str) -> int:
    code: int = argo.main(["sync", "--credentials", str(api.binding), "--destination-namespace", "shop", *extra])
    return code


def test_sync_requests_again_when_its_requested_sync_failed(
    api: FakeAPI, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A requested sync that fails on something passing (an admission webhook that did not answer in time) is
    requested again, up to --attempts syncs in all: Argo CD's automated sync does not retry a revision whose sync
    failed, so nothing else would."""
    monkeypatch.setattr(argo, "POLL", 0.05)
    monkeypatch.setattr(argo, "RESYNC_PAUSE", 0)
    api.store.add(held("shop", "shop", FAILED))
    timeout = FAILED | {"operationState": {"phase": "Failed", "message": "failed calling webhook: context deadline exceeded"}}
    seen: list[dict[str, Any]] = []
    thread = controller(api, [timeout, SYNCED], seen)
    assert sync_shop(api, "--attempts", "3", "--timeout", "10s") == 0
    thread.join()
    assert len(seen) == 2
    got = summary(tmp_path)
    assert got["applications"] == {"shop": "synced"}
    assert got["attempts"] == {"shop": 2}


def test_sync_gives_up_after_its_attempts_and_says_why(api: FakeAPI, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(argo, "POLL", 0.05)
    monkeypatch.setattr(argo, "RESYNC_PAUSE", 0)
    api.store.add(held("shop", "shop", FAILED))
    refused = FAILED | {"operationState": {"phase": "Failed", "message": "refused"}}
    seen: list[dict[str, Any]] = []
    thread = controller(api, [refused, refused], seen)
    started = time.monotonic()
    assert sync_shop(api, "--attempts", "2", "--timeout", "1h") == 1
    thread.join()
    assert time.monotonic() - started < 10
    assert len(seen) == 2
    got = summary(tmp_path)
    assert got["gaveUp"]["shop"] == "2 requested syncs failed, the last: refused"


@pytest.mark.parametrize("message", ["one or more objects failed to apply", "Operation terminated"])
def test_sync_syncs_an_application_whose_last_operation_failed_or_was_terminated(
    api: FakeAPI, tmp_path: Path, monkeypatch: pytest.MonkeyPatch, message: str
) -> None:
    """Argo CD ends a terminated operation as Failed with the message Operation terminated; automated sync starts no
    other of the same revision, so the action does."""
    monkeypatch.setattr(argo, "POLL", 0.05)
    last = {"operation": {"sync": {"revision": "new"}}, "phase": "Failed", "message": message}
    status = {"sync": {"status": "OutOfSync", "revision": "new"}, "health": {"status": "Progressing"}, "operationState": last}
    api.store.add(held("shop", "shop", status))
    seen: list[dict[str, Any]] = []
    thread = controller(api, SYNCED, seen)
    assert sync_shop(api, "--timeout", "10s") == 0
    thread.join()
    assert len(seen) == 1
    assert summary(tmp_path)["applications"] == {"shop": "synced"}


def terminator(api: FakeAPI) -> threading.Thread:
    """Argo CD's controller ending an operation a client asked it to terminate (status.operationState.phase
    Terminating, as argocd app terminate-op sets it): Failed, Operation terminated, and no operation any more."""

    def run() -> None:
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            obj = api.store.get("argoproj.io", "applications", "argocd", "shop") or {}
            state = (obj.get("status") or {}).get("operationState") or {}
            if state.get("phase") == "Terminating":
                ended = state | {"phase": "Failed", "message": "Operation terminated"}
                api.store.add(
                    {k: v for k, v in obj.items() if k != "operation"} | {"status": obj["status"] | {"operationState": ended}}
                )
                return
            time.sleep(0.02)

    thread = threading.Thread(target=run, daemon=True)
    thread.start()
    return thread


def stuck(revision: str, started: str) -> dict[str, Any]:
    """An Application whose automated sync of revision retries since started (a hold refused its workloads) while
    Argo CD's target is the revision new."""
    operation = {"initiatedBy": {"automated": True}, "sync": {"revision": revision}, "retry": {"limit": -1}}
    state = {"operation": operation, "phase": "Running", "startedAt": started}
    obj = held(
        "shop",
        "shop",
        {"sync": {"status": "OutOfSync", "revision": "new"}, "health": {"status": "Degraded"}, "operationState": state},
    )
    return obj | {"operation": operation}


def test_sync_terminates_an_operation_of_an_older_revision_that_runs_too_long(
    api: FakeAPI, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """An operation that retries an older revision for longer than --stale-after (the hold's retry loop) keeps Argo CD
    from syncing the revision it now targets: the action terminates it, once, and syncs the Application."""
    monkeypatch.setattr(argo, "POLL", 0.05)
    api.store.add(stuck("old", "2020-01-01T00:00:00Z"))
    ending = terminator(api)
    seen: list[dict[str, Any]] = []
    thread = controller(api, SYNCED, seen, delay=0.3)
    assert sync_shop(api, "--stale-after", "10m", "--timeout", "10s") == 0
    ending.join()
    thread.join()
    got = summary(tmp_path)
    assert got["applications"] == {"shop": "synced"}
    assert got["terminated"] == {"shop": "an operation of old, running since 2020-01-01T00:00:00Z, while Argo CD targets new"}
    assert [s["operation"]["info"][0]["name"] for s in seen] == [argo.REQUEST_INFO]


def test_sync_leaves_a_replacement_operation_running(api: FakeAPI, monkeypatch: pytest.MonkeyPatch) -> None:
    api.store.add(stuck("old", "2020-01-01T00:00:00Z"))
    client = kube.API.from_binding(str(api.binding))
    request = client.request
    patches = 0

    def replace_before_patch(method: str, *args: Any, **kwargs: Any) -> Any:
        nonlocal patches
        if method == "PATCH":
            patches += 1
            if patches == 1:
                api.store.add(stuck("new", "2020-01-01T00:00:00Z"))
        return request(method, *args, **kwargs)

    monkeypatch.setattr(client, "request", replace_before_patch)
    args = argo.command_line().parse_args(["sync", "--credentials", str(api.binding), "--application", "shop"])
    sync = argo.Sync(client, args)

    sync.look()
    obj = api.store.get("argoproj.io", "applications", "argocd", "shop")
    assert obj is not None
    assert obj["status"]["operationState"]["phase"] == "Running"
    assert obj["status"]["operationState"]["operation"]["sync"]["revision"] == "new"
    assert not sync.tracked["shop"].terminated

    sync.look()
    assert patches == 1


@pytest.mark.parametrize(
    ("revision", "started"),
    [("new", "2020-01-01T00:00:00Z"), ("old", "2999-01-01T00:00:00Z")],
    ids=["of the target revision", "not running long"],
)
def test_sync_waits_for_an_operation_of_the_target_revision_or_a_recent_one(
    api: FakeAPI, tmp_path: Path, monkeypatch: pytest.MonkeyPatch, revision: str, started: str
) -> None:
    monkeypatch.setattr(argo, "POLL", 0.05)
    api.store.add(stuck(revision, started))
    assert sync_shop(api, "--stale-after", "10m", "--timeout", "1s") == 1
    obj = api.store.get("argoproj.io", "applications", "argocd", "shop") or {}
    assert obj["status"]["operationState"]["phase"] == "Running"
    assert "terminated" not in summary(tmp_path)
    assert not any(c.startswith("PATCH") for c in api.store.calls)


def test_sync_does_not_wait_for_a_request_another_sync_replaced(
    api: FakeAPI, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A person's sync that replaces the requested operation before Argo CD took it (both set operation) leaves the
    request unrun for good: once no operation is set or runs, the Application counts by its own state again."""
    monkeypatch.setattr(argo, "POLL", 0.05)
    api.store.add(held("shop", "shop", FAILED))

    def person() -> None:
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            obj = api.store.get("argoproj.io", "applications", "argocd", "shop") or {}
            if obj.get("operation"):
                theirs = {"initiatedBy": {"username": "admin"}, "sync": {"revision": "new", "prune": True}}
                api.store.add(obj | {"operation": theirs})
                return
            time.sleep(0.01)

    replacing = threading.Thread(target=person, daemon=True)
    replacing.start()
    seen: list[dict[str, Any]] = []
    thread = controller(api, SYNCED, seen, delay=0.2)
    assert sync_shop(api, "--timeout", "10s") == 0
    replacing.join()
    thread.join()
    assert [s["operation"]["initiatedBy"] for s in seen] == [{"username": "admin"}]
    assert summary(tmp_path)["applications"] == {"shop": "synced"}


def test_a_repeated_registration_keeps_the_first_record(api: FakeAPI, target: Path) -> None:
    """A run repeated after the binding's token changed finds the Secret the first run made: its record still says there
    was none before, so the undo deletes the Secret instead of putting the first run's back."""
    assert register(api, target, "run") == 0
    (target / "token").write_text("renewed-token\n")
    assert register(api, target, "run") == 0
    secret = api.store.get("", "secrets", "argocd", "cluster-target")
    assert secret is not None
    assert json.loads(decoded(secret)["config"])["bearerToken"] == "renewed-token"
    assert register(api, target, "undo") == 0
    assert api.store.get("", "secrets", "argocd", "cluster-target") is None


def test_a_repeated_registration_over_a_secret_puts_back_the_original(api: FakeAPI, target: Path) -> None:
    api.store.add(
        {
            "apiVersion": "v1",
            "kind": "Secret",
            "metadata": {"name": "cluster-target", "namespace": "argocd"},
            "data": {"name": "b2xk"},
        }
    )
    assert register(api, target, "run") == 0
    (target / "token").write_text("renewed-token\n")
    assert register(api, target, "run") == 0
    assert register(api, target, "undo") == 0
    secret = api.store.get("", "secrets", "argocd", "cluster-target")
    assert secret is not None
    assert secret["data"] == {"name": "b2xk"}


def test_a_run_after_an_undo_records_anew(api: FakeAPI, target: Path) -> None:
    """Once undone, the earlier record no longer describes the Secret: a Secret made since is what a new run's undo puts
    back."""
    assert register(api, target, "run") == 0
    assert register(api, target, "undo") == 0
    api.store.add(
        {
            "apiVersion": "v1",
            "kind": "Secret",
            "metadata": {"name": "cluster-target", "namespace": "argocd"},
            "data": {"name": "bmV3"},
        }
    )
    assert register(api, target, "run") == 0
    assert register(api, target, "undo") == 0
    secret = api.store.get("", "secrets", "argocd", "cluster-target")
    assert secret is not None
    assert secret["data"] == {"name": "bmV3"}


def test_a_partly_failed_repeated_registration_keeps_the_first_record(
    api: FakeAPI, target: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A repeated run whose write of the Secret fails leaves the first run's Secret: a later run still keeps the first
    run's record, and the undo deletes the Secret."""
    assert register(api, target, "run") == 0
    (target / "token").write_text("renewed-token\n")
    request = kube.API.request

    def refusing(self: Any, method: str, path: str, *args: Any, **kwargs: Any) -> Any:
        if method == "PUT":
            raise kube.APIError(500, "the API server failed")
        return request(self, method, path, *args, **kwargs)

    with monkeypatch.context() as m:
        m.setattr(kube.API, "request", refusing)
        with pytest.raises(kube.APIError):
            register(api, target, "run")
    assert register(api, target, "run") == 0
    assert register(api, target, "undo") == 0
    assert api.store.get("", "secrets", "argocd", "cluster-target") is None
