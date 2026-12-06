# OpenTofu states procedure

## Overview

`opentofu-states` backs up the OpenTofu states a GitLab project keeps (GitLab's HTTP state backend): every state's
latest version, with an index of their serials, sizes and SHA-256. Its restore test loads them into the schema of
OpenTofu's `pg` backend (`terraform_remote_state.states`) in an empty PostgreSQL server that runs isolated beside the
Restore, and checks every state's SHA-256 there. `values.yaml` holds the procedure as chart values; its capture runs in
the upstream Python image with `tofu_states.py`, its restore in the PostgreSQL procedure's runtime `postgres-17`.

Use it when your OpenTofu or Terraform states live in GitLab and you want them in your backups' points beside the
infrastructure they describe. For a restore into the live project, `tofu_states.py` has `push` and `verify-live`; the
Restore mode that runs them comes separately.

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

## Restore into the live project

All three take `capture`'s `--url`, `--project` and `--exclude` and a `GITLAB_TOKEN`; `push` and `verify-live` read a
point's `states` archive from standard input, and `push` needs a token that may change the project's states (capture's
stays `read_api`):

| Subcommand | What it does |
| --- | --- |
| `push [--outputs <directory>] [--scratch <directory>] [--files-lost]` | reads each state's live version, locks every state it writes through GitLab's state lock, printing the lock IDs to standard error for a force-unlock after a killed step, and pushes the point's bytes as captured: a state the project lacks or holds at a lower serial of the same lineage. It skips one the project holds at a higher serial (the higher serial wins) or at the same serial with the same bytes, and fails before it writes anything on the same serial with other bytes, another lineage or another's lock, naming every such state. It unlocks every lock at the end and writes `pushed` and `skipped`, the counts, and `pushed-states` and `skipped-states`, JSON lists of names, into the outputs directory, or one JSON object to standard output. With `--files-lost` a state the project lists but whose file GitLab cannot read (it answers 500) counts as absent and is pushed, as a switchover that restored the GitLab database into a new object store lists the point's states without their files: under its lock it first deletes such a state's lost version at the point's serial, since GitLab holds one version per serial; without it such a state fails the push before any write |
| `empty [--baseline <state>...] [--point]` | fails, naming every such state, when the project lists a state beyond the baseline (the states the target's own deploy made, none by default) and the excluded ones, also one that holds no version yet; with `--point` (the point's archive on standard input) a state the point holds counts as known too, as a switchover that restored the GitLab database first lists the point's states before their files exist; it reads and writes no state, so it needs only `read_api` |
| `verify-live [--pushed <file>]` | fails, naming every such state, unless the project holds each of the point's states with its SHA-256, or at a higher serial of the same lineage; a state that `--pushed` (push's `pushed-states`) names must hold the point's SHA-256 |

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
