"""The smoke test of the procedure postgres-logical (values.yaml) in its runtime's images, as procedure_test.go composes
them: exercise the catalog's exact scripts with the upstream PostgreSQL image's own tools and the Python the runtime adds,
as root in the container, with every client step as the step's user 65532.

1. A source server on a private socket: capture, restore into a second database, and the checks of compare_relations.py
   and postgres_snapshot.py verify, each with a case it must refuse.
2. The image as the server of ClusterRecoveryService source-compatible-postgres: its own entrypoint as user 65532 with
   the service's environment and readiness command, then postgres-logical-v2's restore actions against it over TCP,
   bootstrap and pg_restore, and its verify, from a source whose owner role has a name no SQL text may carry.

Run by procedure_test.go only."""

# The image supplies gosu, initdb, pg_ctl, psql, pg_restore, pg_isready and the docker entrypoint.
# ruff: noqa: INP001, S603, S105

from __future__ import annotations

import os
import subprocess
import sys
import time
from pathlib import Path

WORK = Path("/work")
SOURCE = {"PGHOST": str(WORK), "PGUSER": "postgres"}
RUNTIME = ["gosu", "65532:65532"]
PROCEDURE = Path("/procedure")
PSQL = ["psql", "-X", "-v", "ON_ERROR_STOP=1"]
# the owner of the second source database: quotes, a semicolon and a comment, which only quoting keeps out of SQL;
# the store's read-only login, which captures it, and another role with a column grant
OWNER = "own'er\"; DROP DATABASE postgres; --"
READER = "shop_readonly"
AUDITOR = "audit'or"
# ClusterRecoveryService source-compatible-postgres (values.yaml)
PASSWORD = "smoke-only-password"
SERVICE = {
    "POSTGRES_USER": "restore",
    "POSTGRES_PASSWORD": PASSWORD,
    "POSTGRES_DB": "restored",
    "PGDATA": str(WORK / "target/data/pgdata"),
}
READINESS = ["pg_isready", "--host=127.0.0.1", "--port=5432", "--username=restore", "--dbname=restored"]
# the bindings targetWriter and targetReader through libpq-environment
TARGET = {
    "PGHOST": "127.0.0.1",
    "PGPORT": "5432",
    "PGDATABASE": "restored",
    "PGUSER": "restore",
    "PGPASSWORD": PASSWORD,
    "PGSSLMODE": "disable",
}


def environment(**variables: str) -> dict[str, str]:
    return {"PATH": os.environ["PATH"], "HOME": "/tmp", **variables}  # noqa: S108


def run(args: list[str], env: dict[str, str], *, stdin: Path | None = None, stdout: Path | None = None, text: str = "") -> str:
    """Run a program, its stdin from a file or text and its stdout into a file or returned; a failure raises."""
    if stdin is not None or stdout is not None:
        with (
            stdin.open("rb") if stdin else open(os.devnull, "rb") as source,  # noqa: PTH123
            stdout.open("wb") if stdout else open(os.devnull, "wb") as sink,  # noqa: PTH123
        ):
            subprocess.run(args, env=env, stdin=source, stdout=sink, check=True)
        return ""
    return subprocess.run(args, env=env, input=text, capture_output=True, text=True, check=True).stdout


def expect(found: str, wanted: str) -> None:
    if found != wanted:
        raise AssertionError(f"expected {wanted!r}, found {found!r}")


def refused(args: list[str], env: dict[str, str]) -> None:
    try:
        run(args, env)
    except subprocess.CalledProcessError:
        return
    raise AssertionError(f"expected a refusal: {args}")


def sql(env: dict[str, str], *statements: str, **variables: str) -> str:
    """The statements in one session, read from stdin so that psql interpolates its variables (:'name' as a literal,
    :"name" as an identifier); the last statement's rows, unaligned."""
    settings = [f"--set={name}={value}" for name, value in variables.items()]
    return run([*PSQL, "-At", *settings], env, text="".join(f"{statement};\n" for statement in statements)).strip()


def snapshot(mode: str, metadata: Path, env: dict[str, str], *, stdout: Path | None = None) -> None:
    run([*RUNTIME, "python3", str(PROCEDURE / "postgres_snapshot.py"), mode, str(metadata)], env, stdout=stdout)


