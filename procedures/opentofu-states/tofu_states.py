"""The steps of the procedure opentofu-states (the recipe deploy/charts/yoink/recipes/opentofu-states.yaml): a GitLab
project's OpenTofu states, backed up and restored into the schema of OpenTofu's pg backend in an isolated PostgreSQL target.

  capture --url <GitLab> --project <path> [--exclude <expression>]
      writes the archive of the project's states to standard output: each state's latest version as GitLab lists it,
      but those whose whole name the expression matches, as states/<escaped name>.tfstate, and then index.json with
      each state's serial, size and SHA-256 and, as versionless, the names of the states it lists without a version
      (they hold nothing); read with the binding's GITLAB_TOKEN only. A project without a state fails.
  load-sql | verify-sql
      read that archive from standard input, check every state against its index and write the psql script that loads
      the states into terraform_remote_state.states, or fails unless that table holds exactly the archive's states.
  push --url <GitLab> --project <path> [--exclude <expression>] [--outputs <directory>] [--scratch <directory>] [--files-lost]
       [--restore <namespace>/<name>]
      reads that archive from standard input and writes its states back into the project through GitLab's state API, with
      a GITLAB_TOKEN that may change the project's states: it pushes a state the project lacks or holds at a lower serial
      of the same lineage, skips one the project holds at a higher serial or at the same serial with the same bytes, and
      fails before it writes anything when the project holds one at the same serial with other bytes or of another
      lineage. It locks every state it writes before the first write, printing each lock's ID to standard error, fails
      without writing when another holds a lock, and unlocks them all at the end. It writes pushed and skipped, the
      counts, and pushed-states and skipped-states, their names as JSON lists, into the outputs directory, or all four
      as one JSON object to standard output. With --files-lost, a state the project lists but whose file GitLab cannot
      read (it answers 500) counts as absent and is pushed: a project whose GitLab database was restored without its
      object store lists states whose files are gone; under its lock, the push first deletes such a state's lost
      version at the point's serial, since GitLab holds one version per serial. Without it, such a state fails the push
      before any write. It takes over a lock the target's restored database came with: a lock GitLab says was taken before
      the push began (its first answer's Date), whose holder cannot exist on a target no process has used yet, and,
      with --restore (an into's Restore), a lock of the same Restore, which a failed earlier attempt may still hold; it
      unlocks it by its ID, prints its ID and time to standard error and locks the state itself. A later lock of
      another still fails the push. With --restore, the IDs of its locks begin with the Restore's <namespace>/<name>/.
  verify-live --url <GitLab> --project <path> [--exclude <expression>] [--pushed <file>]
      reads that archive from standard input and fails unless the project holds every state of it with the point's
      SHA-256 or at a higher serial of the same lineage; a state the file (push's pushed-states) names must hold the
      point's SHA-256.
  empty --url <GitLab> --project <path> [--exclude <expression>] [--baseline <state>...] [--point] [--replace true|false]
      fails, naming each, when the project lists a state beyond the baseline (and, with --point, the states of the
      archive on standard input): an into's check that it writes into an empty project. With --replace true it removes
      each such state through the state API instead.

Both scripts are made at capture from the archive, so a restore runs nothing but psql. Standard library only: the step
runs in the upstream Python image."""

# The scripts it writes quote every name as a literal (literal) and carry each state as base64.
# ruff: noqa: INP001, S310, S608

from __future__ import annotations

import argparse
import base64
import email.utils
import hashlib
import io
import json
import os
import re
import sys
import tarfile
import tempfile
import time
import urllib.error
import urllib.request
import uuid
from dataclasses import asdict, dataclass
from datetime import UTC, datetime
from pathlib import Path
from typing import IO, TYPE_CHECKING, Any
from urllib.parse import quote

if TYPE_CHECKING:
    from collections.abc import Callable

