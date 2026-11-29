"""Verify relation identity, extension names and schema privileges from a captured pg_dump archive.

A Restore into another existing store (mode into) restores with pg_restore --no-owner --no-acl into a database another
role owns, whose rights its store applies: --empty checks first that the database holds no relation, and --contents
compares the relations and extensions alone, without their owners or the privileges, and then every table's rows and every
sequence's value with the point's, and says how many matched. pg_restore --list prints an entry's owner unquoted after its
name, and a role's name may hold spaces, so --contents strips only an owner it knows: on the captured side one of the
roles the capture's metadata names (--metadata), on the target's the role it connects as, which owns everything
pg_restore --no-owner made. An entry that ends with no known owner fails the check. A point an earlier procedure froze
calls --contents without --metadata: each entry's last word is its owner then."""

# This standalone runtime asset executes the pinned image's pg_restore and pg_dump via its PATH.
# ruff: noqa: INP001, S603, S607

from __future__ import annotations

import hashlib
import json
import secrets
import subprocess
import sys
import tempfile
from collections import Counter
from pathlib import Path
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from collections.abc import Iterable, Iterator

WORK = Path("/work")

# the relations of a database outside the system's schemas: what an into's target must not hold before it restores
USER_RELATIONS = (
    "SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace"
    " WHERE n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\\_toast%'"
    " AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f')"
)


def without_owner(description: bytes, owners: frozenset[bytes] | None) -> bytes:
    # pg_restore --list ends an entry's description with its owner, empty for one without: TABLE public items owner.
    # The longest known owner first, so that one named as another's suffix ("a b" and "b") is stripped whole; without
    # known owners (a point frozen before --metadata) the last word.
    if owners is None:
        return description.rpartition(b" ")[0]
    for owner in sorted(owners, key=len, reverse=True):
        if description.endswith(b" " + owner):
            return description[: -len(owner) - 1]
    if description.endswith(b" "):
        return description[:-1]
    raise ValueError("an archive entry ends with no owner the check knows")


def inventory(
    archive: Path, *, contents: bool = False, owners: frozenset[bytes] | None = None
) -> tuple[Counter[bytes], list[bytes]]:
    # contents: compare the entries without their owners, which owners names (all of them when None)
    # Ask pg_restore for the schema section on both sides. Data entries, including
    # large object ACLs, do not belong to the target's schema-only verification dump.
    listing = subprocess.run(["pg_restore", "--schema-only", "--list", str(archive)], stdout=subprocess.PIPE, check=True)
    objects: Counter[bytes] = Counter()
    privileges: list[tuple[bytes, bytes]] = []
    for line in listing.stdout.split(b"\n"):
        if not line or line.startswith(b";"):
            continue
        dump_id, sep, entry = line.partition(b"; ")
        class_oid, _, rest = entry.partition(b" ")
        object_oid, _, description = rest.partition(b" ")
        if not sep or not dump_id.isdigit() or not class_oid.isdigit() or not object_oid.isdigit() or not description:
            raise ValueError("unrecognized archive table of contents")
        if class_oid in {b"1259", b"3079"}:  # pg_class and pg_extension
            objects[without_owner(description, owners) if contents else description] += 1
        if description.startswith((b"ACL ", b"DEFAULT ACL ")):
            privileges.append((description, dump_id))
    # IDs change after restore. Request the same logical order and give the native
    # list reader only numeric IDs. Identifiers in descriptions may contain spaces.
    return objects, [dump_id for _, dump_id in sorted(privileges)]


