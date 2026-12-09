# Flux switchover actions

## Overview

The recipe `switchover-flux` declares actions that read Flux's Kustomizations and their sources. The recipe is an
example to change, not a part of Yoink!: the program knows none of these actions. [Switchover actions](../README.md)
covers what all switchover recipes share: how actions are declared, their conventions, how to install and change a
recipe, and the recipes' tests.

| | |
| --- | --- |
| Recipe | [`deploy/charts/yoink/recipes/switchover-flux.yaml`](../../../deploy/charts/yoink/recipes/switchover-flux.yaml) |
| Runtime `switchover-flux` | The upstream Python image, with [`flux.py`](./flux.py) and a copy of [`kube.py`](../kubernetes/kube.py) |
| Requires | The recipe [`kubernetes-api`](../../kubernetes-api/README.md) |
| Unit tests | `tests/test_switchover_flux.py` |

Neither action writes to the cluster: the hold is the `spec.suspend` that the cluster-state policy's `hold` sets and
the cluster-state procedure's `release` lifts, and changes go through Git (`git-commit-and-wait`).

## Actions

Both are `idempotent` and take the binding `api` (`kubernetes-api`).

| Action | What it does | `check` |
| --- | --- | --- |
| `flux-await-ready` | Waits until every selected Kustomization is Ready for its generation and not suspended, with its last applied revision holding the commit when one is given | yes |
| `flux-diff-gate` | Before a held Kustomization is released in `adopt` mode: fails on a protected object that the release would create anew, recreate or might prune | yes: the same command |

## Parameters

| Action | Parameter | Default | Meaning |
| --- | --- | --- | --- |
| both | `namespace` | `flux-system` | The Kustomizations' namespace |
| | `kustomizations`, `selector` | `[]`, `""` | Kustomizations by name or label selector; every Kustomization of the namespace when both are empty |
| `flux-await-ready` | `revision` | `""` | A commit that `status.lastAppliedRevision` must hold |
| | `timeout` | `10m` | How long to wait |
| `flux-diff-gate` | `stampLabel` | `yoink-backup.org/switchover` | The label the restore stamps the objects it creates with |
| | `protectedCategories` | `[managed, composite, claim]` | Resource categories of the `binding` class |
| | `protectedKinds` | `[core/PersistentVolume]` | `<group>/<Kind>` globs of further protected kinds, such as those of the `identity` class |

## Example

The recipe's test waits for the Kustomization `apps` at a commit and gates the Kustomization `stores`. As plan steps,
with the same parameters:

```yaml
- name: apps-applied
  type: action
  actionRef: flux-await-ready
  with: {kustomizations: [apps], revision: <commit>, timeout: 30s}
  bind: {api: targetApi}
  network: default
- name: stores-gate
  type: action
  actionRef: flux-diff-gate
  with: {kustomizations: [stores]}
  bind: {api: targetApi}
  network: default
```

The gate's summary lists what blocks it under `blocked` and everything else under `differences`, each by
`<namespace>/<Kustomization>`, such as `flux-system/stores`.

## The diff gate

Flux records no diff in the cluster, so the gate works from what Flux acts on: the inventory in
`status.inventory`, the Kustomization's `prune` and `force`, and the revision of its source. For each inventory entry
the gate decides what reconciling the released Kustomization would do:

| Situation | Flux would |
| --- | --- |
| `prune` is on and the Kustomization is being deleted | prune the object with it |
| The object is gone | create it anew |
| `spec.force` is on | delete and recreate the object where a field it cannot change differs |
| `prune` is on and the source's `status.artifact.revision` differs from `status.lastAppliedRevision` | prune the object if the new revision drops it |

An entry of a protected kind or category, or whose live object carries `stampLabel`, blocks the gate. Every other
entry the release would touch, and the pending revision, are listed under `differences`.

A Kustomization restored in `adopt` mode has no status, so its inventory is empty: Flux prunes nothing at its first
reconcile and adopts the restored objects with server-side apply. The gate then passes for it.

!!! warning
    The gate cannot see what a pending revision changes: every protected object blocks it while one is pending. Review
    the commits between the two revisions, and run the gate again once the source and the Kustomization agree, or
    confirm the plan's step after the review.