# the schema and table OpenTofu's pg backend keeps its states in
PG_SCHEMA = "terraform_remote_state"
STATE_INDEX = "index.json"
# the index's key of the names of the states the project listed without a version; an earlier capture's index has none
VERSIONLESS = "versionless"
STATE_DIR = "states/"
# the largest state a step holds in memory, one at a time
MAX_STATE = 64 << 20
STATE_LIST_QUERY = (
    "query($project: ID!, $after: String) { project(fullPath: $project) { "
    "terraformStates(first: 100, after: $after) { nodes { name latestVersion { serial } } "
    "pageInfo { hasNextPage endCursor } } } }"
)
TIMEOUT = 300
# the longest lock ID GitLab keeps
MAX_LOCK_ID = 255


@dataclass
class Lock:
    """Another's lock of a state, as GitLab answers a refused lock: its ID and when it was taken."""

    id: str
    created: str


@dataclass
class StateEntry:
    name: str
    serial: int
    size: int = 0
    sha256: str = ""


def state_file(name: str) -> str:
    """A state's file in the archive: its name escaped as a URL path segment."""
    return quote(name, safe="$&+,:;=@") + ".tfstate"


@dataclass(frozen=True)
class Version:
    """A state's version as OpenTofu tells versions apart: its serial and lineage, and its bytes' SHA-256."""

    serial: int
    lineage: str
    sha256: str


def excluded(exclude: str | None) -> Callable[[str], bool]:
    """Whether a state's whole name matches the expression of the states another data set keeps."""
    if not exclude:
        return lambda _: False
    expression = re.compile(f"(?:{exclude})")
    return lambda name: expression.fullmatch(name) is not None


def literal(value: str) -> str:
    """A PostgreSQL string literal; a state's name holds no NUL (GitLab's names are paths)."""
    if "\0" in value:
        raise ValueError("a state's name holds a NUL")
    return "'" + value.replace("'", "''") + "'"