def privilege_digest(archive: Path, ids: list[bytes], scratch: Path, key: str) -> bytes:
    selection = scratch / "selected.list"
    selection.write_bytes(b"".join(dump_id + b";\n" for dump_id in ids))
    script = scratch / "privileges.sql"
    subprocess.run(
        ["pg_restore", "--schema-only", "--use-list", str(selection), "--restrict-key", key, "--file", str(script), str(archive)],
        check=True,
    )
    # The pinned client writes version comments before its first SET. Hash the
    # statements after it verbatim, including grant options, grantors and quoted
    # identifiers. The SQL is never executed. Comment lines are left out: above
    # each ACL they name its object's owner, and an extension's objects belong to
    # the server's bootstrap superuser, whose name differs between a managed
    # source and its restore target and which no restore can change.
    with script.open("rb") as stream:
        for line in stream:
            if line == b"SET statement_timeout = 0;\n":
                digest = hashlib.sha256()
                for statement in grants_in_order(stream):
                    digest.update(statement)
                return digest.digest()
    raise ValueError("unrecognized pg_restore script preamble")


def grants_in_order(lines: Iterable[bytes]) -> Iterator[bytes]:
    """The statements of a privileges script, those of each ACL entry sorted. PostgreSQL keeps an object's grants in
    the order they were made, which a restore does not keep, so pg_dump writes the same grants of one entry (a table's,
    a role's default privileges) in another order; the comment above each entry ends it. A grantor's statements stay
    behind the SET SESSION AUTHORIZATION that names it, so each run between two of them is sorted on its own."""
    run: list[bytes] = []
    for line in lines:
        if line.startswith((b"--", b"SET SESSION AUTHORIZATION ", b"RESET SESSION AUTHORIZATION")):
            yield from sorted(run)
            run = []
            if not line.startswith(b"--"):
                yield line
        else:
            run.append(line)
    yield from sorted(run)


# a table's rows as a count and an order-independent digest (the sum of the rows' SHA-256 modulo 2**256), so a restored
# table whose rows lie in another physical order still matches and memory stays flat whatever its size
TableRows = tuple[int, int]


def data_summary(lines: Iterable[bytes]) -> tuple[dict[bytes, TableRows], Counter[bytes]]:
    """Every table's rows and every sequence's value of a plain data-only dump; comments, and with them owners, aside."""
    tables: dict[bytes, TableRows] = {}
    sequences: Counter[bytes] = Counter()
    table: bytes | None = None
    rows = digest = 0
    for line in lines:
        if table is not None:
            if line == b"\\.\n":
                tables[table] = (rows, digest)
                table = None
            else:
                rows += 1
                digest = (digest + int.from_bytes(hashlib.sha256(line).digest())) % (1 << 256)
        elif line.startswith(b"COPY ") and line.endswith(b" FROM stdin;\n"):
            # the whole statement: a quoted name may hold spaces, and both sides write it the same way
            table, rows, digest = line.removeprefix(b"COPY ").removesuffix(b" FROM stdin;\n"), 0, 0
        elif line.startswith(b"SELECT pg_catalog.setval("):
            sequences[line.removeprefix(b"SELECT pg_catalog.setval(").removesuffix(b");\n")] += 1
    if table is not None:
        raise ValueError("unterminated table data in dump")
    return tables, sequences


def dumped_data(argv: list[str]) -> Iterator[bytes]:
    """The lines a data-only dump writes to its standard output, as it writes them."""
    with subprocess.Popen(argv, stdout=subprocess.PIPE) as dump:
        if dump.stdout is None:
            raise RuntimeError("missing dump pipe")
        yield from dump.stdout
    if dump.returncode != 0:
        raise subprocess.CalledProcessError(dump.returncode, argv)


def compare_data(archive: Path) -> None:
    point_tables, point_sequences = data_summary(dumped_data(["pg_restore", "--data-only", "--file=-", str(archive)]))
    tables, sequences = data_summary(dumped_data(["pg_dump", "--no-password", "--data-only"]))
    if tables.keys() != point_tables.keys():
        raise ValueError("restored database tables with data differ from the point")
    for name, rows in point_tables.items():
        if tables[name] != rows:
            raise ValueError(f"rows of {name.decode(errors='replace')} differ from the point")
    if sequences != point_sequences:
        raise ValueError("restored sequence values differ from the point")
    total = sum(rows for rows, _ in tables.values())
    count = sum(sequences.values())
    print(f"{len(tables)} tables, {total} rows and {count} sequence{'' if count == 1 else 's'} match the point", file=sys.stderr)
    # the into step's outputs, which the Restore records (status.checked)
    for output, value in (("tables", len(tables)), ("rows", total), ("sequences", count)):
        (WORK / output).write_text(str(value))


