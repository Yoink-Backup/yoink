# PostgreSQL recipe

## Overview

The recipe `postgres` declares how to back up one PostgreSQL database with `pg_dump`, restore it into an empty
PostgreSQL server that runs isolated beside the Restore, and verify the copy before the run counts as a success. Use
it when your hosting provisions PostgreSQL databases as a custom resource with a read-only login Secret.

The recipe is an example of the [procedure](../../docs/procedures.md) mechanism and a starting point to change, not a
part of Yoink! ([Recipes](../../docs/recipes.md)). For other data, write a procedure of your own on the same pattern:
[Write a procedure](../../docs/write-a-procedure.md) shows how to build this recipe's simpler procedure piece by
piece.

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/postgres.yaml`](../../deploy/charts/yoink/recipes/postgres.yaml) |
| SQL files of the runtime `postgres-17` | [`capture.sql`](./capture.sql), [`metadata.sql`](./metadata.sql), [`empty.sql`](./empty.sql), [`here.sql`](./here.sql), [`into.sql`](./into.sql) |
| Scripts of the runtime `python-3` | [`bootstrap.py`](./bootstrap.py), [`compare.py`](./compare.py) |

## What it does

Each step runs in one unchanged upstream image: whatever touches a database or an archive in the PostgreSQL image,
and the checks that only read and write files in the Python image (standard library only). The steps hand each other
files in `/work`. The phases of the current procedure, `postgres-logical-v2`:

| Phase | Step | What it does |
| --- | --- | --- |
| capture | `psql -f capture.sql` | Writes the database's roles, owner, privileges and extensions (`metadata.sql`) as metadata, and a custom-format `pg_dump` at one exported snapshot |
| restore | `psql` with `empty.sql`, `here.sql` | Checks for existing relations before any changes, and lists what the target offers |
| | `bootstrap.py` | Writes the script that creates the captured roles, owner, privileges and extensions there |
| | `psql` | Runs that script |
| | `pg_restore` | Restores the archive |
| verify | `pg_dump` | Reads the copy |
| | `pg_restore`, `pg_dump`, `psql -f metadata.sql` | Write the schema-only tables of contents and scripts of the point's archive (its table of contents alone, `stdin: {partial: true}`) and of the copy's, and the copy's metadata, each to `/work` |
| | `compare.py verify` | Compares relations, extensions and privileges (each ACL entry's grants in any order, owner comments aside) and the metadata |
| into | `psql -f into.sql` | Claims an empty store for the Restore, or empties what an earlier attempt of the same Restore wrote, and refuses every other store with relations |
| | `pg_restore --single-transaction --no-owner --no-acl` | Restores into the store as its owner |
| | `pg_restore`, `pg_dump` | Write the tables of contents and data-only dumps of the point and the store, without the claim |
| | `compare.py contents` | Checks the relations, every table's rows and every sequence's value and reports how many matched |
| | `psql` | Drops the claim |

The `into` steps run on a person's request only: a Restore of `mode` `into` or `beside`.

A failed into can be retried. The claim is the schema `yoink_into`, owned by the store's owner login: it names the
Restore by its namespace and name (`$(restore.namespace)` and `$(restore.name)`) and lists the objects the login owned
before the restore. When a failed Restore is made anew under the same name, its first step drops every other object of
a kind a restore writes that the login owns in the store, which the earlier attempt wrote, and restores again. A store
that another Restore claimed, or that holds relations without a claim, is refused. The kinds a restore writes are those
of every catalog of a database with an owner, publications and languages among them. Objects of other kinds stay, such
as the default privileges a provisioner gives a reader in the owner login's name, and so does every object of another
role; a relation of another role refuses it all the same.

!!! note
    No captured name ever reaches SQL text: `bootstrap.py` hands the captured values to the server as one
    dollar-quoted JSON literal, and the server quotes every name it takes from it.

## Install

The chart installs the recipe by default ([install the chart](../../docs/how-to/install.md)).

Opt out with `recipes.postgres.enabled: false`. The recipe `opentofu-states` requires it, so opt out of that one too.
[Recipes](../../docs/recipes.md) explains how entries of your values merge over the recipe's and how to copy it.

## Its declaration

The head of the procedure `postgres-logical-v2` and its capture action, abridged from the recipe file:

```yaml
procedureCatalog:
  sharedProcedures:
    postgres-logical-v2:
      subjectTypes:
        - {apiVersion: stores.example.com/v1, kind: PostgreSQLDatabase}
      runtimeRef: {kind: ClusterBackupRuntime, name: postgres-17}
      targetProfileRef: empty-compatible-postgres
      captureBindings:
        sourceReader: {from: subjectRef, grantRef: database-backup-reader, configRef: libpq-environment}
      artifacts:
        dump: {path: /point/database.dump}
        databaseMetadata: {path: /point/database.json}
      actions:
        capture:
          - bind: sourceReader
            exec: &psqlFile [psql, --no-psqlrc, --no-password, --quiet, --tuples-only, --no-align, --set=ON_ERROR_STOP=1, --file=/procedure/capture.sql]
            stdout: {artifact: dump}
            resources: &stepSize
              requests: {cpu: 100m, memory: 128Mi}
              limits: {memory: 512Mi}
