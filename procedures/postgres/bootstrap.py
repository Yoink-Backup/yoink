"""Write the psql script that prepares an empty target database for a point's archive, from the metadata the capture
wrote (/point/database.json, format 1 or 2) and what the target offers (here.sql's answer):

  bootstrap.py <capture metadata> <target offer> <script>

The script creates the roles the metadata names that do not exist yet (NOLOGIN, no password), makes the captured owner
own the database, gives the database exactly the captured privileges and creates the captured extensions at their
versions in their schemas, each after the listed ones it requires, where the target offers them; the others are left to
the archive and named on standard error. It runs in the upstream Python image and only reads and writes files: the next
step runs the script with psql against the target.

No captured value becomes SQL text: each statement hands the captured values to the server as one dollar-quoted JSON
literal, whose tag the content does not hold, and the server quotes every name it takes from it (format %I, %L)."""

# ruff: noqa: INP001

from __future__ import annotations

import json
import secrets
import sys
from dataclasses import dataclass
from graphlib import TopologicalSorter
from pathlib import Path

# a database privilege is [grantor, grantee, privilege, grantable], an extension [name, version, schema, owner]
ENTRY_FIELDS = 4
# the privileges a database has (aclexplode's names), the only ones bootstrap grants
DATABASE_PRIVILEGES = frozenset({"CONNECT", "CREATE", "TEMPORARY"})
FORMAT_2 = 2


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
    """The metadata a capture wrote, checked against its format, 1 or 2; anything else is refused rather than guessed."""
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
        owner = None if entry[3] is None and evidence["format"] == FORMAT_2 else _text(entry[3])
        parsed_extensions.append(Extension(_text(entry[0]), _text(entry[1]), _text(entry[2]), owner))
    referred: list[str] = []
    if evidence["format"] == FORMAT_2:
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


@dataclass(frozen=True)
class Offer:
    """What the target offers (here.sql's answer): its installed extensions, its schemas and the extensions each
    available extension version requires."""

    installed: frozenset[str]
    schemas: frozenset[str]
    available: dict[tuple[str, str], list[str]]

    def here(self, extension: Extension) -> Here:
        return Here(
            extension.name in self.installed,
            extension.schema in self.schemas,
            self.available.get((extension.name, extension.version)),
        )


def parse_offer(answer: object) -> Offer:
    """here.sql's answer, checked against its shape."""
    if not isinstance(answer, dict):
        raise TypeError("the target's offer is not a JSON object")
    installed, schemas, available = answer.get("installed"), answer.get("schemas"), answer.get("available")
    if not isinstance(installed, list) or not isinstance(schemas, list) or not isinstance(available, list):
        raise TypeError("the target's offer lacks its installed extensions, schemas or available versions")
    versions: dict[tuple[str, str], list[str]] = {}
    for entry in available:
        if not isinstance(entry, list) or len(entry) != 3 or not isinstance(entry[2], list):  # noqa: PLR2004
            raise ValueError("an available extension version is not [name, version, requires]")
        versions[_text(entry[0]), _text(entry[1])] = [_text(r) for r in entry[2]]
    return Offer(frozenset(_text(e) for e in installed), frozenset(_text(s) for s in schemas), versions)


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


def grant_order(owner: str, privileges: tuple[tuple[str, str | None, str, bool], ...]) -> list[tuple[str, str | None, str, bool]]:
    """The database privileges in an order that has each grantor grant only once it holds the privilege's grant option:
    the owner holds every one, and a grantee receives one with a grant WITH GRANT OPTION. Each pass takes, in captured
    order, every privilege whose grantor holds its grant option by then, until a pass takes none; a privilege whose
    grantor never receives it comes last, in captured order, and the server grants nothing for it."""
    holders = {(owner, privilege) for privilege in DATABASE_PRIVILEGES}
    pending = list(privileges)
    ordered: list[tuple[str, str | None, str, bool]] = []
    while True:
        ready = []
        for entry in pending:
            grantor, grantee, privilege, grantable = entry
            if (grantor, privilege) in holders:
                ready.append(entry)
                if grantable and grantee is not None:
                    holders.add((grantee, privilege))
        if not ready:
            return ordered + pending
        ordered.extend(ready)
        pending = [entry for entry in pending if entry not in ready]


