# Write a procedure

## Overview

This tutorial shows a procedure piece by piece: the declarations by which Yoink! backs up one PostgreSQL database with
`pg_dump`, restores it into an empty server and verifies the copy. Every snippet is taken from the
[postgres recipe](../deploy/charts/yoink/recipes/postgres.yaml); the procedure shown is `postgres-logical-v1`, the
simpler of the recipe's two, with the file's YAML aliases written out and the steps' `resources` left out. A test
fails when a snippet differs from that file.

Use the tutorial as the pattern for your own store: the paragraphs that begin "For your store" name what you replace.
Read [Procedures](procedures.md) for what a procedure is, and work through the [quickstart](quickstart.md) first if
you want a cluster to try the result on.

You write a procedure as chart values under `procedureCatalog`. The chart renders them as the resources the
[procedures](procedures.md#what-a-procedure-declares) page lists. You write the same keys whatever your store is.

## 1. Declare the runtime

A runtime is the image a step runs in: an upstream image, such as the store's own, pinned by digest, with the files
your steps need. Here it is the PostgreSQL image, which holds `pg_dump`, `pg_restore` and `psql`, with one SQL file mounted at
`/procedure`.

```yaml
procedureCatalog:
  sharedRuntimes:
    postgres-17:
      image:
        platform: linux/amd64
        digest: sha256:e711be2c7ff64c9eb8883fc87571621be6caa2f943d825a49e5d20ac5b0221d7
        sources:
          - registry: docker.io/library/postgres
          - recoveryBundle: true
      files:
        mountPath: /procedure
        items:
          empty.sql: |
            -- Check for relations outside the system schemas before writing to a restore target.
            DO $$
            BEGIN
              IF EXISTS (SELECT FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
                         WHERE n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_toast%'
                           AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f')) THEN
                RAISE EXCEPTION 'the target database contains relations; select an empty database for the restore';
              END IF;
            END
            $$;
```

`sources` says where the image comes from: its registry, and the recovery bundle, from which an offline restore
takes its copy. The files go under `files.items`, each as a key with the file's text; this procedure needs
`empty.sql`, whose check fails when the restore target already holds relations (the recipe's runtime carries its other
procedure's SQL files too).

For your store, replace the digest and registry with your tool's upstream image and the items with your scripts.

The recipe declares two more runtimes in `sharedRuntimes`: `postgres-17-server`, the same image without
files, which the recovery service below runs with the image's own entrypoint, and `python-3`, the upstream Python image with
the procedure's `compare.py` at `/procedure`, which the last verify step runs in. Declare each image your steps or
services name as a runtime of its own, as above.

## 2. Give the steps the store's credential

A step never names a Secret. A grant declares, per kind of store, which Secret holds the credential and which keys a
step receives. A binding format turns those keys into the variables your tool reads.

```yaml
procedureCatalog:
  sharedGrants:
    database-backup-reader:
      subjects:
        - apiVersion: stores.example.com/v1
          kind: PostgreSQLDatabase
          secret: {nameFrom: metadata.name, suffix: -readonly}
          keys: [host, port, dbname, username, password, sslmode]
  sharedBindingFormats:
    libpq-environment:
      env: {PGHOST: host, PGPORT: port, PGDATABASE: dbname, PGUSER: username, PGPASSWORD: password, PGSSLMODE: sslmode}
```

The grant names the Secret called after the database with the suffix `-readonly`, which holds the store's read-only
login: a login that cannot change live data. The format hands the Secret's keys to the steps as the variables libpq's
tools read.

For your store, replace the kind with the one your hosting provisions, the Secret's name with its read-only
credential's, and the variables with those your tool reads.

## 3. Declare what a restore runs against

A restore test never touches the live store. It restores into a recovery service: one Pod that can reach nothing,
started for the one Restore and removed after it. Here the service is an empty PostgreSQL server from the same
upstream image, with a password generated per Restore.

```yaml
procedureCatalog:
  sharedRecoveryServices:
    source-compatible-postgres:
      runtimeRef: {kind: ClusterBackupRuntime, name: postgres-17-server}
      port: 5432
      dataPath: /var/lib/postgresql/data
      writablePaths: [/var/run/postgresql, /tmp]
      credentials: [password]
      env:
        POSTGRES_USER: restore
        POSTGRES_PASSWORD: $(credentials.password)
        POSTGRES_DB: restored
        PGDATA: /var/lib/postgresql/data/pgdata
      readiness:
        exec: [pg_isready, --host=127.0.0.1, --port=5432, --username=restore, --dbname=restored]
        timeout: 5m
      outputs:
        database: {value: restored}
        writerConnection:
          binding: {host: $(service.host), port: "5432", dbname: restored, username: restore, password: $(credentials.password), sslmode: disable}
        readerConnection:
          binding: {host: $(service.host), port: "5432", dbname: restored, username: restore, password: $(credentials.password), sslmode: disable}
```

The service's `outputs` are what it offers the steps: a value and two connections. A target profile names the
services of a restore and binds their outputs to the names the steps use.

```yaml
procedureCatalog:
  sharedTargetProfiles:
    empty-compatible-postgres:
      isolation: private
      storage: {encryption: required, lifetime: request}
      services:
        postgres: {imageRef: source-compatible-postgres}
      bindings:
        database: {from: postgres.database}
        targetWriter: {from: postgres.writerConnection, configRef: libpq-environment}
        targetReader: {from: postgres.readerConnection, configRef: libpq-environment}
```

For your store, declare the service that can hold a copy of it: its upstream server image, how to tell that it is
ready, and the connection it offers.

## 4. Declare the procedure

The procedure names the kind of store it backs up, its default runtime, its target profile, the binding its capture
steps read the store through, and the files a point holds.

```yaml
procedureCatalog:
  sharedProcedures:
    postgres-logical-v1:
      subjectTypes:
        - {apiVersion: stores.example.com/v1, kind: PostgreSQLDatabase}
      runtimeRef: {kind: ClusterBackupRuntime, name: postgres-17}
      targetProfileRef: empty-compatible-postgres
      captureBindings:
        sourceReader: {from: subjectRef, grantRef: database-backup-reader, configRef: libpq-environment}
      artifacts:
        dump: {path: /point/database.dump}
```

`sourceReader` joins the parts of section 2: the credential the grant gives for the DataSet's store, in the format's
variables. An artifact is a file of the point, below `/point`. Steps hand each other working files below `/work`.

!!! note
    An artifact a capture step writes on its standard output streams into the seal while the step writes it, and a
    restore or verify step reads it on its standard input while the fetch reads it from the repository: no volume
    holds it, however large it is. A file a step writes into `/point` itself, as `capture.sql` writes the database's
    metadata, lies whole on the run's volume, so keep such files small.

## 5. Capture

The capture steps write the point. Each step is one command, `exec`, in the procedure's runtime unless the step names
its own (section 7).

```yaml
procedureCatalog:
  sharedProcedures:
    postgres-logical-v1:
      actions:
        capture:
          - bind: sourceReader
            exec: [pg_dump, --no-password, --format=custom, --compress=0]
            stdout: {artifact: dump}
```

The step runs `pg_dump` with the store's read-only login (`bind: sourceReader`), and the step's standard output
becomes the artifact `dump`. A capture step reads no artifact: the restore and verify steps read artifacts on their
standard input.

!!! warning
    Write the point uncompressed, as `--compress=0` does here. The platform compresses each chunk itself, and a
    compressed file shares no chunk with the next point ([Concepts](concepts.md#how-a-backup-is-made)).

## 6. Restore

The restore steps run against the target profile's services. `bind: targetWriter` gives a step the service's
writer connection, and `$(target.database)` is the profile's binding `database`.

```yaml
procedureCatalog:
  sharedProcedures:
    postgres-logical-v1:
      actions:
        restore:
          - bind: targetWriter
            exec: [psql, --no-psqlrc, --no-password, --quiet, --set=ON_ERROR_STOP=1, '--dbname=$(target.database)', --file=/procedure/empty.sql]
          - bind: targetWriter
            stdin: {artifact: dump}
            exec: [pg_restore, --no-password, --exit-on-error, '--dbname=$(target.database)']
```

The first step runs the runtime's `empty.sql`, which raises an error in a target that already holds relations. The
second step passes the point's dump to `pg_restore` on standard input.

## 7. Verify

A restore succeeds only when the verify steps pass. They compare the copy with the point: here the schema of the
restored database with the schema in the dump.

```yaml
procedureCatalog:
  sharedProcedures:
    postgres-logical-v1:
      actions:
        verify:
          - bind: targetReader
            exec: [pg_dump, --no-password, '--dbname=$(target.database)', --format=custom, --compress=0]
            stdout: {discard: true}
          - stdin: {artifact: dump, partial: true}
            exec: [pg_restore, --schema-only, --list]
            stdout: {file: /work/point.list}
          - stdin: {artifact: dump, partial: true}
            exec: [pg_restore, --schema-only, --file=/work/point.sql]
          - bind: targetReader
            exec: [pg_dump, --no-password, '--dbname=$(target.database)', --schema-only, --format=custom, --file=/work/target.dump]
          - exec: [pg_restore, --schema-only, --list, /work/target.dump]
            stdout: {file: /work/target.list}
          - exec: [pg_restore, --schema-only, --file=/work/target.sql, /work/target.dump]
          - runtimeRef: {kind: ClusterBackupRuntime, name: python-3}
            exec: [python3, /procedure/compare.py, verify, --point-list=/work/point.list, --target-list=/work/target.list,
              --point-schema=/work/point.sql, --target-schema=/work/target.sql]
```

The first step reads the whole restored database, so unreadable data fails the restore. The next five write the
tables of contents and the schemas of the point and of the copy to `/work`. The two that read the dump take only its
table of contents, which `partial: true` allows: a step that ends before it has read all of its input fails
otherwise. The last step runs in another runtime, the upstream Python image with the procedure's `compare.py`, and
fails when the point's and the copy's tables of contents or schemas differ. A step names its own `runtimeRef`
whenever it needs another image than the procedure's.

For your store, decide what proves a copy: a checksum of every object, a count of rows, a comparison of schemas.
Write it as a step that fails when the copy differs from the point.

## 8. Enroll the stores

Under an enrollment policy, enrollment registers the stores of a kind as DataSets with your procedure.

```yaml
procedureCatalog:
  enrollmentPolicies:
    postgres:
      subjects:
        - {apiVersion: stores.example.com/v1, kind: PostgreSQLDatabase, bindingRef: postgres-connection}
      procedureRef: {kind: ClusterBackupProcedure, name: postgres-logical-v2}
      instanceAnnotation: {key: yoink-backup.org/enrollment, values: [enabled, disabled]}
      namespaceAnnotation: {key: yoink-backup.org/postgres, values: [enabled]}
      defaultEnrollment:
        otherwise: enabled
      tierAssignment:
        otherwise: standard
```

`procedureRef` names the procedure every selected store gets; name yours there. `tierAssignment` sets the
tier of a store for which no annotation chooses one: `standard` here, one of your `BackupTier`s.

## 9. Install and try it

Install the chart as the [quickstart](quickstart.md#install-the-chart) describes, with your procedure's values file
before your other values:

```shell
helm upgrade --install yoink oci://ghcr.io/yoink-backup/charts/yoink --version <version> \
  --namespace yoink-system -f <your procedure's values.yaml> -f <your values>
```

Then take a backup of an enrolled store and run a restore test of it:

```shell
yoink backup <namespace>/<data set> --cluster <cluster> --reason "first backup"
yoink restore <namespace>/<data set> --cluster <cluster> --mode drill --request-name first-test --reason "first restore test"
kubectl -n <namespace> get restore first-test -o yaml
```

The Restore's `status.isolation` shows each isolation check of its target.

## 10. Test the procedure

Test the steps without a cluster, as `procedures/postgres/procedure_test.go` does: the test runs each step in the
step's runtime's image, as the step's user on a read-only root file system, against a source server and the recovery
service's server. Keep such a test beside your procedure, so that a new image digest is tested before a backup
uses it.

## Further reading

- [Procedures](procedures.md): what a procedure declares and the ones this repository ships
- [PostgreSQL procedure](../procedures/postgres/README.md): the full procedure, with `postgres-logical-v2`
- [BackupProcedure](resources/backupprocedure.v1alpha2.md): every field of a procedure
- [Coordinate procedure runs](reference/procedure-runs.md): how the coordinator runs the steps
