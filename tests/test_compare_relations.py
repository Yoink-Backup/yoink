"""The PostgreSQL procedure's relation check (procedures/postgres/compare_relations.py, a file of the runtime
postgres-client): a restore test compares the restored database's relations, extensions and schema privileges
with the captured archive's. A Restore into another existing store (mode into) restores with
pg_restore --no-owner --no-acl into a database another role owns, whose rights its store's composition applies: it checks
the target is empty first (--empty) and then the contents alone (--contents), without owners or privileges, and every
table's rows and every sequence's value.

procedures/postgres/procedure_test.go runs it against a real server. Usage: pytest tests/test_compare_relations.py"""

from __future__ import annotations

import importlib.util
import json
import subprocess
import sys
from pathlib import Path
from typing import TYPE_CHECKING

import pytest

if TYPE_CHECKING:
    from collections.abc import Callable
    from types import ModuleType

SCRIPT = Path(__file__).resolve().parents[1] / "procedures/postgres/compare_relations.py"


def load() -> ModuleType:
    spec = importlib.util.spec_from_file_location("compare_relations", SCRIPT)
    assert spec is not None
    assert spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


relations = load()


@pytest.fixture(autouse=True)
def no_data(monkeypatch: pytest.MonkeyPatch) -> None:
    """A database without table data or sequences on both sides, unless a test gives its own dump."""
    monkeypatch.setattr(relations, "dumped_data", lambda _argv: iter([]))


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


def listings(by_file: dict[str, bytes], current_user: bytes = b"web_owner") -> Callable[..., subprocess.CompletedProcess[bytes]]:
    def run(argv: list[str], **_: object) -> subprocess.CompletedProcess[bytes]:
        if argv[0] == "psql":
            return subprocess.CompletedProcess(argv, 0, current_user + b"\n")
        if argv[0] == "pg_dump":
            Path(argv[argv.index("--file") + 1]).write_bytes(b"")
            return subprocess.CompletedProcess(argv, 0, b"")
        archive = Path(argv[-1]).name
        return subprocess.CompletedProcess(argv, 0, by_file["target" if archive == "schema.dump" else "archive"])

    return run


