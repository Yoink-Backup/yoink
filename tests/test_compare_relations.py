"""The PostgreSQL runtime's relation check (procedures/postgres/compare_relations.py, the image
yoink-postgres17-runtime): a restore test compares the restored database's relations, extensions and schema privileges
with the captured archive's. A Restore into another existing store (mode into) restores with
pg_restore --no-owner --no-acl into a database another role owns, whose rights its store's composition applies: it checks
the target is empty first (--empty) and then the contents alone (--contents), without owners or privileges.

The image's build (postgres17_smoke.py) runs it against a real server. Usage: pytest tests/test_compare_relations.py"""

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