class GitLab:
    def __init__(self, base: str, token: str) -> None:
        self.base, self.token = base.rstrip("/"), token
        # GitLab's time of its first answer: what began before it, began before this step
        self.first_answer: datetime | None = None

    def answered(self, date: str | None) -> None:
        if self.first_answer is None:
            try:
                self.first_answer = email.utils.parsedate_to_datetime(date) if date else None
            except (TypeError, ValueError):
                self.first_answer = None
            if self.first_answer is None or self.first_answer.tzinfo is None:
                # no usable Date: the step's own clock
                self.first_answer = datetime.now(UTC).replace(microsecond=0)

    def call(  # noqa: PLR0913 - a request's parts
        self,
        method: str,
        path: str,
        what: str,
        *,
        body: bytes | None = None,
        accept: tuple[int, ...] = (200,),
        limit: int = 16 << 20,
    ) -> tuple[int, bytes]:
        """The status and body of an answer whose status it accepts; any other fails naming what it asked for. The body
        of an accepted error is the caller's to read, never shown: it may quote what it refused."""
        headers = {"Authorization": f"Bearer {self.token}"}
        if body is not None:
            headers["Content-Type"] = "application/json"
        req = urllib.request.Request(self.base + path, data=body, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=TIMEOUT) as answer:
                self.answered(answer.headers.get("Date"))
                status: int = answer.status
                data: bytes = answer.read(limit + 1)
        except urllib.error.HTTPError as e:
            self.answered(e.headers.get("Date") if e.headers else None)
            # the answer is not shown: it may quote what it refused
            if e.code in accept:
                return e.code, e.read(limit)
            raise SystemExit(f"GitLab answered {e.code} to {what}") from None
        except (urllib.error.URLError, TimeoutError) as e:
            raise SystemExit(f"GitLab did not answer {what}: {getattr(e, 'reason', e)}") from None
        if status not in accept:
            raise SystemExit(f"GitLab answered {status} to {what}")
        if len(data) > limit:
            raise SystemExit(f"GitLab's answer to {what} is larger than {limit} bytes")
        return status, data

    def request(self, path: str, body: bytes | None = None, limit: int = 16 << 20) -> bytes:
        return self.call(
            "POST" if body is not None else "GET", path, "the state list or a state version", body=body, limit=limit
        )[1]

    def listed(self, project: str) -> list[dict[str, Any]]:
        """Every state the project lists, with its latest version or none."""
        out: list[dict[str, Any]] = []
        after: str | None = None
        while True:
            body = json.dumps({"query": STATE_LIST_QUERY, "variables": {"project": project, "after": after}}).encode()
            answer: dict[str, Any] = json.loads(self.request("/api/graphql", body))
            listed = (answer.get("data") or {}).get("project")
            if answer.get("errors") or listed is None:
                raise SystemExit(f"GitLab lists no states of project {project} for this token")
            ts = listed["terraformStates"]
            out += ts["nodes"]
            if not ts["pageInfo"]["hasNextPage"]:
                return out
            after = ts["pageInfo"]["endCursor"]

    def states(self, project: str) -> tuple[list[StateEntry], list[str]]:
        """The states with a version, and the names of those without one: a state without a version holds nothing yet."""
        listed = self.listed(project)
        return (
            [StateEntry(n["name"], n["latestVersion"]["serial"]) for n in listed if n.get("latestVersion")],
            [n["name"] for n in listed if not n.get("latestVersion")],
        )

    def state(self, project: str, entry: StateEntry) -> bytes:
        """The exact serial whose bytes are indexed."""
        return self.request(f"{state_path(project, entry.name)}/versions/{entry.serial}", limit=MAX_STATE)

    def live(self, project: str, name: str, *, files_lost: bool = False) -> Version | None:
        """The version of the state the project holds now; None when it holds none (404) or one without a version (204),
        and with files_lost when GitLab cannot read its file (500): a database restored without its object store lists
        states whose files are gone."""
        accept = (200, 204, 404, 500) if files_lost else (200, 204, 404)
        status, data = self.call("GET", state_path(project, name), f"the read of state {name}", accept=accept, limit=MAX_STATE)
        if status == 500:  # noqa: PLR2004 - HTTP's internal server error
            print(f"GitLab cannot read state {name}: its file is lost, the point's state replaces it", file=sys.stderr)
            return None
        if status != 200:  # noqa: PLR2004 - HTTP's OK
            return None
        version = inspect_state(data, None).version
        if version is None:
            raise SystemExit(f"the project's state {name} is no OpenTofu state")
        return version

    def lock(self, project: str, name: str, lock_id: str) -> Lock | None:
        """Lock a state as OpenTofu's http backend does; the lock another holds when GitLab refuses (409)."""
        info = {
            "ID": lock_id,
            "Operation": "OperationTypePush",
            "Info": "tofu_states.py push of a recovery point",
            "Who": "tofu_states.py",
            "Version": "",
            "Created": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
            "Path": name,
        }
        status, data = self.call(
            "POST",
            f"{state_path(project, name)}/lock",
            f"the lock of state {name}",
            body=json.dumps(info).encode(),
            accept=(200, 409),
        )
        if status == 200:  # noqa: PLR2004 - HTTP's OK
            return None
        try:
            held = json.loads(data)
        except ValueError:
            held = {}
        held = held if isinstance(held, dict) else {}
        return Lock(str(held.get("ID") or ""), str(held.get("Created") or ""))

    def drop_lost_version(self, project: str, name: str, serial: int) -> None:
        """Delete the state's version of that serial when GitLab lists it but cannot read its file (500): GitLab holds one
        version per serial, so a push of that serial fails (422) while the lost one stays. Nothing when it has none (404);
        a version it can read is not lost and fails."""
        path = f"{state_path(project, name)}/versions/{serial}"
        status, _ = self.call(
            "GET", path, f"the read of version {serial} of state {name}", accept=(200, 404, 500), limit=MAX_STATE
        )
        if status == 200:  # noqa: PLR2004 - HTTP's OK
            raise SystemExit(f"state {name} holds a readable version {serial} that its latest version hides")
        if status == 500:  # noqa: PLR2004 - HTTP's internal server error
            self.call("DELETE", path, f"the deletion of version {serial} of state {name}", accept=(204,))
            print(f"deleted the lost version {serial} of state {name}", file=sys.stderr, flush=True)

    def unlock(self, project: str, name: str, lock_id: str) -> bool:
        """Remove the lock of that ID; False when GitLab refuses it, since the state holds a lock of another ID (409)."""
        path = f"{state_path(project, name)}/lock?ID={quote(lock_id, safe='')}"
        status, _ = self.call("DELETE", path, f"the unlock of state {name}", accept=(200, 409))
        return status == 200  # noqa: PLR2004 - HTTP's OK

    def remove(self, project: str, name: str) -> None:
        """Remove a state with every version of it."""
        self.call("DELETE", state_path(project, name), f"the removal of state {name}", accept=(200, 204))

    def push(self, project: str, name: str, data: bytes, lock_id: str) -> None:
        """Write a state's bytes as they are, under the lock of that ID."""
        self.call("POST", f"{state_path(project, name)}?ID={quote(lock_id, safe='')}", f"the push of state {name}", body=data)


