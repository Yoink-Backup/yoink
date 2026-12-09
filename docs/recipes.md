# Recipes

## Overview

A recipe is an example of the [procedure](procedures.md) mechanism: ready-made declarations for one kind of store or
one tool a switchover drives, which you take as a starting point and change to fit your hosting. Nothing of Yoink!
relies on a recipe. The program knows none of them; it reads the resources the chart renders from them exactly as it
reads the ones you write, so a recipe has no standing that your own procedure lacks.

Each recipe is a fragment of the chart's values, `deploy/charts/yoink/recipes/<name>.yaml`: entries of the sections
of `procedureCatalog`, and optionally `requires`, the recipes whose entries it uses. The scripts, SQL files and policy
documents its runtimes declare are kept in the recipe's directory below `procedures/` with their tests; the recipe
file embeds copies of them, and a test fails when a copy differs.

## Recipes in this repository

| Recipe | Declares | Requires | Definition |
| --- | --- | --- | --- |
| [`postgres`](../procedures/postgres/README.md) | The procedures `postgres-logical-v2` and `postgres-logical-v1`: one PostgreSQL database with `pg_dump`, restored and verified in an isolated server; their runtimes, grants, binding format, recovery service, target profile and enrollment policy | | [postgres.yaml](../deploy/charts/yoink/recipes/postgres.yaml) |
| [`object-sets`](../procedures/object-sets/README.md) | The procedure `object-set-v1`: the exact current object versions of a versioned S3 bucket as one archive, restore-tested in a private S3 store; its runtimes, grants, binding format, recovery service and target profile | | [object-sets.yaml](../deploy/charts/yoink/recipes/object-sets.yaml) |
| [`opentofu-states`](../procedures/opentofu-states/README.md) | The procedure `opentofu-states-v1`: the OpenTofu states a GitLab project keeps, restored into an isolated PostgreSQL server | `postgres` | [opentofu-states.yaml](../deploy/charts/yoink/recipes/opentofu-states.yaml) |
| [`kubernetes-api`](../procedures/kubernetes-api/README.md) | The binding format `kubernetes-api`, through which a step signs in to a Kubernetes API server | | [kubernetes-api.yaml](../deploy/charts/yoink/recipes/kubernetes-api.yaml) |
| [`cluster-state`](../procedures/cluster-state/README.md) | The procedure `cluster-state-v1`: every Kubernetes object of the cluster as one point, tested in a throwaway API server | `kubernetes-api` | [cluster-state.yaml](../deploy/charts/yoink/recipes/cluster-state.yaml) |
| [`switchover-kubernetes`](../procedures/switchover/kubernetes/README.md) | The switchover actions `wait-rollouts`, `wait-condition`, `apply-manifest` and `smoke-http` | `kubernetes-api` | [switchover-kubernetes.yaml](../deploy/charts/yoink/recipes/switchover-kubernetes.yaml) |
| [`switchover-argo-cd`](../procedures/switchover/argo-cd/README.md) | The switchover actions `argo-await-synced`, `argo-sync`, `argo-diff-gate` and `argo-register-cluster` | `kubernetes-api` | [switchover-argo-cd.yaml](../deploy/charts/yoink/recipes/switchover-argo-cd.yaml) |
| [`switchover-crossplane`](../procedures/switchover/crossplane/README.md) | The switchover actions `crossplane-await-ready`, `crossplane-external-names` and `crossplane-observe-check` | `kubernetes-api` | [switchover-crossplane.yaml](../deploy/charts/yoink/recipes/switchover-crossplane.yaml) |
| [`switchover-flux`](../procedures/switchover/flux/README.md) | The switchover actions `flux-await-ready` and `flux-diff-gate` | `kubernetes-api` | [switchover-flux.yaml](../deploy/charts/yoink/recipes/switchover-flux.yaml) |
| [`switchover-git`](../procedures/switchover/git/README.md) | The switchover action `git-commit-and-wait` and the binding format `git-https` | `kubernetes-api` | [switchover-git.yaml](../deploy/charts/yoink/recipes/switchover-git.yaml) |
| [`switchover-dns`](../procedures/switchover/dns/README.md) | The switchover actions `dns-await` and `dns-alias` and the binding format `dns-tsig` | | [switchover-dns.yaml](../deploy/charts/yoink/recipes/switchover-dns.yaml) |
| [`switchover-opentofu`](../procedures/switchover/opentofu/README.md) | The switchover actions `tofu-plan`, `tofu-destroy-plan` and `tofu-apply-plan` and the binding formats `opentofu-environment` and `opentofu-plan` | | [switchover-opentofu.yaml](../deploy/charts/yoink/recipes/switchover-opentofu.yaml) |

