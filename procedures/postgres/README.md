# PostgreSQL procedure

## Overview

`postgres-logical` backs up one PostgreSQL database with `pg_dump`, restores it into an empty PostgreSQL server that
runs isolated beside the Restore, and verifies the copy before the run counts as a success. `values.yaml` holds the
procedure as chart values. Each step runs in one unchanged upstream image: whatever touches a database or an archive in
the PostgreSQL image (runtime `postgres-17`, with the procedure's SQL files at `/procedure`), and the checks that only
read and write files in the Python image (runtime `python-3`, with `bootstrap.py` and `compare.py`, standard library
only). The steps hand each other files in `/work` (`stdout: {file: /work/...}`); Yoink builds no image for it.

Use it when your hosting provisions PostgreSQL databases as a custom resource with a read-only login Secret. For other
data, write a procedure of your own on the same pattern (docs/concepts.md "Procedures").

## What it does

| Phase | Steps |
| --- | --- |
| capture | `psql -f capture.sql` writes the database's roles, owner, privileges and extensions (`metadata.sql`) as metadata and a custom-format `pg_dump` at one exported snapshot; `pg_restore --list` checks the archive |
| restore | `empty.sql` checks for existing relations before any changes, `here.sql` lists what the target offers, `bootstrap.py` writes the script that creates the captured roles, owner, privileges and extensions there, `psql` runs it, then `pg_restore` |
| verify | a `pg_dump` of the copy; the schema-only tables of contents and scripts of the point's archive and of the copy's, and `metadata.sql` on the copy, each to `/work`; `compare.py verify` compares relations, extensions and privileges (each ACL entry's grants in any order, owner comments aside) and the metadata |
| into | on a person's request only: `empty.sql` refuses a store with relations, `pg_restore --single-transaction --no-owner --no-acl` into it as its owner, then the tables of contents and data-only dumps of the point and the store; `compare.py contents` checks the relations, every table's rows and every sequence's value and reports how many matched |

`postgres-logical-v1` restores and verifies points of the first generation, which hold the archive alone. No captured
name ever reaches SQL text: `bootstrap.py` hands the captured values to the server as one dollar-quoted JSON literal,
and the server quotes every name it takes from it.

Points an earlier generation of a procedure froze keep restoring with the current one once it declares them replaced,
in your values:

```yaml
procedureCatalog:
  sharedProcedures:
    postgres-logical-v2:
      replaces:
        # every older generation of this procedure a point froze; or {uid}, {uid, generation} or {digest}
        - {allEarlier: true, reason: one upstream image per step}
```

## Install

1. Keep or move the images' digests in `procedureCatalog.sharedRuntimes` of `values.yaml`, and point their registries at
   your mirror of Docker Hub if you run one.
2. Replace `stores.example.com/v1 PostgreSQLDatabase` with your hosting's PostgreSQL kind, and the Secret suffixes
   `-readonly` and `-owner` with its logins' Secret names.
3. Install the chart with this file before your own values:

```shell
helm upgrade --install yoink oci://ghcr.io/yoink-backup/charts/yoink --version <version> \
  --namespace yoink-system -f procedures/postgres/values.yaml -f <your values>
```

!!! note
    `procedure_test.go` runs both procedures step by step as their Jobs run them, each step in its runtime's image as
    the step's user on a read-only root file system, against a source server and the recovery service's server; it
    runs with `YOINK_PROCEDURE_IMAGES=1` and a docker-compatible CLI. The scripts' unit tests are
    `tests/test_postgres_bootstrap.py` and `tests/test_postgres_compare.py`. `values.yaml` embeds the SQL and Python
    files; after you change one, copy it there too, and the chart's tests check that the copies are equal.
