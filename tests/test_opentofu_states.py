"""The OpenTofu states procedure's script (procedures/opentofu-states/tofu_states.py, a file of its runtime): its capture
writes a GitLab project's OpenTofu states, at the serials GitLab lists and without the excluded ones, with their index
into one archive, read with the binding's GITLAB_TOKEN only; load-sql and verify-sql check that archive against its index
and write the psql scripts that load the states into the schema of OpenTofu's pg backend and check them there.

Usage: pytest tests/test_opentofu_states.py"""

from __future__ import annotations

import base64
import contextlib
import hashlib
import importlib.util
import io
import json
import re
import sys
import tarfile
import threading
from datetime import UTC, datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import TYPE_CHECKING
from unittest.mock import patch
from urllib.parse import quote, unquote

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


def test_archive_state_inspection_parses_and_hashes_each_payload_once() -> None:
    data = b'{"serial": 12, "lineage": "sample"}'
    digest = hashlib.sha256(data).hexdigest()
    with (
        patch.object(json, "loads", wraps=json.loads) as parse,
        patch.object(hashlib, "sha256", wraps=hashlib.sha256) as hash_,
    ):
        member = states.inspect_state(data, None)
    parse.assert_called_once_with(data)
    hash_.assert_called_once_with(data)
    assert member.valid_json
    assert member.sha256 == digest
    assert member.version == states.Version(12, "sample", digest)


class GitLab:
    """A GitLab that lists a project's states, over two pages, and serves each one's latest version."""

    def __init__(self, names: list[str]) -> None:
        self.states = {name: json.dumps({"version": 4, "serial": 3, "lineage": name}) for name in names}
        # the states it lists without a version, such as one a lock made and nothing wrote
        self.versionless = ["empty"]
        self.serials: dict[str, int] = {}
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
                        "nodes": [{"name": n, "latestVersion": {"serial": g.serials.get(n, 3)}} for n in page]
                        + ([{"name": n, "latestVersion": None} for n in g.versionless] if after is None else []),
                        "pageInfo": {"hasNextPage": after is None and len(names) > 1, "endCursor": "c1"},
                    }
                }
            }
            self.answer(json.dumps({"data": data}).encode())

        def do_GET(self) -> None:
            if not self.authorized():
                return
            for name, state in g.states.items():
                serial = g.serials.get(name, 3)
                if self.path == f"/api/v4/projects/group%2Fproject/terraform/state/{quote(name, safe='')}/versions/{serial}":
                    self.answer(state.encode())
                    return
            self.answer(b"not found", 404)

        def do_DELETE(self) -> None:
            if not self.authorized():
                return
            for name in [*g.states, *g.versionless]:
                if self.path == f"/api/v4/projects/group%2Fproject/terraform/state/{quote(name, safe='')}":
                    g.states.pop(name, None)
                    g.versionless = [n for n in g.versionless if n != name]
                    self.answer(b"", 204)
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
    assert index["versionless"] == ["empty"]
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


def tfstate(lineage: str, serial: int, value: str = "") -> bytes:
    return json.dumps({"version": 4, "lineage": lineage, "serial": serial, "outputs": {"value": value}}).encode()


def point(point_states: dict[str, bytes]) -> bytes:
    """A point's archive as capture writes it."""
    out = io.BytesIO()
    with tarfile.open(fileobj=out, mode="w", format=tarfile.PAX_FORMAT) as tar:
        index = []
        for name, data in point_states.items():
            index.append(
                {
                    "name": name,
                    "serial": json.loads(data)["serial"],
                    "size": len(data),
                    "sha256": hashlib.sha256(data).hexdigest(),
                }
            )
            info = tarfile.TarInfo(f"states/{states.state_file(name)}")
            info.size = len(data)
            tar.addfile(info, io.BytesIO(data))
        body = json.dumps({"project": "group/project", "states": index}).encode()
        info = tarfile.TarInfo("index.json")
        info.size = len(body)
        tar.addfile(info, io.BytesIO(body))
    return out.getvalue()


