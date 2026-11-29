"""The PostgreSQL procedure's bootstrap (procedures/postgres/bootstrap.py, a file of the runtime python-3): the step
before pg_restore reads the metadata the capture wrote (metadata.sql's answer, format 1 or 2) and what the empty target
offers (here.sql's answer) and writes the psql script that

- creates every role the metadata names (owner, grantors, grantees, extension owners, the roles the objects refer to),
  NOLOGIN and without password;
- makes the captured owner own the target database and gives it exactly the captured privileges;
- creates the captured extensions at their versions in their schemas, each after the listed ones it requires;
- never puts a captured value into SQL text: the values reach the server as one dollar-quoted JSON literal, and the
  server quotes every name it takes from it (format %I, %L).

procedures/postgres/procedure_test.go runs it against a real server. Usage: pytest tests/test_postgres_bootstrap.py"""

from __future__ import annotations

import importlib.util
import json
import re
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
    sys.modules[spec.name] = module  # dataclasses resolve their annotations through the module
    spec.loader.exec_module(module)
    return module


bootstrap = load("bootstrap")

# what the capture writes (metadata.sql): the owner, the database privileges as [grantor, grantee or null for PUBLIC,
# privilege, grantable], the extensions as [name, version, schema, owner or null for the bootstrap superuser], and the
# roles the database's objects refer to (owners, grantors and grantees, policy roles)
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
# here.sql's answer on an empty target
OFFER: dict[str, Any] = {
    "installed": ["plpgsql"],
    "schemas": ["pg_catalog", "public"],
    "available": [["cube", "1.5", []], ["earthdistance", "1.2", ["cube", "plpgsql"]], ["plpgsql", "1.0", []]],
}
HOSTILE = "x'); DROP DATABASE restored; --"
METADATA_SQL = (PROCEDURE / "metadata.sql").read_text(encoding="utf-8")


def test_the_metadata_names_its_roles_but_not_public_nor_the_bootstrap_superuser() -> None:
    metadata = bootstrap.parse_metadata(CAPTURED)
    assert metadata.owner == "app"
    assert metadata.roles() == ["admin", "app", "app_readonly", "auditor", "pg_database_owner"]
    assert [e.name for e in metadata.extensions] == ["earthdistance", "cube", "plpgsql"]
    assert metadata.extensions[2].owner is None
    # format 1 named the bootstrap superuser, which then becomes a role like any other
    named = CAPTURED | {"format": 1, "extensions": [["plpgsql", "1.0", "pg_catalog", "postgres"]]}
    del named["roles"]
    assert bootstrap.parse_metadata(named).roles() == ["admin", "app", "auditor", "postgres"]


def test_the_capture_records_the_bootstrap_superuser_without_its_name() -> None:
    assert "'format', 2," in METADATA_SQL
    assert "CASE WHEN e.extowner <> 10 THEN pg_get_userbyid(e.extowner) END" in METADATA_SQL


def test_the_capture_records_every_role_the_objects_refer_to() -> None:
    roles = METADATA_SQL[METADATA_SQL.index("'roles'") :]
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
    assert "x.deptype = 'e') AS of_extension" in roles
    assert "g.grantee FROM kept CROSS JOIN LATERAL aclexplode(kept.acl) g)" in roles


def test_the_capture_takes_the_dump_and_the_metadata_at_one_snapshot() -> None:
    capture = (PROCEDURE / "capture.sql").read_text(encoding="utf-8")
    assert "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;" in capture
    assert "SELECT pg_export_snapshot() AS snapshot \\gset" in capture
    assert '--snapshot="$YOINK_SNAPSHOT"' in capture
    # the metadata goes to its artifact, the dump to standard output, and a failed dump fails the step
    assert capture.index("\\o /point/database.json") < capture.index("\\i /procedure/metadata.sql") < capture.index("\\o\n")
    assert "\\if :SHELL_ERROR" in capture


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
        bootstrap.parse_metadata(CAPTURED | change)
    with pytest.raises((ValueError, TypeError)):
        bootstrap.parse_metadata([CAPTURED])


@pytest.mark.parametrize(
    "change",
    [{"installed": None}, {"schemas": [""]}, {"available": [["cube", "1.5"]]}, {"available": [["cube", "1.5", "plpgsql"]]}],
)
def test_another_offer_is_refused(change: dict[str, Any]) -> None:
    with pytest.raises((ValueError, TypeError)):
        bootstrap.parse_offer(OFFER | change)


def test_extensions_follow_the_listed_ones_they_require() -> None:
    metadata = bootstrap.parse_metadata(CAPTURED)
    requires = {"earthdistance": ["cube"], "cube": [], "plpgsql": [], "unlisted": ["earthdistance"]}
    assert [e.name for e in bootstrap.creation_order(metadata.extensions, requires)] == ["cube", "plpgsql", "earthdistance"]
    assert [e.name for e in bootstrap.creation_order(metadata.extensions, {"cube": ["missing"]})] == [
        "earthdistance",
        "cube",
        "plpgsql",
    ]


def here(*, installed: bool = False, schema: bool = True, requires: list[str] | None = None) -> Any:
    return bootstrap.Here(installed, schema, [] if requires is None else requires)


