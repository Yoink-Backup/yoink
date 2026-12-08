# Argo CD switchover recipe

## Overview

The recipe `switchover-argo-cd` declares switchover actions for Argo CD. It is an example of the
[SwitchoverAction](../../../docs/resources/switchoveraction.v1alpha2.md) mechanism, declared exactly as you would
declare your own: a starting point to change, not a part of Yoink! ([Recipes](../../../docs/recipes.md)). The program
knows none of these actions; a plan may name them, actions of your own, or both.

These actions read Argo CD's own view of its Applications and register clusters with it. They run `argo_cd.py` in the
upstream Python image and reach Argo CD through the Kubernetes API of the cluster it runs in, with a binding of the
format `kubernetes-api` (see [the conventions](../README.md#conventions)). They never refresh or patch what an
Application manages: Argo CD stays the only one that acts on it. `argo-sync` alone writes an Application, its
`operation`, to request the sync Argo CD then runs.

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/switchover-argo-cd.yaml`](../../../deploy/charts/yoink/recipes/switchover-argo-cd.yaml) |
| Scripts of the runtime `switchover-argo-cd` | [`argo_cd.py`](./argo_cd.py), with the shared API client [`kube.py`](../kubernetes/kube.py) |

| Action | What it does | Changes | `check` | `undo` |
| --- | --- | --- | --- | --- |
| `argo-await-synced` | Waits until Applications are synced, at a revision, healthy and idle | nothing | yes | no |
| `argo-sync` | Requests a sync of held Applications and waits until they are synced and healthy | the Applications' `operation` | yes | no |
| `argo-diff-gate` | Fails on any protected resource a sync would prune, create anew or recreate | nothing | yes | no |
| `argo-register-cluster` | Registers a cluster as a destination: a declarative cluster Secret | the Secret | yes | yes |

## Its resources

The recipe file declares these entries of `procedureCatalog`, in this order.

1. **Action** `argo-await-synced` ([SwitchoverAction](../../../docs/resources/switchoveraction.v1alpha2.md)). Waits
   until every named or selected Application (all of the namespace when neither is given) is synced, at the revision
   when one is given, has the health and runs no operation, without awaiting the Applications of `exceptNamespaces`.
   `failOn` ends the wait early, see [A precheck after a restore](#a-precheck-after-a-restore). It reads through the
   binding `api`. Its `check` is the same command with `--timeout 0s`. It is `idempotent` and changes nothing.
2. **Action** `argo-sync`. Requests a sync of the Applications that need one and waits until each is synced and
   healthy, see [Releasing held Applications](#releasing-held-applications). It writes only the Applications'
   `operation`, through the binding `api` and with its identity. Its `check` is `sync --check` with `--timeout 0s`,
   which requests no sync. It is `idempotent`.
3. **Action** `argo-diff-gate`. Fails on a protected resource that a sync would prune, create anew or recreate, see
   [The diff gate](#the-diff-gate). It reads through the binding `api`; its `check` is the same command. It is
   `idempotent` and changes nothing.
4. **Action** `argo-register-cluster`. Writes the cluster Secret of the cluster of the binding `cluster` in the Argo CD
   of the binding `hub`, see [Registering a cluster](#registering-a-cluster). Its `check` (`register-cluster check`)
   tells whether the Secret is registered; its `undo` (`register-cluster undo`) reads the record the run wrote. It is
   `idempotent`.
5. **Runtime** `switchover-argo-cd` ([ClusterBackupRuntime](../../../docs/resources/clusterbackupruntime.v1alpha2.md)).
   The upstream Python image (`python:3.15.2-slim-trixie`, the image of the `cluster-state` procedure) by digest,
   from Docker Hub with the recovery bundle as a second source, with `kube.py` and `argo_cd.py` at `/procedure`.

The binding format `kubernetes-api` comes from the recipe [`kubernetes-api`](../../kubernetes-api/README.md)
([ClusterBindingFormat](../../../docs/resources/clusterbindingformat.v1alpha2.md)).

## Parameters

| Action | Parameter | Default | Meaning |
| --- | --- | --- | --- |
| all | `namespace` | `argocd` | Argo CD's namespace |
| `argo-await-synced`, `argo-diff-gate` | `applications`, `selector` | `[]`, `""` | Applications by name or label selector; every Application of the namespace when both are empty |
| `argo-await-synced` | `revision` | `""` | The commit every Application must be synced to (a prefix of `status.sync.revision`) |
| | `health` | `Healthy` | The health every Application must report |
| | `failOn` | `[]` | `pendingPrune` fails at once when an Application would prune a resource, `outOfSync` when one reports `OutOfSync` while no sync of it runs or is requested (otherwise it waits); both may be given |
| | `exceptNamespaces` | `[]` | Destination namespaces whose Applications are not awaited, such as held ones |
| | `timeout` | `10m` | How long to wait |
| `argo-sync` | `namespaces` | `[]` | Destination namespaces whose Applications it syncs |
| | `applications`, `selector` | `[]`, `""` | Applications by name or label selector, within `namespaces` when it is set |
| | `health` | `Healthy` | The health every Application must report |
| | `timeout` | `30m` | How long to wait for the syncs |
| `argo-diff-gate` | `stampLabel` | `yoink-backup.org/switchover` | The label the restore stamps the objects it creates with |
| | `protectedCategories` | `[managed, composite, claim]` | Resource categories of the `binding` class |
| | `protectedKinds` | `[core/PersistentVolume]` | `<group>/<Kind>` globs of further protected kinds, such as the `identity` class's |
| `argo-register-cluster` | `name` | required | The cluster's name in Argo CD |
| | `secret` | `""` | The Secret's name, `cluster-<name>` when empty |
| | `project`, `labels` | `""`, `[]` | The project the cluster is scoped to, and `<key>=<value>` labels for ApplicationSet cluster generators |

`argo-await-synced`, `argo-sync` and `argo-diff-gate` take the binding `api`. `argo-register-cluster` takes `hub`, the
cluster Argo CD runs in, and `cluster`, the cluster to register: its `server`, `token` and `ca.crt` go into the
Secret. Argo CD keeps that token, so `cluster` is the static form with a lasting token; a token that expires (a
binding given as a kubeconfig, with `expires`) is refused.

## The diff gate

`argo-diff-gate` runs in `adopt` mode before the hold on automated sync is released. It reads `status.resources` of
each Application, which is Argo CD's diff of the desired state against the live cluster, and decides for each
resource what a sync would do to it:

| Resource | A sync would |
| --- | --- |
| `requiresPruning: true` | prune it |
| `OutOfSync` with health `Missing` | create it anew |
| `OutOfSync` with `Replace=true` or `Force=true` in the Application's sync options or the object's `argocd.argoproj.io/sync-options` | delete and recreate it |

If such a resource is protected, the gate fails and names it. A resource is protected when its kind matches
`protectedKinds`, its resource belongs to one of `protectedCategories`, or the live object carries `stampLabel`. Every
other difference is listed under `differences` for the confirmation that follows the gate.

!!! warning
    The gate reads live objects from the cluster of its binding, so the Applications' destination must be that cluster,
    as it is for the target's own Argo CD in `adopt` mode. Argo CD computes `status.resources` at its refresh: make sure
    it refreshed after the restore (wait with `argo-await-synced` for the revision, or a `confirm` step) before the gate.

## Registering a cluster

`argo-register-cluster` writes the Secret that Argo CD documents for declarative clusters: label
`argocd.argoproj.io/secret-type: cluster`, keys `name`, `server`, `config` (`bearerToken` and `tlsClientConfig.caData`)
and optionally `project`. It refuses a Secret of that name that a configuration manager tracks. Before it changes
anything it records the Secret it replaces, if any, so that `undo` deletes the new Secret or puts the old one back. A
second run that finds the Secret already registered keeps the first run's record.

## Releasing held Applications

`argo-sync` releases the Applications of namespaces held for a data restore (see
[Hold a fresh target's writers](../../../docs/switchover.md#hold-a-fresh-targets-writers)). For each Application that
is not synced and healthy, or whose last operation failed, and that runs no operation, it sets `operation` as
`argocd app sync` does: the Application's own `syncOptions`, its automated sync's `prune` and its `retry`, initiated
by `yoink-switchover`. It requests one sync per Application per run, then waits, and fails at once when a requested
sync failed after Argo CD's retries. An Application that is synced and healthy gets nothing, so a run again changes
nothing.

A hold needs this explicit sync: a held Application's sync fails fast on its refused workloads, Argo CD's retries may
run out while the hold lasts, and its automated sync does not try a revision again whose sync failed. However long the
hold lasted, the release syncs the held Applications again.

## A precheck after a restore

After a restore every Application should be synced already. A precheck that waits for it would wait out a drift the
restore caused, so give it `failOn: [pendingPrune, outOfSync]`: an Application that would prune a resource, or that
reports `OutOfSync` while no sync of it runs or is requested, fails the step at once, and the summary names it
(`pendingPrune`, `outOfSync`). An Application whose sync runs or is requested (its `operation` is set, or its
`status.operationState.phase` is `Running`) rolls out a change of its source, such as a release that has nothing to do
with the restore: the step waits for it as for any other until it is synced or the timeout ends the wait. Without
`outOfSync` the step waits for every `OutOfSync` Application until its timeout. A finished hook that Argo CD flags as
requiring pruning does not count, in this step or in `argo-diff-gate`: a sync never prunes a hook, its delete policy
removes it.

## Customise it

- Keep or move the image's digest in `sharedRuntimes.switchover-argo-cd`, and point its registry at your mirror of
  Docker Hub if you run one.
- Change an action's parameter defaults key by key, such as `namespace` where Argo CD runs elsewhere than `argocd`, or
  `protectedKinds` and `stampLabel` of `argo-diff-gate` ([Install and customise](../README.md#install-and-customise)).

To change `argo_cd.py`, change it here and copy it into the recipe file; `kube.py`'s source is
[`kubernetes/kube.py`](../kubernetes/kube.py).

## Install

The chart installs the recipe by default. Opt out with `recipes.switchover-argo-cd.enabled: false`. It requires the
recipe [`kubernetes-api`](../../kubernetes-api/README.md), so keep that one enabled. See
[Recipes](../../../docs/recipes.md) for how entries of your values merge over the recipe's and how to copy it.

!!! note
    `procedure_test.go` checks that the recipe's copies of the scripts equal their sources and that every action is
    valid, and with `YOINK_PROCEDURE_IMAGES=1` runs the actions in the runtime's image against a k3s API server. The
    script's unit tests are `tests/test_switchover_argo_cd.py`.