def state_path(project: str, name: str) -> str:
    return f"/api/v4/projects/{quote(project, safe='')}/terraform/state/{quote(name, safe='')}"


def capture(url: str, project: str, exclude: str | None, token: str, out: IO[bytes]) -> int:
    gitlab = live_gitlab(url, token)
    # the states another data set keeps are neither read nor indexed
    skip = excluded(exclude)
    with_version, without_version = gitlab.states(project)
    entries = [e for e in with_version if not skip(e.name)]
    versionless = [name for name in without_version if not skip(name)]
    if not entries:
        raise SystemExit(f"project {project} has no state")
    started = int(time.time())
    with tarfile.open(fileobj=out, mode="w|", format=tarfile.PAX_FORMAT) as tar:

        def add(name: str, data: bytes) -> None:
            info = tarfile.TarInfo(name)
            info.size, info.mode, info.mtime = len(data), 0o600, started
            tar.addfile(info, io.BytesIO(data))

        for entry in entries:
            data = gitlab.state(project, entry)
            entry.size, entry.sha256 = len(data), hashlib.sha256(data).hexdigest()
            add(STATE_DIR + state_file(entry.name), data)
        index = {"project": project, "states": [asdict(e) for e in entries], VERSIONLESS: versionless}
        add(STATE_INDEX, json.dumps(index, indent=2).encode())
    return len(entries)


@dataclass
class StateFile:
    size: int
    sha256: str
    valid_json: bool
    offset: int
    version: Version | None = None


def inspect_state(data: bytes, payloads: IO[bytes] | None) -> StateFile:
    offset = 0
    if payloads is not None:
        offset = payloads.tell()
        payloads.write(data)
    digest = hashlib.sha256(data).hexdigest()
    try:
        parsed = json.loads(data)
    except ValueError:
        return StateFile(len(data), digest, valid_json=False, offset=offset)
    version = None
    if isinstance(parsed, dict) and type(parsed.get("serial")) is int:
        lineage = parsed.get("lineage")
        version = Version(parsed["serial"], lineage if isinstance(lineage, str) else "", digest)
    return StateFile(len(data), digest, valid_json=True, offset=offset, version=version)


def read_archive(source: IO[bytes], payloads: IO[bytes] | None) -> tuple[dict[str, Any], dict[str, StateFile]]:
    """Inspect one member at a time. Only load-sql needs its bytes again after the index arrives."""
    files: dict[str, StateFile] = {}
    index: dict[str, Any] | None = None
    try:
        with tarfile.open(fileobj=source, mode="r|") as tar:
            for member in tar:
                if not member.isfile():
                    continue
                if member.size > MAX_STATE:
                    raise SystemExit(f"the archive's {member.name} is larger than {MAX_STATE} bytes")
                handle = tar.extractfile(member)
                data = handle.read() if handle else b""
                if member.name == STATE_INDEX:
                    index = json.loads(data)
                elif member.name.startswith(STATE_DIR) and member.name.endswith(".tfstate"):
                    files[member.name] = inspect_state(data, payloads)
    except tarfile.ReadError:
        if index is not None or files:
            raise
    if index is None:
        raise SystemExit("the archive holds no index")
    return index, files


def problem(entry: StateEntry, member: StateFile | None) -> str | None:
    if member is None:
        return f"state {entry.name} is missing"
    if member.size != entry.size or member.sha256 != entry.sha256:
        return f"state {entry.name} is not as indexed"
    if not member.valid_json:
        return f"state {entry.name} is no JSON"
    return None