class LiveGitLab:
    """GitLab's Terraform state API of one project: its states (None: a state that holds no version yet), their locks,
    and every write it took."""

    def __init__(self) -> None:
        self.states: dict[str, bytes | None] = {}
        self.locks: dict[str, str] = {}
        # when each lock was taken, as GitLab answers it (Created): one taken here is taken now
        self.locked_at: dict[str, str] = {}
        self.writes: list[tuple[str, str]] = []
        self.calls: list[str] = []
        self.failing: set[str] = set()
        # the serials of each state's versions whose files GitLab cannot read (500): its database restored without its
        # object store; the state's latest version is its highest serial, lost or not
        self.lost: dict[str, set[int]] = {}
        self.url = ""


STATE_PATH = re.compile(r"/api/v4/projects/group%2Fproject/terraform/state/([^/?]+)(/lock|/versions/(\d+))?(?:\?ID=([^&]*))?")


def NOW() -> str:  # noqa: N802 - a constant's look
    """The time as GitLab's JSON writes a lock's Created: UTC with milliseconds."""
    return datetime.now(UTC).isoformat(timespec="milliseconds").replace("+00:00", "Z")


# a lock the target's GitLab database came with: a source's pipeline held it when the database was backed up
RESTORED_AT = "2026-01-01T00:00:00.000Z"
# a lock another process took after the push began
LATER_AT = "2999-01-01T00:00:00.000Z"


def serial(data: bytes | None) -> int:
    return -1 if data is None else int(json.loads(data)["serial"])


@pytest.fixture
def live() -> Iterator[LiveGitLab]:  # noqa: C901 - the fake GitLab's handlers
    g = LiveGitLab()

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_: object) -> None:
            pass

        def answer(self, status: int, body: bytes = b"") -> None:
            self.send_response(status)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def route(self) -> tuple[str, bool, int | None, str | None] | None:
            """The state's name, whether the path is its lock, the version the path names and the lock ID."""
            g.calls.append(f"{self.command} {self.path}")
            match = STATE_PATH.fullmatch(self.path)
            if self.headers.get("Authorization") != f"Bearer {TOKEN}" or match is None:
                self.answer(401 if match else 404)
                return None
            version = int(match[3]) if match[3] is not None else None
            return unquote(match[1]), match[2] == "/lock", version, unquote(match[4]) if match[4] is not None else None

        def body(self) -> bytes:
            return self.rfile.read(int(self.headers.get("Content-Length") or 0))

        def do_GET(self) -> None:
            if (route := self.route()) is None:
                return
            name, _, version, _ = route
            lost = g.lost.get(name, set())
            if name not in g.states and not lost:
                self.answer(404)
                return
            data = g.states.get(name)
            if version is not None:
                if version in lost:
                    self.answer(500)
                else:
                    self.answer(200, data or b"") if data is not None and serial(data) == version else self.answer(404)
                return
            if lost and max(lost) > serial(data):
                self.answer(500)
                return
            self.answer(204) if data is None else self.answer(200, data)

        def do_POST(self) -> None:
            if (route := self.route()) is None:
                return
            name, lock, _, lock_id = route
            data = self.body()
            if lock:
                info = json.loads(data)
                assert {"ID", "Operation", "Info", "Who", "Version", "Created", "Path"} <= info.keys()
                if name in g.locks:
                    created = g.locked_at.get(name, NOW())
                    self.answer(409, json.dumps({"ID": g.locks[name], "Who": "someone", "Created": created}).encode())
                    return
                g.states.setdefault(name, None)
                g.locks[name] = info["ID"]
                g.locked_at[name] = NOW()
                self.answer(200, data)
                return
            if g.locks.get(name) != lock_id:
                self.answer(409)
                return
            if name in g.failing:
                self.answer(500)
                return
            if serial(data) in g.lost.get(name, set()):
                # GitLab's unique version per serial (ActiveRecord::RecordNotUnique)
                self.answer(422)
                return
            g.states[name] = data
            g.writes.append((name, hashlib.sha256(data).hexdigest()))
            self.answer(200)

        def do_DELETE(self) -> None:
            if (route := self.route()) is None:
                return
            name, lock, version, lock_id = route
            if version is not None:
                if version not in g.lost.get(name, set()):
                    self.answer(404)
                    return
                g.lost[name].discard(version)
                self.answer(204)
                return
            if not lock or name not in g.states:
                self.answer(404)
                return
            if name in g.locks and g.locks[name] != lock_id:
                self.answer(409)
                return
            g.locks.pop(name, None)
            g.locked_at.pop(name, None)
            self.answer(200)

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    g.url = f"http://127.0.0.1:{server.server_port}"
    yield g
    server.shutdown()


