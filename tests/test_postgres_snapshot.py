"""The PostgreSQL runtime's metadata script (procedures/postgres/postgres_snapshot.py, the image
yoink-postgres17-runtime): its bootstrap mode, which postgres-logical-v2's first restore action runs against the empty
target before pg_restore, reads the metadata capture wrote and

- creates every role the metadata names (owner, grantors, grantees, extension owners), NOLOGIN and without password;
- makes the captured owner own the target database;
- creates the captured extensions at their versions in their schemas, each after the listed ones it requires;
- never puts a captured value into SQL text: names reach psql only as variables, which the server quotes (format %I).

The image's build (postgres17_smoke.py) runs it against a real server. Usage: pytest tests/test_postgres_snapshot.py"""

from __future__ import annotations

import importlib.util
import json
import subprocess
import sys
from pathlib import Path
from typing import TYPE_CHECKING, Any

import pytest

if TYPE_CHECKING:
    from types import ModuleType

SCRIPT = Path(__file__).resolve().parents[1] / "procedures/postgres/postgres_snapshot.py"


def load() -> ModuleType:
    spec = importlib.util.spec_from_file_location("postgres_snapshot", SCRIPT)
    assert spec is not None
    assert spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module  # dataclasses resolve their annotations through the module
    spec.loader.exec_module(module)
    return module


snapshot = load()

# what capture writes (METADATA): the owner, the database privileges as [grantor, grantee or null for PUBLIC, privilege,
# grantable], the extensions as [name, version, schema, owner or null for the bootstrap superuser], and the roles the
# database's objects refer to (owners, grantors and grantees, policy roles)
CAPTURED: dict[str, Any] = {
    "format": 2,
    "owner": "app",
    "privileges": [
        ["app", None, "CONNECT", False],
        ["app", "app", "CREATE", False],
        ["admin", "auditor", "CONNECT", True],
    ],
    "extensions": [
        ["earthdistance", "1.2", "public", "app"],
        ["cube", "1.5", "public", "app"],
        ["plpgsql", "1.0", "pg_catalog", None],
    ],
    "roles": ["app", "app_readonly", "pg_database_owner"],
}
HOSTILE = "x'); DROP DATABASE restored; --"


def test_the_metadata_names_its_roles_but_not_public_nor_the_bootstrap_superuser() -> None:
    metadata = snapshot.parse_metadata(CAPTURED)
    assert metadata.owner == "app"
    assert metadata.roles() == ["admin", "app", "app_readonly", "auditor", "pg_database_owner"]
    assert [e.name for e in metadata.extensions] == ["earthdistance", "cube", "plpgsql"]
    assert metadata.extensions[2].owner is None
    # format 1 named the bootstrap superuser, which then becomes a role like any other
    named = CAPTURED | {"format": 1, "extensions": [["plpgsql", "1.0", "pg_catalog", "postgres"]]}
    del named["roles"]
    assert snapshot.parse_metadata(named).roles() == ["admin", "app", "auditor", "postgres"]


def test_capture_and_verify_record_the_bootstrap_superuser_without_its_name() -> None:
    assert "'format', 2," in snapshot.METADATA
    assert "CASE WHEN e.extowner <> 10 THEN pg_get_userbyid(e.extowner) END" in snapshot.METADATA


