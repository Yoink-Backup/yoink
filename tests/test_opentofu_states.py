"""The OpenTofu states procedure's script (procedures/opentofu-states/tofu_states.py, a file of its runtime): its capture
writes a GitLab project's OpenTofu states, at the serials GitLab lists and without the excluded ones, with their index
into one archive, read with the binding's GITLAB_TOKEN only; load-sql and verify-sql check that archive against its index
and write the psql scripts that load the states into the schema of OpenTofu's pg backend and check them there.

Usage: pytest tests/test_opentofu_states.py"""

from __future__ import annotations

import base64
import importlib.util
import io
import json
import sys
import tarfile
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import TYPE_CHECKING
from urllib.parse import quote

import pytest

if TYPE_CHECKING:
    from collections.abc import Iterator
    from types import ModuleType

SCRIPT = Path(__file__).resolve().parents[1] / "procedures/opentofu-states/tofu_states.py"
TOKEN = "glpat-test"


def load() -> ModuleType:
    spec = importlib.util.spec_from_file_location("tofu_states", SCRIPT)
    assert spec is not None
    assert spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


states = load()


class GitLab:
    """A GitLab that lists a project's states, over two pages, and serves each one's latest version."""

    def __init__(self, names: list[str]) -> None:
        self.states = {name: json.dumps({"version": 4, "serial": 3, "lineage": name}) for name in names}
        self.seen: list[str] = []
        self.url = ""


@pytest.fixture
def gitlab(request: pytest.FixtureRequest) -> Iterator[GitLab]:  # noqa: C901 - the fake GitLab's handlers
    g = GitLab(request.param)

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_: object) -> None:
            pass

        def answer(self, body: bytes, status: int = 200) -> None:
            self.send_response(status)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def authorized(self) -> bool:
            g.seen.append(f"{self.command} {self.path} {self.headers.get('Authorization')}")
            if self.headers.get("Authorization") != f"Bearer {TOKEN}":
                self.answer(b"no", 401)
                return False
            return True

        def do_POST(self) -> None:
            if not self.authorized():
                return
            request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            names = list(g.states)
            after = request["variables"]["after"]
            page = names[:1] if after is None else names[1:]
            data = {
                "project": {
                    "terraformStates": {
                        "nodes": [{"name": n, "latestVersion": {"serial": 3}} for n in page]
                        + ([{"name": "empty", "latestVersion": None}] if after is None else []),
                        "pageInfo": {"hasNextPage": after is None and len(names) > 1, "endCursor": "c1"},
                    }
                }
            }
            self.answer(json.dumps({"data": data}).encode())

        def do_GET(self) -> None:
            if not self.authorized():
                return
            for name, state in g.states.items():
                if self.path == f"/api/v4/projects/group%2Fproject/terraform/state/{quote(name, safe='')}/versions/3":
                    self.answer(state.encode())
                    return
            self.answer(b"not found", 404)

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    g.url = f"http://127.0.0.1:{server.server_port}"
    yield g
    server.shutdown()


def capture(g: GitLab, exclude: str | None = None) -> bytes:
    out = io.BytesIO()
    args = ["capture", "--url", g.url, "--project", "group/project"]
    if exclude is not None:
        args += ["--exclude", exclude]
    states.main(args, stdin=io.BytesIO(), stdout=out, environ={"GITLAB_TOKEN": TOKEN})
    return out.getvalue()


def files(archive: bytes) -> dict[str, bytes]:
    with tarfile.open(fileobj=io.BytesIO(archive)) as tar:
        return {m.name: tar.extractfile(m).read() for m in tar.getmembers() if m.isfile()}  # type: ignore[union-attr]


def script(command: str, archive: bytes) -> str:
    out = io.BytesIO()
    states.main([command], stdin=io.BytesIO(archive), stdout=out, environ={})
    return out.getvalue().decode()


@pytest.mark.parametrize("gitlab", [["network", "prod/cluster", "live--sec--vpn"]], indirect=True)
def test_the_capture_writes_every_state_and_its_index(gitlab: GitLab) -> None:
    archive = files(capture(gitlab, "live--sec--.*"))
    for name in ("network", "prod/cluster"):
        assert archive[f"states/{states.state_file(name)}"].decode() == gitlab.states[name]
    assert f"states/{states.state_file('live--sec--vpn')}" not in archive
    index = json.loads(archive["index.json"])
    assert index["project"] == "group/project"
    assert [s["name"] for s in index["states"]] == ["network", "prod/cluster"]
    assert all(s["serial"] == 3 and len(s["sha256"]) == 64 and s["size"] > 0 for s in index["states"])
    assert all(seen.endswith(f"Bearer {TOKEN}") for seen in gitlab.seen)
    assert not any("live--sec--vpn/versions" in seen for seen in gitlab.seen)


