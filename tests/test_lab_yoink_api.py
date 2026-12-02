"""The kind lab of the archive API (`yoink api`): the archive API server in a real cluster behind its APIService, so the parts a unit test
cannot hold are tested against a real API server: the front proxy's delegated authentication, SubjectAccessReview with
the caller's identity, kubectl's discovery and tables, the namespace controller's deletecollection when a
namespace goes, and the recovery points read from two repositories with the server's own ServiceAccount asking whether
their DataSets exist. It builds the program's image and the fake object storage's with podman, starts a kind cluster from kind's node image (Docker Hub or DOCKER_HUB_MIRROR's copy)
image and removes it again. It takes some minutes, so it runs only with YOINK_KIND_LAB=1 (needs kind, podman, kubectl,
go); never in CI. YOINK_KIND_LAB_KEEP=1 retains the cluster for inspection. Use kind get clusters to find its
archive-lab name and kind get kubeconfig --name <name> to retrieve its configuration.
"""

from __future__ import annotations

import base64
import hashlib
import json
import os
import secrets
import subprocess
import time
from pathlib import Path
from typing import TYPE_CHECKING

import pytest

if TYPE_CHECKING:
    from collections.abc import Callable, Iterator

ROOT = Path(__file__).resolve().parent.parent
CLUSTER = f"yoink-archive-lab-{secrets.token_hex(6)}"
# Docker Hub and the Go module proxy, or the hosting's mirrors of them (DOCKER_HUB_MIRROR, GOPROXY and GOSUMDB)
MIRROR = os.environ.get("DOCKER_HUB_MIRROR", "docker.io")
NODE = f"{MIRROR}/{(ROOT / 'tests/lab/kind-node.txt').read_text(encoding='utf-8').strip()}"
PROXY = {
    "DOCKER_HUB_MIRROR": MIRROR,
    "GOPROXY": os.environ.get("GOPROXY", "https://proxy.golang.org"),
    "GOSUMDB": os.environ.get("GOSUMDB", "sum.golang.org"),
}
CONTEXT = f"kind-{CLUSTER}"
COORDINATOR = "system:serviceaccount:yoink-lab:yoink-coordinator"

pytestmark = pytest.mark.skipif(os.environ.get("YOINK_KIND_LAB") != "1", reason="the kind lab runs with YOINK_KIND_LAB=1")


def run(
    *args: str, check: bool = True, stdin: str | None = None, env: dict[str, str] | None = None
) -> subprocess.CompletedProcess[str]:
    done = subprocess.run(
        args, check=False, text=True, capture_output=True, input=stdin, cwd=ROOT, env={**os.environ, **(env or {})}
    )
    if check and done.returncode != 0:
        pytest.fail(f"{' '.join(args)} failed ({done.returncode}): {done.stderr}")
    return done


def kubectl(*args: str, who: str | None = None, check: bool = True, stdin: str | None = None) -> subprocess.CompletedProcess[str]:
    identity = ["--as", who] if who else []
    return run("kubectl", "--context", CONTEXT, *identity, *args, check=check, stdin=stdin)


def wait(what: str, ok: Callable[[], bool], timeout: float = 300) -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if ok():
            return
        time.sleep(3)
    pytest.fail(f"timed out waiting for {what}")


@pytest.fixture(scope="module")
def _private_kubeconfig(tmp_path_factory: pytest.TempPathFactory) -> Iterator[None]:
    with pytest.MonkeyPatch.context() as patch:
        patch.setenv("KUBECONFIG", str(tmp_path_factory.mktemp("archive-lab") / "kubeconfig"))
        yield


@pytest.fixture(scope="module")
def lab(_private_kubeconfig: None) -> Iterator[None]:
    kind = {"KIND_EXPERIMENTAL_PROVIDER": "podman"}
    build = [f"--build-arg={k}={v}" for k, v in PROXY.items()]
    run("podman", "build", "-q", "-t", "localhost/yoink-lab/yoink:lab", "--build-arg=VERSION=0.0.0-ci", *build, ".")
    run("podman", "build", "-q", "-t", "localhost/yoink-lab/fakes3:lab", "-f", "tests/lab/fakes3/Dockerfile", *build, ".")
    run("kind", "create", "cluster", "--name", CLUSTER, "--image", NODE, "--wait", "120s", env=kind)
    try:
        for image in ("localhost/yoink-lab/yoink:lab", "localhost/yoink-lab/fakes3:lab"):
            run("kind", "load", "docker-image", "--name", CLUSTER, image, env=kind)
        seed = secrets.token_urlsafe(48)
        kubectl("create", "namespace", "yoink-lab")
        kubectl("-n", "yoink-lab", "create", "secret", "generic", "yoink-api-identity", "--from-literal=seed=" + seed)
        kubectl("apply", "-f", "tests/lab/yoink-api.yaml")
        wait(
            "the APIService",
            lambda: (
                "True"
                in kubectl(
                    "get",
                    "apiservice",
                    "v1alpha1.archive.yoink-backup.org",
                    "-o",
                    "jsonpath={.status.conditions[?(@.type=='Available')].status}",
                    check=False,
                ).stdout
            ),
        )
        yield
    finally:
        if os.environ.get("YOINK_KIND_LAB_KEEP") != "1":
            run("kind", "delete", "cluster", "--name", CLUSTER, env=kind, check=False)


