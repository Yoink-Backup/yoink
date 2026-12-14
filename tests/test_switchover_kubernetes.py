"""The switchover actions of procedures/switchover/kubernetes (kubernetes.py with kube.py): when a workload counts as rolled
out, conditions current for an object's generation, a manifest applied with a record its undo takes back exactly,
refusals of objects a configuration manager tracks and of fields another manager owns, and HTTP probes sent to
another address than the URL's host. An in-memory API server (kube_fake) stands in for the cluster.

Usage: pytest tests/test_switchover_kubernetes.py"""

from __future__ import annotations

import json
import socket
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import TYPE_CHECKING, Any

import pytest

import kube_fake
from kube_fake import CORE_RESOURCES, FakeAPI, load_script, serve

if TYPE_CHECKING:
    from collections.abc import Iterator
    from pathlib import Path

k8s = load_script("procedures/switchover/kubernetes/kubernetes.py", "switchover_kubernetes")
kube = sys.modules["kube"]


@pytest.fixture
def api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Iterator[FakeAPI]:
    monkeypatch.setattr(kube, "SUMMARY", tmp_path / "out/summary.json")
    monkeypatch.setattr(kube, "RECORD", tmp_path / "record.json")
    yield from serve(CORE_RESOURCES, tmp_path / "binding")


def summary(tmp_path: Path) -> dict[str, Any]:
    result: dict[str, Any] = json.loads((tmp_path / "out/summary.json").read_text())
    return result


def deployment(name: str, desired: int, **status: Any) -> dict[str, Any]:
    return {
        "apiVersion": "apps/v1",
        "kind": "Deployment",
        "metadata": {"name": name, "namespace": "app", "generation": 2},
        "spec": {"replicas": desired},
        "status": {"observedGeneration": 2} | status,
    }


@pytest.mark.parametrize(
    ("obj", "want"),
    [
        (deployment("web", 2, updatedReplicas=2, replicas=2, availableReplicas=2), None),
        (deployment("web", 0), None),
        (deployment("web", 2, observedGeneration=1, updatedReplicas=2, replicas=2, availableReplicas=2), "generation 2"),
        (deployment("web", 2, updatedReplicas=1, replicas=2, availableReplicas=2), "1 of 2 replicas updated"),
        (deployment("web", 2, updatedReplicas=2, replicas=3, availableReplicas=2), "1 old replicas"),
        (deployment("web", 2, updatedReplicas=2, replicas=2, availableReplicas=1), "1 of 2 updated replicas available"),
        (
            deployment("web", 2, conditions=[{"type": "Progressing", "status": "False", "reason": "ProgressDeadlineExceeded"}]),
            "progress deadline",
        ),
        (
            {
                "kind": "StatefulSet",
                "metadata": {"generation": 1},
                "spec": {"replicas": 2},
                "status": {
                    "observedGeneration": 1,
                    "readyReplicas": 2,
                    "updatedReplicas": 2,
                    "currentRevision": "a",
                    "updateRevision": "b",
                },
            },
            "run revision b",
        ),
        (
            {
                "kind": "StatefulSet",
                "metadata": {"generation": 1},
                "spec": {"replicas": 3, "updateStrategy": {"rollingUpdate": {"partition": 2}}},
                "status": {
                    "observedGeneration": 1,
                    "readyReplicas": 3,
                    "updatedReplicas": 1,
                    "currentRevision": "a",
                    "updateRevision": "b",
                },
            },
            None,
        ),
        (
            {
                "kind": "DaemonSet",
                "metadata": {"generation": 1},
                "status": {
                    "observedGeneration": 1,
                    "desiredNumberScheduled": 3,
                    "updatedNumberScheduled": 3,
                    "numberAvailable": 2,
                },
            },
            "2 of 3 pods available",
        ),
    ],
)
def test_a_workload_is_rolled_out_when_every_replica_runs_the_current_revision(obj: dict[str, Any], want: str | None) -> None:
    got = k8s.pending(obj)
    assert got == want if want is None else want in (got or "")


def test_wait_rollouts_lists_every_workload_and_fails_when_one_is_pending(api: FakeAPI, tmp_path: Path) -> None:
    api.store.add(deployment("ready", 1, updatedReplicas=1, replicas=1, availableReplicas=1))
    api.store.add(deployment("slow", 2, updatedReplicas=1, replicas=2, availableReplicas=1))
    assert k8s.main(["wait-rollouts", "--credentials", str(api.binding), "--timeout", "0s", "app"]) == 1
    assert summary(tmp_path)["workloads"] == {
        "apps/Deployment app/ready": "rolled out",
        "apps/Deployment app/slow": "1 of 2 replicas updated",
    }
    api.store.add(deployment("slow", 2, updatedReplicas=2, replicas=2, availableReplicas=2))
    assert k8s.main(["wait-rollouts", "--credentials", str(api.binding), "--timeout", "0s"]) == 0


