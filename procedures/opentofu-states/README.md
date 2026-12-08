# OpenTofu states recipe

## Overview

The recipe `opentofu-states` backs up the OpenTofu states a GitLab project keeps (GitLab's HTTP state backend): every
state's latest version, with an index of their serials, sizes and SHA-256. Its restore test loads them into the
schema of OpenTofu's `pg` backend (`terraform_remote_state.states`) in an empty PostgreSQL server that runs isolated
beside the Restore, and checks every state's SHA-256 there. It is an example of the
[procedure](../../docs/procedures.md) mechanism and a starting point to change ([Recipes](../../docs/recipes.md)).

Its capture runs in the upstream Python image with `tofu_states.py`; its restore runs in the runtime `postgres-17` of
the recipe [`postgres`](../postgres/README.md), which it requires.

Use it when your OpenTofu or Terraform states live in GitLab and you want them in your backups' points beside the
infrastructure they describe.

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/opentofu-states.yaml`](../../deploy/charts/yoink/recipes/opentofu-states.yaml) |
| The script of the runtime `opentofu-states` | [`tofu_states.py`](./tofu_states.py) |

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

## Its resources

1. **Runtime** `opentofu-states` ([ClusterBackupRuntime](../../docs/resources/clusterbackupruntime.v1alpha2.md)): the
   Python image by digest with `tofu_states.py` at `/procedure`, in which the capture steps run.
2. **Grant** `gitlab-api-token` ([ClusterBackupGrant](../../docs/resources/clusterbackupgrant.v1alpha2.md)): the key
   `token` of the Secret `<subject>-gitlab-token`, a project token with the scope `read_api`, which lists and reads the
   states and changes nothing.
3. **Binding format** `gitlab-api-token` ([ClusterBindingFormat](../../docs/resources/clusterbindingformat.v1alpha2.md)):
   hands that key to the capture as `GITLAB_TOKEN`.
4. **Procedure** `opentofu-states-v1`
   ([ClusterBackupProcedure](../../docs/resources/clusterbackupprocedure.v1alpha2.md)): its capture binding
   `stateReader` joins the grant and the format; its parameter `source` holds `capture`'s arguments (`--url`,
   `--project` and optionally `--exclude`); its artifacts are the states' archive and the load and verify scripts,
   made from the archive at capture, so that a restore runs nothing but `psql`. Its restore and verify steps name the
   runtime `postgres-17` and bind `targetWriter` and `targetReader` of the target profile `empty-compatible-postgres`,
   both from the recipe `postgres`.

## Customise it

Replace the placeholder kind `stores.example.com/v1 GitLabProjectToken` with the kind your hosting keeps a project's
`read_api` token as, the Secret suffix `-gitlab-token` with its Secret's, and the parameter `source` with your
GitLab's address and project:

```yaml
procedureCatalog:
  sharedProcedures:
    opentofu-states-v1:
      subjectTypes: [{apiVersion: <group>/<version>, kind: <kind>}]
      parameters:
        source: [--url, https://<gitlab host>, --project, <group>/<project>]
  sharedGrants:
    gitlab-api-token:
      subjects:
        - apiVersion: <group>/<version>
          kind: <kind>
          secret: {nameFrom: metadata.name, suffix: <suffix of the token's Secret>}
          keys: [token]
```

The parameter `source` belongs to the procedure, so every DataSet of it captures that one project. For another
project, add a procedure of another name with its own `source`.

## Restore into the live project

`tofu_states.py` also writes a point's states back into a live project. No action of the recipe runs these
subcommands: they are there for a procedure, an extra action or a switchover action of your own that restores into the
live project. All three take `capture`'s `--url`, `--project` and `--exclude` and a `GITLAB_TOKEN`; `push` and
`verify-live` read a point's `states` archive from standard input, and `push` needs a token that may change the
project's states (capture's stays `read_api`):

| Subcommand | What it does |
| --- | --- |
| `push [--outputs <directory>] [--scratch <directory>] [--files-lost]` | reads each state's live version, locks every state it writes through GitLab's state lock, printing the lock IDs to standard error for a force-unlock after a killed step, and pushes the point's bytes as captured: a state the project lacks or holds at a lower serial of the same lineage. It skips one the project holds at a higher serial (the higher serial wins) or at the same serial with the same bytes, and fails before it writes anything on the same serial with other bytes, another lineage or another's lock, naming every such state. It unlocks every lock at the end and writes `pushed` and `skipped`, the counts, and `pushed-states` and `skipped-states`, JSON lists of names, into the outputs directory, or one JSON object to standard output. With `--files-lost` a state the project lists but whose file GitLab cannot read (it answers 500) counts as absent and is pushed, as a switchover that restored the GitLab database into a new object store lists the point's states without their files: under its lock it first deletes such a state's lost version at the point's serial, since GitLab holds one version per serial; without it such a state fails the push before any write |
| `empty [--baseline <state>...] [--point]` | fails, naming every such state, when the project lists a state beyond the baseline (the states the target's own deploy made, none by default) and the excluded ones, also one that holds no version yet; with `--point` (the point's archive on standard input) a state the point holds counts as known too, as a switchover that restored the GitLab database first lists the point's states before their files exist; it reads and writes no state, so it needs only `read_api` |
| `verify-live [--pushed <file>]` | fails, naming every such state, unless the project holds each of the point's states with its SHA-256, or at a higher serial of the same lineage; a state that `--pushed` (push's `pushed-states`) names must hold the point's SHA-256 |

## Install

The chart installs the recipe by default, with the recipe `postgres`, which it requires. Opt out with
`recipes.opentofu-states.enabled: false`. See [Recipes](../../docs/recipes.md) for how entries of your values merge
over the recipe's and how to copy it.

!!! note
    The recipe file embeds `tofu_states.py`; after you change it, copy it there too, and `recipe_test.go` checks that
    the copies are equal. Its unit tests are `tests/test_opentofu_states.py`; `procedure_test.go` loads and checks a
    point's scripts in a real PostgreSQL server with `YOINK_PROCEDURE_IMAGES=1`.