def capture_restore_verify() -> None:
    """The source's capture, a restore into a second database of the same server, and the verifications."""
    sql(
        environment(**SOURCE, PGDATABASE="postgres"),
        "CREATE ROLE auditor LOGIN",
        "CREATE EXTENSION hstore VERSION '1.7'",
        "CREATE TABLE orders (id integer PRIMARY KEY, note text)",
        "INSERT INTO orders (id) VALUES (42)",
        "GRANT SELECT (id) ON orders TO auditor",
        "ALTER DEFAULT PRIVILEGES GRANT SELECT ON TABLES TO auditor",
    )
    dump, metadata = WORK / "database.dump", WORK / "database.json"
    snapshot("capture", metadata, environment(**SOURCE, PGDATABASE="postgres"), stdout=dump)
    run(["createdb", "restored"], environment(**SOURCE))
    restored = environment(**SOURCE, PGDATABASE="restored")
    run([*RUNTIME, "pg_restore", "--no-password", "--exit-on-error", "--dbname=restored", str(dump)], restored)
    compare = [*RUNTIME, "python3", str(PROCEDURE / "compare_relations.py"), str(dump)]
    verify = [*RUNTIME, "python3", str(PROCEDURE / "postgres_snapshot.py"), "verify", str(metadata)]
    run(compare, restored)
    # the ordinary native restore installs hstore at the target package's default
    refused(verify, restored)
    sql(restored, "DROP EXTENSION hstore", "CREATE EXTENSION hstore VERSION '1.7'")
    run(verify, restored)
    sql(restored, "REVOKE TEMPORARY ON DATABASE restored FROM PUBLIC")
    refused(verify, restored)
    sql(restored, "GRANT TEMPORARY ON DATABASE restored TO PUBLIC")
    run(verify, restored)
    expect(sql(restored, "SELECT id FROM orders"), "42")
    expect(sql(environment(**(SOURCE | {"PGDATABASE": "restored", "PGUSER": "auditor"})), "SELECT id FROM orders"), "42")
    sql(restored, "GRANT SELECT (note) ON orders TO auditor")
    refused(compare, restored)
    sql(restored, "REVOKE SELECT (note) ON orders FROM auditor", "ALTER DEFAULT PRIVILEGES REVOKE SELECT ON TABLES FROM auditor")
    refused(compare, restored)
    sql(restored, "ALTER DEFAULT PRIVILEGES GRANT SELECT ON TABLES TO auditor")
    run(compare, restored)
    sql(restored, "DROP TABLE orders")
    refused(compare, restored)
    restore_into_existing_store(dump, metadata)


def restore_into_existing_store(dump: Path, metadata: Path) -> None:
    """postgres-logical-v2's into steps (mode into): into another role's existing database, empty first, without the
    captured owners and privileges, which the target's store applies; then its contents as captured. The target's
    owner has a space in its name, which pg_restore --list prints unquoted after every entry."""
    sql(environment(**SOURCE, PGDATABASE="postgres"), 'CREATE ROLE "mo ver" LOGIN', 'CREATE DATABASE moved OWNER "mo ver"')
    # the target's owner login, as the into binding hands it to the steps
    moved = environment(**(SOURCE | {"PGDATABASE": "moved", "PGUSER": "mo ver"}))
    empty = [*RUNTIME, "python3", str(PROCEDURE / "compare_relations.py"), "--empty"]
    contents = [
        *RUNTIME,
        "python3",
        str(PROCEDURE / "compare_relations.py"),
        "--contents",
        str(dump),
        "--metadata",
        str(metadata),
    ]
    restore = [
        *RUNTIME,
        "pg_restore",
        "--no-password",
        "--exit-on-error",
        "--single-transaction",
        "--no-owner",
        "--no-acl",
        "--dbname=application_name=yoink-into",
    ]
    run(empty, moved)
    run(restore, moved, stdin=dump)
    expect(sql(moved, "SELECT id FROM orders"), "42")
    expect(sql(moved, "SELECT pg_get_userbyid(relowner) FROM pg_class WHERE relname = 'orders'"), "mo ver")
    run(contents, moved)
    # what the check matched, the into step's outputs: the one table, its one row, no sequence
    expect(" ".join((WORK / name).read_text() for name in ("tables", "rows", "sequences")), "1 1 0")
    # the full check compares owners and privileges, which an into leaves to the target's store
    refused([*RUNTIME, "python3", str(PROCEDURE / "compare_relations.py"), str(dump)], moved)
    # a database with relations is refused before anything is written
    refused(empty, moved)
    sql(moved, "DROP TABLE orders")
    refused(contents, moved)


def start_service() -> subprocess.Popen[bytes]:
    """The image's own entrypoint and command as the runtime's user, with the recovery service's environment, until its
    readiness command succeeds (the service allows 5m; the build's own server starts in seconds)."""
    server = subprocess.Popen([*RUNTIME, "docker-entrypoint.sh", "postgres"], env=environment(**SERVICE))
    deadline = time.monotonic() + 120
    while subprocess.run([*RUNTIME, *READINESS], env=environment(), check=False).returncode != 0:
        if server.poll() is not None or time.monotonic() > deadline:
            raise RuntimeError("the recovery service's server did not become ready")
        time.sleep(1)
    return server