def test_a_condition_counts_only_for_the_generation_it_was_written_for() -> None:
    obj: dict[str, Any] = {
        "metadata": {"generation": 3},
        "status": {"conditions": [{"type": "Ready", "status": "True", "observedGeneration": 2}]},
    }
    assert "generation 2, not 3" in k8s.unmet(obj, "Ready=True", "")
    obj["status"]["conditions"][0]["observedGeneration"] = 3
    assert k8s.unmet(obj, "Ready=True", "") is None
    assert k8s.unmet(obj, "Ready=False", "") == "condition Ready is True:"
    obj["metadata"]["annotations"] = {"example.org/name": "a"}
    assert k8s.unmet(obj, "", "metadata.annotations[example.org/name]=a") is None
    assert k8s.unmet(obj, "", "metadata.annotations[example.org/name]=b") == "metadata.annotations[example.org/name] is a"


def test_enrollment_must_observe_the_current_dataset_generation() -> None:
    enrollment: dict[str, Any] = {"state": "Registered"}
    obj = {"metadata": {"generation": 2}, "status": {"enrollment": enrollment}}
    field = "status.enrollment.state=Registered"
    observed = "status.enrollment.observedGeneration"
    for generation in (None, 1, 3, "2", True):
        enrollment["observedGeneration"] = generation
        assert k8s.unmet(obj, "", field, observed)
    del enrollment["observedGeneration"]
    assert k8s.unmet(obj, "", field, observed)
    enrollment["observedGeneration"] = 2
    assert k8s.unmet(obj, "", field, observed) is None
    enrollment["state"] = "Pending"
    assert k8s.unmet(obj, "", field, observed)


