# OpenTofu states recipe

## Overview

The recipe `opentofu-states` backs up the OpenTofu states a GitLab project keeps (GitLab's HTTP state backend): every
state's latest version, with an index of their serials, sizes and SHA-256. Use it when your OpenTofu or Terraform
states live in GitLab and you want them in your backups' points beside the infrastructure they describe.

It is an example of the [procedure](../../docs/procedures.md) mechanism and a starting point to change
([Recipes](../../docs/recipes.md)). It requires the recipe [`postgres`](../postgres/README.md), in whose runtime
`postgres-17` its restore runs.

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/opentofu-states.yaml`](../../deploy/charts/yoink/recipes/opentofu-states.yaml) |
| The script of the runtime `opentofu-states` | [`tofu_states.py`](./tofu_states.py) |

## What it does

The restore test loads the states into the schema of OpenTofu's `pg` backend (`terraform_remote_state.states`) in an
empty PostgreSQL server that runs isolated beside the Restore, and checks every state's SHA-256 there.

| Phase | Step | Runs in | What it does |
| --- | --- | --- | --- |
| capture | `tofu_states.py capture` | The upstream Python image | Writes the archive of the states with the binding's `GITLAB_TOKEN` |
| | `tofu_states.py load-sql`, `verify-sql` | The upstream Python image | Check the archive against its index and write the psql scripts of the restore |
| restore | `psql` | `postgres-17` | Runs the load script in the empty target |
| verify | `psql` | `postgres-17` | Runs the verify script, which fails unless the target holds exactly the point's states, each with its SHA-256 |

The scripts are made from the archive at capture, so that a restore runs nothing but `psql`.

- Generating the load script uses temporary space in `/work` equal to the combined state payloads. The step removes
  that file when it finishes.
- Verification reads the states one at a time and keeps their checksums in memory.

!!! note
    When you replay a point with an older frozen procedure, set `dbname` in both the writer and reader binding files
    to the intended database. Earlier generations used the connection default in both steps, even when the replay
    named another database with `--value database=...`.

## Install

The chart installs the recipe by default, with the recipe `postgres`, so installing the chart installs it:

```shell
helm upgrade --install yoink oci://ghcr.io/yoink-backup/charts/yoink --version 0.0.0-main.g<short commit> \
  --namespace yoink-system --create-namespace --values <your-values.yaml>
```

Opt out with `recipes.opentofu-states.enabled: false`. [Recipes](../../docs/recipes.md) explains how entries of your
values merge over the recipe's and how to copy it.

## Its declaration

The head of the procedure `opentofu-states-v1` and its capture action, from the recipe file (comments left out):

```yaml
procedureCatalog:
  sharedProcedures:
    opentofu-states-v1:
      subjectTypes:
        - {apiVersion: stores.example.com/v1, kind: GitLabProjectToken}
      runtimeRef: {kind: ClusterBackupRuntime, name: opentofu-states}
      targetProfileRef: empty-compatible-postgres
      captureBindings:
        stateReader: {from: subjectRef, grantRef: gitlab-api-token, configRef: gitlab-api-token}
      artifacts:
        states: {path: /point/states.tar}
        loadScript: {path: /point/load.sql}
        verifyScript: {path: /point/verify.sql}
      parameters:
        source: [--url, https://gitlab.example.com, --project, group/project]
      actions:
        capture:
          - bind: stateReader
            exec: [python3, /procedure/tofu_states.py, capture, '$(parameters.source[*])']
            stdout: {artifact: states}
          - exec: [python3, /procedure/tofu_states.py, load-sql, --scratch, /work]
            stdin: {artifact: states}
            stdout: {artifact: loadScript}
          - exec: [python3, /procedure/tofu_states.py, verify-sql]
            stdin: {artifact: states}
            stdout: {artifact: verifyScript}
```

The recipe file declares these entries of `procedureCatalog`:

| Entry | Kind | What it declares |
| --- | --- | --- |
| `opentofu-states` | [ClusterBackupRuntime](../../docs/resources/clusterbackupruntime.v1alpha2.md) | The Python image by digest with `tofu_states.py` at `/procedure`, in which the capture steps run |
| `gitlab-api-token` | [ClusterBackupGrant](../../docs/resources/clusterbackupgrant.v1alpha2.md) | The key `token` of the Secret `<subject>-gitlab-token`: a project token with the scope `read_api`, which lists and reads the states and changes nothing |
| `gitlab-api-token` | [ClusterBindingFormat](../../docs/resources/clusterbindingformat.v1alpha2.md) | Hands that key to the capture as `GITLAB_TOKEN` |
| `opentofu-states-v1` | [ClusterBackupProcedure](../../docs/resources/clusterbackupprocedure.v1alpha2.md) | The procedure above. Its parameter `source` holds `capture`'s arguments: `--url`, `--project` and optionally `--exclude` |

The restore and verify steps name the runtime `postgres-17` and bind `targetWriter` and `targetReader` of the target
profile `empty-compatible-postgres`, both from the recipe `postgres`.

## Adapt it to your hosting

Replace these three:

| Placeholder | Replace with |
| --- | --- |
| The kind `stores.example.com/v1 GitLabProjectToken` | The kind your hosting keeps a project's `read_api` token as |
| The Secret suffix `-gitlab-token` | Its Secret's suffix |
| The parameter `source` | Your GitLab's address and project |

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

## How it is tested

| Test | What it checks | Runs |
| --- | --- | --- |
| `tests/test_opentofu_states.py` | The script's unit tests | Always |
| `recipe_test.go` | The recipe file embeds `tofu_states.py` unchanged | Always |
| `procedure_test.go` | Loads and checks a point's scripts in a real PostgreSQL server | With `YOINK_PROCEDURE_IMAGES=1` |
| `e2e_test.go` | A real point, captured from a stand-in for GitLab, sealed and read back by the offline restore, replays with `yoink --offline replay` into the recovery service | With `YOINK_PROCEDURE_IMAGES=1` |

```shell
pytest tests/test_opentofu_states.py
YOINK_PROCEDURE_IMAGES=1 go test -count=1 -v ./procedures/opentofu-states/
```

The tests with images need a container engine (docker or podman). After you change the script, copy it into the
recipe file too.

## Restore into the live project

`tofu_states.py` also writes a point's states back into a live project. No action of the recipe runs these
subcommands: they are there for a procedure, an extra action or a switchover action of your own.

All three take `capture`'s `--url`, `--project` and `--exclude` and a `GITLAB_TOKEN`. `push` and `verify-live` read a
point's `states` archive from standard input.

| Subcommand | Token | What it does |
| --- | --- | --- |
| `push [--outputs <directory>] [--scratch <directory>] [--files-lost]` | One that may change the project's states | Pushes the point's states, as captured, under GitLab's state lock |
| `empty [--baseline <state>...] [--point]` | `read_api` | Fails, naming every such state, when the project lists a state beyond the baseline and the excluded ones. It reads and writes no state |
| `verify-live [--pushed <file>]` | `read_api` | Fails, naming every such state, unless the project holds each of the point's states with its SHA-256, or at a higher serial of the same lineage. A state that `--pushed` (push's `pushed-states`) names must hold the point's SHA-256 |

### What push does with each state

`push` reads each state's live version first and decides:

| The project holds the state | Push |
| --- | --- |
| Not at all, or at a lower serial of the same lineage | Pushes the point's bytes |
| At a higher serial | Skips it: the higher serial wins |
| At the same serial with the same bytes | Skips it |
| At the same serial with other bytes, in another lineage, or under another's lock | Fails before it writes anything, naming every such state |

1. It locks every state it writes through GitLab's state lock and prints the lock IDs to standard error, for a
   force-unlock after a killed step.
2. It pushes the states.
3. It unlocks every lock.
4. It writes `pushed` and `skipped`, the counts, and `pushed-states` and `skipped-states`, JSON lists of names, into
   the outputs directory, or one JSON object to standard output.

### After a switchover restored the GitLab database

A switchover that restored the GitLab database into a new object store lists the point's states without their files.
Two options cover that:

| Option | Effect |
| --- | --- |
| `push --files-lost` | A state the project lists but whose file GitLab cannot read (it answers 500) counts as absent and is pushed. Under its lock, push first deletes such a state's lost version at the point's serial, since GitLab holds one version per serial. Without the option such a state fails the push before any write |
| `empty --point` | With the point's archive on standard input, a state the point holds counts as known too |

For `empty`, the baseline is the states the target's own deploy made, none by default. A listed state that holds no
version yet counts as a state too.