def steplog(name: str, run_uid: str, step: str, pod: str, log: str) -> str:
    return json.dumps(
        {
            "apiVersion": "archive.yoink-backup.org/v1alpha1",
            "kind": "StepLog",
            "metadata": {"name": name, "labels": {"yoink-backup.org/run": run_uid, "yoink-backup.org/step": step}},
            "spec": {
                "run": {"kind": "Backup", "name": "orders-1", "uid": run_uid},
                "step": step,
                "pod": pod,
                "container": "step",
                "bytes": len(log),
                "original": len(log),
            },
            "log": log,
        }
    )


@pytest.mark.usefixtures("lab")
def test_the_cluster_delegates_who_may_write_and_read_kept_logs() -> None:
    resources = kubectl("api-resources", "--api-group=archive.yoink-backup.org", "-o", "wide").stdout
    assert "steplogs" in resources, resources
    assert "deletecollection" in resources, resources
    log = steplog(
        "uid-1.capture-1.yk-uid-1-c1-a1-x", "uid-1", "capture-1", "yk-uid-1-c1-a1-x", "FATAL: password authentication failed"
    )
    denied = kubectl("-n", "shop", "create", "--validate=false", "-f", "-", who="alice", stdin=log, check=False)
    assert denied.returncode != 0, denied.stderr
    assert "forbidden" in denied.stderr.lower(), denied.stderr
    kubectl("-n", "shop", "create", "--validate=false", "-f", "-", who=COORDINATOR, stdin=log)
    table = kubectl("-n", "shop", "get", "steplogs", "-l", "yoink-backup.org/run=uid-1", who="alice").stdout
    assert "capture-1" in table, table
    assert "Backup/orders-1" in table, table
    got = json.loads(
        kubectl("-n", "shop", "get", "steplog", "uid-1.capture-1.yk-uid-1-c1-a1-x", "-o", "json", who="alice").stdout
    )
    assert got["log"] == "FATAL: password authentication failed"
    bob = kubectl("-n", "shop", "get", "steplogs", who="bob", check=False)
    assert bob.returncode != 0, bob.stderr
    assert "forbidden" in bob.stderr.lower(), bob.stderr


@pytest.mark.usefixtures("lab")
def test_a_namespace_takes_its_kept_logs_when_it_goes() -> None:
    kubectl("create", "namespace", "leaving")
    kubectl(
        "-n",
        "leaving",
        "create",
        "--validate=false",
        "-f",
        "-",
        who=COORDINATOR,
        stdin=steplog("uid-2.verify-1.yk-uid-2-v1-x", "uid-2", "verify-1", "yk-uid-2-v1-x", "server log"),
    )
    assert "uid-2.verify-1" in kubectl("-n", "leaving", "get", "steplogs").stdout
    kubectl("delete", "namespace", "leaving", "--wait=false")
    wait("the namespace to go", lambda: kubectl("get", "namespace", "leaving", check=False).returncode != 0, timeout=180)
    assert "uid-2.verify-1" not in kubectl("get", "steplogs", "-A").stdout


