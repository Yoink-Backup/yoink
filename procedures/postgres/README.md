# PostgreSQL procedure

## Overview

`postgres-logical` backs up one PostgreSQL database with `pg_dump`, restores it into an empty PostgreSQL server that
runs isolated beside the Restore, and verifies the copy before the run counts as a success. `values.yaml` holds the
procedure as chart values; this directory's `Dockerfile` builds its runtime image, which the project publishes as
`ghcr.io/yoink-backup/yoink-postgres17-runtime`.

Use it when your hosting provisions PostgreSQL databases as a custom resource with a read-only login Secret. For other
data, write a procedure of your own on the same pattern (docs/concepts.md "Procedures").

## What it does

| Phase | Steps |
| --- | --- |
| capture | `postgres_snapshot.py capture` writes the database's roles, owner and extensions as metadata beside a custom-format `pg_dump`; `pg_restore --list` checks the archive |
| restore | `postgres_snapshot.py bootstrap` creates the captured roles, owner and extensions in the empty target, then `pg_restore` |
| verify | a `pg_dump` of the copy, `compare_relations.py` (every relation's row count against the archive's) and `postgres_snapshot.py verify` |
| into | on a person's request only: the final point into another existing, empty store, as its owner |

No captured name ever reaches SQL text: the scripts pass names to `psql` as variables, which the server quotes.

## Install

1. Pin the runtime image's digest in `procedureCatalog.sharedRuntimes` of `values.yaml`, for both runtimes (`postgres-client` and `postgres-17-server` run the same image).
2. Replace `stores.example.com/v1 PostgreSQLDatabase` with your hosting's PostgreSQL kind, and the Secret suffixes
   `-readonly` and `-owner` with its logins' Secret names.
3. Install the chart with this file before your own values:

```shell
helm upgrade --install yoink oci://ghcr.io/yoink-backup/charts/yoink --version <version> \
  --namespace yoink-system -f procedures/postgres/values.yaml -f <your values>
```

!!! note
    The image's build runs `postgres17_smoke.py`, which exercises the scripts against a real server and the image as the
    recovery service's server. The scripts' unit tests are `tests/test_postgres_snapshot.py` and
    `tests/test_compare_relations.py`.