def read_states(source: IO[bytes], payloads: IO[bytes] | None = None) -> list[tuple[StateEntry, StateFile]]:
    """Return checked members in index order."""
    return read_checked(source, payloads)[1]


def read_checked(source: IO[bytes], payloads: IO[bytes] | None) -> tuple[dict[str, Any], list[tuple[StateEntry, StateFile]]]:
    """The archive's index and its checked members in index order."""
    index, files = read_archive(source, payloads)
    entries = [StateEntry(**e) for e in index.get("states") or []]
    problems = [p for e in entries if (p := problem(e, files.get(STATE_DIR + state_file(e.name))))]
    if not entries:
        problems.append("the archive holds no state")
    if problems:
        raise SystemExit("; ".join(problems))
    return index, [(e, files[STATE_DIR + state_file(e.name)]) for e in entries]


def load_sql(source: IO[bytes], out: IO[bytes], scratch: str | None) -> None:
    with tempfile.TemporaryFile(dir=scratch) as payloads:
        checked = read_states(source, payloads)
        header = (
            f"BEGIN;\nCREATE SCHEMA {PG_SCHEMA};\n"
            f"CREATE TABLE {PG_SCHEMA}.states (id bigserial PRIMARY KEY, name text UNIQUE NOT NULL, data text NOT NULL);\n"
        )
        out.write(header.encode())
        for entry, member in checked:
            insert = f"INSERT INTO {PG_SCHEMA}.states (name, data) VALUES ({literal(entry.name)}, convert_from(decode('"
            out.write(insert.encode())
            payloads.seek(member.offset)
            remaining = member.size
            while remaining:
                # A multiple of three keeps base64 padding at the end of the state.
                chunk = payloads.read(min(remaining, 3 * 65536))
                if not chunk:
                    raise EOFError("incomplete temporary state file")
                out.write(base64.b64encode(chunk))
                remaining -= len(chunk)
            out.write(b"', 'base64'), 'UTF8'));\n")
        out.write(b"COMMIT;\n")


def verify_sql(source: IO[bytes]) -> str:
    read = read_states(source)
    rows = ",\n    ".join(f"({literal(entry.name)}, '{entry.sha256}')" for entry, _ in read)
    return f"""DO $verify$
DECLARE
  restored bigint;
  differ bigint;
BEGIN
  SELECT count(*) INTO restored FROM {PG_SCHEMA}.states;
  IF restored <> {len(read)} THEN
    RAISE EXCEPTION 'the target holds % states, the point {len(read)}', restored;
  END IF;
  SELECT count(*) INTO differ FROM (VALUES
    {rows}
  ) AS point(name, sha256)
  WHERE NOT EXISTS (SELECT 1 FROM {PG_SCHEMA}.states s
    WHERE s.name = point.name AND encode(sha256(convert_to(s.data, 'UTF8')), 'hex') = point.sha256);
  IF differ > 0 THEN
    RAISE EXCEPTION '% restored states differ from the point', differ;
  END IF;
END
$verify$;
"""


@dataclass(frozen=True)
class Project:
    """A live project's states: GitLab's address, the project, the expression of the states another data set keeps."""

    url: str
    path: str
    exclude: str | None
    token: str


def live_gitlab(url: str, token: str) -> GitLab:
    if not token:
        raise SystemExit("no GitLab token (GITLAB_TOKEN)")
    return GitLab(url, token)


def point_states(
    source: IO[bytes], exclude: str | None, payloads: IO[bytes] | None
) -> list[tuple[StateEntry, StateFile, Version]]:
    """The point's checked states with their versions, but the excluded ones."""
    return read_point(source, exclude, payloads)[0]


