"""The switchover action git-commit-and-wait (procedures/switchover/git/git_change.py with kube.py): the template rendered
into one file, committed once, recorded before the push, waited for until the cluster reports a commit that holds it
(the commit or a later one), and taken back by its undo unless someone changed the file since. A bare repository on
disk stands in for the Git server, the in-memory API server (kube_fake) for the cluster.

Usage: pytest tests/test_switchover_git.py"""

from __future__ import annotations

import json
import subprocess
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import TYPE_CHECKING, Any
from urllib.parse import parse_qs, unquote, urlparse

import pytest

from kube_fake import CORE_RESOURCES, FakeAPI, load_script, serve

if TYPE_CHECKING:
    from collections.abc import Iterator
    from pathlib import Path

gc = load_script("procedures/switchover/git/git_change.py", "switchover_git")
kube = sys.modules["kube"]


def git(cwd: Path, *args: str) -> str:
    return subprocess.run(["git", *args], cwd=cwd, capture_output=True, text=True, check=True).stdout.strip()


@pytest.fixture
def origin(tmp_path: Path) -> Path:
    """A bare repository whose main holds apps/web.yaml."""
    bare, seed = tmp_path / "origin.git", tmp_path / "seed"
    git(tmp_path, "init", "--quiet", "--bare", "--initial-branch", "main", str(bare))
    git(tmp_path, "clone", "--quiet", str(bare), str(seed))
    (seed / "apps").mkdir()
    (seed / "apps/web.yaml").write_text("replicas: 1\n")
    git(seed, "add", ".")
    git(seed, "-c", "user.name=t", "-c", "user.email=t@example.org", "commit", "--quiet", "-m", "seed")
    git(seed, "push", "--quiet", "origin", "HEAD:main")
    return bare


@pytest.fixture
def env(tmp_path: Path, origin: Path, monkeypatch: pytest.MonkeyPatch) -> Iterator[tuple[FakeAPI, Path]]:
    monkeypatch.setattr(kube, "SUMMARY", tmp_path / "out/summary.json")
    monkeypatch.setattr(kube, "RECORD", tmp_path / "record.json")
    monkeypatch.setattr(gc, "CHECKOUT", tmp_path / "checkout")
    monkeypatch.setattr(kube, "wait", lambda _timeout, attempt, **_: attempt())
    monkeypatch.setattr(gc, "wait", lambda _timeout, attempt, **_: attempt())
    repo = tmp_path / "repository"
    repo.mkdir()
    (repo / "url").write_text(f"file://{origin}\n")
    (repo / "username").write_text("yoink")
    (repo / "password").write_text("secret")
    yield from ((api, repo) for api in serve(CORE_RESOURCES, tmp_path / "binding"))


def run(env: tuple[FakeAPI, Path], mode: str, *extra: str, path: str = "apps/web.yaml") -> int:
    api, repo = env
    args = [mode, "--repository", str(repo), "--credentials", str(api.binding), "--path", path, "--timeout", "0s"]
    args += [
        "--wait-resource",
        "core/configmaps",
        "--wait-namespace",
        "default",
        "--wait-name",
        "applied",
        "--revision-field",
        "data.revision",
    ]
    code: int = gc.main(args + list(extra))
    return code


def summary(tmp_path: Path) -> dict[str, Any]:
    result: dict[str, Any] = json.loads((tmp_path / "out/summary.json").read_text())
    return result


def report(api: FakeAPI, origin: Path) -> str:
    head = git(origin, "rev-parse", "main")
    api.store.add(
        {
            "apiVersion": "v1",
            "kind": "ConfigMap",
            "metadata": {"name": "applied", "namespace": "default"},
            "data": {"revision": f"main@sha1:{head}"},
        }
    )
    return head


TEMPLATE = ("--template", "replicas: ${replicas}\n", "--value", "replicas=3")


