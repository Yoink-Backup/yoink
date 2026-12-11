# Argo CD switchover recipe

## Overview

The recipe `switchover-argo-cd` declares actions that read what Argo CD reports about its Applications, request syncs
and register clusters with Argo CD. The recipe is an example to change, not a part of Yoink!: the program knows none of
these actions. [Switchover actions](../README.md) covers what all switchover recipes share: how actions are declared,
their conventions, how to install and change a recipe, and the recipes' tests.

| | |
| --- | --- |
| Recipe | [`deploy/charts/yoink/recipes/switchover-argo-cd.yaml`](../../../deploy/charts/yoink/recipes/switchover-argo-cd.yaml) |
| Runtime `switchover-argo-cd` | The upstream Python image, with [`argo_cd.py`](./argo_cd.py) and a copy of [`kube.py`](../kubernetes/kube.py) |
| Requires | The recipe [`kubernetes-api`](../../kubernetes-api/README.md) |
| Unit tests | `tests/test_switchover_argo_cd.py` |

The actions reach Argo CD through the Kubernetes API of the cluster it runs in. They never refresh or patch what an
Application manages: Argo CD alone acts on those resources. Only `argo-sync` writes to an Application: it sets
`operation`, to request the sync that Argo CD then runs, and sets `status.operationState.phase` to `Terminating`, as
`argocd app terminate-op` does, to end an operation that keeps the target revision from being synced.

## Actions

All four are `idempotent`.

| Action | What it does | Bindings | Changes | `check` | `undo` |
| --- | --- | --- | --- | --- | --- |
| `argo-await-synced` | Waits until the selected Applications are synced (at `revision` when it is given), report the health `health` and run no operation | `api` | nothing | yes | no |
| `argo-sync` | Requests a sync of the Applications that need one and waits until that sync has run and each is synced and healthy | `api` | the Applications' `operation` and `status.operationState.phase`, with the binding's identity | yes: `sync --check`, which requests and terminates nothing | no |
| `argo-diff-gate` | Fails on any protected resource a sync would prune, create anew or recreate | `api` | nothing | yes: the same command | no |
| `argo-register-cluster` | Registers the cluster of the binding `cluster` as a destination of the Argo CD of the binding `hub`: a declarative cluster Secret | `hub`, `cluster` | the Secret | yes: the Secret is registered | yes |

All bindings have the format `kubernetes-api`. `argo-register-cluster` puts the `server`, `token` and `ca.crt` of
`cluster` into the Secret. Argo CD keeps that token, so `cluster` must be the static form with a lasting token; a token
that expires (a binding given as a kubeconfig, with `expires`) is refused.

## Parameters

| Action | Parameter | Default | Meaning |
| --- | --- | --- | --- |
| all | `namespace` | `argocd` | Argo CD's namespace |
| `argo-await-synced`, `argo-diff-gate` | `applications`, `selector` | `[]`, `""` | Applications by name or label selector; every Application of the namespace when both are empty |
| `argo-await-synced` | `revision` | `""` | The commit every Application must be synced to (a prefix of `status.sync.revision`) |
| | `health` | `Healthy` | The health every Application must report; empty for any |
| | `failOn` | `[]` | `pendingPrune` fails at once when an Application would prune a resource, `outOfSync` when one reports `OutOfSync` while no sync of it runs or is requested (otherwise it waits); both may be given |
| | `exceptNamespaces` | `[]` | Destination namespaces whose Applications are not awaited, such as held ones |
| | `timeout` | `10m` | How long to wait |
| `argo-sync` | `namespaces` | `[]` | Destination namespaces whose Applications it syncs |
| | `applications`, `selector` | `[]`, `""` | Applications by name or label selector, within `namespaces` when it is set |
| | `health` | `Healthy` | The health every Application must report; empty for any |
| | `attempts` | `3` | How many syncs it requests of one Application at most, the first included |
| | `staleAfter` | `10m` | How long an operation of another revision than the target revision runs before the action terminates it |
| | `timeout` | `30m` | How long to wait for the syncs |
| `argo-diff-gate` | `stampLabel` | `yoink-backup.org/switchover` | The label the restore stamps the objects it creates with |
| | `protectedCategories` | `[managed, composite, claim]` | Resource categories of the `binding` class |
| | `protectedKinds` | `[core/PersistentVolume]` | `<group>/<Kind>` globs of further protected kinds, such as the `identity` class's |
| `argo-register-cluster` | `name` | required | The cluster's name in Argo CD |
| | `secret` | `""` | The Secret's name, `cluster-<name>` when empty |
| | `project`, `labels` | `""`, `[]` | The project the cluster is scoped to, and `<key>=<value>` labels for ApplicationSet cluster generators |

## Example

Two steps of the end-to-end test's plan ([`e2e/testdata/fresh/plan.yaml`](../e2e/testdata/fresh/plan.yaml)): the
first waits in `provision` until the target's Argo CD built the cluster, the second checks in `verify` that no
Application would prune a resource.

```yaml
- name: target-synced
  type: action
  actionRef: argo-await-synced
  with: {timeout: 10m}
  bind: {api: targetApi}
  network: $(NETWORK)      # the test rig's network; network: default in a plan of yours
- name: target-still-synced
  type: action
  actionRef: argo-await-synced
  with: {failOn: [pendingPrune], timeout: 5m}
  bind: {api: targetApi}
  network: $(NETWORK)
```