def test_the_contents_match_whoever_owns_them(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    monkeypatch.setattr(relations, "WORK", tmp_path)
    monkeypatch.setattr(relations.subprocess, "run", listings({"archive": CAPTURED, "target": MOVED}))
    relations.main(["--contents", str(tmp_path / "database.dump"), "--metadata", str(metadata(tmp_path, ["shop_owner"]))])
    # the full check compares owners too
    with pytest.raises(ValueError, match="differs from capture"):
        relations.main([str(tmp_path / "database.dump")])


def metadata(tmp_path: Path, roles: list[str]) -> Path:
    path = tmp_path / "database.json"
    path.write_text(json.dumps({"format": 2, "owner": roles[0], "roles": roles}), encoding="utf-8")
    return path


def test_the_contents_match_whoever_owns_them_whatever_their_names(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    # role names may hold spaces, which pg_restore --list prints unquoted: the owner is the known role the entry ends with
    captured = CAPTURED.replace(b"shop_owner", b"shop owner; --")
    moved = MOVED.replace(b"web_owner", b"web owner")
    monkeypatch.setattr(relations, "WORK", tmp_path)
    monkeypatch.setattr(relations.subprocess, "run", listings({"archive": captured, "target": moved}, b"web owner"))
    roles = metadata(tmp_path, ["shop owner; --", "reader"])
    relations.main(["--contents", str(tmp_path / "database.dump"), "--metadata", str(roles)])


def test_a_format_1_capture_names_its_owners_without_a_list_of_roles(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    # format 1 lists no roles: its owner, its privileges' grantors and grantees and its extensions' owners are the roles
    monkeypatch.setattr(relations, "WORK", tmp_path)
    monkeypatch.setattr(relations.subprocess, "run", listings({"archive": CAPTURED, "target": MOVED}))
    path = tmp_path / "database.json"
    path.write_text(
        json.dumps({"format": 1, "owner": "app", "privileges": [["shop_owner", None, "CONNECT", False]], "extensions": []})
    )
    relations.main(["--contents", str(tmp_path / "database.dump"), "--metadata", str(path)])


def test_an_entry_of_an_unknown_owner_fails(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    monkeypatch.setattr(relations, "WORK", tmp_path)
    monkeypatch.setattr(relations.subprocess, "run", listings({"archive": CAPTURED, "target": MOVED}))
    roles = metadata(tmp_path, ["someone else"])
    with pytest.raises(ValueError, match="owner"):
        relations.main(["--contents", str(tmp_path / "database.dump"), "--metadata", str(roles)])


def test_missing_contents_fail(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    monkeypatch.setattr(relations, "WORK", tmp_path)
    monkeypatch.setattr(relations.subprocess, "run", listings({"archive": CAPTURED, "target": MOVED.split(b"\n", 1)[1]}))
    with pytest.raises(ValueError, match="differs from capture"):
        relations.main(["--contents", str(tmp_path / "database.dump"), "--metadata", str(metadata(tmp_path, ["shop_owner"]))])


@pytest.mark.parametrize(("count", "empty"), [(b"0\n", True), (b"3\n", False)])
def test_an_into_starts_only_in_an_empty_database(monkeypatch: pytest.MonkeyPatch, count: bytes, *, empty: bool) -> None:
    calls: list[list[str]] = []

    def run(argv: list[str], **_: object) -> subprocess.CompletedProcess[bytes]:
        calls.append(argv)
        return subprocess.CompletedProcess(argv, 0, count)

    monkeypatch.setattr(relations.subprocess, "run", run)
    if empty:
        relations.main(["--empty"])
    else:
        with pytest.raises(ValueError, match="not empty"):
            relations.main(["--empty"])
    assert calls[0][0] == "psql"


def privileges_script(owner: bytes, grantee: bytes) -> bytes:
    return (
        b"--\n-- PostgreSQL database dump\n--\n\nSET statement_timeout = 0;\nSET lock_timeout = 0;\n\n"
        b"--\n-- Name: FUNCTION show_limit(); Type: ACL; Schema: public; Owner: " + owner + b"\n--\n\n"
        b"REVOKE ALL ON FUNCTION public.show_limit() FROM PUBLIC;\n"
        b"GRANT ALL ON FUNCTION public.show_limit() TO " + grantee + b";\n"
    )


def digest_of(monkeypatch: pytest.MonkeyPatch, tmp_path: Path, script: bytes) -> bytes:
    def run(argv: list[str], **_: object) -> subprocess.CompletedProcess[bytes]:
        Path(argv[argv.index("--file") + 1]).write_bytes(script)
        return subprocess.CompletedProcess(argv, 0, b"")

    monkeypatch.setattr(relations.subprocess, "run", run)
    digest: bytes = relations.privilege_digest(tmp_path / "database.dump", [b"3441"], tmp_path, "key")
    return digest


# An extension's objects belong to the server's bootstrap superuser, whose name differs between a managed source
# (_rdb_superadmin) and its restore target (restore) and which no restore can change; pg_restore names that owner in the
# comment above each ACL. The grants themselves must match, the comments' owners do not count.
def test_the_privileges_compare_the_grants_not_the_owner_comments(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    managed = digest_of(monkeypatch, tmp_path, privileges_script(b"_rdb_superadmin", b"shop_readonly"))
    restored = digest_of(monkeypatch, tmp_path, privileges_script(b"restore", b"shop_readonly"))
    assert managed == restored
    regranted = digest_of(monkeypatch, tmp_path, privileges_script(b"restore", b"someone_else"))
    assert regranted != restored


DATA = (
    b"--\n-- Data for Name: items; Type: TABLE DATA; Schema: public; Owner: shop_owner\n--\n\n"
    b"COPY public.items (id, note) FROM stdin;\n1\tone\n2\ttwo\n\\.\n\n"
    b"COPY public.empty (id) FROM stdin;\n\\.\n\n"
    b"SELECT pg_catalog.setval('public.items_id_seq', 2, true);\n"
)


def test_the_rows_and_sequences_are_summed_whatever_their_order_or_owner() -> None:
    summary = relations.data_summary(iter(DATA.splitlines(keepends=True)))
    moved = DATA.replace(b"Owner: shop_owner", b"Owner: web_owner").replace(b"1\tone\n2\ttwo\n", b"2\ttwo\n1\tone\n")
    assert relations.data_summary(iter(moved.splitlines(keepends=True))) == summary
    tables, sequences = summary
    assert {name: rows for name, (rows, _) in tables.items()} == {b"public.items (id, note)": 2, b"public.empty (id)": 0}
    assert sequences == {b"'public.items_id_seq', 2, true": 1}
    for changed in (DATA.replace(b"2\ttwo\n", b""), DATA.replace(b"two", b"zwei"), DATA.replace(b", 2, true", b", 3, true")):
        assert relations.data_summary(iter(changed.splitlines(keepends=True))) != summary


def test_an_into_compares_every_row_and_sequence(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    monkeypatch.setattr(relations, "WORK", tmp_path)
    monkeypatch.setattr(relations.subprocess, "run", listings({"archive": CAPTURED, "target": MOVED}))
    monkeypatch.setattr(relations, "dumped_data", lambda _argv: iter(DATA.splitlines(keepends=True)))
    relations.main(["--contents", str(tmp_path / "database.dump"), "--metadata", str(metadata(tmp_path, ["shop_owner"]))])
    assert "2 tables, 2 rows and 1 sequence match the point" in capsys.readouterr().err
    # the into step's outputs, which the Restore records (status.checked)
    written = {n: (tmp_path / n).read_text() for n in ("tables", "rows", "sequences")}
    assert written == {"tables": "2", "rows": "2", "sequences": "1"}
    sources = iter([DATA, DATA.replace(b"2\ttwo\n", b"")])
    monkeypatch.setattr(relations, "dumped_data", lambda _argv: iter(next(sources).splitlines(keepends=True)))
    with pytest.raises(ValueError, match=r"rows of public\.items \(id, note\) differ"):
        relations.main(["--contents", str(tmp_path / "database.dump"), "--metadata", str(metadata(tmp_path, ["shop_owner"]))])


def test_tables_whose_quoted_names_share_a_prefix_are_kept_apart() -> None:
    dump = b'COPY public."order items" (id) FROM stdin;\n1\n\\.\nCOPY public."order lines" (id) FROM stdin;\n1\n2\n\\.\n'
    tables, _ = relations.data_summary(iter(dump.splitlines(keepends=True)))
    assert sorted(rows for rows, _ in tables.values()) == [1, 2]


DEFAULT_ACL = (
    b"--\n-- Name: DEFAULT PRIVILEGES FOR TABLES; Type: DEFAULT ACL; Schema: public; Owner: shop_owner\n--\n\n"
    b"ALTER DEFAULT PRIVILEGES FOR ROLE shop_owner IN SCHEMA public GRANT SELECT,INSERT ON TABLES TO shop_runtime;\n"
    b"ALTER DEFAULT PRIVILEGES FOR ROLE shop_owner IN SCHEMA public GRANT SELECT ON TABLES TO shop_readonly;\n\n"
)


def acl_script(body: bytes) -> bytes:
    return b"--\n-- PostgreSQL database dump\n--\n\nSET statement_timeout = 0;\n" + body


# PostgreSQL keeps an object's grants in the order they were made, which a restore does not keep: pg_dump then writes the
# same grants of one ACL entry in another order. The grants of each entry count, not their order.
def test_the_privileges_compare_each_entrys_grants_whatever_their_order(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    lines = DEFAULT_ACL.split(b"\n")
    reordered = b"\n".join([*lines[:4], lines[5], lines[4], *lines[6:]])
    assert reordered != DEFAULT_ACL
    captured = digest_of(monkeypatch, tmp_path, acl_script(DEFAULT_ACL))
    assert digest_of(monkeypatch, tmp_path, acl_script(reordered)) == captured
    assert digest_of(monkeypatch, tmp_path, acl_script(DEFAULT_ACL.replace(b"SELECT,INSERT", b"SELECT"))) != captured


# A point an earlier procedure froze calls the into's check without the capture's metadata: the last word of each entry
# is its owner then, as that procedure's check read it, so its point stays restorable.
def test_a_point_frozen_without_metadata_still_checks_its_contents(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    monkeypatch.setattr(relations, "WORK", tmp_path)
    monkeypatch.setattr(relations.subprocess, "run", listings({"archive": CAPTURED, "target": MOVED}))
    relations.main(["--contents", str(tmp_path / "database.dump")])
    monkeypatch.setattr(relations.subprocess, "run", listings({"archive": CAPTURED, "target": MOVED.split(b"\n", 1)[1]}))
    with pytest.raises(ValueError, match="differs from capture"):
        relations.main(["--contents", str(tmp_path / "database.dump")])