def test_the_change_is_committed_once_recorded_first_and_waited_for(
    env: tuple[FakeAPI, Path], origin: Path, tmp_path: Path
) -> None:
    assert run(env, "run", *TEMPLATE) == 1
    head = git(origin, "rev-parse", "main")
    got = summary(tmp_path)
    assert got["commit"] == head
    assert "reports None" in got["waiting"]
    assert git(origin, "show", "main:apps/web.yaml") == "replicas: 3"
    assert git(origin, "log", "-1", "--format=%s %an", "main") == "Switchover: change apps/web.yaml Yoink switchover"
    assert json.loads((tmp_path / "record.json").read_text()) == {
        "branch": "main",
        "path": "apps/web.yaml",
        "before": "replicas: 1\n",
        "writes": ["replicas: 3\n"],
    }
    assert run(env, "check", *TEMPLATE) == 1
    report(env[0], origin)
    assert run(env, "check", *TEMPLATE) == 0
    assert run(env, "run", *TEMPLATE) == 0
    assert "commit" not in summary(tmp_path)
    assert git(origin, "rev-parse", "main") == head


def test_a_later_commit_reported_counts_and_an_unrelated_one_does_not(env: tuple[FakeAPI, Path], origin: Path) -> None:
    api, _ = env
    assert run(env, "run", *TEMPLATE) == 1
    assert run(env, "run", "--template", "other\n", path="apps/other.yaml") == 1
    report(api, origin)  # the later commit
    assert run(env, "check", *TEMPLATE) == 0
    api.store.add(
        {
            "apiVersion": "v1",
            "kind": "ConfigMap",
            "metadata": {"name": "applied", "namespace": "default"},
            "data": {"revision": "main@sha1:" + "0" * 40},
        }
    )
    assert run(env, "check", *TEMPLATE) == 1


def test_the_undo_puts_the_content_back_unless_it_changed_since(env: tuple[FakeAPI, Path], origin: Path, tmp_path: Path) -> None:
    assert run(env, "run", *TEMPLATE) == 1
    assert run(env, "undo", "--wait-resource", "") == 0
    assert git(origin, "show", "main:apps/web.yaml") == "replicas: 1"
    assert git(origin, "log", "-1", "--format=%s", "main") == "Undo: Switchover: change apps/web.yaml"
    assert run(env, "run", *TEMPLATE) == 1
    assert run(env, "run", "--template", "replicas: 9\n") == 1
    (tmp_path / "record.json").write_text(
        json.dumps({"branch": "main", "path": "apps/web.yaml", "before": "replicas: 1\n", "writes": ["replicas: 3\n"]})
    )
    assert run(env, "undo", "--wait-resource", "") == 1
    assert "changed since the run" in summary(tmp_path)["refused"]


def test_a_change_for_review_waits_until_the_branch_holds_it(env: tuple[FakeAPI, Path], origin: Path, tmp_path: Path) -> None:
    assert run(env, "run", *TEMPLATE, "--review-branch", "switchover") == 1
    got = summary(tmp_path)
    assert got["pushedTo"] == "switchover"
    assert "does not hold the change yet" in got["waiting"]
    assert git(origin, "show", "switchover:apps/web.yaml") == "replicas: 3"
    assert git(origin, "show", "main:apps/web.yaml") == "replicas: 1"


def test_a_failed_fetch_while_it_waits_is_one_more_look_not_the_end(
    env: tuple[FakeAPI, Path], origin: Path, tmp_path: Path, capsys: pytest.CaptureFixture[str], monkeypatch: pytest.MonkeyPatch
) -> None:
    """The wait for the merge fetches the branch every few seconds for up to an hour: a look whose fetch fails (the
    Git server's name did not resolve for a moment) says so and counts as not held yet, and the wait goes on."""
    api, _ = env
    away = tmp_path / "away.git"
    waits: list[int] = []

    def flaky(_timeout: float, attempt: Any, **_: Any) -> Any:
        waits.append(1)
        if len(waits) == 1:
            origin.rename(away)
            held, _ = attempt()
            away.rename(origin)
            assert held is False
            # the person merges the review branch
            git(origin, "update-ref", "refs/heads/main", git(origin, "rev-parse", "switchover"))
            return attempt()
        report(api, origin)
        return attempt()

    monkeypatch.setattr(gc, "wait", flaky)
    assert run(env, "run", *TEMPLATE, "--review-branch", "switchover") == 0
    assert "could not fetch main" in capsys.readouterr().err
    assert summary(tmp_path)["revision"] == git(origin, "rev-parse", "main")