The [switchover actions](../procedures/switchover/README.md) page explains the conventions the switchover recipes
share.

## How the chart installs them

The chart installs every recipe whose `recipes.<name>.enabled` is true, the default for all of them. The chart merges
the enabled recipes' entries into one procedure catalog, merges your own `procedureCatalog` over it, and renders each
entry as a resource named after its key:

| Section of `procedureCatalog` | Resource |
| --- | --- |
| `sharedRuntimes` | [ClusterBackupRuntime](resources/clusterbackupruntime.v1alpha2.md) |
| `sharedProcedures` | [ClusterBackupProcedure](resources/clusterbackupprocedure.v1alpha2.md) |
| `sharedGrants` | [ClusterBackupGrant](resources/clusterbackupgrant.v1alpha2.md) |
| `sharedBindingFormats` | [ClusterBindingFormat](resources/clusterbindingformat.v1alpha2.md) |
| `sharedRecoveryServices` | [ClusterRecoveryService](resources/clusterrecoveryservice.v1alpha2.md) |
| `sharedTargetProfiles` | [ClusterRecoveryTargetProfile](resources/clusterrecoverytargetprofile.v1alpha2.md) |
| `enrollmentPolicies` | [BackupEnrollmentPolicy](resources/backupenrollmentpolicy.v1alpha2.md) |
| `switchoverActions` | [SwitchoverAction](resources/switchoveraction.v1alpha2.md) |

A recipe that names a kind of store your hosting does not have, such as the placeholder `stores.example.com/v1
PostgreSQLDatabase`, is installed all the same: change its kinds (below) or opt out of it. Each recipe's page says
which placeholders it holds and where to start changing it.

!!! note
    A chart upgrade brings the recipes' new declarations, such as a new image digest. A point keeps the procedure it
    froze when it was taken, so older points restore as they did
    ([Frozen procedure steps](reference/frozen-procedure-steps.md)).

## Opt out of a recipe

Set `enabled: false` for each recipe you do not want:

```yaml
recipes:
  object-sets: {enabled: false}
  switchover-dns: {enabled: false}
```

A recipe's `requires` lists the recipes whose entries it uses: `opentofu-states` requires `postgres`, in whose runtime
and target profile its restore runs. Rendering the chart fails when an enabled recipe requires a disabled one
(`recipes.opentofu-states requires recipes.postgres, which is not enabled`), so opt out of a recipe together with
every recipe that requires it, or keep it.

## Change a recipe's entries

An entry of your `procedureCatalog` that has the name of a recipe's entry, in the same section, changes that entry key
by key: a map of yours merges into the recipe's map, and any other value, a list or a string, replaces the recipe's
value. So you set only what differs, such as the kind of store a procedure backs up:

```yaml
procedureCatalog:
  sharedProcedures:
    postgres-logical-v2:
      # replaces the recipe's list; every other key of the procedure stays the recipe's
      subjectTypes: [{apiVersion: <group>/<version>, kind: <kind>}]
```

A list is replaced whole: to change one step of an action, give the action's whole list of steps. A key you leave out
keeps the recipe's value, so an entry of yours cannot remove a key; to remove one, copy the recipe (below).

An entry of another name is added beside the recipe's, as your own procedures, runtimes and actions are.

## Copy a recipe

To start from a recipe and change it wholesale, opt out of it and copy the entries of its file into your values. Give
them names of your own, or keep the recipe's names where DataSets, enrollment policies or plans already name them.
The copy is then yours: a chart upgrade no longer changes it, so you take new image digests and script fixes from the
recipe file yourself.

## Further reading

- [Procedures](procedures.md): what a procedure declares
- [Write a procedure](write-a-procedure.md): a procedure built piece by piece, from the recipe `postgres`
- [Chart values](../deploy/charts/yoink/values.yaml): the keys `recipes` and `procedureCatalog`
- [Cluster switchover](switchover.md): the plans that name the switchover recipes' actions