def test_an_extension_waits_for_what_it_requires_or_is_left_to_the_archive() -> None:
    extensions = tuple(
        bootstrap.Extension(name, "1", schema, None)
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
        "old": bootstrap.Here(installed=False, schema=True, requires=None),
    }
    create, skipped = bootstrap.extension_plan(extensions, found, {"plpgsql"})
    assert [e.name for e in create] == ["hstore", "cube", "earthdistance"]
    assert skipped == [
        "skipped extension postgis 1 in schema gis: no such schema yet",
        "skipped extension old 1 in schema public: version not available",
        "skipped extension postgis_topology 1 in schema public: requires postgis, which is not installed",
        "skipped extension pgrouting 1 in schema public: requires postgis, which is not installed",
    ]


def literal_of(script: str) -> tuple[str, Any]:
    """The script with its one dollar-quoted literal cut out, and the literal's JSON."""
    tags = set(re.findall(r"\$yoink_[0-9a-f]{16}\$", script))
    assert len(tags) == 1
    tag = tags.pop()
    first, document, *rest = script.split(tag)
    others = rest[0::2]
    assert all(doc == document for doc in rest[1::2])
    return first + "".join(others), json.loads(document)


def test_the_script_hands_every_captured_value_to_the_server_as_one_literal(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    captured = CAPTURED | {
        "owner": HOSTILE,
        "extensions": [["cube", "1.5'; --", "public", HOSTILE], ["earthdistance", "1.2", "my schema", "app"]],
    }
    offer = OFFER | {"available": [["cube", "1.5'; --", []], ["earthdistance", "1.2", ["cube"]]]}
    (tmp_path / "database.json").write_text(json.dumps(captured), encoding="utf-8")
    (tmp_path / "offer.json").write_text(json.dumps(offer), encoding="utf-8")
    bootstrap.main([str(tmp_path / "database.json"), str(tmp_path / "offer.json"), str(tmp_path / "bootstrap.sql")])
    script = (tmp_path / "bootstrap.sql").read_text(encoding="utf-8")
    sql, document = literal_of(script)
    assert HOSTILE not in sql
    assert "1.5'" not in sql
    assert script.isascii()
    assert document == {
        "roles": sorted(["admin", "app", "app_readonly", "auditor", "pg_database_owner", HOSTILE]),
        "owner": HOSTILE,
        "privileges": CAPTURED["privileges"],
        # earthdistance's schema does not exist yet: the archive creates it, and the extension with it
        "extensions": [["cube", "1.5'; --", "public", HOSTILE]],
    }
    assert capsys.readouterr().err == "skipped extension earthdistance 1.2 in schema my schema: no such schema yet\n"


def test_each_grantor_grants_after_it_received_the_grant_option() -> None:
    # owner -> zed (WITH GRANT OPTION) -> amy (WITH GRANT OPTION) -> bob: captured sorted by grantor, amy's grant first
    chain = CAPTURED | {
        "privileges": [
            ["amy", "bob", "CONNECT", False],
            ["app", "app", "CONNECT", False],
            ["zed", "amy", "CONNECT", True],
            ["amy", "bob", "CREATE", False],
            ["app", "zed", "CONNECT", True],
            ["app", "amy", "CREATE", True],
            ["nobody", "bob", "TEMPORARY", False],
        ]
    }
    script, _ = bootstrap.script(bootstrap.parse_metadata(chain), bootstrap.parse_offer(OFFER))
    _, document = literal_of(script)
    assert document["privileges"] == [
        ["app", "app", "CONNECT", False],
        ["app", "zed", "CONNECT", True],
        ["app", "amy", "CREATE", True],
        ["zed", "amy", "CONNECT", True],
        ["amy", "bob", "CREATE", False],
        ["amy", "bob", "CONNECT", False],
        # a grantor nobody gave the grant option comes last, as captured, and the server grants nothing for it
        ["nobody", "bob", "TEMPORARY", False],
    ]
    assert "ORDER BY p.position" in script


def test_the_script_creates_roles_without_login_and_quotes_every_identifier() -> None:
    script, _ = bootstrap.script(bootstrap.parse_metadata(CAPTURED), bootstrap.parse_offer(OFFER))
    sql, _ = literal_of(script)
    assert sql.startswith("SET search_path = pg_catalog;")
    assert "format('CREATE ROLE %I NOLOGIN', wanted.name)" in sql
    assert "PASSWORD" not in sql
    assert "WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = wanted.name)" in sql
    assert "format('ALTER DATABASE %I OWNER TO %I'" in sql
    assert "format('REVOKE ALL ON DATABASE %I FROM PUBLIC', current_database())" in sql
    assert "SET ROLE %I; GRANT %s ON DATABASE %I TO %s%s; RESET ROLE" in sql
    assert "CREATE EXTENSION %I WITH SCHEMA %I VERSION %L" in sql
    assert "x.owner IS NOT NULL AND v.trusted" in sql
    # psql never reads a variable: the script holds no :name and no :'name'
    assert re.search(r":'?[a-z]", sql.replace("::", "")) is None


def test_a_tag_the_document_holds_is_never_its_quote(monkeypatch: pytest.MonkeyPatch) -> None:
    tokens = iter(["0" * 16, "1" * 16])
    monkeypatch.setattr(bootstrap.secrets, "token_hex", lambda _n: next(tokens))
    quoted = bootstrap.literal({"owner": "$yoink_" + "0" * 16 + "$"})
    assert quoted.startswith("$yoink_" + "1" * 16 + "$")


def test_wrong_arguments_are_refused() -> None:
    with pytest.raises(SystemExit, match="usage"):
        bootstrap.main(["/point/database.json"])