def test_capture_records_every_role_the_objects_refer_to() -> None:
    roles = snapshot.METADATA[snapshot.METADATA.index("'roles'") :]
    # owners and privileges of the objects outside the system schemas, columns, default privileges, large objects and
    # the roles of row security policies; grantors and grantees of every privilege
    for source in (
        "nspowner, nspacl FROM pg_namespace",
        "relowner, relacl FROM pg_class",
        "a.attacl FROM pg_attribute",
        "proowner, proacl FROM pg_proc",
        "typowner, typacl FROM pg_type",
        "defaclrole, defaclacl FROM pg_default_acl",
        "lomowner, lomacl FROM pg_largeobject_metadata",
        "unnest(polroles), NULL FROM pg_policy",
        "umuser, NULL FROM pg_user_mappings",
        "g.grantor FROM kept CROSS JOIN LATERAL aclexplode(kept.acl) g WHERE NOT kept.of_extension",
    ):
        assert source in roles, source
    assert "nspname NOT IN ('pg_catalog', 'information_schema') AND nspname !~ '^pg_(toast|temp_)'" in roles
    # the bootstrap superuser counts when it owns an object, but not as the owner of an extension's own objects, whose
    # owner the extension sets on any server; the grants on those objects still count
    assert "r.oid <> 10" not in roles
    assert "x.deptype = 'e') AS of_extension" in roles
    assert "SELECT role FROM kept WHERE NOT of_extension" in roles
    assert "g.grantee FROM kept CROSS JOIN LATERAL aclexplode(kept.acl) g)" in roles