def test_wait_condition_needs_at_least_one_object(api: FakeAPI, tmp_path: Path) -> None:
    args = ["wait-condition", "--credentials", str(api.binding), "--resource", "core/configmaps", "--namespace", "app"]
    assert k8s.main([*args, "--field", "data.k=v", "--timeout", "0s"]) == 1
    assert summary(tmp_path)["objects"] == {"(none)": "no object matches yet"}
    api.store.add({"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "c", "namespace": "app"}, "data": {"k": "v"}})
    assert k8s.main([*args, "--name", "c", "--field", "data.k=v", "--timeout", "0s"]) == 0


def apply(api: FakeAPI, mode: str, manifest: str = "", *extra: str) -> int:
    code: int = k8s.main(
        ["apply-manifest", mode, "--credentials", str(api.binding), "--manifest", manifest, "--namespace", "app", *extra]
    )
    return code


MANIFEST = json.dumps(
    {
        "apiVersion": "v1",
        "kind": "List",
        "items": [
            {"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "old"}, "data": {"mode": "new"}},
            {"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "fresh"}, "data": {"k": "v"}},
        ],
    }
)


def test_apply_manifest_records_first_and_its_undo_takes_back_exactly_what_it_changed(api: FakeAPI, tmp_path: Path) -> None:
    api.store.add(
        {"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "old", "namespace": "app"}, "data": {"mode": "old"}}
    )
    assert apply(api, "check", MANIFEST) == 1
    assert apply(api, "run", MANIFEST) == 0
    assert summary(tmp_path)["applied"] == {"core/ConfigMap app/old": "updated", "core/ConfigMap app/fresh": "created"}
    assert apply(api, "check", MANIFEST) == 0
    record = json.loads((tmp_path / "record.json").read_text())
    assert [o["before"] and o["before"]["data"] for o in record["objects"]] == [{"mode": "old"}, None]
    assert apply(api, "undo") == 0
    assert api.store.get("", "configmaps", "app", "fresh") is None
    assert api.store.get("", "configmaps", "app", "old")["data"] == {"mode": "old"}  # type: ignore[index]


def test_apply_manifest_refuses_an_object_a_configuration_manager_tracks(api: FakeAPI, tmp_path: Path) -> None:
    api.store.add(
        {
            "apiVersion": "v1",
            "kind": "ConfigMap",
            "metadata": {
                "name": "old",
                "namespace": "app",
                "annotations": {"argocd.argoproj.io/tracking-id": "app:/ConfigMap:app/old"},
            },
        }
    )
    assert apply(api, "run", MANIFEST) == 1
    assert summary(tmp_path)["refused"] == {"core/ConfigMap app/old": ["argocd.argoproj.io/tracking-id"]}
    assert api.store.get("", "configmaps", "app", "fresh") is None
    assert not (tmp_path / "record.json").exists()


def test_apply_manifest_changes_nothing_when_another_manager_owns_a_field(api: FakeAPI, tmp_path: Path) -> None:
    api.store.add(
        {"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "old", "namespace": "app"}, "data": {"mode": "old"}}
    )
    api.store.owned.add(("", "configmaps", "app", "old", "mode"))
    assert apply(api, "run", MANIFEST) == 1
    assert list(summary(tmp_path)["conflicts"]) == ["core/ConfigMap app/old"]
    assert api.store.get("", "configmaps", "app", "fresh") is None
    assert apply(api, "run", MANIFEST, "--force", "true") == 0


def test_a_manifest_is_json() -> None:
    with pytest.raises(SystemExit, match="not JSON"):
        list(kube.manifests("kind: ConfigMap"))


@pytest.mark.parametrize(("text", "seconds"), [("90s", 90), ("15m", 900), ("1h30m", 5400), ("0s", 0), ("500ms", 0.5)])
def test_durations_read_as_go_writes_them(text: str, seconds: float) -> None:
    assert kube.duration(text) == seconds


def test_a_duration_without_a_unit_is_refused() -> None:
    with pytest.raises(SystemExit, match="not a duration"):
        kube.duration("15")


class Hello(BaseHTTPRequestHandler):
    def log_message(self, *_: object) -> None:
        pass

    def do_GET(self) -> None:
        body = f"hello {self.headers['Host']}".encode()
        self.send_response(200 if self.path == "/" else 404)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


@pytest.fixture
def web(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Iterator[int]:
    monkeypatch.setattr(kube, "SUMMARY", tmp_path / "out/summary.json")
    server = ThreadingHTTPServer(("127.0.0.1", 0), Hello)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    yield server.server_address[1]
    server.shutdown()


def test_smoke_http_sends_the_name_to_another_address(web: int, tmp_path: Path) -> None:
    url = f"http://www.example.org:{web}/"
    args = ["smoke-http", "--url", url, "--resolve", f"www.example.org:{web}:127.0.0.1", "--contains", "hello www.example.org"]
    assert k8s.main([*args, "--successes", "2", "--interval", "0", "--timeout", "5s"]) == 0
    assert summary(tmp_path)["successesInARow"] == 2


def test_smoke_http_fails_on_another_status(web: int, tmp_path: Path) -> None:
    assert k8s.main(["smoke-http", "--url", f"http://127.0.0.1:{web}/absent", "--interval", "0", "--timeout", "0s"]) == 1
    assert summary(tmp_path)["last"] == "status 404"


def test_a_failed_action_reports_its_summary_on_one_line_of_standard_error(
    web: int, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    # standard error is what reaches the log of the run that started the step; standard output stays in the step's own
    assert k8s.main(["smoke-http", "--url", f"http://127.0.0.1:{web}/absent", "--interval", "0", "--timeout", "0s"]) == 1
    lines = capsys.readouterr().err.splitlines()
    assert len(lines) == 1
    assert json.loads(lines[0]) == summary(tmp_path)


def test_a_succeeded_action_writes_nothing_to_standard_error(web: int, capsys: pytest.CaptureFixture[str]) -> None:
    assert k8s.main(["smoke-http", "--url", f"http://127.0.0.1:{web}/", "--interval", "0", "--successes", "1"]) == 0
    assert capsys.readouterr().err == ""


def test_smoke_http_says_that_the_name_does_not_resolve(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(kube, "SUMMARY", tmp_path / "out/summary.json")
    # .invalid never resolves (RFC 6761)
    assert k8s.main(["smoke-http", "--url", "https://web.example.invalid/", "--interval", "0", "--timeout", "0s"]) == 1
    assert summary(tmp_path)["last"].startswith("web.example.invalid does not resolve: ")


def test_smoke_http_names_the_address_that_did_not_answer(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(kube, "SUMMARY", tmp_path / "out/summary.json")
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        port = s.getsockname()[1]
    # nothing listens on the port any more: the connection is refused
    assert k8s.main(["smoke-http", "--url", f"http://localhost:{port}/", "--interval", "0", "--timeout", "0s"]) == 1
    last = summary(tmp_path)["last"]
    assert last.startswith(f"no answer from localhost:{port} (")
    assert "127.0.0.1" in last
    assert "refused" in last
    resolved = ["--resolve", f"www.example.org:{port}:127.0.0.1", "--interval", "0", "--timeout", "0s"]
    assert k8s.main(["smoke-http", "--url", f"http://www.example.org:{port}/", *resolved]) == 1
    assert summary(tmp_path)["last"].startswith(f"no answer from 127.0.0.1:{port}: ")


def test_a_wait_rides_out_an_api_that_does_not_answer_until_its_deadline() -> None:
    """A switchover waits while API servers restart: an error of the API, a refused or dropped connection, counts as
    not done until the deadline, and only then ends the step, naming the error."""
    calls = []

    def flaky() -> tuple[bool, str]:
        calls.append(1)
        if len(calls) == 1:
            raise kube.APIError(503, "Service Unavailable")
        if len(calls) == 2:  # the second attempt
            raise ConnectionRefusedError("connection refused")
        return True, "done"

    assert kube.wait(5, flaky, interval=0) == (True, "done")
    assert len(calls) == 3  # two failures, then the answer

    def down() -> tuple[bool, str]:
        raise kube.APIError(503, "Service Unavailable")

    with pytest.raises(SystemExit, match="the API did not answer: 503 Service Unavailable"):
        kube.wait(0.05, down, interval=0)


def test_the_token_is_read_again_for_every_request(api: FakeAPI, monkeypatch: pytest.MonkeyPatch) -> None:
    client = kube.API.from_binding(str(api.binding))
    assert client.find("/api/v1/namespaces/app") is None
    (api.binding / "token").write_text("renewed-token")
    monkeypatch.setattr(kube_fake, "TOKEN", "renewed-token")
    assert client.find("/api/v1/namespaces/app") is None


def test_a_refused_request_waits_for_the_renewed_token_of_a_binding_that_expires(
    api: FakeAPI, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(kube, "RENEWAL_POLL", 0.01)
    monkeypatch.setattr(kube_fake, "TOKEN", "renewed-token")
    client = kube.API.from_binding(str(api.binding))
    # a token that does not expire is refused at once
    with pytest.raises(kube.APIError, match="401"):
        client.find("/api/v1/namespaces/app")
    (api.binding / "expires").write_text("2027-01-14T09:20:00Z")
    renew = threading.Timer(0.2, (api.binding / "token").write_text, ["renewed-token"])
    renew.start()
    assert client.find("/api/v1/namespaces/app") is None
    renew.join()
    monkeypatch.setattr(kube, "RENEWAL_WAIT", 0.05)
    monkeypatch.setattr(kube_fake, "TOKEN", "never-handed-out")
    with pytest.raises(kube.APIError, match="401"):
        client.find("/api/v1/namespaces/app")


def test_a_repeated_apply_with_another_manifest_keeps_the_first_record(api: FakeAPI) -> None:
    """A run repeated with a changed manifest finds the objects the first run wrote: the undo still deletes what did not
    exist and puts back what was there before the first run."""
    api.store.add(
        {"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "old", "namespace": "app"}, "data": {"mode": "old"}}
    )
    assert apply(api, "run", MANIFEST) == 0
    assert apply(api, "run", MANIFEST.replace('"new"', '"newer"')) == 0
    assert api.store.get("", "configmaps", "app", "old")["data"] == {"mode": "newer"}  # type: ignore[index]
    assert apply(api, "undo") == 0
    assert api.store.get("", "configmaps", "app", "fresh") is None
    assert api.store.get("", "configmaps", "app", "old")["data"] == {"mode": "old"}  # type: ignore[index]


def test_a_partly_failed_repeated_apply_keeps_the_first_record(api: FakeAPI, monkeypatch: pytest.MonkeyPatch) -> None:
    """A repeated run with another manifest that fails before it reaches an object leaves that object holding the first
    run's manifest: a later run still keeps the first run's record of it, and the undo deletes what did not exist (#518)."""
    api.store.add(
        {"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "old", "namespace": "app"}, "data": {"mode": "old"}}
    )
    assert apply(api, "run", MANIFEST) == 0
    second = MANIFEST.replace('"new"', '"newer"').replace('"v"', '"w"')
    request = kube.API.request

    def refusing(self: Any, method: str, path: str, *args: Any, **kwargs: Any) -> Any:
        if method == "PATCH" and "dryRun" not in path and "/configmaps/old" in path:
            raise kube.APIError(422, "an admission webhook refused it")
        return request(self, method, path, *args, **kwargs)

    with monkeypatch.context() as m:
        m.setattr(kube.API, "request", refusing)
        with pytest.raises(kube.APIError):
            apply(api, "run", second)
    assert api.store.get("", "configmaps", "app", "fresh")["data"] == {"k": "v"}  # type: ignore[index]
    assert apply(api, "run", second) == 0
    assert apply(api, "undo") == 0
    assert api.store.get("", "configmaps", "app", "fresh") is None
    assert api.store.get("", "configmaps", "app", "old")["data"] == {"mode": "old"}  # type: ignore[index]