def test_a_template_value_that_is_not_given_is_refused(env: tuple[FakeAPI, Path]) -> None:
    with pytest.raises(SystemExit, match="not given"):
        run(env, "run", "--template", "replicas: ${replicas}\n")


APPLICATIONS = [*CORE_RESOURCES, ("argoproj.io", "v1alpha1", "applications", "Application", True, [])]
OTHER_REPOSITORY = "f" * 40  # a commit of another source's repository, which this one does not hold


@pytest.fixture
def argo(env: tuple[FakeAPI, Path], tmp_path: Path) -> Iterator[tuple[FakeAPI, Path]]:
    """The environment with Argo CD's Applications, waited for through the default revision field."""
    yield from ((api, env[1]) for api in serve(APPLICATIONS, tmp_path / "argo-binding"))


def run_argo(env: tuple[FakeAPI, Path], mode: str, *extra: str) -> int:
    api, repo = env
    args = [mode, "--repository", str(repo), "--credentials", str(api.binding), "--path", "apps/web.yaml", "--timeout", "0s"]
    # the action's default revision field
    args += ["--wait-resource", "argoproj.io/applications", "--wait-namespace", "argocd", "--wait-name", "cluster"]
    args += ["--revision-field", "status.sync.revision"]
    code: int = gc.main(args + list(extra))
    return code


def application(api: FakeAPI, sync: dict[str, Any]) -> None:
    api.store.add(
        {
            "apiVersion": "argoproj.io/v1alpha1",
            "kind": "Application",
            "metadata": {"name": "cluster", "namespace": "argocd"},
            "status": {"sync": sync},
        }
    )


def test_a_single_source_application_reports_its_revision(argo: tuple[FakeAPI, Path], origin: Path) -> None:
    api, _ = argo
    assert run_argo(argo, "run", *TEMPLATE) == 1
    application(api, {"status": "Synced", "revision": git(origin, "rev-parse", "main")})
    assert run_argo(argo, "check", *TEMPLATE) == 0
    assert run_argo(argo, "run", *TEMPLATE) == 0


@pytest.mark.parametrize("ours_first", [False, True])
def test_a_multi_source_application_counts_when_any_source_holds_the_change(
    argo: tuple[FakeAPI, Path], origin: Path, ours_first: bool
) -> None:
    api, _ = argo
    assert run_argo(argo, "run", *TEMPLATE) == 1
    head = git(origin, "rev-parse", "main")
    application(api, {"status": "Synced", "revisions": [head, OTHER_REPOSITORY] if ours_first else [OTHER_REPOSITORY, head]})
    assert run_argo(argo, "check", *TEMPLATE) == 0
    assert run_argo(argo, "run", *TEMPLATE) == 0


def test_a_multi_source_application_that_did_not_apply_the_change_keeps_the_step_waiting(
    argo: tuple[FakeAPI, Path], origin: Path, tmp_path: Path
) -> None:
    api, _ = argo
    before = git(origin, "rev-parse", "main")
    assert run_argo(argo, "run", *TEMPLATE) == 1
    application(api, {"status": "Synced", "revisions": [OTHER_REPOSITORY, before]})
    assert run_argo(argo, "check", *TEMPLATE) == 1
    assert run_argo(argo, "run", *TEMPLATE) == 1
    assert "not " + git(origin, "rev-parse", "main") in summary(tmp_path)["waiting"]


def test_the_undo_waits_for_a_multi_source_application(argo: tuple[FakeAPI, Path], origin: Path) -> None:
    api, _ = argo
    assert run_argo(argo, "run", *TEMPLATE) == 1
    application(api, {"status": "Synced", "revisions": [OTHER_REPOSITORY, git(origin, "rev-parse", "main")]})
    assert run_argo(argo, "undo") == 1  # its revert is not applied yet
    application(api, {"status": "Synced", "revisions": [OTHER_REPOSITORY, git(origin, "rev-parse", "main")]})
    assert run_argo(argo, "undo") == 0
    assert git(origin, "show", "main:apps/web.yaml") == "replicas: 1"


