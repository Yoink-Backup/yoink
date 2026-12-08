# PostgreSQL recipe

## Overview

The recipe `postgres` backs up one PostgreSQL database with `pg_dump`, restores it into an empty PostgreSQL server
that runs isolated beside the Restore, and verifies the copy before the run counts as a success. It is an example of
the [procedure](../../docs/procedures.md) mechanism, declared exactly as you would declare your own: a starting point
to change, not a part of Yoink! ([Recipes](../../docs/recipes.md)).

Each step runs in one unchanged upstream image: whatever touches a database or an archive in the PostgreSQL image,
with the procedure's SQL files, and the checks that only read and write files in the Python image, with
`bootstrap.py` and `compare.py` (standard library only). The steps hand each other files in `/work`
(`stdout: {file: /work/...}`); Yoink! builds no image for it.

Use it when your hosting provisions PostgreSQL databases as a custom resource with a read-only login Secret. For other
data, write a procedure of your own on the same pattern ([Write a procedure](../../docs/write-a-procedure.md), which
builds this recipe's simpler procedure piece by piece).

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/postgres.yaml`](../../deploy/charts/yoink/recipes/postgres.yaml) |
| SQL files of the runtime `postgres-17` | [`capture.sql`](./capture.sql), [`metadata.sql`](./metadata.sql), [`empty.sql`](./empty.sql), [`here.sql`](./here.sql) |
| Scripts of the runtime `python-3` | [`bootstrap.py`](./bootstrap.py), [`compare.py`](./compare.py) |

## What it does

| Phase | Steps |
| --- | --- |
| capture | `psql -f capture.sql` writes the database's roles, owner, privileges and extensions (`metadata.sql`) as metadata and a custom-format `pg_dump` at one exported snapshot; `pg_restore --list` checks the archive |
| restore | `empty.sql` checks for existing relations before any changes, `here.sql` lists what the target offers, `bootstrap.py` writes the script that creates the captured roles, owner, privileges and extensions there, `psql` runs it, then `pg_restore` |
| verify | a `pg_dump` of the copy; the schema-only tables of contents and scripts of the point's archive and of the copy's, and `metadata.sql` on the copy, each to `/work`; `compare.py verify` compares relations, extensions and privileges (each ACL entry's grants in any order, owner comments aside) and the metadata |
| into | on a person's request only, a Restore of `mode` `into` or `beside`: `empty.sql` refuses a store with relations, `pg_restore --single-transaction --no-owner --no-acl` into it as its owner, then the tables of contents and data-only dumps of the point and the store; `compare.py contents` checks the relations, every table's rows and every sequence's value and reports how many matched |

No captured name ever reaches SQL text: `bootstrap.py` hands the captured values to the server as one dollar-quoted
JSON literal, and the server quotes every name it takes from it.

## Its resources

The recipe file declares these entries of `procedureCatalog`, in the order a run needs them.

1. **Runtimes** ([ClusterBackupRuntime](../../docs/resources/clusterbackupruntime.v1alpha2.md)). `postgres-17` is the
   PostgreSQL image by digest with the SQL files at `/procedure`: every step that talks to a server or reads an
   archive runs there. `python-3` is the Python image by digest with `bootstrap.py` and `compare.py` at `/procedure`,
   for the steps that only work on files. `postgres-17-server` is the same PostgreSQL image without files: the
   restore target's server. Each lists the recovery bundle as a second source, from which an offline restore takes its
   copy of the image.
2. **Grants** ([ClusterBackupGrant](../../docs/resources/clusterbackupgrant.v1alpha2.md)). `database-backup-reader`
   reads the Secret `<database>-readonly`, the store's read-only login, which cannot change live data: the capture
   reads through it. `database-owner-writer` reads `<database>-owner`, the owner login, which only the `into` steps get,
   and only on their target.
3. **Binding format** `libpq-environment` ([ClusterBindingFormat](../../docs/resources/clusterbindingformat.v1alpha2.md)).
   It hands a grant's keys to the steps as the variables libpq's tools read (`PGHOST`, `PGPORT`, `PGDATABASE`,
   `PGUSER`, `PGPASSWORD`, `PGSSLMODE`), so no step names a host or a password.
4. **Recovery service** `source-compatible-postgres`
   ([ClusterRecoveryService](../../docs/resources/clusterrecoveryservice.v1alpha2.md)). An empty server of the runtime
   `postgres-17-server` with a password generated per Restore, ready once `pg_isready` answers. Its outputs are the
   database's name and a writer and a reader connection.
5. **Target profile** `empty-compatible-postgres`
   ([ClusterRecoveryTargetProfile](../../docs/resources/clusterrecoverytargetprofile.v1alpha2.md)). A private,
   encrypted target with that one service, whose outputs become the bindings `database`, `targetWriter` and
   `targetReader` the restore and verify steps use.
6. **Procedures** ([ClusterBackupProcedure](../../docs/resources/clusterbackupprocedure.v1alpha2.md)).
   `postgres-logical-v2` is the current one: its capture binding `sourceReader` joins the grant
   `database-backup-reader` and the format `libpq-environment`; its artifacts are the dump and the database's
   metadata; its actions are the phases above. `into` names the kinds of store a Restore `into` may write to, and `intoBindings`
   the owner login it writes with. `beside` lets a person restore a point next to the live database: a Restore with
   `mode: beside` creates a new database of the subject's kind, taking over the subject's `spec.instanceRef`, the
   field of your kind that places a database on its instance, and restores into it with the `into` steps.
   `postgres-logical-v1` restores and verifies points of the first generation, which hold the archive alone.
7. **Enrollment policy** `postgres` ([BackupEnrollmentPolicy](../../docs/resources/backupenrollmentpolicy.v1alpha2.md)).
   It registers the databases of the kind as DataSets with `postgres-logical-v2` (`procedureRef`): every one by
   default (`defaultEnrollment`), with the annotations `yoink-backup.org/enrollment` on a database and
   `yoink-backup.org/postgres` on a namespace to choose otherwise, each in the tier `standard` (`tierAssignment`)
   unless the annotation `yoink-backup.org/tier` names another.

Points an earlier generation of a procedure froze keep restoring with the current one once it declares them replaced,
as `postgres-logical-v2` does:

```yaml
procedureCatalog:
  sharedProcedures:
    postgres-logical-v2:
      replaces:
        # every older generation of this procedure a point froze; or {uid}, {uid, generation} or {digest}
        - {allEarlier: true, reason: one upstream image per step}
```

## Customise it

The recipe names a placeholder kind of store, `stores.example.com/v1 PostgreSQLDatabase`. Replace it with the kind your
hosting provisions PostgreSQL databases as, wherever the recipe names it, and the Secret suffixes `-readonly` and
`-owner` with the names its logins' Secrets have. Lists replace the recipe's whole, so give each one complete:

```yaml
procedureCatalog:
  sharedProcedures:
    postgres-logical-v2:
      subjectTypes: [{apiVersion: <group>/<version>, kind: <kind>}]
      into: {targetTypes: [{apiVersion: <group>/<version>, kind: <kind>}]}
      # the field of your kind that places a database on its instance, which a Restore beside copies
      beside: {store: {copy: [spec.<instance field>]}}
    postgres-logical-v1:
      subjectTypes: [{apiVersion: <group>/<version>, kind: <kind>}]
  sharedGrants:
    database-backup-reader:
      subjects:
        - apiVersion: <group>/<version>
          kind: <kind>
          secret: {nameFrom: metadata.name, suffix: <suffix of the read-only login's Secret>}
          keys: [host, port, dbname, username, password, sslmode]
    database-owner-writer:
      subjects:
        - apiVersion: <group>/<version>
          kind: <kind>
          secret: {nameFrom: metadata.name, suffix: <suffix of the owner login's Secret>}
          keys: [host, port, dbname, username, password, sslmode]
  enrollmentPolicies:
    postgres:
      subjects: [{apiVersion: <group>/<version>, kind: <kind>, bindingRef: postgres-connection}]
      tierAssignment: {otherwise: <tier>}
```

Then:

- Keep or move the images' digests in `sharedRuntimes`, and point their registries at your mirror of Docker Hub if
  you run one.
- Choose the enrollment policy's annotations and default (`instanceAnnotation`, `namespaceAnnotation`,
  `defaultEnrollment`), or set `enrollmentPolicies.postgres` aside and create the DataSets yourself.
- Change a step's `resources` to your databases' size: the recipe's were measured against a small dump.

To change the SQL or the scripts, change them here and copy them into the recipe file, or copy the recipe and its
files under names of your own.

## Install

The chart installs the recipe by default. Opt out with `recipes.postgres.enabled: false`; the recipe
`opentofu-states` requires it, so opt out of that one too. See [Recipes](../../docs/recipes.md) for how entries of
your values merge over the recipe's and how to copy it.

!!! note
    `procedure_test.go` runs both procedures step by step as their Jobs run them, each step in its runtime's image as
    the step's user on a read-only root file system, against a source server and the recovery service's server; it
    runs with `YOINK_PROCEDURE_IMAGES=1` and a docker-compatible CLI. The scripts' unit tests are
    `tests/test_postgres_bootstrap.py` and `tests/test_postgres_compare.py`. The recipe file embeds the SQL and Python
    files; after you change one, copy it there too, and `recipe_test.go` checks that the copies are equal.
