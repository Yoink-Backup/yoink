"""The PostgreSQL procedure's checks (procedures/postgres/compare.py, a file of the runtime python-3), which compare the
files the PostgreSQL steps before them wrote to /work. A restore test (verify) compares the restored database's
relations, extensions and schema privileges with the point's archive, and its owner, privileges and extensions with the
captured metadata. A Restore into another existing store (contents) restores with pg_restore --no-owner --no-acl into
a database another role owns, whose rights its store applies: it compares the contents alone, without owners or
privileges, and every table's rows and every sequence's value.

procedures/postgres/procedure_test.go runs it against a real server. Usage: pytest tests/test_postgres_compare.py"""

from __future__ import annotations

import importlib.util
import json
import sys
from pathlib import Path
from typing import TYPE_CHECKING, Any

import pytest

if TYPE_CHECKING:
    from types import ModuleType

PROCEDURE = Path(__file__).resolve().parents[1] / "procedures/postgres"


def load(name: str) -> ModuleType:
    spec = importlib.util.spec_from_file_location(name, PROCEDURE / f"{name}.py")
    assert spec is not None
    assert spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


load("bootstrap")  # compare.py imports it from its own directory, as python3 /procedure/compare.py does
compare = load("compare")

CAPTURED = (
    b";\n; Archive created at 2026-11-29\n"
    b"215; 1259 16390 TABLE public items shop_owner\n"
    b"216; 1259 16395 SEQUENCE public items_id_seq shop_owner\n"
    b"3; 3079 16384 EXTENSION - hstore \n"
    b"4100; 0 0 ACL public TABLE items shop_owner\n"
)
# the same contents restored --no-owner --no-acl into a database another role owns
MOVED = (
    b"301; 1259 17001 TABLE public items web_owner\n"
    b"302; 1259 17006 SEQUENCE public items_id_seq web_owner\n"
    b"5; 3079 16999 EXTENSION - hstore \n"
)
DATA = (
    b"--\n-- Data for Name: items; Type: TABLE DATA; Schema: public; Owner: shop_owner\n--\n\n"
    b"COPY public.items (id, note) FROM stdin;\n1\tone\n2\ttwo\n\\.\n\n"
    b"COPY public.empty (id) FROM stdin;\n\\.\n\n"
    b"SELECT pg_catalog.setval('public.items_id_seq', 2, true);\n"
)
METADATA: dict[str, Any] = {
    "format": 2,
    "owner": "shop_owner",
    "privileges": [["shop_owner", None, "CONNECT", False]],
    "extensions": [["hstore", "1.8", "public", None]],
    "roles": ["shop_owner"],
}


def write(tmp_path: Path, **files: bytes | dict[str, Any]) -> dict[str, Path]:
    paths = {}
    for name, content in files.items():
        path = tmp_path / name
        path.write_bytes(json.dumps(content).encode() if isinstance(content, dict) else content)
        paths[name] = path
    return paths


def contents(
    tmp_path: Path,
    point: bytes,
    target: bytes,
    *,
    role: bytes = b"web_owner\n",
    metadata: dict[str, Any] | None = None,
    point_data: bytes = DATA,
    target_data: bytes = DATA,
) -> None:
    p = write(tmp_path, point_list=point, target_list=target, point_data=point_data, target_data=target_data, role=role)
    argv = [
        "contents",
        "--point-list",
        str(p["point_list"]),
        "--target-list",
        str(p["target_list"]),
        "--point-data",
        str(p["point_data"]),
        "--target-data",
        str(p["target_data"]),
        "--role",
        str(p["role"]),
        "--outputs",
        str(tmp_path),
    ]
    if metadata is not None:
        argv += ["--metadata", str(write(tmp_path, metadata=metadata)["metadata"])]
    compare.main(argv)