```

The recipe file declares these entries of `procedureCatalog`:

| Entry | Kind | What it declares |
| --- | --- | --- |
| `postgres-17` | [ClusterBackupRuntime](../../docs/resources/clusterbackupruntime.v1alpha2.md) | The PostgreSQL image by digest with the SQL files at `/procedure` |
| `python-3` | ClusterBackupRuntime | The Python image by digest with `bootstrap.py` and `compare.py` at `/procedure` |
| `postgres-17-server` | ClusterBackupRuntime | The same PostgreSQL image without files: the restore target's server |
| `database-backup-reader` | [ClusterBackupGrant](../../docs/resources/clusterbackupgrant.v1alpha2.md) | The Secret `<database>-readonly`, the store's read-only login, which cannot change live data. The capture reads with it |
| `database-owner-writer` | ClusterBackupGrant | The Secret `<database>-owner`, the owner login, which only the `into` steps get, and only on their target |
| `libpq-environment` | [ClusterBindingFormat](../../docs/resources/clusterbindingformat.v1alpha2.md) | Maps a grant's keys to the variables libpq's tools read (`PGHOST`, `PGPORT`, `PGDATABASE`, `PGUSER`, `PGPASSWORD`, `PGSSLMODE`), so no step names a host or a password |
| `source-compatible-postgres` | [ClusterRecoveryService](../../docs/resources/clusterrecoveryservice.v1alpha2.md) | An empty server of the runtime `postgres-17-server` with a password generated per Restore, ready once `pg_isready` answers. Its outputs are the database's name and a writer and a reader connection |
| `empty-compatible-postgres` | [ClusterRecoveryTargetProfile](../../docs/resources/clusterrecoverytargetprofile.v1alpha2.md) | A private, encrypted target with that one service, whose outputs become the bindings `database`, `targetWriter` and `targetReader` of the restore and verify steps |
| `postgres-logical-v2` | [ClusterBackupProcedure](../../docs/resources/clusterbackupprocedure.v1alpha2.md) | The current procedure. Its artifacts are the dump and the database's metadata |
| `postgres-logical-v1` | ClusterBackupProcedure | The restore and verify steps for points of the first generation, which hold the archive alone |
| `postgres` | [BackupEnrollmentPolicy](../../docs/resources/backupenrollmentpolicy.v1alpha2.md) | That enrollment registers the databases of the kind as DataSets with `postgres-logical-v2` (`procedureRef`) |

Each runtime lists the recovery bundle as a second source, from which an offline replay takes its copy of the image.

Three keys of `postgres-logical-v2` let a person restore outside the restore test:

| Key | What it allows |
| --- | --- |
| `into` | Names the kinds of store a Restore with `mode: into` may write to |
| `intoBindings` | Names the owner login such a Restore writes with |
| `beside` | A Restore with `mode: beside` creates a new database of the subject's kind next to the live one, taking over the subject's `spec.instanceRef`, and restores into it with the `into` steps |

The enrollment policy decides which databases are backed up, and in which tier:

| Key of the policy | Recipe's value | Effect |
| --- | --- | --- |
| `defaultEnrollment` | `otherwise: enabled` | Every database of the kind is registered |
| `instanceAnnotation` | `yoink-backup.org/enrollment` | An annotation on a database chooses otherwise |
| `namespaceAnnotation` | `yoink-backup.org/postgres` | An annotation on a namespace chooses otherwise |
| `tierAssignment` | `otherwise: standard` | The tier, unless the annotation `yoink-backup.org/tier` names another |

Points an earlier generation of a procedure froze keep restoring with the current generation once the current one
declares the earlier generations replaced, as `postgres-logical-v2` does:

```yaml
procedureCatalog:
  sharedProcedures:
    postgres-logical-v2:
      replaces:
        # every older generation of this procedure a point froze; or {uid}, {uid, generation} or {digest}
        - {allEarlier: true, reason: "the dump is uncompressed now; pg_restore reads the earlier compressed archives alike"}
