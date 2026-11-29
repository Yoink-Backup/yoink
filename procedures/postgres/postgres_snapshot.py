"""Capture a native PostgreSQL archive and its database metadata at the same exported snapshot, prepare an empty
target database from that metadata before the archive is restored into it, and verify the restored database against it."""

# The pinned runtime supplies psql and pg_dump. No source or captured value becomes SQL text: bootstrap hands the
# captured names to psql as variables, which it quotes as literals, and the server quotes them as identifiers (format %I).
# ruff: noqa: INP001, S603, S607

from __future__ import annotations

import json
import os
import subprocess
import sys
from dataclasses import dataclass
from graphlib import TopologicalSorter
from pathlib import Path

# Compare role names rather than cluster-local OIDs. A null grantee denotes PUBLIC. A null extension owner denotes the
# server's bootstrap superuser (OID 10 on every server), which owns what initdb installs, such as plpgsql, and whose
# name differs between a source and its restore target, which no restore can change (an extension has no ALTER OWNER).
# roles lists every role the archive's objects refer to, so that the target has them before pg_restore: the owners of
# the objects outside the system schemas, the bootstrap superuser too when it owns one, the grantors and grantees of
# their privileges (columns, default privileges and large objects included) and the roles of row security policies.
# verify leaves it out of the comparison, which compare_relations makes object by object.
METADATA = """
SELECT jsonb_build_object(
  'format', 2,
  'owner', pg_get_userbyid(d.datdba),
  'privileges', (SELECT coalesce(jsonb_agg(entry ORDER BY entry::text COLLATE "C"), '[]')
    FROM (SELECT jsonb_build_array(pg_get_userbyid(a.grantor),
                   CASE WHEN a.grantee <> 0 THEN pg_get_userbyid(a.grantee) END,
                   a.privilege_type, a.is_grantable) AS entry
          FROM aclexplode(coalesce(d.datacl, acldefault('d', d.datdba))) AS a) acl),
  'extensions', (SELECT coalesce(jsonb_agg(jsonb_build_array(e.extname, e.extversion, n.nspname,
                                          CASE WHEN e.extowner <> 10 THEN pg_get_userbyid(e.extowner) END)
                       ORDER BY e.extname::text COLLATE "C"), '[]')
                 FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace),
  'roles', (WITH ns AS (SELECT oid FROM pg_namespace
                        WHERE nspname NOT IN ('pg_catalog', 'information_schema') AND nspname !~ '^pg_(toast|temp_)'),
                 owned(classid, objid, role, acl) AS (
                   SELECT 'pg_namespace'::regclass::oid, oid, nspowner, nspacl FROM pg_namespace WHERE oid IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_class'::regclass::oid, oid, relowner, relacl FROM pg_class
                     WHERE relnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_class'::regclass::oid, a.attrelid, 0::oid, a.attacl FROM pg_attribute a
                     JOIN pg_class c ON c.oid = a.attrelid WHERE a.attacl IS NOT NULL AND c.relnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_proc'::regclass::oid, oid, proowner, proacl FROM pg_proc
                     WHERE pronamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_type'::regclass::oid, oid, typowner, typacl FROM pg_type
                     WHERE typnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_operator'::regclass::oid, oid, oprowner, NULL FROM pg_operator
                     WHERE oprnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_opclass'::regclass::oid, oid, opcowner, NULL FROM pg_opclass
                     WHERE opcnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_opfamily'::regclass::oid, oid, opfowner, NULL FROM pg_opfamily
                     WHERE opfnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_collation'::regclass::oid, oid, collowner, NULL FROM pg_collation
                     WHERE collnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_conversion'::regclass::oid, oid, conowner, NULL FROM pg_conversion
                     WHERE connamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_ts_config'::regclass::oid, oid, cfgowner, NULL FROM pg_ts_config
                     WHERE cfgnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_ts_dict'::regclass::oid, oid, dictowner, NULL FROM pg_ts_dict
                     WHERE dictnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_statistic_ext'::regclass::oid, oid, stxowner, NULL FROM pg_statistic_ext
                     WHERE stxnamespace IN (SELECT oid FROM ns)
                   UNION ALL SELECT 'pg_default_acl'::regclass::oid, oid, defaclrole, defaclacl FROM pg_default_acl
                   UNION ALL SELECT 'pg_largeobject'::regclass::oid, oid, lomowner, lomacl FROM pg_largeobject_metadata
                   UNION ALL SELECT 'pg_language'::regclass::oid, oid, lanowner, lanacl FROM pg_language WHERE lanispl
                   UNION ALL SELECT 'pg_foreign_data_wrapper'::regclass::oid, oid, fdwowner, fdwacl FROM pg_foreign_data_wrapper
                   UNION ALL SELECT 'pg_foreign_server'::regclass::oid, oid, srvowner, srvacl FROM pg_foreign_server
                   UNION ALL SELECT 'pg_user_mapping'::regclass::oid, umid, umuser, NULL FROM pg_user_mappings
                   UNION ALL SELECT 'pg_event_trigger'::regclass::oid, oid, evtowner, NULL FROM pg_event_trigger
                   UNION ALL SELECT 'pg_publication'::regclass::oid, oid, pubowner, NULL FROM pg_publication
                   UNION ALL SELECT 'pg_policy'::regclass::oid, oid, unnest(polroles), NULL FROM pg_policy),
                 -- an extension's own objects (plpgsql among them) keep the owner the extension gives them on any
                 -- server, so only the grants on them count
                 kept AS (SELECT o.*, EXISTS (SELECT FROM pg_depend x WHERE x.classid = o.classid AND x.objid = o.objid
                                                AND x.deptype = 'e') AS of_extension FROM owned o),
                 referred(role) AS (
                   SELECT role FROM kept WHERE NOT of_extension
                   UNION SELECT g.grantor FROM kept CROSS JOIN LATERAL aclexplode(kept.acl) g WHERE NOT kept.of_extension
                   UNION SELECT g.grantee FROM kept CROSS JOIN LATERAL aclexplode(kept.acl) g)
            SELECT coalesce(jsonb_agg(r.rolname ORDER BY r.rolname), '[]')
              FROM pg_roles r WHERE r.oid IN (SELECT role FROM referred))
) FROM pg_database d WHERE d.datname = current_database()
"""
PSQL = ["psql", "--no-psqlrc", "--no-password", "--quiet", "--tuples-only", "--no-align", "--set", "ON_ERROR_STOP=1"]
BEGIN = "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; SET LOCAL search_path = pg_catalog; SET LOCAL client_encoding = 'UTF8';"


