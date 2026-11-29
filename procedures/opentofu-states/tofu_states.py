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


def read_archive(source: IO[bytes]) -> tuple[dict[str, Any], dict[str, bytes]]:
    """The archive's index and its other files."""
    files: dict[str, bytes] = {}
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
                else:
                    files[member.name] = data
    except tarfile.ReadError:
        if index is not None or files:
            raise
    if index is None:
        raise SystemExit("the archive holds no index")
    return index, files


def problem(entry: StateEntry, data: bytes | None) -> str | None:
    """What is wrong with a state of the archive, None when it is as indexed."""
    if data is None:
        return f"state {entry.name} is missing"
    if len(data) != entry.size or hashlib.sha256(data).hexdigest() != entry.sha256:
        return f"state {entry.name} is not as indexed"
    try:
        json.loads(data)
    except ValueError:
        return f"state {entry.name} is no JSON"
    return None


def read_states(source: IO[bytes]) -> list[tuple[StateEntry, bytes]]:
    """The archive's states in its index's order, each checked against the index first."""
    index, files = read_archive(source)
    entries = [StateEntry(**e) for e in index.get("states") or []]
    problems = [p for e in entries if (p := problem(e, files.get(STATE_DIR + state_file(e.name))))]
    if not entries:
        problems.append("the archive holds no state")
    if problems:
        raise SystemExit("; ".join(problems))
    return [(e, files[STATE_DIR + state_file(e.name)]) for e in entries]


def load_sql(source: IO[bytes]) -> str:
    lines = [
        "BEGIN;",
        f"CREATE SCHEMA {PG_SCHEMA};",
        f"CREATE TABLE {PG_SCHEMA}.states (id bigserial PRIMARY KEY, name text UNIQUE NOT NULL, data text NOT NULL);",
    ]
    for entry, data in read_states(source):
        encoded = base64.b64encode(data).decode()
        value = f"convert_from(decode('{encoded}', 'base64'), 'UTF8')"
        lines.append(f"INSERT INTO {PG_SCHEMA}.states (name, data) VALUES ({literal(entry.name)}, {value});")
    return "\n".join([*lines, "COMMIT;", ""])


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
    commands.add_parser("load-sql")
    commands.add_parser("verify-sql")
    args = parser.parse_args(argv)
    if args.command == "capture":
        capture(args.url, args.project, args.exclude, environ.get("GITLAB_TOKEN", ""), stdout)
    elif args.command == "load-sql":
        stdout.write(load_sql(stdin).encode())
    else:
        stdout.write(verify_sql(stdin).encode())


if __name__ == "__main__":
    main(sys.argv[1:], sys.stdin.buffer, sys.stdout.buffer, dict(os.environ))