def run(g: LiveGitLab, command: str, archive: bytes, *extra: str) -> tuple[bytes, str]:
    out, err = io.BytesIO(), io.StringIO()
    with contextlib.redirect_stderr(err):
        states.main(
            [command, "--url", g.url, "--project", "group/project", *extra],
            stdin=io.BytesIO(archive),
            stdout=out,
            environ={"GITLAB_TOKEN": TOKEN},
        )
    return out.getvalue(), err.getvalue()


def test_push_writes_missing_and_older_states_and_skips_newer_and_equal_ones(live: LiveGitLab) -> None:
    pushed_older, kept_newer, kept_equal = tfstate("a", 3), tfstate("b", 5), tfstate("c", 4)
    live.states = {"older": tfstate("a", 2), "newer": tfstate("b", 6), "equal": kept_equal}
    archive = point({"missing": tfstate("m", 1), "older": pushed_older, "newer": kept_newer, "equal": kept_equal})
    out, err = run(live, "push", archive)
    assert json.loads(out) == {
        "pushed": 2,
        "skipped": 2,
        "pushedStates": ["missing", "older"],
        "skippedStates": ["newer", "equal"],
    }
    assert live.states["missing"] == tfstate("m", 1)
    assert live.states["older"] == pushed_older
    assert live.states["newer"] == tfstate("b", 6)
    assert [name for name, _ in live.writes] == ["missing", "older"]
    assert live.locks == {}
    # the lock IDs it took, before it wrote, for a force-unlock after a killed step
    for name in ("missing", "older"):
        assert re.search(rf"lock of state {name}: ID [0-9a-f-]{{36}}", err)
    assert TOKEN not in err
    assert '"lineage"' not in err
    # it locks only what it writes, and every lock before the first write
    first_write = next(i for i, c in enumerate(live.calls) if c.startswith("POST") and "?ID=" in c)
    locks = [i for i, c in enumerate(live.calls) if c.startswith("POST") and c.endswith("/lock")]
    assert len(locks) == 2
    assert max(locks) < first_write
    assert not any("/state/newer/lock" in c or "/state/equal/lock" in c for c in live.calls)


def test_push_with_files_lost_replaces_a_lost_version_at_the_points_serial(live: LiveGitLab) -> None:
    """A switchover restores the target's GitLab database before the states: the database lists the point's states, but
    the target's new object store lacks their files, and GitLab answers 500 to their read and refuses a push of a serial
    it holds already (422). With --files-lost (the into's push) such a state counts as absent: the lost version at the
    point's serial is deleted under the lock, then the point's state written; without it the push fails before any
    write."""
    live.states = {"kept": tfstate("k", 7)}
    live.lost = {"network": {1, 2}}
    archive = point({"network": tfstate("n", 2), "kept": tfstate("k", 7)})
    with pytest.raises(SystemExit, match="GitLab answered 500 to the read of state network"):
        run(live, "push", archive)
    assert live.writes == []
    out, err = run(live, "push", archive, "--files-lost")
    assert json.loads(out)["pushedStates"] == ["network"]
    assert json.loads(out)["skippedStates"] == ["kept"]
    assert live.states["network"] == tfstate("n", 2)
    assert live.lost["network"] == {1}
    assert "GitLab cannot read state network" in err
    assert "deleted the lost version 2 of state network" in err
    delete = next(i for i, c in enumerate(live.calls) if c.startswith("DELETE") and "/versions/2" in c)
    lock = next(i for i, c in enumerate(live.calls) if c.endswith("/state/network/lock"))
    assert lock < delete
    assert live.locks == {}
    _, verified = run(live, "verify-live", archive)
    assert "2 states hold in the project" in verified


