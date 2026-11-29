"""Compare a restored database with its point, from the files the PostgreSQL steps before it wrote to /work:

  compare.py verify --point-list <file> --target-list <file> --point-schema <file> --target-schema <file>
                    [--metadata <capture metadata> --target-metadata <file>]
  compare.py contents --point-list <file> --target-list <file> --point-data <file> --target-data <file>
                      --role <file> [--metadata <capture metadata>] --outputs <directory>

The lists are pg_restore --schema-only --list of the point's archive and of a schema-only archive of the target; the
schemas their plain scripts (pg_restore --schema-only --file); the data the point's pg_restore --data-only and the
target's pg_dump --data-only; the target metadata metadata.sql's answer on the target; the role the role the target's
login connects as.

verify, a restore test's check, compares the relations and extensions with their owners, every ACL and DEFAULT ACL
entry's grants in any order (owners in the comments aside) and, with --metadata, the database's owner, privileges and
extensions. contents, an into's check (pg_restore --no-owner --no-acl into a database another role owns, whose rights
its store applies), compares the relations and extensions without their owners and every table's rows and every
sequence's value, and writes how many matched to tables, rows and sequences in the outputs directory. pg_restore --list
prints an entry's owner unquoted after its name, and a role's name may hold spaces, so contents strips only an owner it
knows: on the point's side one of the roles the capture's metadata names, on the target's the connected role, which owns
everything pg_restore --no-owner made. An entry that ends with no known owner fails the check. Without --metadata (a
point of postgres-logical-v1) each entry's last word is its owner.

It runs in the upstream Python image and only reads files and writes its outputs."""

# ruff: noqa: INP001

from __future__ import annotations

import argparse
import hashlib
import json
import sys
from collections import Counter
from pathlib import Path
from typing import TYPE_CHECKING

from bootstrap import Extension, parse_metadata

if TYPE_CHECKING:
    from collections.abc import Iterable, Iterator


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


def inventory(listing: bytes, *, contents: bool = False, owners: frozenset[bytes] | None = None) -> Counter[bytes]:
    """The relations (pg_class) and extensions (pg_extension) of a schema-only table of contents; with contents, without
    their owners, which owners names (all of them when None)."""
    objects: Counter[bytes] = Counter()
    for line in listing.split(b"\n"):
        if not line or line.startswith(b";"):
            continue
        dump_id, sep, entry = line.partition(b"; ")
        class_oid, _, rest = entry.partition(b" ")
        object_oid, _, description = rest.partition(b" ")
        if not sep or not dump_id.isdigit() or not class_oid.isdigit() or not object_oid.isdigit() or not description:
            raise ValueError("unrecognized archive table of contents")
        if class_oid in {b"1259", b"3079"}:  # pg_class and pg_extension
            objects[without_owner(description, owners) if contents else description] += 1
    return objects


HEADER = b"-- Name: "
PRIVILEGE_TYPES = (b"; Type: ACL; ", b"; Type: DEFAULT ACL; ")


def grants_in_order(lines: Iterable[bytes]) -> Iterator[bytes]:
    """The statements of one ACL entry, sorted. PostgreSQL keeps an object's grants in the order they were made, which a
    restore does not keep, so pg_dump writes the same grants of one entry (a table's, a role's default privileges) in
    another order. A grantor's statements stay behind the SET SESSION AUTHORIZATION that names it, so each run between
    two of them is sorted on its own."""
    run: list[bytes] = []
    for line in lines:
        if line.startswith((b"SET SESSION AUTHORIZATION ", b"RESET SESSION AUTHORIZATION")):
            yield from sorted(run)
            run = []
            yield line
        else:
            run.append(line)
    yield from sorted(run)


def privileges(script: bytes) -> list[tuple[bytes, tuple[bytes, ...]]]:
    """The ACL and DEFAULT ACL entries of a plain schema script, sorted: each entry's comment header without its owner
    (an extension's objects belong to the server's bootstrap superuser, whose name differs between a source and its
    target and which no restore can change) and its statements, grants in any order. The script is never executed;
    psql's meta-commands (\\restrict) and comments are left out."""
    entries: list[tuple[bytes, tuple[bytes, ...]]] = []
    header: bytes | None = None
    statements: list[bytes] = []

    def close() -> None:
        if header is not None and any(kind in header for kind in PRIVILEGE_TYPES):
            entries.append((header, tuple(grants_in_order(statements))))

    for line in script.split(b"\n"):
        if line.startswith(HEADER):
            close()
            header, statements = line.rpartition(b"; Owner: ")[0] or line, []
        elif line and not line.startswith((b"--", b"\\")):
            statements.append(line)
    close()
    return sorted(entries)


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


def compare_data(point: Path, target: Path) -> tuple[int, int, int]:
    """The tables, rows and sequences that match between the two data-only dumps; any difference raises."""
    with point.open("rb") as p, target.open("rb") as t:
        point_tables, point_sequences = data_summary(p)
        tables, sequences = data_summary(t)
    if tables.keys() != point_tables.keys():
        raise ValueError("restored database tables with data differ from the point")
    for name, rows in point_tables.items():
        if tables[name] != rows:
            raise ValueError(f"rows of {name.decode(errors='replace')} differ from the point")
    if sequences != point_sequences:
        raise ValueError("restored sequence values differ from the point")
    return len(tables), sum(rows for rows, _ in tables.values()), sum(sequences.values())


