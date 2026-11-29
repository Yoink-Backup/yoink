"""scripts/collection_release.py: what goes into the collection, and when nothing does."""

from __future__ import annotations

import base64
import hashlib
import json
import os
import subprocess
import urllib.parse
from typing import TYPE_CHECKING, Any

import pytest

import build_release
import collection_release

if TYPE_CHECKING:
    from pathlib import Path

SERVER = "https://gitlab.example"
COLLECTION_API = f"{SERVER}/api/v4/projects/tools%2Fcollection"
LFS = f"{SERVER}/tools/collection.git"
DOWNLOADS = "https://files.example/releases"
RELEASES = f"{DOWNLOADS}/{build_release.PROGRAM}/1.0.0/"
FOLDER = f"files/{build_release.PROGRAM}"
ATTRIBUTES_LINE = f"{FOLDER}/{build_release.PROGRAM}_* filter=lfs diff=lfs merge=lfs -text"


def release_binaries(version: str = "1.0.0") -> dict[str, bytes]:
    return {
        build_release.binary_name(version, goos, goarch): f"{goos}-{goarch}-{version}".encode()
        for goos, goarch in build_release.PLATFORMS
    }


def answer(status: int, body: Any) -> tuple[int, bytes]:
    return status, json.dumps(body).encode()


class SelfService:
    """GitLab, the collection's Git LFS server and the release's file repository, as the release job meets them."""

    def __init__(self, *, files: dict[str, str] | None = None, held: set[str] | None = None, newest: str = "v1.0.0") -> None:
        self.newest = newest
        self.files = dict(files or {})
        self.binaries = release_binaries()
        self.sums = "".join(f"{hashlib.sha256(data).hexdigest()}  {name}\n" for name, data in self.binaries.items())
        self.held = held or set()
        self.uploads: dict[str, bytes] = {}
        self.commits: list[dict[str, Any]] = []
        self.merge_requests: list[dict[str, Any]] = []
        self.branches: set[str] = set()
        self.calls: list[tuple[str, str, dict[str, str]]] = []

    def __call__(self, url: str, *, method: str, headers: dict[str, str], data: bytes | None = None) -> tuple[int, bytes]:
        self.calls.append((method, url, headers))
        if url.startswith(RELEASES):
            return self.release_file(url.removeprefix(RELEASES))
        if url.startswith(f"{SERVER}/api/v4/projects/7/releases"):
            assert headers["JOB-TOKEN"] == "job-token"
            return answer(200, [{"tag_name": self.newest}])
        if url.startswith(f"{LFS}/"):
            return self.lfs(url.removeprefix(f"{LFS}/"), method, headers, data)
        if url.startswith(f"{COLLECTION_API}/"):
            return self.api(url.removeprefix(f"{COLLECTION_API}/"), method, data)
        return 404, b""

    def release_file(self, name: str) -> tuple[int, bytes]:
        if name.endswith("SHA256SUMS"):
            return 200, self.sums.encode()
        return (200, self.binaries[name]) if name in self.binaries else (404, b"")

    def read(self, path: str) -> tuple[int, bytes]:
        if path.startswith("repository/files/"):
            name = urllib.parse.unquote(path.removeprefix("repository/files/").split("/raw", maxsplit=1)[0])
            return (200, self.files[name].encode()) if name in self.files else (404, b"")
        if path.startswith("repository/tree"):
            return answer(200, [{"path": name, "type": "blob"} for name in self.files if name.startswith(f"{FOLDER}/")])
        if path.startswith("repository/branches/"):
            found = urllib.parse.unquote(path.removeprefix("repository/branches/")) in self.branches
            return (200, b"{}") if found else (404, b"")
        if path.startswith("merge_requests?"):
            branch = urllib.parse.parse_qs(urllib.parse.urlsplit(path).query)["source_branch"][0]
            return answer(200, [mr for mr in self.merge_requests if mr["source_branch"] == branch])
        return 404, b""

    def api(self, path: str, method: str, data: bytes | None) -> tuple[int, bytes]:
        if method == "GET":
            return self.read(path)
        body = json.loads(data) if data else {}
        if path == "merge_requests" and method == "POST":
            self.merge_requests.append({**body, "state": "opened", "web_url": f"{SERVER}/mr/1"})
            return answer(201, self.merge_requests[-1])
        if path == "repository/commits" and method == "POST":
            self.commits.append(body)
            self.branches.add(body["branch"])
            return answer(201, {})
        return 404, b""

    def lfs(self, path: str, method: str, headers: dict[str, str], data: bytes | None) -> tuple[int, bytes]:
        if path == "info/lfs/objects/batch" and method == "POST":
            objects = []
            for item in json.loads(data or b"{}")["objects"]:
                href = f"{LFS}/gitlab-lfs/objects/{item['oid']}/{item['size']}"
                header = {
                    "Authorization": headers["Authorization"],
                    "Content-Type": "application/octet-stream",
                    "Transfer-Encoding": "chunked",
                }
                upload = {"upload": {"href": href, "header": header}}
                objects.append(item if item["oid"] in self.held else {**item, "actions": upload})
            return answer(200, {"objects": objects})
        if path.startswith("gitlab-lfs/objects/") and method == "PUT":
            assert "Transfer-Encoding" not in headers, "the whole object goes with its length, not chunked"
            assert headers["Authorization"].startswith("Basic ")
            self.uploads[path.removeprefix("gitlab-lfs/objects/").split("/", maxsplit=1)[0]] = data or b""
            return 200, b""
        return 404, b""