def test_push_with_files_lost_leaves_a_newer_lost_version_to_verify_live(live: LiveGitLab) -> None:
    """A lost version above the point's serial (an apply between the point and the database's backup) is not the
    point's to replace: the push writes the point's serial, and verify-live fails on the newer version it cannot read."""
    live.lost = {"network": {3}}
    archive = point({"network": tfstate("n", 2)})
    out, _ = run(live, "push", archive, "--files-lost")
    assert json.loads(out)["pushedStates"] == ["network"]
    assert live.lost["network"] == {3}
    with pytest.raises(SystemExit, match="GitLab answered 500 to the read of state network"):
        run(live, "verify-live", archive)


def test_push_writes_its_outputs_into_a_directory(live: LiveGitLab, tmp_path: Path) -> None:
    live.states = {"newer": tfstate("b", 9)}
    out, _ = run(live, "push", point({"missing": tfstate("m", 1), "newer": tfstate("b", 5)}), "--outputs", str(tmp_path))
    assert out == b""
    assert (tmp_path / "pushed").read_text() == "1"
    assert (tmp_path / "skipped").read_text() == "1"
    assert json.loads((tmp_path / "pushed-states").read_text()) == ["missing"]
    assert json.loads((tmp_path / "skipped-states").read_text()) == ["newer"]


def test_push_fails_before_any_write_on_an_equal_serial_with_other_bytes_or_another_lineage(live: LiveGitLab) -> None:
    live.states = {"same-serial": tfstate("a", 4, "live"), "other-lineage": tfstate("x", 1), "older": tfstate("o", 1)}
    archive = point({"same-serial": tfstate("a", 4, "point"), "other-lineage": tfstate("y", 7), "older": tfstate("o", 2)})
    with pytest.raises(SystemExit, match=r"same-serial.*other-lineage") as failed:
        run(live, "push", archive)
    assert "older" not in str(failed.value)
    assert live.writes == []
    assert live.locks == {}
    assert not any(c.startswith("POST") for c in live.calls)


def test_push_fails_without_writing_when_a_state_is_locked_and_releases_its_own_locks(live: LiveGitLab) -> None:
    live.states = {"first": tfstate("f", 1), "taken": tfstate("t", 1), "last": tfstate("l", 1)}
    live.locks = {"taken": "someone-elses"}
    archive = point({"first": tfstate("f", 2), "taken": tfstate("t", 2), "last": tfstate("l", 2)})
    with pytest.raises(SystemExit, match=r"taken is locked by another"):
        run(live, "push", archive)
    assert live.writes == []
    assert live.locks == {"taken": "someone-elses"}
    assert any(c.startswith("DELETE") and "/state/first/lock?ID=" in c for c in live.calls)


def test_an_into_takes_over_a_lock_restored_with_the_database(live: LiveGitLab) -> None:
    """A switchover restores the target's GitLab database before the states, with the locks the source's pipelines
    held at its backup. Nothing can hold them on the target, whose GitLab no process has used yet: the into's push
    (--files-lost) takes over a lock taken before it began, naming its ID and time, and writes. The recover push
    still refuses it."""
    live.states = {"network-acl": tfstate("n", 1), "other": tfstate("o", 1)}
    live.locks, live.locked_at = {"network-acl": "restored-lock-id"}, {"network-acl": RESTORED_AT}
    archive = point({"network-acl": tfstate("n", 2), "other": tfstate("o", 2)})
    with pytest.raises(SystemExit, match="nothing pushed: state network-acl is locked by another"):
        run(live, "push", archive)
    assert live.writes == []
    out, err = run(live, "push", archive, "--files-lost")
    assert json.loads(out)["pushedStates"] == ["network-acl", "other"]
    assert re.search(rf"took over the lock of state network-acl: ID restored-lock-id, locked at {RESTORED_AT}", err)
    assert any(c.startswith("DELETE") and "/state/network-acl/lock?ID=restored-lock-id" in c for c in live.calls)
    assert live.locks == {}


