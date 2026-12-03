"""The steps of the procedure opentofu-states (values.yaml): a GitLab project's OpenTofu states, backed up and restored
into the schema of OpenTofu's pg backend in an isolated PostgreSQL target.

  capture --url <GitLab> --project <path> [--exclude <expression>]
      writes the archive of the project's states to standard output: each state's latest version as GitLab lists it,
      but those whose whole name the expression matches, as states/<escaped name>.tfstate, and then index.json with
      each state's serial, size and SHA-256; read with the binding's GITLAB_TOKEN only. A project without a state fails.
  load-sql | verify-sql
      read that archive from standard input, check every state against its index and write the psql script that loads
      the states into terraform_remote_state.states, or fails unless that table holds exactly the archive's states.

Both scripts are made at capture from the archive, so a restore runs nothing but psql. Standard library only: the step
runs in the upstream Python image."""

# The scripts it writes quote every name as a literal (literal) and carry each state as base64.
# ruff: noqa: INP001, S310, S608

from __future__ import annotations

import argparse
import base64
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
from dataclasses import asdict, dataclass
from typing import IO, Any
from urllib.parse import quote

# the schema and table OpenTofu's pg backend keeps its states in
PG_SCHEMA = "terraform_remote_state"
STATE_INDEX = "index.json"
STATE_DIR = "states/"
# the largest state a step holds in memory, one at a time
MAX_STATE = 64 << 20
STATE_LIST_QUERY = (
    "query($project: ID!, $after: String) { project(fullPath: $project) { "
    "terraformStates(first: 100, after: $after) { nodes { name latestVersion { serial } } "
    "pageInfo { hasNextPage endCursor } } } }"
)
TIMEOUT = 300


@dataclass
class StateEntry:
    name: str
    serial: int
    size: int = 0
    sha256: str = ""


def state_file(name: str) -> str:
    """A state's file in the archive: its name escaped as a URL path segment."""
    return quote(name, safe="$&+,:;=@") + ".tfstate"


def literal(value: str) -> str:
    """A PostgreSQL string literal; a state's name holds no NUL (GitLab's names are paths)."""
    if "\0" in value:
        raise ValueError("a state's name holds a NUL")
    return "'" + value.replace("'", "''") + "'"


class GitLab:
    def __init__(self, base: str, token: str) -> None:
        self.base, self.token = base.rstrip("/"), token

    def request(self, path: str, body: bytes | None = None, limit: int = 16 << 20) -> bytes:
        headers = {"Authorization": f"Bearer {self.token}"}
        if body is not None:
            headers["Content-Type"] = "application/json"
        req = urllib.request.Request(self.base + path, data=body, headers=headers, method="POST" if body is not None else "GET")
        try:
            with urllib.request.urlopen(req, timeout=TIMEOUT) as answer:
                data: bytes = answer.read(limit + 1)
        except urllib.error.HTTPError as e:
            # the answer is not shown: it may quote what it refused
            raise SystemExit(f"GitLab answered {e.code}") from None
        if len(data) > limit:
            raise SystemExit(f"GitLab's answer is larger than {limit} bytes")
        return data

    def states(self, project: str) -> list[StateEntry]:
        out: list[StateEntry] = []
        after: str | None = None
        while True:
            body = json.dumps({"query": STATE_LIST_QUERY, "variables": {"project": project, "after": after}}).encode()
            answer: dict[str, Any] = json.loads(self.request("/api/graphql", body))
            listed = (answer.get("data") or {}).get("project")
            if answer.get("errors") or listed is None:
                raise SystemExit(f"GitLab lists no states of project {project} for this token")
            ts = listed["terraformStates"]
            # a state without a version holds nothing yet
            out += [StateEntry(n["name"], n["latestVersion"]["serial"]) for n in ts["nodes"] if n.get("latestVersion")]
            if not ts["pageInfo"]["hasNextPage"]:
                return out
            after = ts["pageInfo"]["endCursor"]

    def state(self, project: str, entry: StateEntry) -> bytes:
        """The exact serial whose bytes are indexed."""
        path = f"/api/v4/projects/{quote(project, safe='')}/terraform/state/{quote(entry.name, safe='')}/versions/{entry.serial}"
        return self.request(path, limit=MAX_STATE)


def capture(url: str, project: str, exclude: str | None, token: str, out: IO[bytes]) -> int:
    if not token:
        raise SystemExit("no GitLab token (GITLAB_TOKEN)")
    gitlab = GitLab(url, token)
    entries = gitlab.states(project)
    if exclude:
        # the states another data set keeps are neither read nor indexed
        expression = re.compile(f"(?:{exclude})")
        entries = [e for e in entries if not expression.fullmatch(e.name)]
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
        add(STATE_INDEX, json.dumps({"project": project, "states": [asdict(e) for e in entries]}, indent=2).encode())
    return len(entries)


@dataclass
class StateFile:
    size: int
    sha256: str
    valid_json: bool
    offset: int


def inspect_state(data: bytes, payloads: IO[bytes] | None) -> StateFile:
    offset = 0
    if payloads is not None:
        offset = payloads.tell()
        payloads.write(data)
    try:
        json.loads(data)
        valid_json = True
    except ValueError:
        valid_json = False
    return StateFile(len(data), hashlib.sha256(data).hexdigest(), valid_json, offset)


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
    index, files = read_archive(source, payloads)
    entries = [StateEntry(**e) for e in index.get("states") or []]
    problems = [p for e in entries if (p := problem(e, files.get(STATE_DIR + state_file(e.name))))]
    if not entries:
        problems.append("the archive holds no state")
    if problems:
        raise SystemExit("; ".join(problems))
    return [(e, files[STATE_DIR + state_file(e.name)]) for e in entries]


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


def main(argv: list[str], stdin: IO[bytes], stdout: IO[bytes], environ: dict[str, str]) -> None:
    parser = argparse.ArgumentParser(prog="tofu_states.py", description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    capture_command = commands.add_parser("capture")
    capture_command.add_argument("--url", required=True)
    capture_command.add_argument("--project", required=True)
    capture_command.add_argument("--exclude")
    commands.add_parser("load-sql").add_argument("--scratch", help="directory for the temporary state file")
    commands.add_parser("verify-sql")
    args = parser.parse_args(argv)
    if args.command == "capture":
        capture(args.url, args.project, args.exclude, environ.get("GITLAB_TOKEN", ""), stdout)
    elif args.command == "load-sql":
        load_sql(stdin, stdout, args.scratch)
    else:
        stdout.write(verify_sql(stdin).encode())


if __name__ == "__main__":
    main(sys.argv[1:], sys.stdin.buffer, sys.stdout.buffer, dict(os.environ))