def environment(**extra: str) -> dict[str, str]:
    return {
        "COLLECTION_TOKEN": "collection-secret",
        "COLLECTION_PROJECT": "tools/collection",
        "COLLECTION_FOLDER": FOLDER,
        "COLLECTION_MERGE_LABEL": "merge",
        "RELEASE_DOWNLOAD_URL": DOWNLOADS,
        "CI_SERVER_URL": SERVER,
        "CI_API_V4_URL": f"{SERVER}/api/v4",
        "CI_PROJECT_ID": "7",
        "CI_PROJECT_URL": f"{SERVER}/tools/program",
        "CI_JOB_TOKEN": "job-token",
        **extra,
    }


def run(monkeypatch: pytest.MonkeyPatch, server: SelfService, env: dict[str, str]) -> int:
    monkeypatch.setattr(collection_release, "request", server)
    monkeypatch.setattr(os, "environ", env)
    return collection_release.main()


def test_the_collection_names_its_binaries_without_the_version() -> None:
    names = [collection_release.collection_name(goos, goarch) for goos, goarch in build_release.PLATFORMS]
    assert names == [
        "yoink_linux_amd64",
        "yoink_linux_arm64",
        "yoink_darwin_amd64",
        "yoink_darwin_arm64",
        "yoink_windows_amd64.exe",
        "yoink_windows_arm64.exe",
    ]


def test_a_pointer_file_is_the_one_git_lfs_writes() -> None:
    digest = hashlib.sha256(b"binary").hexdigest()
    assert collection_release.pointer(b"binary") == f"version https://git-lfs.github.com/spec/v1\noid sha256:{digest}\nsize 6\n"


def test_gitattributes_gets_the_binaries_line_once_and_keeps_its_other_lines() -> None:
    assert collection_release.with_attributes("", ATTRIBUTES_LINE) == f"{ATTRIBUTES_LINE}\n"
    assert collection_release.with_attributes("*.png binary", ATTRIBUTES_LINE) == f"*.png binary\n{ATTRIBUTES_LINE}\n"
    assert collection_release.with_attributes(f"*.png binary\n{ATTRIBUTES_LINE}\n", ATTRIBUTES_LINE) is None


def test_git_stores_the_binaries_with_lfs_and_version_as_a_plain_file(tmp_path: Path) -> None:
    # git itself decides which path the line covers (`git check-attr`), as it does in the collection's checkouts
    subprocess.run(["git", "init", "--quiet", str(tmp_path)], check=True)
    (tmp_path / ".gitattributes").write_text(collection_release.with_attributes("", ATTRIBUTES_LINE) or "")
    binaries = [f"files/yoink/{collection_release.collection_name(goos, goarch)}" for goos, goarch in build_release.PLATFORMS]
    paths = [*binaries, f"{FOLDER}/VERSION"]
    result = subprocess.run(
        ["git", "-C", str(tmp_path), "check-attr", "filter", "--", *paths], check=True, capture_output=True, text=True
    )
    filters = dict(line.rsplit(": filter: ", maxsplit=1) for line in result.stdout.splitlines())
    assert {path: filters[path] for path in binaries} == dict.fromkeys(binaries, "lfs")
    assert filters[f"{FOLDER}/VERSION"] == "unspecified"


@pytest.mark.parametrize(
    ("candidate", "current", "want"),
    [
        ("1.0.0", None, True),
        ("1.0.1", "1.0.0", True),
        ("1.10.0", "1.9.0", True),
        ("1.0.0", "1.0.0", False),
        ("1.0.0", "1.1.0", False),
    ],
)
def test_only_a_newer_release_replaces_what_the_collection_holds(candidate: str, current: str | None, want: bool) -> None:
    assert collection_release.newer(candidate, current) is want