def test_an_into_refuses_a_lock_taken_after_it_began_and_releases_its_own(live: LiveGitLab) -> None:
    live.states = {"first": tfstate("f", 1), "taken": tfstate("t", 1)}
    live.locks, live.locked_at = {"taken": "fresh-lock-id"}, {"taken": LATER_AT}
    archive = point({"first": tfstate("f", 2), "taken": tfstate("t", 2)})
    with pytest.raises(SystemExit, match="nothing pushed: state taken is locked by another"):
        run(live, "push", archive, "--files-lost")
    assert live.writes == []
    assert live.locks == {"taken": "fresh-lock-id"}
    assert any(c.startswith("DELETE") and "/state/first/lock?ID=" in c for c in live.calls)


def test_a_retried_into_takes_over_the_locks_of_its_restore_only(live: LiveGitLab) -> None:
    """The lock IDs carry the Restore (--restore): a Restore made anew after a failed attempt takes over what that
    attempt may still hold, whenever it was taken, and still refuses another Restore's lock."""
    live.states = {"mine": tfstate("m", 1), "theirs": tfstate("t", 1)}
    live.locks = {"mine": "shop/orders-move/0b7c5d1e-0000-4000-8000-000000000000"}
    live.locked_at = {"mine": LATER_AT, "theirs": LATER_AT}
    archive = point({"mine": tfstate("m", 2)})
    out, err = run(live, "push", archive, "--files-lost", "--restore", "shop/orders-move")
    assert json.loads(out)["pushedStates"] == ["mine"]
    assert "took over the lock of state mine: ID shop/orders-move/0b7c5d1e" in err
    assert re.search(r"lock of state mine: ID shop/orders-move/[0-9a-f-]{36}\n", err)
    assert live.locks == {}
    live.locks = {"theirs": "shop/orders-other/0b7c5d1e-0000-4000-8000-000000000000"}
    with pytest.raises(SystemExit, match="nothing pushed: state theirs is locked by another"):
        run(live, "push", point({"theirs": tfstate("t", 2)}), "--files-lost", "--restore", "shop/orders-move")
    assert live.locks == {"theirs": "shop/orders-other/0b7c5d1e-0000-4000-8000-000000000000"}


def test_a_restore_must_be_namespace_and_name() -> None:
    with pytest.raises(SystemExit, match="names no Restore as <namespace>/<name>"):
        states.lock_prefix("orders-move")


def test_push_unlocks_every_state_when_a_write_fails(live: LiveGitLab) -> None:
    live.failing = {"second"}
    archive = point({"first": tfstate("f", 1), "second": tfstate("s", 1), "third": tfstate("t", 1)})
    with pytest.raises(SystemExit, match="GitLab answered 500 to the push of state second") as failed:
        run(live, "push", archive)
    # it names what it already wrote: a write cannot be taken back
    assert "first" in str(failed.value)
    assert [name for name, _ in live.writes] == ["first"]
    assert live.locks == {}


def test_push_and_verify_live_ignore_excluded_states(live: LiveGitLab) -> None:
    archive = point({"network": tfstate("n", 1), "live--sec--vpn": tfstate("v", 1)})
    out, _ = run(live, "push", archive, "--exclude", "live--sec--.*")
    assert json.loads(out)["pushedStates"] == ["network"]
    assert "live--sec--vpn" not in live.states
    assert not any("live--sec--vpn" in c for c in live.calls)
    run(live, "verify-live", archive, "--exclude", "live--sec--.*")


def test_push_needs_its_token(live: LiveGitLab) -> None:
    with pytest.raises(SystemExit, match="GITLAB_TOKEN"):
        states.main(
            ["push", "--url", live.url, "--project", "group/project"],
            stdin=io.BytesIO(point({"a": tfstate("a", 1)})),
            stdout=io.BytesIO(),
            environ={},
        )