def read_point(
    source: IO[bytes], exclude: str | None, payloads: IO[bytes] | None
) -> tuple[list[tuple[StateEntry, StateFile, Version]], list[str]]:
    """The point's checked states with their versions and the names of the states its capture listed without a version,
    but the excluded ones; an earlier capture's archive names none."""
    skip = excluded(exclude)
    out: list[tuple[StateEntry, StateFile, Version]] = []
    index, checked = read_checked(source, payloads)
    for entry, member in checked:
        if skip(entry.name):
            continue
        if member.version is None:
            raise SystemExit(f"the point's state {entry.name} holds no serial")
        out.append((entry, member, member.version))
    if not out:
        raise SystemExit("the point holds no state but excluded ones")
    versionless = index.get(VERSIONLESS) or []
    if not isinstance(versionless, list) or not all(isinstance(name, str) for name in versionless):
        raise SystemExit(f"the archive's {VERSIONLESS} is no list of names")
    return out, [name for name in versionless if not skip(name)]


def lock_prefix(restore: str | None) -> str:
    """The beginning of the IDs of the locks a push for that Restore (<namespace>/<name>) takes; none without one."""
    if restore is None:
        return ""
    namespace, _, name = restore.partition("/")
    if not namespace or not name or "/" in name:
        raise SystemExit(f"--restore {restore} names no Restore as <namespace>/<name>")
    prefix = f"{namespace}/{name}/"
    if len(prefix) + len(str(uuid.UUID(int=0))) > MAX_LOCK_ID:
        prefix = f"sha256:{hashlib.sha256(restore.encode()).hexdigest()}/"
    return prefix


def stale(held: Lock, began: datetime | None, prefix: str) -> bool:
    """Whether an into may take over that lock: one its target's restored database came with, taken before the push
    began, or one of its own Restore, which a failed earlier attempt may hold."""
    if not held.id:
        return False
    if prefix and held.id.startswith(prefix):
        return True
    try:
        created = datetime.fromisoformat(held.created)
    except ValueError:
        return False
    return began is not None and created.tzinfo is not None and created < began


def take_lock(  # noqa: PLR0913 - a lock's parts
    gitlab: GitLab, project: str, name: str, lock_id: str, *, files_lost: bool, prefix: str
) -> None:
    """Lock the state, taking over a lock an into may take over (stale); fail when another holds it."""
    held = gitlab.lock(project, name, lock_id)
    if held is None:
        return
    if files_lost and stale(held, gitlab.first_answer, prefix) and gitlab.unlock(project, name, held.id):
        print(f"took over the lock of state {name}: ID {held.id}, locked at {held.created}", file=sys.stderr, flush=True)
        held = gitlab.lock(project, name, lock_id)
    if held is not None:
        raise SystemExit(f"nothing pushed: state {name} is locked by another")


def decide(name: str, point: Version, live: Version | None) -> tuple[bool, str | None]:
    """Whether to push the point's state over the project's, or the problem that forbids both pushing and skipping it."""
    if live is None:
        return True, None
    if live.lineage != point.lineage:
        return False, f"state {name} is of another lineage in the project"
    if live.serial == point.serial and live.sha256 != point.sha256:
        return False, f"state {name} has the point's serial {point.serial} with other bytes in the project"
    # the higher serial wins
    return live.serial < point.serial, None


def plan(
    gitlab: GitLab, project: str, checked: list[tuple[StateEntry, StateFile, Version]], *, files_lost: bool = False
) -> tuple[list[tuple[StateEntry, StateFile, Version]], list[str]]:
    """The states to push and the names of those to skip, or a failure naming every state that forbids the push."""
    pushes: list[tuple[StateEntry, StateFile, Version]] = []
    skips: list[str] = []
    problems: list[str] = []
    for entry, member, version in checked:
        write, problem_ = decide(entry.name, version, gitlab.live(project, entry.name, files_lost=files_lost))
        if problem_:
            problems.append(problem_)
        elif write:
            pushes.append((entry, member, version))
        else:
            skips.append(entry.name)
    if problems:
        raise SystemExit("nothing pushed: " + "; ".join(problems))
    return pushes, skips