def bootstrap_into_the_recovery_service() -> None:
    """postgres-logical-v2's restore actions into the empty server of source-compatible-postgres."""
    source = environment(**SOURCE, PGDATABASE="postgres")
    sql(
        source,
        'CREATE ROLE :"owner" LOGIN',
        'CREATE ROLE :"reader" LOGIN',
        'CREATE ROLE :"auditor" NOLOGIN',
        'CREATE DATABASE shop OWNER :"owner"',
        # the provider grants each login of a store CONNECT on its database: a privilege of the database itself, which
        # the database's archive does not hold, so bootstrap grants it as captured
        'GRANT CONNECT ON DATABASE shop TO :"reader"',
        owner=OWNER,
        reader=READER,
        auditor=AUDITOR,
    )
    shop = environment(**SOURCE, PGDATABASE="shop")
    # the owner installs the trusted extension in its database's public schema and owns the data; the store's read-only
    # login reads every table, and another role reads one column, as an object grant of the archive each
    sql(
        shop,
        'SET ROLE :"owner"',
        "CREATE EXTENSION hstore VERSION '1.7'",
        "CREATE TABLE items (id integer PRIMARY KEY, tags hstore)",
        "INSERT INTO items VALUES (7, 'colour => blue')",
        'GRANT SELECT ON items TO :"reader"',
        'GRANT SELECT (id) ON items TO :"auditor"',
        "RESET ROLE",
        # a table a migration created as the source's bootstrap superuser, which the target knows by another name
        "CREATE TABLE migrations (version integer PRIMARY KEY)",
        'GRANT SELECT ON migrations TO :"reader"',
        owner=OWNER,
        reader=READER,
        auditor=AUDITOR,
    )
    dump, metadata = WORK / "shop.dump", WORK / "shop.json"
    # captured as the backup does it, by the read-only login, which holds no other right
    snapshot("capture", metadata, environment(**(SOURCE | {"PGDATABASE": "shop", "PGUSER": READER})), stdout=dump)
    server = start_service()
    try:
        writer = environment(**TARGET)
        bootstrap = [*RUNTIME, "python3", str(PROCEDURE / "postgres_snapshot.py"), "bootstrap", "/dev/stdin"]
        run(bootstrap, writer, stdin=metadata)
        # a second run finds everything in place and changes nothing
        run(bootstrap, writer, stdin=metadata)
        run([*RUNTIME, "pg_restore", "--no-password", "--exit-on-error", "--dbname=restored"], writer, stdin=dump)
        for name in (OWNER, READER, AUDITOR, "postgres"):
            role = sql(writer, "SELECT rolcanlogin, rolpassword IS NULL FROM pg_authid WHERE rolname = :'role'", role=name)
            expect(role, "f|t")
        grants = sql(
            writer,
            "SELECT has_table_privilege(:'reader', 'items', 'SELECT'), has_column_privilege(:'auditor', 'items', 'id', 'SELECT')",
            reader=READER,
            auditor=AUDITOR,
        )
        expect(grants, "t|t")
        expect(sql(writer, "SELECT has_database_privilege(:'reader', 'restored', 'CONNECT')", reader=READER), "t")
        owner = sql(writer, "SELECT pg_get_userbyid(datdba) = :'owner' FROM pg_database WHERE datname = 'restored'", owner=OWNER)
        expect(owner, "t")
        extension = sql(
            writer,
            "SELECT e.extversion, n.nspname, pg_get_userbyid(e.extowner) = :'owner' FROM pg_extension e"
            " JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = 'hstore'",
            owner=OWNER,
        )
        expect(extension, "1.7|public|t")
        expect(sql(writer, "SELECT tags -> 'colour' FROM items WHERE id = 7"), "blue")
        run([*RUNTIME, "python3", str(PROCEDURE / "compare_relations.py"), str(dump)], writer)
        # postgres-logical-v2's verify: owner, database privileges and extensions as captured, plpgsql included,
        # which each server's own bootstrap superuser (postgres here, restore there) owns
        snapshot("verify", metadata, writer)
        expect(sql(writer, "SELECT pg_get_userbyid(relowner) FROM pg_class WHERE relname = 'migrations'"), "postgres")
    finally:
        server.send_signal(2)  # SIGINT, the image's stop signal: a fast shutdown
        server.wait(timeout=60)


def main() -> None:
    WORK.chmod(0o1777)
    run(
        ["gosu", "postgres", "initdb", "-D", str(WORK / "db"), "--no-locale", "--auth-local=trust", "--auth-host=reject"],
        environment(),
    )
    start = ["pg_ctl", "-D", str(WORK / "db"), "-l", str(WORK / "log"), "-o", f"-k {WORK} -c listen_addresses=''", "-w", "start"]
    run(["gosu", "postgres", *start], environment())
    try:
        capture_restore_verify()
        bootstrap_into_the_recovery_service()
    finally:
        run(["gosu", "postgres", "pg_ctl", "-D", str(WORK / "db"), "-m", "immediate", "-w", "stop"], environment())


if __name__ == "__main__":
    main()
    sys.exit(0)