def test_verify_live_passes_pushed_and_newer_states(live: LiveGitLab, tmp_path: Path) -> None:
    archive = point({"pushed": tfstate("p", 2), "newer": tfstate("n", 2), "equal": tfstate("e", 3)})
    live.states = {"pushed": tfstate("p", 1), "newer": tfstate("n", 8), "equal": tfstate("e", 3)}
    run(live, "push", archive, "--outputs", str(tmp_path))
    _, err = run(live, "verify-live", archive, "--pushed", str(tmp_path / "pushed-states"))
    assert "3 states" in err
    run(live, "verify-live", archive)


def test_verify_live_names_every_state_that_does_not_hold(live: LiveGitLab, tmp_path: Path) -> None:
    archive = point(
        {
            "ok": tfstate("o", 2),
            "gone": tfstate("g", 2),
            "older": tfstate("d", 5),
            "lineage": tfstate("l", 1),
            "same": tfstate("s", 3),
            "overwritten": tfstate("w", 1),
        }
    )
    live.states = {
        "ok": tfstate("o", 2),
        "older": tfstate("d", 4),
        "lineage": tfstate("other", 9),
        "same": tfstate("s", 3, "other bytes"),
        # pushed, then a newer one: a pushed state must hold the point's bytes
        "overwritten": tfstate("w", 2),
    }
    (tmp_path / "pushed").write_text(json.dumps(["overwritten"]))
    with pytest.raises(SystemExit) as failed:
        run(live, "verify-live", archive, "--pushed", str(tmp_path / "pushed"))
    message = str(failed.value)
    for name in ("gone", "older", "lineage", "same", "overwritten"):
        assert f"state {name} " in message
    assert "state ok " not in message
    assert live.writes == []
    assert not any(c.startswith(("POST", "DELETE")) for c in live.calls)


def test_a_gitlab_error_names_the_state_and_status(live: LiveGitLab) -> None:
    live.failing = {"broken"}
    with pytest.raises(SystemExit, match="GitLab answered 500 to the push of state broken"):
        run(live, "push", point({"broken": tfstate("b", 1)}))


def empty(g: GitLab, *extra: str, stdin: bytes = b"") -> str:
    err = io.StringIO()
    with contextlib.redirect_stderr(err):
        states.main(
            ["empty", "--url", g.url, "--project", "group/project", *extra],
            stdin=io.BytesIO(stdin),
            stdout=io.BytesIO(),
            environ={"GITLAB_TOKEN": TOKEN},
        )
    return err.getvalue()


@pytest.mark.parametrize("gitlab", [["network", "prod/cluster"]], indirect=True)
def test_empty_passes_a_project_that_holds_only_its_baseline_and_excluded_states(gitlab: GitLab) -> None:
    """An into's first step: the target project holds no state beyond the baseline, what its own deploy made; the
    states another data set keeps (--exclude) are not this one's to judge."""
    err = empty(gitlab, "--exclude", "prod/.*", "--baseline", "network", "empty")
    assert "holds no state beyond its baseline" in err
    assert all(seen.startswith("POST /api/graphql") for seen in gitlab.seen)


@pytest.mark.parametrize("gitlab", [["network", "prod/cluster"]], indirect=True)
def test_empty_names_every_state_beyond_the_baseline_and_fails(gitlab: GitLab) -> None:
    """Every listed state counts, also one that holds no version yet (it exists, and a push would lock it); each is
    named, and the step fails before anything is written."""
    with pytest.raises(SystemExit, match="holds 2 states beyond its baseline") as failed:
        empty(gitlab, "--baseline", "network")
    assert "prod/cluster" in str(failed.value)
    assert "empty" in str(failed.value)
    with pytest.raises(SystemExit, match="holds 3 states"):
        empty(gitlab, "--baseline")
    with pytest.raises(SystemExit, match="GITLAB_TOKEN"):
        states.main(
            ["empty", "--url", gitlab.url, "--project", "group/project"], stdin=io.BytesIO(), stdout=io.BytesIO(), environ={}
        )


