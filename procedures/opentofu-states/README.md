# OpenTofu states procedure

## Overview

`opentofu-states` backs up the OpenTofu states a GitLab project keeps (GitLab's HTTP state backend): every state's
latest version, with an index of their serials, sizes and SHA-256. Its restore test loads them into the schema of
OpenTofu's `pg` backend (`terraform_remote_state.states`) in an empty PostgreSQL server that runs isolated beside the
Restore, and checks every state's SHA-256 there. `values.yaml` holds the procedure as chart values; its capture runs in
the upstream Python image with `tofu_states.py`, its restore in the PostgreSQL procedure's runtime `postgres-17`.

Use it when your OpenTofu or Terraform states live in GitLab and you want them in your backups' points beside the
infrastructure they describe. Restoring a state for real stays a person's `tofu state push` of a state fetched from a
point.

## What it does

| Phase | Steps |
| --- | --- |
| capture | `tofu_states.py capture` writes the archive of the states with the binding's `GITLAB_TOKEN`; `load-sql` and `verify-sql` check it against its index and write the psql scripts of the restore |
| restore | `psql` runs the load script in the empty target |
| verify | `psql` runs the verify script, which fails unless the target holds exactly the point's states, each with its SHA-256 |

When replaying a point with an older frozen procedure, set `dbname` in both the writer and reader binding files to
the intended database. Earlier generations used the connection default in both steps, even when the replay named
another database with `--value database=...`.

Generating the load script uses temporary space in `/work` equal to the combined state payloads. The step removes
that file when it finishes. Verification reads the states one at a time and keeps their checksums in memory.

## Install

1. Install the PostgreSQL procedure (`procedures/postgres/values.yaml`): this procedure restores with its runtime
   `postgres-17`, its recovery service and its target profile `empty-compatible-postgres`.
2. Replace `stores.example.com/v1 GitLabProjectToken` with the kind your hosting keeps a project's `read_api` token as,
   and the parameter `source` with your GitLab's address and project.
3. Install the chart with both files before your own values:

```shell
helm upgrade --install yoink oci://ghcr.io/yoink-backup/charts/yoink --version <version> \
  --namespace yoink-system -f procedures/postgres/values.yaml -f procedures/opentofu-states/values.yaml -f <your values>
```

!!! note
    `values.yaml` embeds `tofu_states.py`; after you change it, copy it there too, and the chart's tests check that the
    copies are equal. Its unit tests are `tests/test_opentofu_states.py`; `procedure_test.go` loads and checks a point's
    scripts in a real PostgreSQL server with `YOINK_PROCEDURE_IMAGES=1`.