@pytest.mark.parametrize("gitlab", [["live--sec--vpn"]], indirect=True)
def test_a_capture_without_a_state_fails(gitlab: GitLab) -> None:
    # an empty point would pass for a backup
    with pytest.raises(SystemExit, match="has no state"):
        capture(gitlab, "live--sec--.*")


@pytest.mark.parametrize("gitlab", [["network"]], indirect=True)
def test_a_capture_needs_its_token(gitlab: GitLab) -> None:
    with pytest.raises(SystemExit, match="GITLAB_TOKEN"):
        states.main(
            ["capture", "--url", gitlab.url, "--project", "group/project"], stdin=io.BytesIO(), stdout=io.BytesIO(), environ={}
        )


@pytest.mark.parametrize("gitlab", [["network", "prod/cluster"]], indirect=True)
def test_the_scripts_load_and_check_every_indexed_state(gitlab: GitLab) -> None:
    archive = capture(gitlab)
    load = script("load-sql", archive)
    for want in (
        "BEGIN;\nCREATE SCHEMA terraform_remote_state;\n",
        "CREATE TABLE terraform_remote_state.states (id bigserial PRIMARY KEY, name text UNIQUE NOT NULL, data text NOT NULL);\n",
        "'prod/cluster', convert_from(decode('"
        + base64.b64encode(gitlab.states["prod/cluster"].encode()).decode()
        + "', 'base64'), 'UTF8'));\n",
        "COMMIT;\n",
    ):
        assert want in load
    verify = script("verify-sql", archive)
    for entry in json.loads(files(archive)["index.json"])["states"]:
        assert f"('{entry['name']}', '{entry['sha256']}')" in verify
    assert "IF restored <> 2 THEN" in verify
    assert "RAISE EXCEPTION" in verify


@pytest.mark.parametrize("gitlab", [["network", "prod/cluster"]], indirect=True)
def test_load_sql_keeps_index_order_and_exact_bytes_across_chunks(gitlab: GitLab, tmp_path: Path) -> None:
    gitlab.states["network"] = json.dumps({"value": "x" * (512 << 10)})
    members = files(capture(gitlab))
    archive = io.BytesIO()
    with tarfile.open(fileobj=archive, mode="w") as tar:
        for name, data in reversed(members.items()):
            info = tarfile.TarInfo(name)
            info.size = len(data)
            tar.addfile(info, io.BytesIO(data))
    archive.seek(0)
    out = io.BytesIO()
    states.main(["load-sql", "--scratch", str(tmp_path)], archive, out, {})
    sql = out.getvalue()
    assert sql.index(b"'network'") < sql.index(b"'prod/cluster'")
    for state in gitlab.states.values():
        assert base64.b64encode(state.encode()) in sql
    assert list(tmp_path.iterdir()) == []


def test_a_name_is_a_quoted_literal() -> None:
    assert states.literal("it's") == "'it''s'"
    with pytest.raises(ValueError, match="NUL"):
        states.literal("a\0b")


def test_a_state_file_is_its_escaped_name() -> None:
    # as the earlier capture named them, so its archives read alike
    assert states.state_file("prod/cluster") == "prod%2Fcluster.tfstate"
    assert states.state_file("a b:c;d") == "a%20b:c;d.tfstate"


@pytest.mark.parametrize("gitlab", [["network"]], indirect=True)
def test_the_scripts_refuse_a_state_that_is_not_as_indexed(gitlab: GitLab) -> None:
    archive = files(capture(gitlab))
    broken = io.BytesIO()
    with tarfile.open(fileobj=broken, mode="w") as tar:
        for name in (f"states/{states.state_file('network')}", "index.json"):
            data = archive[name]
            if name != "index.json":
                data = data[:-2] + b"y" + data[-1:]
            info = tarfile.TarInfo(name)
            info.size = len(data)
            tar.addfile(info, io.BytesIO(data))
    for command in ("load-sql", "verify-sql"):
        out = io.BytesIO()
        with pytest.raises(SystemExit, match="not as indexed"):
            states.main([command], io.BytesIO(broken.getvalue()), out, {})
        assert out.getvalue() == b""
    with pytest.raises(SystemExit, match="no index"):
        script("verify-sql", b"")


def test_the_commands_check_their_arguments() -> None:
    for args in ([], ["push"], ["capture"], ["capture", "--url", "http://gitlab"], ["load-sql", "states.tar"]):
        with pytest.raises(SystemExit):
            states.main(args, stdin=io.BytesIO(), stdout=io.BytesIO(), environ={"GITLAB_TOKEN": TOKEN})