@pytest.mark.parametrize("gitlab", [["network", "prod/cluster", "written-later"]], indirect=True)
def test_a_replacing_empty_removes_every_state_beyond_the_baseline_and_the_point(gitlab: GitLab) -> None:
    """A Restore that replaces what the project holds, as a switchover's rerun makes, removes each state beyond the
    baseline and the point through the state API instead of failing, and leaves those another data set keeps."""
    archive = point({"network": tfstate("n", 1)})
    err = empty(gitlab, "--point", "--exclude", "prod/.*", "--replace", "true", stdin=archive)
    assert sorted(gitlab.states) == ["network", "prod/cluster"]
    assert gitlab.versionless == []
    assert "removed 2 states beyond its baseline and the point: empty, written-later" in err
    assert empty(gitlab, "--point", "--exclude", "prod/.*", stdin=archive).count("holds no state beyond") == 1


@pytest.mark.parametrize("gitlab", [["network", "prod/cluster"]], indirect=True)
def test_empty_with_the_point_passes_the_states_the_point_holds(gitlab: GitLab) -> None:
    """A switchover restores the GitLab database before the states: the restored database already lists the point's
    states, whose files the target's object store lacks. With --point (the point's archive on standard input), a state
    the point holds is the push's to decide, not a foreign one; any other still fails the step."""
    archive = point({"network": tfstate("n", 1), "empty": tfstate("e", 1)})
    err = empty(gitlab, "--point", "--exclude", "prod/.*", stdin=archive)
    assert "holds no state beyond its baseline and the point" in err
    with pytest.raises(SystemExit, match="holds 1 states beyond its baseline and the point: prod/cluster"):
        empty(gitlab, "--point", stdin=archive)


@pytest.mark.parametrize("gitlab", [["network", "prod/cluster"]], indirect=True)
def test_empty_with_the_point_passes_the_versionless_states_its_capture_saw(gitlab: GitLab) -> None:
    """A switchover restores the GitLab database before the states, and with it the states the source lists without a
    version (one a lock made and nothing wrote), which the capture leaves out of the point as they hold nothing. The
    capture names them in the index, so empty --point counts them as known; one it did not see still fails the step."""
    archive = capture(gitlab, "prod/.*")
    err = empty(gitlab, "--point", "--exclude", "prod/.*", stdin=archive)
    assert "holds no state beyond its baseline and the point" in err
    gitlab.versionless.append("lock-only")
    with pytest.raises(SystemExit, match=r"holds 1 states beyond its baseline and the point: lock-only$"):
        empty(gitlab, "--point", "--exclude", "prod/.*", stdin=archive)
    # without the point, every listed state counts
    with pytest.raises(SystemExit, match=r"holds 2 states beyond its baseline: empty, lock-only$"):
        empty(gitlab, "--exclude", "prod/.*", "--baseline", "network")


@pytest.mark.parametrize("gitlab", [["network"]], indirect=True)
def test_empty_with_the_point_refuses_a_versionless_state_that_now_holds_a_version(gitlab: GitLab) -> None:
    archive = capture(gitlab)
    gitlab.versionless.remove("empty")
    gitlab.states["empty"] = tfstate("empty", 0).decode()
    gitlab.serials["empty"] = 0
    with pytest.raises(SystemExit, match=r"holds 1 states beyond its baseline and the point: empty$"):
        empty(gitlab, "--point", stdin=archive)


@pytest.mark.parametrize("gitlab", [["network"]], indirect=True)
def test_push_and_verify_live_write_and_check_nothing_for_versionless_states(gitlab: GitLab) -> None:
    """The index's versionless states hold no bytes: the point's states stay those with a version."""
    archive = capture(gitlab)
    assert [entry.name for entry, _, _ in states.point_states(io.BytesIO(archive), None, None)] == ["network"]


def test_an_archive_without_versionless_states_reads_as_none() -> None:
    """An archive of an earlier capture has no such list."""
    archive = point({"network": tfstate("n", 1)})
    assert "versionless" not in json.loads(files(archive)["index.json"])
    assert states.read_point(io.BytesIO(archive), None, None)[1] == []