def push(
    target: Project, source: IO[bytes], scratch: str | None, *, files_lost: bool = False, restore: str | None = None
) -> tuple[list[str], list[str]]:
    """Write the point's states back into the project; the names of those pushed and those skipped. With files_lost (an
    into right after its target's database restore) a state GitLab lists but cannot read counts as absent, and its lost
    version at the point's serial is deleted under the lock before the write; a lock the restored database came with or
    one of the same Restore is taken over (take_lock). Every lock it took is released on every way out."""
    prefix = lock_prefix(restore)
    gitlab, project = live_gitlab(target.url, target.token), target.path
    with tempfile.TemporaryFile(dir=scratch) as payloads:
        pushes, skips = plan(gitlab, project, point_states(source, target.exclude, payloads), files_lost=files_lost)
        locks: dict[str, str] = {}
        written: list[str] = []
        failed = True
        try:
            for entry, _, _ in pushes:
                lock_id = f"{prefix}{uuid.uuid4()}"
                print(f"lock of state {entry.name}: ID {lock_id}", file=sys.stderr, flush=True)
                take_lock(gitlab, project, entry.name, lock_id, files_lost=files_lost, prefix=prefix)
                locks[entry.name] = lock_id
            # what changed before its lock decides again
            locked, newer = plan(gitlab, project, pushes, files_lost=files_lost)
            skips += newer
            for entry, member, version in locked:
                payloads.seek(member.offset)
                data = payloads.read(member.size)
                try:
                    if files_lost:
                        gitlab.drop_lost_version(project, entry.name, version.serial)
                    gitlab.push(project, entry.name, data, locks[entry.name])
                except SystemExit as e:
                    raise SystemExit(f"{e}; pushed before it: {', '.join(written) or 'none'}") from None
                written.append(entry.name)
            failed = False
        finally:
            stuck: list[str] = []
            for name, lock_id in locks.items():
                try:
                    if not gitlab.unlock(project, name, lock_id):
                        stuck.append(f"{name} (ID {lock_id}: another holds its lock now)")
                except SystemExit as e:
                    stuck.append(f"{name} (ID {lock_id}: {e})")
            if stuck:
                print(f"still locked, unlock by its ID: {'; '.join(stuck)}", file=sys.stderr)
                if not failed:
                    raise SystemExit("the states are pushed, but some are still locked")
    print(f"pushed {len(written)} states, skipped {len(skips)}", file=sys.stderr)
    return written, skips


def empty(target: Project, baseline: list[str], point: IO[bytes] | None = None, *, replace: bool = False) -> None:
    """Fail, naming each, when the project lists a state beyond the baseline (what the target's own deploy made) and
    those another data set keeps: an into's check that it writes into an empty project. A state without a version
    counts, since it exists. With the point's archive, a state the point holds is the push's to decide, not foreign:
    a switchover that restored the GitLab database first finds the point's states listed already, their files missing,
    and the states its capture listed without a version. The latter count as known only while they still hold no version.
    A replacing into (replace) removes each such state through the state API instead of failing."""
    gitlab, project = live_gitlab(target.url, target.token), target.path
    skip = excluded(target.exclude)
    known = set(baseline)
    known_versionless: set[str] = set()
    if point is not None:
        checked, versionless = read_point(point, target.exclude, None)
        known.update(entry.name for entry, _, _ in checked)
        known_versionless.update(versionless)
    extra = sorted(
        {
            n["name"]
            for n in gitlab.listed(project)
            if n["name"] not in known
            and not skip(n["name"])
            and not (n["name"] in known_versionless and n.get("latestVersion") is None)
        }
    )
    beyond = "its baseline and the point" if point is not None else "its baseline"
    if extra and replace:
        for name in extra:
            gitlab.remove(project, name)
        print(f"removed {len(extra)} states beyond {beyond}: {', '.join(extra)}", file=sys.stderr)
        return
    if extra:
        raise SystemExit(f"the project is not empty: it holds {len(extra)} states beyond {beyond}: {', '.join(extra)}")
    print(f"the project holds no state beyond {beyond} ({len(baseline)})", file=sys.stderr)


def write_outputs(pushed: list[str], skipped: list[str], outputs: Path | None, stdout: IO[bytes]) -> None:
    """The push's outputs, which the Restore records (status.checked), as files or one JSON object."""
    values = {"pushed": len(pushed), "skipped": len(skipped), "pushedStates": pushed, "skippedStates": skipped}
    if outputs is None:
        stdout.write(json.dumps(values).encode() + b"\n")
        return
    files = {"pushed": str(len(pushed)), "skipped": str(len(skipped))}
    files |= {"pushed-states": json.dumps(pushed), "skipped-states": json.dumps(skipped)}
    for output, text in files.items():
        (outputs / output).write_text(text, encoding="utf-8")