```

## Adapt it to your hosting

The recipe names a placeholder kind of store, `stores.example.com/v1 PostgreSQLDatabase`, and the Secret suffixes
`-readonly` and `-owner`. Replace them with the kind your hosting provisions PostgreSQL databases as and the names its
logins' Secrets have. Lists replace the recipe's whole, so give each one complete:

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

| What | Where |
| --- | --- |
| Keep or move the images' digests, and point their registries at your mirror of Docker Hub if you run one | `sharedRuntimes` |
| Choose the enrollment policy's annotations and default, or set the policy aside and create the DataSets yourself | `enrollmentPolicies.postgres`: `instanceAnnotation`, `namespaceAnnotation`, `defaultEnrollment` |
| Size the steps for your databases: the recipe's sizes were measured against a small dump | A step's `resources` |
| Change the SQL or the scripts | Change them here and copy them into the recipe file, or copy the recipe and its files under names of your own |

## Optional parallel restore

[parallel.values.yaml](./parallel.values.yaml) is a Helm values file for installations with room for a full
uncompressed custom archive in the private `/work` volume. It replaces only the `restore` list of
`postgres-logical-v2`, including the three bootstrap steps. The default streams the dump. The example fails if
the archive does not fit. The `into` action still uses one transaction.

Parallel `pg_restore` needs a seekable input. The example
stages the dump, runs two jobs for pre-data and data, then two for post-data. The second pass starts after all
table loads finish so a trigger on a partitioned parent cannot fire during a child's `COPY`. The final step
removes the staged archive before verification. If a step fails, the archive can remain until the workspace
is removed. Staging costs an extra write and read, so the two jobs may take longer than streaming.

## How it is tested

| Test | What it checks | Runs |
| --- | --- | --- |
| `tests/test_postgres_bootstrap.py`, `tests/test_postgres_compare.py` | The scripts' unit tests | Always |
| `recipe_test.go` | The recipe file embeds the SQL and Python files unchanged | Always |
| `parallel_test.go` | The parallel example preserves bootstrap, separates data and post-data, and passes the procedure schema and rules | Always |
| `procedure_test.go` | Both procedures step by step as their Jobs run them: each step in its runtime's image, as the step's user on a read-only root file system, against a source server and the recovery service's server | With `YOINK_PROCEDURE_IMAGES=1` |
| `e2e_test.go` | A real point, sealed and read back by the offline restore, replays with `yoink --offline replay` into the recovery service and into an existing server, including a parallel restore with a partition trigger | With `YOINK_PROCEDURE_IMAGES=1` |
| `tutorial_test.go` | Every YAML block of [Write a procedure](../../docs/write-a-procedure.md) is part of this recipe as it is | Always |
| `cluster_loss_test.go` | The [PostgreSQL cluster-loss exercise](../../docs/how-to/run-the-cluster-loss-exercise.md) | With `YOINK_KIND_LAB=1` |

```shell
pytest tests/test_postgres_bootstrap.py tests/test_postgres_compare.py
YOINK_PROCEDURE_IMAGES=1 go test -count=1 -v ./procedures/postgres/
```

The tests with images need a container engine (docker or podman). After you change a SQL or Python file, copy it into
the recipe file too.