REFRESH = "argocd.argoproj.io/refresh"


def annotations_of(api: FakeAPI, group: str, resource: str, namespace: str, name: str) -> dict[str, str]:
    obj = api.store.get(group, resource, namespace, name) or {}
    return dict((obj.get("metadata") or {}).get("annotations") or {})


def test_the_wait_for_an_application_asks_argo_cd_to_refresh_it(argo: tuple[FakeAPI, Path], origin: Path) -> None:
    """Argo CD looks at the repository only every few minutes: once the branch holds the change, the action asks for a
    refresh of the Application it waits for (argocd.argoproj.io/refresh, which Argo CD removes when it refreshed)."""
    api, _ = argo
    application(api, {"status": "Synced", "revision": git(origin, "rev-parse", "main")})
    assert run_argo(argo, "run", *TEMPLATE) == 1
    assert annotations_of(api, "argoproj.io", "applications", "argocd", "cluster") == {REFRESH: "normal"}


@pytest.mark.parametrize(("interval", "refreshes"), [(0, 3), (3600, 1)])
def test_the_refresh_is_asked_for_again_while_the_wait_lasts(
    argo: tuple[FakeAPI, Path], origin: Path, monkeypatch: pytest.MonkeyPatch, interval: int, refreshes: int
) -> None:
    api, _ = argo
    application(api, {"status": "Synced", "revision": git(origin, "rev-parse", "main")})
    monkeypatch.setattr(gc, "REFRESH_INTERVAL", interval)

    def thrice(_timeout: float, attempt: Any, **_: Any) -> Any:
        attempt()
        attempt()
        return attempt()

    monkeypatch.setattr(gc, "wait", thrice)
    assert run_argo(argo, "run", *TEMPLATE) == 1
    patches = [c for c in api.store.calls if c.startswith("PATCH") and "/applications/cluster" in c]
    assert len(patches) == refreshes


def test_an_object_of_no_known_manager_is_only_read(env: tuple[FakeAPI, Path]) -> None:
    api, _ = env
    assert run(env, "run", *TEMPLATE) == 1
    assert not any(c.startswith("PATCH") for c in api.store.calls)


FLUX = [
    *CORE_RESOURCES,
    ("kustomize.toolkit.fluxcd.io", "v1", "kustomizations", "Kustomization", True, []),
    ("source.toolkit.fluxcd.io", "v1", "gitrepositories", "GitRepository", True, []),
]


def test_the_wait_for_a_kustomization_asks_flux_to_reconcile_it_and_its_source(
    env: tuple[FakeAPI, Path], origin: Path, tmp_path: Path
) -> None:
    """As flux reconcile kustomization --with-source does: reconcile.fluxcd.io/requestedAt on the GitRepository the
    Kustomization reads, and on the Kustomization."""
    for api in serve(FLUX, tmp_path / "flux-binding"):
        api.store.add(
            {
                "apiVersion": "kustomize.toolkit.fluxcd.io/v1",
                "kind": "Kustomization",
                "metadata": {"name": "apps", "namespace": "flux-system"},
                "spec": {"sourceRef": {"kind": "GitRepository", "name": "config"}},
                "status": {"lastAppliedRevision": "main@sha1:" + git(origin, "rev-parse", "main")},
            }
        )
        api.store.add(
            {
                "apiVersion": "source.toolkit.fluxcd.io/v1",
                "kind": "GitRepository",
                "metadata": {"name": "config", "namespace": "flux-system"},
            }
        )
        args = [
            "run",
            "--repository",
            str(env[1]),
            "--credentials",
            str(api.binding),
            "--path",
            "apps/web.yaml",
            "--timeout",
            "0s",
        ]
        args += ["--wait-resource", "kustomize.toolkit.fluxcd.io/kustomizations", "--wait-namespace", "flux-system"]
        args += ["--wait-name", "apps", "--revision-field", "status.lastAppliedRevision", *TEMPLATE]
        assert gc.main(args) == 1
        source = annotations_of(api, "source.toolkit.fluxcd.io", "gitrepositories", "flux-system", "config")
        kustomization = annotations_of(api, "kustomize.toolkit.fluxcd.io", "kustomizations", "flux-system", "apps")
        assert source.get("reconcile.fluxcd.io/requestedAt")
        assert kustomization.get("reconcile.fluxcd.io/requestedAt")