def capture(metadata: Path) -> None:
    # The exporter must remain connected until pg_dump imports the snapshot.
    # Keep it open until the entire archive succeeds. EOF rolls back this read-only transaction.
    with subprocess.Popen(PSQL, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, encoding="utf-8") as session:
        if session.stdin is None or session.stdout is None:
            raise RuntimeError("missing snapshot session pipes")
        session.stdin.write(f"{BEGIN}\nSELECT pg_export_snapshot();\n{METADATA};\n")
        session.stdin.flush()
        snapshot = session.stdout.readline().strip()
        if not snapshot:
            raise ValueError("PostgreSQL did not export a snapshot")
        evidence = json.loads(session.stdout.readline())
        subprocess.run(["pg_dump", "--no-password", "--format=custom", f"--snapshot={snapshot}"], check=True)
        session.stdin.close()
        if session.wait() != 0:
            raise ValueError("snapshot session failed")
    # The enclosing step seals both artifacts only after success.
    with os.fdopen(os.open(metadata, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w", encoding="utf-8") as out:
        json.dump(evidence, out, ensure_ascii=False, separators=(",", ":"))
        out.write("\n")


def verify(metadata: Path) -> None:
    with metadata.open(encoding="utf-8") as source:
        captured = parse_metadata(json.load(source))
    answer = subprocess.run(
        PSQL, input=f"{BEGIN}\n{METADATA};\nROLLBACK;\n", capture_output=True, text=True, encoding="utf-8", check=True
    )
    current = parse_metadata(json.loads(answer.stdout))
    # the roles the objects refer to are compared object by object, by compare_relations; an extension's owner only
    # where both name one, since format 1 named the bootstrap superuser, whom format 2 records as None
    if (
        current.owner != captured.owner
        or sorted(current.privileges, key=repr) != sorted(captured.privileges, key=repr)
        or not same_extensions(current.extensions, captured.extensions)
    ):
        raise ValueError("restored database owner, database privileges or installed extension details differ from capture")


def same_extensions(current: tuple[Extension, ...], captured: tuple[Extension, ...]) -> bool:
    """Whether two databases have the same extensions at the same versions in the same schemas, with the same owners
    where both name one."""
    if sorted((e.name, e.version, e.schema) for e in current) != sorted((e.name, e.version, e.schema) for e in captured):
        return False
    owners = {e.name: e.owner for e in captured}
    return all(e.owner is None or owners[e.name] is None or e.owner == owners[e.name] for e in current)


# a database privilege is [grantor, grantee, privilege, grantable], an extension [name, version, schema, owner]
ENTRY_FIELDS = 4
# the privileges a database has (aclexplode's names), the only ones bootstrap grants
DATABASE_PRIVILEGES = frozenset({"CONNECT", "CREATE", "TEMPORARY"})


@dataclass(frozen=True)
class Extension:
    name: str
    version: str
    schema: str
    owner: str | None  # None: the server's bootstrap superuser


@dataclass(frozen=True)
class Metadata:
    """The captured database metadata of format 1 or 2: the database's owner, its privileges as (grantor, grantee or
    None for PUBLIC, privilege, grantable), its extensions and, from format 2, the roles its objects refer to. Format 2
    records an extension of the bootstrap superuser without owner; format 1 named it."""

    owner: str
    privileges: tuple[tuple[str, str | None, str, bool], ...]
    extensions: tuple[Extension, ...]
    referred: tuple[str, ...] = ()

    def roles(self) -> list[str]:
        """Every role the metadata names: the owner, the grantors and grantees of the database privileges, the
        extensions' owners and the roles the objects refer to."""
        named = {self.owner, *self.referred} | {e.owner for e in self.extensions if e.owner is not None}
        for grantor, grantee, _, _ in self.privileges:
            named.add(grantor)
            if grantee is not None:
                named.add(grantee)
        return sorted(named)


def _text(value: object) -> str:
    if not isinstance(value, str) or not value:
        raise ValueError("captured metadata names a role, extension, version or schema that is not a non-empty string")
    return value


def parse_metadata(evidence: object) -> Metadata:
    """The metadata capture wrote, checked against its format, 1 or 2; anything else is refused rather than guessed."""
    if not isinstance(evidence, dict) or evidence.get("format") not in {1, 2}:
        raise ValueError("captured metadata is not of format 1 or 2")
    privileges = evidence.get("privileges")
    extensions = evidence.get("extensions")
    if not isinstance(privileges, list) or not isinstance(extensions, list):
        raise TypeError("captured metadata lacks its privileges or extensions")
    parsed_privileges: list[tuple[str, str | None, str, bool]] = []
    for entry in privileges:
        if not isinstance(entry, list) or len(entry) != ENTRY_FIELDS or not isinstance(entry[3], bool):
            raise ValueError("captured database privilege is not [grantor, grantee, privilege, grantable]")
        grantee = None if entry[1] is None else _text(entry[1])
        if entry[2] not in DATABASE_PRIVILEGES:
            raise ValueError("captured database privilege is none a database has")
        parsed_privileges.append((_text(entry[0]), grantee, _text(entry[2]), entry[3]))
    parsed_extensions: list[Extension] = []
    for entry in extensions:
        if not isinstance(entry, list) or len(entry) != ENTRY_FIELDS:
            raise ValueError("captured extension is not [name, version, schema, owner]")
        owner = None if entry[3] is None and evidence["format"] == 2 else _text(entry[3])  # noqa: PLR2004
        parsed_extensions.append(Extension(_text(entry[0]), _text(entry[1]), _text(entry[2]), owner))
    referred: list[str] = []
    if evidence["format"] == 2:  # noqa: PLR2004
        roles = evidence.get("roles")
        if not isinstance(roles, list):
            raise TypeError("captured metadata of format 2 lacks the roles its objects refer to")
        referred = [_text(role) for role in roles]
    return Metadata(_text(evidence.get("owner")), tuple(parsed_privileges), tuple(parsed_extensions), tuple(referred))


def creation_order(extensions: tuple[Extension, ...], requires: dict[str, list[str]]) -> list[Extension]:
    """The extensions in an order that creates each after the listed ones it requires (requires: the extension names
    each one's captured version requires here); otherwise in captured order."""
    listed = {e.name: e for e in extensions}
    graph = {e.name: [r for r in requires.get(e.name, []) if r in listed] for e in extensions}
    sorter = TopologicalSorter(graph)
    sorter.prepare()
    order: list[str] = []
    while sorter.is_active():
        ready = sorted(sorter.get_ready(), key=[e.name for e in extensions].index)
        order.extend(ready)
        sorter.done(*ready)
    return [listed[name] for name in order]


@dataclass(frozen=True)
class Here:
    """What the target server offers a captured extension: whether it is installed, whether its schema exists, and
    what its captured version requires, None when that version is not available."""

    installed: bool
    schema: bool
    requires: list[str] | None


def extension_plan(
    extensions: tuple[Extension, ...], here: dict[str, Here], installed: set[str]
) -> tuple[list[Extension], list[str]]:
    """The extensions to create, in creation order, and why each other one not yet installed is left to the archive,
    which installs it at the server's default version and lets verify report the difference: its schema does not exist
    yet, its version is not available, or it requires an extension that is neither installed nor created here."""
    requires = {name: found.requires or [] for name, found in here.items()}
    present = set(installed)
    create: list[Extension] = []
    skipped: list[str] = []
    for extension in creation_order(extensions, requires):
        found = here[extension.name]
        if found.installed:
            continue
        missing = sorted(set(requires[extension.name]) - present)
        if not found.schema:
            reason = "no such schema yet"
        elif found.requires is None:
            reason = "version not available"
        elif missing:
            reason = f"requires {', '.join(missing)}, which is not installed"
        else:
            create.append(extension)
            present.add(extension.name)
            continue
        skipped.append(f"skipped extension {extension.name} {extension.version} in schema {extension.schema}: {reason}")
    return create, skipped


# Each statement psql runs is generated by the server from psql variables (:'roles' and the others are quoted literals),
# with every captured name quoted by format(): %I for identifiers, %L for the version.
CREATE_ROLES = """SET search_path = pg_catalog;
SELECT format('CREATE ROLE %I NOLOGIN', wanted.name)
  FROM jsonb_array_elements_text(:'roles'::jsonb) AS wanted(name)
  WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = wanted.name)
  ORDER BY wanted.name COLLATE "C" \\gexec
SELECT format('ALTER DATABASE %I OWNER TO %I', current_database(), :'owner') \\gexec
"""
# The database's own privileges (datacl), which the archive of its contents does not hold and pg_restore does not set: the
# provider grants each login of a store CONNECT on its database. The target's database keeps exactly the captured ones:
# PUBLIC's defaults are revoked, and each captured privilege is granted again as its captured grantor, the owner's first,
# since another grantor holds its grant option from one of them. The privilege's name is one of a database's, which
# parse_metadata checked.
GRANT_DATABASE = """SET search_path = pg_catalog;
SELECT format('REVOKE ALL ON DATABASE %I FROM PUBLIC', current_database()) \\gexec
SELECT format('SET ROLE %I; GRANT %s ON DATABASE %I TO %s%s; RESET ROLE', p.entry->>0, p.entry->>2, current_database(),
              CASE WHEN p.entry->1 = 'null'::jsonb THEN 'PUBLIC' ELSE quote_ident(p.entry->>1) END,
              CASE WHEN (p.entry->>3)::boolean THEN ' WITH GRANT OPTION' ELSE '' END)
  FROM jsonb_array_elements(:'privileges'::jsonb) WITH ORDINALITY AS p(entry, position)
  WHERE p.entry->>2 IN ('CONNECT', 'CREATE', 'TEMPORARY')
  ORDER BY p.entry->>0 <> :'owner', p.position \\gexec
"""
EXTENSIONS_HERE = """SET search_path = pg_catalog;
SELECT jsonb_build_object(
  'installed', (SELECT coalesce(jsonb_agg(extname), '[]') FROM pg_extension),
  'listed', (SELECT coalesce(jsonb_object_agg(e.entry->>0, jsonb_build_object(
      'installed', EXISTS (SELECT FROM pg_extension WHERE extname = e.entry->>0),
      'schema', EXISTS (SELECT FROM pg_namespace WHERE nspname = e.entry->>2),
      'requires', (SELECT to_jsonb(coalesce(v.requires, '{}'::name[])) FROM pg_available_extension_versions v
                   WHERE v.name = e.entry->>0 AND v.version = e.entry->>1))), '{}')
    FROM jsonb_array_elements(:'extensions'::jsonb) AS e(entry)));
"""
# An extension is created as its captured owner when that role may create it here (a trusted extension, CREATE on the
# database and the schema), so that it owns it as at capture, else, and for the bootstrap superuser's, as the session's
# user, this server's bootstrap superuser.
CREATE_EXTENSIONS = """SET search_path = pg_catalog;
SELECT CASE WHEN x.owner IS NOT NULL AND v.trusted AND has_database_privilege(x.owner, current_database(), 'CREATE')
                 AND has_schema_privilege(x.owner, x.schema, 'CREATE')
            THEN format('SET ROLE %I; CREATE EXTENSION %I WITH SCHEMA %I VERSION %L; RESET ROLE',
                        x.owner, x.name, x.schema, x.version)
            ELSE format('CREATE EXTENSION %I WITH SCHEMA %I VERSION %L', x.name, x.schema, x.version) END
  FROM jsonb_array_elements(:'extensions'::jsonb) WITH ORDINALITY AS e(entry, position)
  CROSS JOIN LATERAL (SELECT e.entry->>0 AS name, e.entry->>1 AS version, e.entry->>2 AS schema, e.entry->>3 AS owner) x
  JOIN pg_available_extension_versions v ON v.name = x.name AND v.version = x.version
  ORDER BY e.position \\gexec
"""


def _psql(script: str, **variables: str) -> str:
    settings = [f"--set={name}={value}" for name, value in sorted(variables.items())]
    answer = subprocess.run([*PSQL, *settings], input=script, capture_output=True, text=True, encoding="utf-8", check=False)
    if answer.returncode != 0:
        sys.stderr.write(answer.stderr)
        raise subprocess.CalledProcessError(answer.returncode, PSQL[0])
    return answer.stdout


def _json(value: object) -> str:
    return json.dumps(value, ensure_ascii=False, separators=(",", ":"))


def _listed(extensions: list[Extension]) -> str:
    return _json([[e.name, e.version, e.schema, e.owner] for e in extensions])


def bootstrap(metadata: Path) -> None:
    """Prepare the target database, to which libpq's environment connects as a superuser, for the archive's restore:
    create the roles the metadata names that do not exist yet (NOLOGIN, no password), make the captured owner own the
    database, give the database the captured privileges, and create the captured extensions at their versions in their
    schemas where available."""
    with metadata.open(encoding="utf-8") as source:
        captured = parse_metadata(json.load(source))
    _psql(CREATE_ROLES, roles=_json(captured.roles()), owner=captured.owner)
    _psql(GRANT_DATABASE, privileges=_json([list(p) for p in captured.privileges]), owner=captured.owner)
    answer = json.loads(_psql(EXTENSIONS_HERE, extensions=_listed(list(captured.extensions))))
    here = {name: Here(found["installed"], found["schema"], found["requires"]) for name, found in answer["listed"].items()}
    create, skipped = extension_plan(captured.extensions, here, set(answer["installed"]))
    for note in skipped:
        print(note, file=sys.stderr)
    if create:
        _psql(CREATE_EXTENSIONS, extensions=_listed(create))


def main(args: list[str]) -> None:
    match args:
        case ["capture", path]:
            capture(Path(path))
        case ["bootstrap", path]:
            bootstrap(Path(path))
        case ["verify", path]:
            verify(Path(path))
        case _:
            raise SystemExit("expected capture, bootstrap or verify followed by the metadata artifact path")


if __name__ == "__main__":
    main(sys.argv[1:])
