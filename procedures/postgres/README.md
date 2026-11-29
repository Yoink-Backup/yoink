# PostgreSQL procedure

## Overview

`postgres-logical` backs up one PostgreSQL database with `pg_dump`, restores it into an empty PostgreSQL server that
runs isolated beside the Restore, and verifies the copy before the run counts as a success. `values.yaml` holds the
procedure as chart values. Its steps run in the upstream PostgreSQL image, with the upstream Python image's `/usr/local`
copied beside it at `/opt/python` (the runtime's `tools`) and the procedure's scripts mounted at `/procedure` (its
`files`); Yoink builds no image for it.

Use it when your hosting provisions PostgreSQL databases as a custom resource with a read-only login Secret. For other
data, write a procedure of your own on the same pattern (docs/concepts.md "Procedures").

## What it does

| Phase | Steps |
| --- | --- |
| capture | `postgres_snapshot.py capture` writes the database's roles, owner and extensions as metadata beside a custom-format `pg_dump`; `pg_restore --list` checks the archive |
| restore | `postgres_snapshot.py bootstrap` creates the captured roles, owner and extensions in the empty target, then `pg_restore` |
| verify | a `pg_dump` of the copy, `compare_relations.py` (relations, extensions and privileges, each ACL entry's grants in any order, against the archive's) and `postgres_snapshot.py verify` |
| into | on a person's request only: the final point into another existing, empty store, as its owner; `compare_relations.py --contents` then checks its relations, every table's rows and every sequence's value against the point and reports how many matched |

No captured name ever reaches SQL text: the scripts pass names to `psql` as variables, which the server quotes.

## Install

1. Keep or move the images' digests in `procedureCatalog.sharedRuntimes` of `values.yaml`, and point their registries at
   your mirror of Docker Hub if you run one. Move the PostgreSQL and Python images together: both must be builds of the
   same Debian release, since the copied Python runs on the PostgreSQL image's C library.
2. Replace `stores.example.com/v1 PostgreSQLDatabase` with your hosting's PostgreSQL kind, and the Secret suffixes
   `-readonly` and `-owner` with its logins' Secret names.
3. Install the chart with this file before your own values:

```shell
helm upgrade --install yoink oci://ghcr.io/yoink-backup/charts/yoink --version <version> \
  --namespace yoink-system -f procedures/postgres/values.yaml -f <your values>
```

!!! note
    `procedure_test.go` runs `postgres17_smoke.py` in the two images, composed as a step's Job composes them, and
    exercises the scripts against a real server and the PostgreSQL image as the recovery service's server; it runs with
    `YOINK_PROCEDURE_IMAGES=1` and a docker-compatible CLI. The scripts' unit tests are `tests/test_postgres_snapshot.py`
    and `tests/test_compare_relations.py`. `values.yaml` embeds the scripts; after you change one, copy it there too,
    and the chart's tests check that the copies are equal.