[Hold, restore, release](../../../docs/how-to/switchover/hold-writers.md#hold-restore-release) shows `argo-await-synced`
with `exceptNamespaces` and `argo-sync` in one plan.

## The diff gate

`argo-diff-gate` is for `adopt` mode: run it before the hold on automated sync is released. It reads `status.resources`
of each Application, which is Argo CD's diff of the desired state against the live cluster, and decides for each
resource what a sync would do to it:

| Resource | A sync would |
| --- | --- |
| `requiresPruning: true` | prune it |
| `OutOfSync` with health `Missing` | create it anew |
| `OutOfSync` with `Replace=true` or `Force=true` in the Application's sync options or the object's `argocd.argoproj.io/sync-options` | delete and recreate it |

If such a resource is protected, the gate fails and names it. A resource is protected when its kind matches
`protectedKinds`, its API resource belongs to one of `protectedCategories`, or the live object carries `stampLabel`.
Every other difference is listed under `differences` for the confirmation that follows the gate.

!!! warning
    The gate reads live objects from the cluster of its binding, so the Applications' destination must be that cluster,
    as it is for the target's own Argo CD in `adopt` mode. Argo CD computes `status.resources` at its refresh: make sure
    Argo CD refreshed after the restore (wait with `argo-await-synced` for the revision, or a `confirm` step) before the
    gate.

## Registering a cluster

`argo-register-cluster` writes the Secret that Argo CD documents for declarative clusters:

| Part of the Secret | Value |
| --- | --- |
| Label | `argocd.argoproj.io/secret-type: cluster` |
| Keys | `name`, `server`, `config` (`bearerToken` and `tlsClientConfig.caData`) and optionally `project` |

It refuses to replace a Secret of that name that a configuration manager tracks. Before it changes anything it records
the Secret it replaces, if any, so that `undo` deletes the new Secret or puts the old one back. A second run that finds
the Secret already registered keeps the first run's record.

## Releasing held Applications

`argo-sync` syncs the Applications of namespaces that were held for a data restore, once the hold is released
([Hold a fresh target's writers](../../../docs/how-to/switchover/hold-writers.md)).

A hold needs this explicit sync: a held Application's sync fails fast on its refused workloads, Argo CD's retries may
run out while the hold lasts, and Argo CD's automated sync does not retry a revision whose sync failed. However long
the hold lasted, `argo-sync` syncs the held Applications again:

1. For each Application that is not synced and healthy, or whose last operation failed, and that runs no operation,
   it sets `operation` as `argocd app sync` does: the Application's own `syncOptions`, its automated sync's `prune`
   and its `retry`, initiated by `yoink-switchover`. Argo CD ends a terminated operation as `Failed` with the message
   `Operation terminated`, so an Application whose operation someone terminated is synced again too.
2. When a requested sync failed after Argo CD's retries, such as on an admission webhook that did not answer in time,
   it requests the next one after a pause, up to `attempts` syncs of the Application in all. The last one's failure
   fails the step at once, and the summary's `gaveUp` names how many requested syncs failed and the last one's
   message; `attempts` counts the syncs requested of each Application.
3. When another operation replaced the requested one before Argo CD took it, such as a sync a person started at the
   same moment, it waits for no request that cannot run any more: the Application counts by its own state again.
4. It waits until each Application is synced and healthy.

An Application that is synced and healthy gets no `operation`, so a second run changes nothing.

### An operation that blocks the target revision

Argo CD runs one operation of an Application at a time. An automated sync that started before the hold was released
retries the revision of its start, with a backoff that grows to minutes and, with `retry.limit: -1`, without end; the
revision Argo CD now targets waits behind it. `argo-sync` terminates such an operation, as `argocd app terminate-op`
does, when all of these hold:

- its `status.operationState.phase` is `Running`;
- the revision it syncs (`operation.sync.revision` or `revisions`) differs from the one Argo CD targets
  (`status.sync.revision` or `revisions`);
- it started (`startedAt`, which stays across the operation's retries) `staleAfter` or longer ago.

An operation of the target revision, or one whose revision or start Argo CD did not record, is waited for, because
terminating it would gain nothing that waiting does not. Terminating an operation of an older revision loses nothing
either: Argo CD would sync the target revision next in any case, and its automated sync would not go back to the older
one. If the Application changes before the termination reaches Kubernetes, the action reads it again before deciding
whether to terminate an operation. Once Argo CD ends the operation, the Application's last operation is `Failed`,
and step 1 syncs it. The summary's
`terminated` names each Application whose operation the step terminated, with the revisions and the start.

## A precheck after a restore

After a restore every Application should be synced already. An `argo-await-synced` precheck that only waits would wait
until its timeout for a drift the restore caused, so give it `failOn: [pendingPrune, outOfSync]`. The summary names what
failed the step (`pendingPrune`, `outOfSync`).

| An Application | The step |
| --- | --- |
| Would prune a resource | Fails at once (`pendingPrune`) |
| Reports `OutOfSync` while no sync of it runs or is requested | Fails at once (`outOfSync`); without `outOfSync` it waits until its timeout |
| Has a sync running or requested: its `operation` is set, or its `status.operationState.phase` is `Running` | Waits until the Application is synced or the timeout ends the wait. Such an Application is rolling out a change of its source, such as a release that has nothing to do with the restore |
| Has a finished hook that Argo CD flags as requiring pruning | Does not count it, and neither does `argo-diff-gate`: a sync never prunes a hook, its delete policy removes it |