class Forge:
    """A forge's API on a local port, in GitLab's or GitHub's dialect: the review requests it holds, and every request it
    got with the token it was signed in with."""

    def __init__(self, dialect: str) -> None:
        self.dialect = dialect
        self.requests: list[dict[str, Any]] = []
        # how many more requests to open a review request it refuses as a forge does whose API does not know the pushed
        # source branch yet (it records a push after the push answered)
        self.unknown_branch = 0
        self.calls: list[tuple[str, str, dict[str, list[str]], Any, str | None]] = []
        forge = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_: object) -> None:
                pass

            def answer(self, status: int, body: object) -> None:
                data = json.dumps(body).encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def do_GET(self) -> None:
                self.handle_call("GET")

            def do_POST(self) -> None:
                self.handle_call("POST")

            def do_PUT(self) -> None:
                self.handle_call("PUT")

            def do_PATCH(self) -> None:
                self.handle_call("PATCH")

            def handle_call(self, method: str) -> None:
                length = int(self.headers.get("Content-Length") or 0)
                body = json.loads(self.rfile.read(length) or b"null")
                url = urlparse(self.path)
                forge.calls.append((method, unquote(url.path), parse_qs(url.query), body, self.headers.get("Authorization")))
                status, out = forge.route(method, unquote(url.path), parse_qs(url.query), body)
                self.answer(status, out)

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.url = f"http://127.0.0.1:{self.server.server_port}"

    def route(self, method: str, path: str, query: dict[str, list[str]], body: Any) -> tuple[int, Any]:
        route = self.gitlab if self.dialect == "gitlab" else self.github
        return route(method, path, query, body) or (404, {"message": f"no route {method} {path}"})

    def gitlab(self, method: str, path: str, query: dict[str, list[str]], body: Any) -> tuple[int, Any] | None:
        if method == "GET" and path.endswith("/merge_requests"):
            found = [r for r in self.requests if r["source_branch"] == query["source_branch"][0] and r["state"] == "opened"]
            return 200, found
        if method == "POST" and path.endswith("/merge_requests"):
            if self.unknown_branch:
                self.unknown_branch -= 1
                return 400, {"message": {"source_branch": ["does not exist"]}}
            labels = [label for label in body["labels"].split(",") if label]
            request = body | {"iid": len(self.requests) + 1, "state": "opened", "labels": labels}
            request["web_url"] = f"{self.url}/mr/{request['iid']}"
            self.requests.append(request)
            return 201, request
        if method == "PUT" and "/merge_requests/" in path:
            request = self.requests[int(path.rsplit("/", 1)[1]) - 1]
            if "add_labels" in body:
                request["labels"] = sorted({*request["labels"], *body["add_labels"].split(",")})
            if "description" in body:
                request["description"] = body["description"]
            return 200, request
        return None

    def github(self, method: str, path: str, query: dict[str, list[str]], body: Any) -> tuple[int, Any] | None:
        if method == "GET" and path.endswith("/pulls"):
            head = query["head"][0].split(":", 1)[1]
            return 200, [r for r in self.requests if r["head"] == head and r["state"] == "open"]
        if method == "POST" and path.endswith("/pulls"):
            if self.unknown_branch:
                self.unknown_branch -= 1
                return 422, {
                    "message": "Validation Failed",
                    "errors": [{"resource": "PullRequest", "field": "head", "code": "invalid"}],
                }
            request = body | {"number": len(self.requests) + 1, "state": "open", "labels": []}
            request["html_url"] = f"{self.url}/pull/{request['number']}"
            self.requests.append(request)
            return 201, request
        if method == "PATCH" and "/pulls/" in path:
            request = self.requests[int(path.rsplit("/", 1)[1]) - 1]
            request["body"] = body["body"]
            return 200, request
        if method == "POST" and path.endswith("/labels"):
            request = self.requests[int(path.split("/")[-2]) - 1]
            request["labels"] = sorted({*request["labels"], *body["labels"]})
            return 200, [{"name": label} for label in request["labels"]]
        return None