def test_the_contents_match_whoever_owns_them(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    contents(tmp_path, CAPTURED, MOVED, metadata=METADATA)
    assert "2 tables, 2 rows and 1 sequence match the point" in capsys.readouterr().err
    # the into step's outputs, which the Restore records (status.checked)
    assert {n: (tmp_path / n).read_text() for n in ("tables", "rows", "sequences")} == {
        "tables": "2",
        "rows": "2",
        "sequences": "1",
    }


def test_the_contents_match_whoever_owns_them_whatever_their_names(tmp_path: Path) -> None:
    # role names may hold spaces, which pg_restore --list prints unquoted: the owner is the known role the entry ends with
    captured = CAPTURED.replace(b"shop_owner", b"shop owner; --")
    contents(
        tmp_path,
        captured,
        MOVED.replace(b"web_owner", b"web owner"),
        role=b"web owner\n",
        metadata=METADATA | {"owner": "shop owner; --", "roles": ["shop owner; --", "reader"]},
    )


def test_a_format_1_capture_names_its_owners_without_a_list_of_roles(tmp_path: Path) -> None:
    first = {"format": 1, "owner": "app", "privileges": [["shop_owner", None, "CONNECT", False]], "extensions": []}
    contents(tmp_path, CAPTURED, MOVED, metadata=first)


def test_an_entry_of_an_unknown_owner_fails(tmp_path: Path) -> None:
    stranger = {"owner": "someone else", "roles": ["someone else"], "privileges": [["someone else", None, "CONNECT", False]]}
    with pytest.raises(ValueError, match="owner"):
        contents(tmp_path, CAPTURED, MOVED, metadata=METADATA | stranger)


def test_missing_contents_fail(tmp_path: Path) -> None:
    with pytest.raises(ValueError, match="differs from capture"):
        contents(tmp_path, CAPTURED, MOVED.split(b"\n", 1)[1], metadata=METADATA)


# A point of postgres-logical-v1 holds no metadata: the last word of each entry is its owner then.
def test_a_point_without_metadata_still_checks_its_contents(tmp_path: Path) -> None:
    contents(tmp_path, CAPTURED, MOVED)
    with pytest.raises(ValueError, match="differs from capture"):
        contents(tmp_path, CAPTURED, MOVED.split(b"\n", 1)[1])


def test_an_into_compares_every_row_and_sequence(tmp_path: Path) -> None:
    with pytest.raises(ValueError, match=r"rows of public\.items \(id, note\) differ"):
        contents(tmp_path, CAPTURED, MOVED, metadata=METADATA, target_data=DATA.replace(b"2\ttwo\n", b""))
    with pytest.raises(ValueError, match="sequence values differ"):
        contents(tmp_path, CAPTURED, MOVED, metadata=METADATA, target_data=DATA.replace(b", 2, true", b", 3, true"))


def test_the_rows_and_sequences_are_summed_whatever_their_order_or_owner() -> None:
    summary = compare.data_summary(iter(DATA.splitlines(keepends=True)))
    moved = DATA.replace(b"Owner: shop_owner", b"Owner: web_owner").replace(b"1\tone\n2\ttwo\n", b"2\ttwo\n1\tone\n")
    assert compare.data_summary(iter(moved.splitlines(keepends=True))) == summary
    tables, sequences = summary
    assert {name: rows for name, (rows, _) in tables.items()} == {b"public.items (id, note)": 2, b"public.empty (id)": 0}
    assert sequences == {b"'public.items_id_seq', 2, true": 1}


def test_tables_whose_quoted_names_share_a_prefix_are_kept_apart() -> None:
    dump = b'COPY public."order items" (id) FROM stdin;\n1\n\\.\nCOPY public."order lines" (id) FROM stdin;\n1\n2\n\\.\n'
    tables, _ = compare.data_summary(iter(dump.splitlines(keepends=True)))
    assert sorted(rows for rows, _ in tables.values()) == [1, 2]


def schema(owner: bytes, grantee: bytes, extra: bytes = b"") -> bytes:
    return (
        b"--\n-- PostgreSQL database dump\n--\n\n\\restrict k3y\nSET statement_timeout = 0;\nSET lock_timeout = 0;\n\n"
        b"--\n-- Name: items; Type: TABLE; Schema: public; Owner: shop_owner\n--\n\nCREATE TABLE public.items (id integer);\n\n"
        b"--\n-- Name: FUNCTION show_limit(); Type: ACL; Schema: public; Owner: " + owner + b"\n--\n\n"
        b"REVOKE ALL ON FUNCTION public.show_limit() FROM PUBLIC;\n"
        b"GRANT ALL ON FUNCTION public.show_limit() TO " + grantee + b";\n\n" + extra + b"\\unrestrict k3y\n"
    )


DEFAULT_ACL = (
    b"--\n-- Name: DEFAULT PRIVILEGES FOR TABLES; Type: DEFAULT ACL; Schema: public; Owner: shop_owner\n--\n\n"
    b"ALTER DEFAULT PRIVILEGES FOR ROLE shop_owner IN SCHEMA public GRANT SELECT,INSERT ON TABLES TO shop_runtime;\n"
    b"ALTER DEFAULT PRIVILEGES FOR ROLE shop_owner IN SCHEMA public GRANT SELECT ON TABLES TO shop_readonly;\n\n"
)


def verify(
    tmp_path: Path,
    point_schema: bytes,
    target_schema: bytes,
    *,
    target_list: bytes = CAPTURED,
    target_metadata: dict[str, Any] | None = None,
) -> None:
    p = write(
        tmp_path,
        point_list=CAPTURED,
        target_list=target_list,
        point_schema=point_schema,
        target_schema=target_schema,
        metadata=METADATA,
        target_metadata=target_metadata or METADATA | {"roles": ["restore"]},
    )
    compare.main(
        [
            "verify",
            "--point-list",
            str(p["point_list"]),
            "--target-list",
            str(p["target_list"]),
            "--point-schema",
            str(p["point_schema"]),
            "--target-schema",
            str(p["target_schema"]),
            "--metadata",
            str(p["metadata"]),
            "--target-metadata",
            str(p["target_metadata"]),
        ]
    )


# An extension's objects belong to the server's bootstrap superuser, whose name differs between a managed source and
# its restore target and which no restore can change; pg_restore names that owner in the comment above each ACL. The
# grants themselves must match, the comments' owners and the scripts' restrict keys do not count.
def test_the_privileges_compare_the_grants_not_the_owner_comments(tmp_path: Path) -> None:
    verify(tmp_path, schema(b"_superadmin", b"shop_readonly"), schema(b"restore", b"shop_readonly").replace(b"k3y", b"other"))
    with pytest.raises(ValueError, match="privileges differ"):
        verify(tmp_path, schema(b"_superadmin", b"shop_readonly"), schema(b"restore", b"someone_else"))


# PostgreSQL keeps an object's grants in the order they were made, which a restore does not keep: pg_dump then writes the
# same grants of one ACL entry in another order. The grants of each entry count, not their order.
def test_the_privileges_compare_each_entrys_grants_whatever_their_order(tmp_path: Path) -> None:
    lines = DEFAULT_ACL.split(b"\n")
    reordered = b"\n".join([*lines[:4], lines[5], lines[4], *lines[6:]])
    assert reordered != DEFAULT_ACL
    verify(tmp_path, schema(b"a", b"b", DEFAULT_ACL), schema(b"a", b"b", reordered))
    with pytest.raises(ValueError, match="privileges differ"):
        verify(tmp_path, schema(b"a", b"b", DEFAULT_ACL), schema(b"a", b"b", DEFAULT_ACL.replace(b"SELECT,INSERT", b"SELECT")))


def test_the_restored_inventory_and_metadata_must_match(tmp_path: Path) -> None:
    same = schema(b"a", b"b")
    # the full check compares owners too
    with pytest.raises(ValueError, match="inventory differs"):
        verify(tmp_path, same, same, target_list=MOVED)
    # the target's own roles differ: the inventory and the privileges check the objects' owners and grants one by one
    verify(tmp_path, same, same, target_metadata=METADATA | {"roles": ["restore", "postgres"]})
    for changed in (
        {"owner": "other"},
        {"extensions": [["hstore", "1.7", "public", None]]},
        {"privileges": [["shop_owner", None, "TEMPORARY", False]]},
    ):
        with pytest.raises(ValueError, match="differ from capture"):
            verify(tmp_path, same, same, target_metadata=METADATA | changed)


def test_a_format_1_capture_is_compared_with_the_restored_format_2() -> None:
    first = {k: v for k, v in METADATA.items() if k != "roles"} | {
        "format": 1,
        "extensions": [["hstore", "1.8", "public", "postgres"]],
    }
    compare.compare_metadata(first, METADATA | {"roles": ["restore"]})
    with pytest.raises(ValueError, match="differ from capture"):
        compare.compare_metadata(first, METADATA | {"extensions": [["hstore", "1.7", "public", None]]})


def test_verify_takes_both_metadata_or_none() -> None:
    with pytest.raises(SystemExit, match="go together"):
        compare.main(
            [
                "verify",
                "--point-list",
                "a",
                "--target-list",
                "b",
                "--point-schema",
                "c",
                "--target-schema",
                "d",
                "--metadata",
                "e",
            ]
        )