def captured_owners(evidence: object) -> frozenset[bytes]:
    """The roles the capture's metadata names: the database's owner, the roles its objects refer to (format 2), and its
    privileges' grantors and grantees and its extensions' owners, which are all a format-1 capture, without a list of
    roles, names."""
    if not isinstance(evidence, dict):
        raise TypeError("the capture's metadata is not a JSON object")
    roles = evidence.get("roles", [])
    if not isinstance(roles, list) or (evidence.get("format") != 1 and "roles" not in evidence):
        raise TypeError("the capture's metadata lacks the roles its objects refer to")
    named = [*roles, evidence.get("owner")]
    named += [entry[i] for entry in evidence.get("privileges", []) if isinstance(entry, list) for i in (0, 1) if len(entry) > i]
    named += [entry[3] for entry in evidence.get("extensions", []) if isinstance(entry, list) and len(entry) > 3]  # noqa: PLR2004
    return frozenset(role.encode() for role in named if isinstance(role, str) and role)


def same_extensions(current: tuple[Extension, ...], captured: tuple[Extension, ...]) -> bool:
    """Whether two databases have the same extensions at the same versions in the same schemas, with the same owners
    where both name one."""
    if sorted((e.name, e.version, e.schema) for e in current) != sorted((e.name, e.version, e.schema) for e in captured):
        return False
    owners = {e.name: e.owner for e in captured}
    return all(e.owner is None or owners[e.name] is None or e.owner == owners[e.name] for e in current)


def compare_metadata(captured_evidence: object, current_evidence: object) -> None:
    """The restored database's owner, privileges and extensions against the captured ones; the roles the objects refer
    to are compared object by object, by the inventory and the privileges. An extension's owner only where both name
    one, since format 1 named the bootstrap superuser, whom format 2 records as None."""
    captured, current = parse_metadata(captured_evidence), parse_metadata(current_evidence)
    if (
        current.owner != captured.owner
        or sorted(current.privileges, key=repr) != sorted(captured.privileges, key=repr)
        or not same_extensions(current.extensions, captured.extensions)
    ):
        raise ValueError("restored database owner, database privileges or installed extension details differ from capture")


def read_json(path: Path) -> object:
    return json.loads(path.read_text(encoding="utf-8"))


def verify(args: argparse.Namespace) -> None:
    if inventory(args.target_list.read_bytes()) != inventory(args.point_list.read_bytes()):
        raise ValueError("restored database relation or extension inventory differs from capture")
    if privileges(args.target_schema.read_bytes()) != privileges(args.point_schema.read_bytes()):
        raise ValueError("restored database schema privileges differ from capture")
    if args.metadata is not None:
        compare_metadata(read_json(args.metadata), read_json(args.target_metadata))


def contents(args: argparse.Namespace) -> None:
    owners = captured_owners(read_json(args.metadata)) if args.metadata is not None else None
    role = frozenset({args.role.read_bytes().rstrip(b"\n")}) if owners is not None else None
    expected = inventory(args.point_list.read_bytes(), contents=True, owners=owners)
    if inventory(args.target_list.read_bytes(), contents=True, owners=role) != expected:
        raise ValueError("restored database relation or extension inventory differs from capture")
    tables, rows, count = compare_data(args.point_data, args.target_data)
    print(f"{tables} tables, {rows} rows and {count} sequence{'' if count == 1 else 's'} match the point", file=sys.stderr)
    # the into step's outputs, which the Restore records (status.checked)
    for output, value in (("tables", tables), ("rows", rows), ("sequences", count)):
        (args.outputs / output).write_text(str(value), encoding="utf-8")


def parser() -> argparse.ArgumentParser:
    top = argparse.ArgumentParser(prog="compare.py")
    modes = top.add_subparsers(dest="mode", required=True)
    for mode in ("verify", "contents"):
        p = modes.add_parser(mode)
        p.add_argument("--point-list", type=Path, required=True)
        p.add_argument("--target-list", type=Path, required=True)
        p.add_argument("--metadata", type=Path)
        if mode == "verify":
            p.add_argument("--point-schema", type=Path, required=True)
            p.add_argument("--target-schema", type=Path, required=True)
            p.add_argument("--target-metadata", type=Path)
        else:
            p.add_argument("--point-data", type=Path, required=True)
            p.add_argument("--target-data", type=Path, required=True)
            p.add_argument("--role", type=Path, required=True)
            p.add_argument("--outputs", type=Path, required=True)
    return top


def main(argv: list[str]) -> None:
    args = parser().parse_args(argv)
    if args.mode == "verify":
        if (args.metadata is None) != (args.target_metadata is None):
            raise SystemExit("--metadata and --target-metadata go together")
        verify(args)
    else:
        contents(args)


if __name__ == "__main__":
    main(sys.argv[1:])