@pytest.fixture(params=["gitlab", "github"])
def forge(request: pytest.FixtureRequest) -> Iterator[Forge]:
    f = Forge(request.param)
    yield f
    f.server.shutdown()


def review(forge: Forge, *extra: str) -> tuple[str, ...]:
    return ("--review-branch", "switchover", "--review-request", forge.dialect, "--forge-api", forge.url, *extra)


def test_a_change_for_review_opens_one_request_with_its_labels(env: tuple[FakeAPI, Path], forge: Forge, tmp_path: Path) -> None:
    labels = ("--review-label", "merge", "--review-label", "switchover")
    assert run(env, "run", *TEMPLATE, *review(forge, "--review-project", "group/config", *labels)) == 1
    assert len(forge.requests) == 1
    request = forge.requests[0]
    got = summary(tmp_path)
    if forge.dialect == "gitlab":
        assert (request["source_branch"], request["target_branch"], request["labels"]) == (
            "switchover",
            "main",
            ["merge", "switchover"],
        )
        assert forge.calls[-1][1] == "/projects/group/config/merge_requests"
        assert got["request"] == request["web_url"]
    else:
        assert (request["head"], request["base"], request["labels"]) == ("switchover", "main", ["merge", "switchover"])
        assert forge.calls[-1][1] == "/repos/group/config/issues/1/labels"
        assert got["request"] == request["html_url"]
    assert request["title"] == "Switchover: change apps/web.yaml"
    # the repository binding's token signs the request in
    assert {call[4] for call in forge.calls} == {"Bearer secret"}
    # a resumed run finds the open request again and opens no second one
    assert run(env, "run", *TEMPLATE, *review(forge, "--review-project", "group/config", *labels)) == 1
    assert len(forge.requests) == 1
    assert summary(tmp_path)["request"] == got["request"]


def test_a_review_request_carries_its_description_and_keeps_it_when_found_again(env: tuple[FakeAPI, Path], forge: Forge) -> None:
    described = ("--review-project", "group/config", "--review-description", "The data step succeeded; ${replicas} replicas.")
    field = "description" if forge.dialect == "gitlab" else "body"
    assert run(env, "run", *TEMPLATE, *review(forge, *described)) == 1
    assert len(forge.requests) == 1
    assert forge.requests[0][field] == "The data step succeeded; 3 replicas."
    # someone emptied it, or an older run opened the request without one: a resumed run writes it again
    forge.requests[0][field] = ""
    assert run(env, "run", *TEMPLATE, *review(forge, *described)) == 1
    assert len(forge.requests) == 1
    assert forge.requests[0][field] == "The data step succeeded; 3 replicas."
    # without a description a resumed run leaves the request's alone
    forge.requests[0][field] = "written by a person"
    assert run(env, "run", *TEMPLATE, *review(forge, "--review-project", "group/config")) == 1
    assert forge.requests[0][field] == "written by a person"


def test_a_review_description_that_names_a_value_not_given_is_refused(env: tuple[FakeAPI, Path], forge: Forge) -> None:
    with pytest.raises(SystemExit, match="review description"):
        run(env, "run", *TEMPLATE, *review(forge, "--review-description", "${missing}"))
    assert forge.requests == []


def test_the_review_request_signs_in_with_the_bindings_api_token_when_it_has_one(env: tuple[FakeAPI, Path], forge: Forge) -> None:
    (env[1] / "apiToken").write_text("api-secret\n")
    assert run(env, "run", *TEMPLATE, *review(forge, "--review-project", "group/config")) == 1
    assert {call[4] for call in forge.calls} == {"Bearer api-secret"}