def captured_owners(metadata: Path) -> frozenset[bytes]:
    """The roles the capture's metadata (postgres_snapshot.py capture) names: the database's owner, the roles its
    objects refer to (format 2), and its privileges' grantors and grantees and its extensions' owners, which are all a
    format-1 capture, without a list of roles, names."""
    evidence = json.loads(metadata.read_text(encoding="utf-8"))
    roles = evidence.get("roles", [])
    if not isinstance(roles, list) or (evidence.get("format") != 1 and "roles" not in evidence):
        raise TypeError("the capture's metadata lacks the roles its objects refer to")
    named = [*roles, evidence.get("owner")]
    named += [entry[i] for entry in evidence.get("privileges", []) if isinstance(entry, list) for i in (0, 1) if len(entry) > i]
    named += [entry[3] for entry in evidence.get("extensions", []) if isinstance(entry, list) and len(entry) > 3]  # noqa: PLR2004
    return frozenset(role.encode() for role in named if isinstance(role, str) and role)


def connected_role() -> bytes:
    """The role the check connects as: an into's target owner, which owns what pg_restore --no-owner made."""
    answer = subprocess.run(
        [
            "psql",
            "--no-password",
            "--no-psqlrc",
            "--tuples-only",
            "--no-align",
            "--set=ON_ERROR_STOP=1",
            "--command",
            "SELECT current_user",
        ],
        stdout=subprocess.PIPE,
        check=True,
    )
    return answer.stdout.rstrip(b"\n")


def verify(archive: Path, *, contents: bool = False, metadata: Path | None = None) -> None:
    expected, expected_acls = inventory(archive, contents=contents, owners=captured_owners(metadata) if metadata else None)
    with tempfile.TemporaryDirectory(dir=WORK) as directory:
        scratch = Path(directory)
        target = scratch / "schema.dump"
        subprocess.run(["pg_dump", "--no-password", "--schema-only", "--format=custom", "--file", str(target)], check=True)
        actual, actual_acls = inventory(target, contents=contents, owners=frozenset({connected_role()}) if metadata else None)
        if actual != expected:
            raise ValueError("restored database relation or extension inventory differs from capture")
        if contents:
            compare_data(archive)
            return
        key = secrets.token_hex(32)
        if privilege_digest(archive, expected_acls, scratch, key) != privilege_digest(target, actual_acls, scratch, key):
            raise ValueError("restored database schema privileges differ from capture")


def require_empty() -> None:
    count = subprocess.run(
        [
            "psql",
            "--no-password",
            "--no-psqlrc",
            "--tuples-only",
            "--no-align",
            "--set=ON_ERROR_STOP=1",
            "--command",
            USER_RELATIONS,
        ],
        stdout=subprocess.PIPE,
        check=True,
    )
    if count.stdout.strip() != b"0":
        raise ValueError("the target database is not empty: an into restores only into a database without relations")


def main(argv: list[str]) -> None:
    if argv == ["--empty"]:
        require_empty()
    elif len(argv) == 4 and argv[0] == "--contents" and argv[2] == "--metadata":  # noqa: PLR2004
        verify(Path(argv[1]), contents=True, metadata=Path(argv[3]))
    elif len(argv) == 2 and argv[0] == "--contents":  # noqa: PLR2004
        # a point frozen before --metadata
        verify(Path(argv[1]), contents=True)
    elif len(argv) == 1:
        verify(Path(argv[0]))
    else:
        raise SystemExit("usage: compare_relations.py <archive> | --contents <archive> [--metadata <capture metadata>] | --empty")


if __name__ == "__main__":
    main(sys.argv[1:])