def test_the_release_goes_into_the_collection_as_lfs_objects_with_a_merge_request_labelled_merge(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    server = SelfService(files={".gitattributes": "*.png binary\n"})
    assert run(monkeypatch, server, environment(CI_COMMIT_TAG="v1.0.0", CI_COMMIT_REF_PROTECTED="true")) == 0
    assert sorted(server.uploads.values()) == sorted(server.binaries.values())
    [commit] = server.commits
    assert commit["branch"] == "yoink-1.0.0"
    assert commit["start_branch"] == "main"
    actions = {action["file_path"]: action for action in commit["actions"]}
    linux = actions["files/yoink/yoink_linux_amd64"]
    assert linux["action"] == "create"
    assert linux["content"] == collection_release.pointer(server.binaries["yoink_1.0.0_linux_amd64"])
    assert "files/yoink/yoink_windows_arm64.exe" in actions
    assert actions["files/yoink/VERSION"]["content"] == "1.0.0\n"
    assert actions[".gitattributes"] == {
        "action": "update",
        "file_path": ".gitattributes",
        "content": f"*.png binary\n{ATTRIBUTES_LINE}\n",
    }
    [merge_request] = server.merge_requests
    assert merge_request["labels"] == "merge"
    assert merge_request["source_branch"] == "yoink-1.0.0"
    assert merge_request["target_branch"] == "main"
    output = capsys.readouterr()
    assert "merge request for yoink 1.0.0" in output.out
    assert "collection-secret" not in output.out + output.err
    batch = next(call for call in server.calls if call[1].endswith("/info/lfs/objects/batch"))
    assert batch[2]["Authorization"] == "Basic " + base64.b64encode(b"yoink:collection-secret").decode()


def test_main_brings_the_newest_release_and_replaces_the_older_one(monkeypatch: pytest.MonkeyPatch) -> None:
    held = {hashlib.sha256(b"linux-amd64-1.0.0").hexdigest()}
    files = {
        "files/yoink/VERSION": "0.9.0\n",
        "files/yoink/yoink_linux_amd64": "pointer",
        ".gitattributes": f"{ATTRIBUTES_LINE}\n",
    }
    server = SelfService(files=files, held=held)
    assert run(monkeypatch, server, environment()) == 0
    assert len(server.uploads) == len(build_release.PLATFORMS) - 1, "an object the server holds is not sent again"
    actions = {action["file_path"]: action["action"] for action in server.commits[0]["actions"]}
    assert actions["files/yoink/yoink_linux_amd64"] == "update"
    assert actions["files/yoink/yoink_darwin_arm64"] == "create"
    assert actions["files/yoink/VERSION"] == "update"
    assert ".gitattributes" not in actions


@pytest.mark.parametrize("held", ["1.0.0\n", "1.2.0\n"])
def test_nothing_happens_when_the_collection_holds_the_release_or_a_newer_one(
    held: str, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    server = SelfService(files={"files/yoink/VERSION": held})
    assert run(monkeypatch, server, environment()) == 0
    assert server.commits == []
    assert server.merge_requests == []
    assert "nothing to do" in capsys.readouterr().out


def test_a_merge_request_of_the_release_in_any_state_is_left_as_it_is(monkeypatch: pytest.MonkeyPatch) -> None:
    server = SelfService()
    server.merge_requests.append({"source_branch": "yoink-1.0.0", "state": "closed", "web_url": f"{SERVER}/mr/9"})
    assert run(monkeypatch, server, environment()) == 0
    assert server.commits == []
    assert len(server.merge_requests) == 1


def test_a_branch_left_by_an_earlier_run_gets_its_merge_request(monkeypatch: pytest.MonkeyPatch) -> None:
    server = SelfService()
    server.branches.add("yoink-1.0.0")
    assert run(monkeypatch, server, environment()) == 0
    assert server.commits == []
    assert [mr["source_branch"] for mr in server.merge_requests] == ["yoink-1.0.0"]


def test_a_binary_that_does_not_match_its_checksum_is_never_committed(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    server = SelfService()
    server.binaries["yoink_1.0.0_darwin_amd64"] = b"tampered"
    assert run(monkeypatch, server, environment()) == 1
    assert "darwin_amd64 does not match its checksum" in capsys.readouterr().err
    assert server.uploads == {}
    assert server.commits == []


def test_without_the_token_or_on_an_unprotected_tag_nothing_is_called(monkeypatch: pytest.MonkeyPatch) -> None:
    server = SelfService()
    without_token = environment()
    del without_token["COLLECTION_TOKEN"]
    assert run(monkeypatch, server, without_token) == 1
    assert run(monkeypatch, server, environment(CI_COMMIT_TAG="v1.0.0", CI_COMMIT_REF_PROTECTED="false")) == 1
    assert server.calls == []


def test_main_leaves_a_release_published_under_a_former_name_alone(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    server = SelfService(newest="v0.1.0")
    assert run(monkeypatch, server, environment()) == 0
    assert [url for _, url, _ in server.calls if not url.startswith(f"{SERVER}/api/v4/projects/7/releases")] == []
    assert "released under a former name" in capsys.readouterr().out