# Each statement selects the statements to run (\gexec) from the captured values, :'doc' below, which literal() replaces
# by one dollar-quoted JSON literal; every captured name is quoted by format(): %I for identifiers, %L for the version.
CREATE_ROLES = """SELECT format('CREATE ROLE %I NOLOGIN', wanted.name)
  FROM jsonb_array_elements_text(:'doc'::jsonb -> 'roles') AS wanted(name)
  WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = wanted.name)
  ORDER BY wanted.name COLLATE "C" \\gexec
SELECT format('ALTER DATABASE %I OWNER TO %I', current_database(), :'doc'::jsonb ->> 'owner') \\gexec
"""
# The database's own privileges (datacl), which the archive of its contents does not hold and pg_restore does not set: the
# provider grants each login of a store CONNECT on its database. The target's database keeps exactly the captured ones:
# PUBLIC's defaults are revoked, and each captured privilege is granted again as its captured grantor, in grant_order's
# order, so that each grantor holds the grant option before it grants. The privilege's name is one of a database's, which
# parse_metadata checked and the query checks again.
GRANT_DATABASE = """SELECT format('REVOKE ALL ON DATABASE %I FROM PUBLIC', current_database()) \\gexec
SELECT format('SET ROLE %I; GRANT %s ON DATABASE %I TO %s%s; RESET ROLE', p.entry->>0, p.entry->>2, current_database(),
              CASE WHEN p.entry->1 = 'null'::jsonb THEN 'PUBLIC' ELSE quote_ident(p.entry->>1) END,
              CASE WHEN (p.entry->>3)::boolean THEN ' WITH GRANT OPTION' ELSE '' END)
  FROM jsonb_array_elements(:'doc'::jsonb -> 'privileges') WITH ORDINALITY AS p(entry, position)
  WHERE p.entry->>2 IN ('CONNECT', 'CREATE', 'TEMPORARY')
  ORDER BY p.position \\gexec
"""
# An extension is created as its captured owner when that role may create it here (a trusted extension, CREATE on the
# database and the schema), so that it owns it as at capture, else, and for the bootstrap superuser's, as the session's
# user, this server's bootstrap superuser.
CREATE_EXTENSIONS = """SELECT CASE WHEN x.owner IS NOT NULL AND v.trusted
                 AND has_database_privilege(x.owner, current_database(), 'CREATE')
                 AND has_schema_privilege(x.owner, x.schema, 'CREATE')
            THEN format('SET ROLE %I; CREATE EXTENSION %I WITH SCHEMA %I VERSION %L; RESET ROLE',
                        x.owner, x.name, x.schema, x.version)
            ELSE format('CREATE EXTENSION %I WITH SCHEMA %I VERSION %L', x.name, x.schema, x.version) END
  FROM jsonb_array_elements(:'doc'::jsonb -> 'extensions') WITH ORDINALITY AS e(entry, position)
  CROSS JOIN LATERAL (SELECT e.entry->>0 AS name, e.entry->>1 AS version, e.entry->>2 AS schema, e.entry->>3 AS owner) x
  JOIN pg_available_extension_versions v ON v.name = x.name AND v.version = x.version
  ORDER BY e.position \\gexec
"""


def literal(document: object) -> str:
    """The document as a dollar-quoted JSON literal whose tag it does not hold; ASCII only, so the session's encoding
    never changes it."""
    text = json.dumps(document, ensure_ascii=True, separators=(",", ":"))
    while True:
        tag = f"$yoink_{secrets.token_hex(8)}$"
        if tag not in text:
            return f"{tag}{text}{tag}"


def script(captured: Metadata, offer: Offer) -> tuple[str, list[str]]:
    """The psql script that prepares the target for the archive, and the notes on the extensions it leaves to it."""
    here = {e.name: offer.here(e) for e in captured.extensions}
    create, skipped = extension_plan(captured.extensions, here, set(offer.installed))
    doc = literal(
        {
            "roles": captured.roles(),
            "owner": captured.owner,
            "privileges": [list(p) for p in grant_order(captured.owner, captured.privileges)],
            "extensions": [[e.name, e.version, e.schema, e.owner] for e in create],
        }
    )
    parts = ["SET search_path = pg_catalog;\n", CREATE_ROLES, GRANT_DATABASE]
    if create:
        parts.append(CREATE_EXTENSIONS)
    return "".join(parts).replace(":'doc'", doc), skipped


def main(args: list[str]) -> None:
    if len(args) != 3:  # noqa: PLR2004
        raise SystemExit("usage: bootstrap.py <capture metadata> <target offer> <script>")
    captured = parse_metadata(json.loads(Path(args[0]).read_text(encoding="utf-8")))
    offer = parse_offer(json.loads(Path(args[1]).read_text(encoding="utf-8")))
    text, skipped = script(captured, offer)
    for note in skipped:
        print(note, file=sys.stderr)
    Path(args[2]).write_text(text, encoding="utf-8")


if __name__ == "__main__":
    main(sys.argv[1:])