def verify_live(target: Project, source: IO[bytes], pushed: Path | None) -> int:
    """Fail unless the project holds every state of the point at its bytes or newer; the number of states checked."""
    gitlab, project = live_gitlab(target.url, target.token), target.path
    exact: set[str] = set(json.loads(pushed.read_text(encoding="utf-8"))) if pushed else set()
    checked = point_states(source, target.exclude, None)
    problems: list[str] = []
    for entry, _, point in checked:
        live = gitlab.live(project, entry.name)
        if live is not None and live.sha256 == point.sha256:
            continue
        if entry.name in exact:
            problems.append(f"state {entry.name} does not hold the pushed bytes in the project")
            continue
        # what push would still write or refuse does not hold; what it skips does
        write, problem_ = decide(entry.name, point, live)
        if problem_:
            problems.append(problem_)
        elif live is None:
            problems.append(f"state {entry.name} is missing in the project")
        elif write:
            problems.append(f"state {entry.name} has serial {live.serial} in the project, older than the point's {point.serial}")
    if problems:
        raise SystemExit("; ".join(problems))
    print(f"{len(checked)} states hold in the project", file=sys.stderr)
    return len(checked)


def main(argv: list[str], stdin: IO[bytes], stdout: IO[bytes], environ: dict[str, str]) -> None:
    parser = argparse.ArgumentParser(prog="tofu_states.py", description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    capture_command = commands.add_parser("capture")
    push_command = commands.add_parser("push")
    verify_live_command = commands.add_parser("verify-live")
    empty_command = commands.add_parser("empty")
    for command in (capture_command, push_command, verify_live_command, empty_command):
        command.add_argument("--url", required=True)
        command.add_argument("--project", required=True)
        command.add_argument("--exclude")
    push_command.add_argument("--outputs", type=Path, help="directory for the outputs instead of standard output")
    push_command.add_argument("--scratch", help="directory for the temporary state file")
    push_command.add_argument(
        "--files-lost",
        action="store_true",
        help="a state the project lists but whose file GitLab cannot read (500) counts as absent: an into after its "
        "target's database restore",
    )
    push_command.add_argument(
        "--restore",
        metavar="NAMESPACE/NAME",
        help="the Restore of an into: its lock IDs carry it, and an into takes over the locks of the same Restore",
    )
    verify_live_command.add_argument("--pushed", type=Path, help="push's pushed-states")
    empty_command.add_argument("--baseline", nargs="*", default=[], metavar="STATE", help="the states the project may hold")
    empty_command.add_argument("--point", action="store_true", help="read the point's archive from standard input")
    empty_command.add_argument(
        "--replace", choices=["true", "false"], default="false", help="true: remove each state beyond them instead of failing"
    )
    commands.add_parser("load-sql").add_argument("--scratch", help="directory for the temporary state file")
    commands.add_parser("verify-sql")
    args = parser.parse_args(argv)
    token = environ.get("GITLAB_TOKEN", "")
    if args.command == "capture":
        capture(args.url, args.project, args.exclude, token, stdout)
    elif args.command == "push":
        target = Project(args.url, args.project, args.exclude, token)
        write_outputs(*push(target, stdin, args.scratch, files_lost=args.files_lost, restore=args.restore), args.outputs, stdout)
    elif args.command == "verify-live":
        verify_live(Project(args.url, args.project, args.exclude, token), stdin, args.pushed)
    elif args.command == "empty":
        target = Project(args.url, args.project, args.exclude, token)
        empty(target, args.baseline, stdin if args.point else None, replace=args.replace == "true")
    elif args.command == "load-sql":
        load_sql(stdin, stdout, args.scratch)
    else:
        stdout.write(verify_sql(stdin).encode())


if __name__ == "__main__":
    main(sys.argv[1:], sys.stdin.buffer, sys.stdout.buffer, dict(os.environ))