def point_objects(namespace: str, data_set: str, run: str, uid: str) -> dict[str, bytes]:
    """A procedure point as a seal writes it: its one part, its catalog, its file list and its manifest."""
    day = f"{run[0:4]}/{run[4:6]}/{run[6:8]}"
    directory = f"lab/{namespace}/{data_set}/backups/{day}/{run}/"
    part = b"sealed part of " + data_set.encode()
    catalog = json.dumps(
        {
            "version": 1,
            "cluster": "lab",
            "subjectUID": "",
            "dataSet": {
                "apiVersion": "backup.yoink-backup.org/v1alpha2",
                "kind": "DataSet",
                "metadata": {"namespace": namespace, "name": data_set, "uid": uid},
                "spec": {"subjectRef": {"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "name": data_set}},
            },
            "procedure": None,
            "targetProfile": None,
            "runtimes": None,
        }
    ).encode()
    evidence = json.dumps([{"path": "/point/dump", "bytes": 4096, "digest": "sha256:" + "ab" * 32}]).encode()
    started = f"{run[0:4]}-{run[4:6]}-{run[6:8]}T{run[9:11]}:{run[11:13]}:{run[13:15]}Z"
    manifest = json.dumps(
        {
            "format": 1,
            "kind": "procedure",
            "cluster": "lab",
            "namespace": namespace,
            "dataSet": data_set,
            "run": run,
            "tier": "T1",
            "intervalSeconds": 86400,
            "started": started,
            "finished": started,
            "program": "lab",
            "engine": {},
            "recipients": ["age1lab"],
            "payload": {
                "format": "yoink-point-tar",
                "parts": [
                    {
                        "name": "data/00000.age",
                        "size": len(part),
                        "sha256": base64.b64encode(hashlib.sha256(part).digest()).decode(),
                    }
                ],
                "size": 4096,
                "sha256": base64.b64encode(b"\0" * 32).decode(),
            },
            "checks": {
                "catalog": "sha256:" + hashlib.sha256(catalog).hexdigest(),
                "evidence": "sha256:" + hashlib.sha256(evidence).hexdigest(),
                "backup": f"{data_set}-x7",
            },
        }
    ).encode()
    return {
        directory + "data/00000.age": part,
        directory + "catalog.json": catalog,
        directory + "evidence.json": evidence,
        directory + "manifest.json": manifest,
    }


@pytest.mark.usefixtures("lab")
def test_a_person_lists_a_namespaces_recovery_points_from_both_repositories() -> None:
    copied = point_objects("shop", "orders", "20261127t040000z", "uid-orders")
    fresh = point_objects("shop", "gone", "20261128t040000z", "uid-gone")
    encode = {key: base64.b64encode(body).decode() for key, body in {**copied, **fresh}.items()}
    seed = {"points-a": encode, "points-b": {key: encode[key] for key in copied}}
    kubectl("-n", "yoink-lab", "create", "configmap", "fakes3-seed", "--from-file=seed.json=/dev/stdin", stdin=json.dumps(seed))
    kubectl("-n", "yoink-lab", "rollout", "restart", "deployment/fakes3")
    kubectl("-n", "yoink-lab", "rollout", "status", "deployment/fakes3", "--timeout=180s")
    kubectl("wait", "--for=condition=Established", "crd/datasets.backup.yoink-backup.org", "--timeout=60s")
    kubectl(
        "apply",
        "-f",
        "-",
        stdin=json.dumps(
            {
                "apiVersion": "backup.yoink-backup.org/v1alpha2",
                "kind": "DataSet",
                "metadata": {"namespace": "shop", "name": "orders"},
                "spec": {},
            }
        ),
    )
    resources = kubectl("api-resources", "--api-group=archive.yoink-backup.org", "-o", "wide").stdout
    assert "recoverypoints" in resources, resources
    # yoink-api reaches the restarted fakes3 once its Service has the new Pod's address
    wait(
        "the repositories",
        lambda: kubectl("-n", "shop", "get", "recoverypoints", who="carol", check=False).returncode == 0,
        timeout=60,
    )
    listed = json.loads(kubectl("-n", "shop", "get", "recoverypoints", "-o", "json", who="carol").stdout)
    points = {p["metadata"]["name"]: p for p in listed["items"]}
    assert set(points) == {"orders.20261127t040000z", "gone.20261128t040000z"}, points
    orders = points["orders.20261127t040000z"]["spec"]
    assert orders["dataSet"]["exists"] is True, orders
    assert orders["registration"]["dataSetUID"] == "uid-orders", orders
    assert orders["registration"]["subject"] == {"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "name": "orders"}
    assert orders["id"] == "sha256:" + hashlib.sha256(copied[next(k for k in copied if k.endswith("manifest.json"))]).hexdigest()
    assert orders["madeBy"] == {"kind": "Backup", "name": "orders-x7"}, orders
    assert [(c["site"], c["state"]) for c in orders["copies"]] == [("region-a", "Visible"), ("region-b", "Visible")], orders
    assert all("lockedUntil" in c for c in orders["copies"]), orders
    gone = points["gone.20261128t040000z"]["spec"]
    assert gone["dataSet"] == {"name": "gone", "exists": False}, gone
    assert [c["site"] for c in gone["copies"]] == ["region-a"], gone
    assert "files" not in points["orders.20261127t040000z"], "a list carries no files"
    table = kubectl("-n", "shop", "get", "recoverypoints", "-l", "yoink-backup.org/data-set=orders", who="carol").stdout
    assert "orders.20261127t040000z" in table, table
    assert "2/2" in table, table
    assert "gone" not in table, table
    got = json.loads(kubectl("-n", "shop", "get", "recoverypoint", "orders.20261127t040000z", "-o", "json", who="carol").stdout)
    assert got["files"] == [{"path": "/point/dump", "bytes": 4096, "sha256": "sha256:" + "ab" * 32}], got
    denied = kubectl("-n", "shop", "delete", "recoverypoint", "orders.20261127t040000z", check=False)
    assert denied.returncode != 0, denied.stdout
    bob = kubectl("-n", "shop", "get", "recoverypoints", who="bob", check=False)
    assert bob.returncode != 0, bob.stderr
    assert "forbidden" in bob.stderr.lower(), bob.stderr