def test_verify_takes_a_format_1_capture(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    # format 1 named the bootstrap superuser as an extension's owner and listed no roles; the restored database's
    # metadata is format 2, so verify compares what both formats record
    first = {k: v for k, v in CAPTURED.items() if k != "roles"} | {"format": 1}
    first["extensions"] = [[*e[:3], e[3] or "postgres"] for e in CAPTURED["extensions"]]
    path = tmp_path / "database.json"
    path.write_text(json.dumps(first))

    def restored(current: dict[str, Any]) -> Any:
        def run(args: list[str], **_: object) -> subprocess.CompletedProcess[str]:
            return subprocess.CompletedProcess(args, 0, stdout=json.dumps(current), stderr="")

        return run

    monkeypatch.setattr(snapshot.subprocess, "run", restored(CAPTURED | {"roles": ["restore"]}))
    snapshot.main(["verify", str(path)])
    changed = CAPTURED | {"extensions": [["cube", "1.4", "public", "app"], *CAPTURED["extensions"][::2]]}
    monkeypatch.setattr(snapshot.subprocess, "run", restored(changed))
    with pytest.raises(ValueError, match="differ from capture"):
        snapshot.main(["verify", str(path)])


def test_verify_compares_all_but_the_roles(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    path = tmp_path / "database.json"
    path.write_text(json.dumps(CAPTURED))

    def restored(current: dict[str, Any]) -> Any:
        def run(args: list[str], **_: object) -> subprocess.CompletedProcess[str]:
            return subprocess.CompletedProcess(args, 0, stdout=json.dumps(current), stderr="")

        return run

    # the target's own roles differ: compare_relations checks the objects' owners and grants one by one
    monkeypatch.setattr(snapshot.subprocess, "run", restored(CAPTURED | {"roles": ["restore"]}))
    snapshot.main(["verify", str(path)])
    monkeypatch.setattr(snapshot.subprocess, "run", restored(CAPTURED | {"owner": "other"}))
    with pytest.raises(ValueError, match="differ from capture"):
        snapshot.main(["verify", str(path)])


@pytest.mark.parametrize(
    "change",
    [
        {"format": 3},
        {"roles": None},
        {"roles": [""]},
        {"format": 1, "extensions": [["plpgsql", "1.0", "pg_catalog", None]]},
        {"owner": ""},
        {"owner": None},
        {"privileges": None},
        {"privileges": [["app", None, "CONNECT"]]},
        {"privileges": [["app", 7, "CONNECT", False]]},
        {"privileges": [["app", None, "CONNECT", "no"]]},
        {"privileges": [["app", None, "CONNECT; DROP DATABASE x", False]]},
        {"privileges": [["app", None, "SELECT", False]]},
        {"extensions": [["cube", "1.5", "public"]]},
        {"extensions": [["cube", 1.5, "public", "app"]]},
    ],
)
def test_other_metadata_is_refused(change: dict[str, Any]) -> None:
    with pytest.raises((ValueError, TypeError)):
        snapshot.parse_metadata(CAPTURED | change)
    with pytest.raises((ValueError, TypeError)):
        snapshot.parse_metadata([CAPTURED])


def test_extensions_follow_the_listed_ones_they_require() -> None:
    metadata = snapshot.parse_metadata(CAPTURED)
    requires = {"earthdistance": ["cube"], "cube": [], "plpgsql": [], "unlisted": ["earthdistance"]}
    assert [e.name for e in snapshot.creation_order(metadata.extensions, requires)] == ["cube", "plpgsql", "earthdistance"]
    # a requirement that is not listed (installed by the archive or already present) does not hold an extension back
    assert [e.name for e in snapshot.creation_order(metadata.extensions, {"cube": ["missing"]})] == [
        "earthdistance",
        "cube",
        "plpgsql",
    ]


def here(*, installed: bool = False, schema: bool = True, requires: list[str] | None = None) -> Any:
    return snapshot.Here(installed, schema, [] if requires is None else requires)


def test_an_extension_waits_for_what_it_requires_or_is_left_to_the_archive() -> None:
    extensions = tuple(
        snapshot.Extension(name, "1", schema, None)
        for name, schema in (
            ("postgis_topology", "public"),
            ("postgis", "gis"),
            ("pgrouting", "public"),
            ("hstore", "public"),
            ("plpgsql", "pg_catalog"),
            ("cube", "public"),
            ("earthdistance", "public"),
            ("old", "public"),
        )
    )
    found = {
        "postgis_topology": here(requires=["postgis"]),
        "postgis": here(schema=False),  # the archive creates its schema later
        "pgrouting": here(requires=["postgis", "plpgsql"]),
        "hstore": here(),
        "plpgsql": here(installed=True),
        "cube": here(),
        "earthdistance": here(requires=["cube", "plpgsql"]),
        "old": snapshot.Here(installed=False, schema=True, requires=None),
    }
    create, skipped = snapshot.extension_plan(extensions, found, {"plpgsql"})
    assert [e.name for e in create] == ["hstore", "cube", "earthdistance"]
    assert skipped == [
        "skipped extension postgis 1 in schema gis: no such schema yet",
        "skipped extension old 1 in schema public: version not available",
        "skipped extension postgis_topology 1 in schema public: requires postgis, which is not installed",
        "skipped extension pgrouting 1 in schema public: requires postgis, which is not installed",
    ]
    # a requirement nobody lists must already be installed
    alone = (snapshot.Extension("earthdistance", "1", "public", None),)
    create, skipped = snapshot.extension_plan(alone, {"earthdistance": here(requires=["cube"])}, set())
    assert create == []
    assert skipped == ["skipped extension earthdistance 1 in schema public: requires cube, which is not installed"]


class FakePsql:
    """Records each psql call (its arguments and its script) and answers the query of what the server offers."""

    def __init__(self, offered: dict[str, Any]) -> None:
        self.calls: list[tuple[list[str], str]] = []
        self.offered = offered

    def __call__(self, args: list[str], **kwargs: object) -> subprocess.CompletedProcess[str]:
        script = str(kwargs["input"])
        self.calls.append((args, script))
        answer = json.dumps(self.offered) if script == snapshot.EXTENSIONS_HERE else ""
        return subprocess.CompletedProcess(args, 0, stdout=answer, stderr="")


def variables(args: list[str]) -> dict[str, str]:
    found = {}
    for arg in args:
        if arg.startswith("--set="):
            name, _, value = arg.removeprefix("--set=").partition("=")
            found[name] = value
    return found


def test_bootstrap_hands_every_captured_name_to_psql_as_a_variable(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    captured = CAPTURED | {
        "owner": HOSTILE,
        "extensions": [["cube", "1.5'; --", "public", HOSTILE], ["earthdistance", "1.2", "my schema", "app"]],
    }
    path = tmp_path / "database.json"
    path.write_text(json.dumps(captured))
    fake = FakePsql(
        {
            "installed": ["plpgsql"],
            "listed": {
                "cube": {"installed": False, "schema": True, "requires": []},
                "earthdistance": {"installed": False, "schema": False, "requires": ["cube"]},
            },
        }
    )
    monkeypatch.setattr(snapshot.subprocess, "run", fake)
    snapshot.main(["bootstrap", str(path)])
    roles, privileges, offered, extensions = fake.calls
    assert [script for _, script in fake.calls] == [
        snapshot.CREATE_ROLES,
        snapshot.GRANT_DATABASE,
        snapshot.EXTENSIONS_HERE,
        snapshot.CREATE_EXTENSIONS,
    ]
    for args, script in fake.calls:
        assert args[0] == "psql"
        assert "--no-psqlrc" in args
        assert args[args.index("--set") + 1] == "ON_ERROR_STOP=1"
        assert HOSTILE not in script
        assert "1.5'" not in script
    assert variables(roles[0]) == {
        "owner": HOSTILE,
        "roles": json.dumps(
            sorted(["admin", "app", "app_readonly", "auditor", "pg_database_owner", HOSTILE]), separators=(",", ":")
        ),
    }
    # the database's own privileges, which pg_restore of the database's archive does not restore
    assert variables(privileges[0]) == {"owner": HOSTILE, "privileges": json.dumps(CAPTURED["privileges"], separators=(",", ":"))}
    listed = [["cube", "1.5'; --", "public", HOSTILE], ["earthdistance", "1.2", "my schema", "app"]]
    assert json.loads(variables(offered[0])["extensions"]) == listed
    # earthdistance's schema does not exist yet: the archive creates it, and the extension with it
    assert json.loads(variables(extensions[0])["extensions"]) == listed[:1]
    assert capsys.readouterr().err == "skipped extension earthdistance 1.2 in schema my schema: no such schema yet\n"


def test_bootstrap_creates_roles_without_login_and_quotes_every_identifier() -> None:
    roles = snapshot.CREATE_ROLES
    assert "format('CREATE ROLE %I NOLOGIN', wanted.name)" in roles
    assert "PASSWORD" not in roles
    assert "WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = wanted.name)" in roles
    assert "format('ALTER DATABASE %I OWNER TO %I', current_database(), :'owner')" in roles
    extensions = snapshot.CREATE_EXTENSIONS
    assert "CREATE EXTENSION %I WITH SCHEMA %I VERSION %L" in extensions
    assert "SET ROLE %I" in extensions
    assert "x.owner IS NOT NULL AND v.trusted" in extensions
    grants = snapshot.GRANT_DATABASE
    # the target's database keeps exactly the captured privileges: none of PUBLIC's defaults beyond them, each grant by
    # its captured grantor, the owner's first, since a grantor other than the owner holds its right from an earlier one
    assert "format('REVOKE ALL ON DATABASE %I FROM PUBLIC', current_database())" in grants
    assert "SET ROLE %I; GRANT %s ON DATABASE %I TO %s%s; RESET ROLE" in grants
    assert "ORDER BY p.entry->>0 <> :'owner', p.position" in grants
    for script in (snapshot.CREATE_ROLES, snapshot.GRANT_DATABASE, snapshot.EXTENSIONS_HERE, snapshot.CREATE_EXTENSIONS):
        assert script.startswith("SET search_path = pg_catalog;")
        # psql reads a variable only as :'name', a quoted literal; never as :name, which it would paste as SQL text
        assert ":roles" not in script
        assert ":owner" not in script
        assert ":extensions" not in script
        assert ":privileges" not in script


def test_a_failing_psql_stops_the_bootstrap(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    path = tmp_path / "database.json"
    path.write_text(json.dumps(CAPTURED))

    def failing(args: list[str], **_: object) -> subprocess.CompletedProcess[str]:
        return subprocess.CompletedProcess(args, 3, stdout="", stderr="ERROR: permission denied\n")

    monkeypatch.setattr(snapshot.subprocess, "run", failing)
    with pytest.raises(subprocess.CalledProcessError):
        snapshot.main(["bootstrap", str(path)])


def test_unknown_modes_are_refused() -> None:
    with pytest.raises(SystemExit, match="capture, bootstrap or verify"):
        snapshot.main(["restore", "/dev/stdin"])
