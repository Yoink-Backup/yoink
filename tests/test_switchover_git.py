"""The switchover action git-commit-and-wait (procedures/switchover/git/git_change.py with kube.py): the template rendered
into one file, committed once, recorded before the push, waited for until the cluster reports a commit that holds it
(the commit or a later one), and taken back by its undo unless someone changed the file since. A bare repository on
disk stands in for the Git server, the in-memory API server (kube_fake) for the cluster.

Usage: pytest tests/test_switchover_git.py"""

from __future__ import annotations

import json
import subprocess
import sys
from typing import TYPE_CHECKING, Any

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
        "after": "replicas: 3\n",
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
        json.dumps({"branch": "main", "path": "apps/web.yaml", "before": "replicas: 1\n", "after": "replicas: 3\n"})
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