def test_the_review_project_and_the_forge_api_come_from_the_clone_url() -> None:
    assert gc.project_of("https://git.example.com/group/sub/config.git") == "group/sub/config"
    assert gc.project_of("https://git.example.com/group/config") == "group/config"
    assert gc.forge_api("gitlab", "https://git.example.com/group/config.git") == "https://git.example.com/api/v4"
    assert gc.forge_api("github", "https://github.com/owner/config.git") == "https://api.github.com"
    assert gc.forge_api("github", "https://git.example.com/owner/config.git") == "https://git.example.com/api/v3"


def test_a_review_request_needs_a_review_branch(env: tuple[FakeAPI, Path]) -> None:
    with pytest.raises(SystemExit, match="--review-request needs --review-branch"):
        run(env, "run", *TEMPLATE, "--review-request", "gitlab")


def test_the_wait_for_the_merge_and_the_apply_reports_its_progress(
    env: tuple[FakeAPI, Path], forge: Forge, capsys: pytest.CaptureFixture[str], monkeypatch: pytest.MonkeyPatch
) -> None:
    # the wait looks three times, and each look reports where it is
    monkeypatch.setattr(gc, "PROGRESS_INTERVAL", 0)

    def thrice(_timeout: float, attempt: Any, **_: Any) -> Any:
        attempt()
        attempt()
        return attempt()

    monkeypatch.setattr(gc, "wait", thrice)
    assert run(env, "run", *TEMPLATE, *review(forge, "--review-project", "group/config")) == 1
    err = capsys.readouterr().err
    url = forge.requests[0].get("web_url") or forge.requests[0].get("html_url")
    assert f"opened {url}" in err
    assert err.count(f"waiting for main to hold apps/web.yaml from switchover ({url})") == 3


def test_a_pushed_branch_the_forge_does_not_know_yet_is_asked_for_again(
    env: tuple[FakeAPI, Path], forge: Forge, monkeypatch: pytest.MonkeyPatch
) -> None:
    # GitLab and GitHub record a push only after it answered: a review request opened right after the push of a new branch
    # is refused for a source branch they do not know yet, which the action asks for again
    monkeypatch.setattr(gc, "BRANCH_RETRY_INTERVAL", 0)
    forge.unknown_branch = 2
    assert run(env, "run", *TEMPLATE, *review(forge, "--review-project", "group/config")) == 1
    assert len(forge.requests) == 1


def test_a_branch_the_forge_never_knows_ends_the_step(
    env: tuple[FakeAPI, Path], forge: Forge, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(gc, "BRANCH_RETRY_INTERVAL", 0)
    forge.unknown_branch = 1000
    with pytest.raises(SystemExit, match="does not know the branch switchover"):
        run(env, "run", *TEMPLATE, *review(forge, "--review-project", "group/config"))
    assert not forge.requests


def test_a_repeated_run_with_other_content_keeps_the_first_record(env: tuple[FakeAPI, Path], origin: Path) -> None:
    """A run repeated with other content finds the first run's change on the branch: the undo still puts back what was
    there before the first run, not the first run's content."""
    assert run(env, "run", *TEMPLATE) == 1
    assert run(env, "run", "--template", "replicas: 9\n") == 1
    assert git(origin, "show", "main:apps/web.yaml") == "replicas: 9"
    assert run(env, "undo", "--wait-resource", "") == 0
    assert git(origin, "show", "main:apps/web.yaml") == "replicas: 1"


def test_a_partly_failed_repeated_run_keeps_the_first_record(
    env: tuple[FakeAPI, Path], origin: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A repeated run with other content that fails before the branch holds it leaves the first run's change: a later
    run still keeps the first run's record, and the undo puts back what was there before the first run."""
    assert run(env, "run", *TEMPLATE) == 1

    def failing(*_: Any) -> Any:
        raise SystemExit("the push failed")

    with monkeypatch.context() as m:
        m.setattr(gc, "change", failing)
        with pytest.raises(SystemExit, match="push failed"):
            run(env, "run", "--template", "replicas: 9\n")
    assert git(origin, "show", "main:apps/web.yaml") == "replicas: 3"
    assert run(env, "run", "--template", "replicas: 9\n") == 1
    assert run(env, "undo", "--wait-resource", "") == 0
    assert git(origin, "show", "main:apps/web.yaml") == "replicas: 1"
