# Flux switchover actions

## Overview

The recipe `switchover-flux` declares actions that read Flux's Kustomizations and their sources. It is an example of
the [SwitchoverAction](../../../docs/resources/switchoveraction.v1alpha2.md) mechanism, declared exactly as you would
declare your own: a starting point to change, not a part of Yoink! ([Recipes](../../../docs/recipes.md)). The program
knows none of these actions.

`flux-await-ready` waits for Flux to apply what it should, and `flux-diff-gate` checks, before a held Kustomization is
released in `adopt` mode, that Flux will not destroy or make anew what the restore brought back. They run `flux.py` in
the upstream Python image with a binding `api` of the format `kubernetes-api` (see
[the conventions](../README.md#conventions)). Neither writes: the hold itself is the policy's `spec.suspend` and its
release, and changes go through Git (`git-commit-and-wait`).

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/switchover-flux.yaml`](../../../deploy/charts/yoink/recipes/switchover-flux.yaml) |
| Scripts of the runtime `switchover-flux` | [`flux.py`](./flux.py), [`kube.py`](../kubernetes/kube.py) |

| Action | What it does | `check` |
| --- | --- | --- |
| `flux-await-ready` | Waits until Kustomizations are Ready for their generation, not suspended, at a revision | yes |
| `flux-diff-gate` | Fails on a protected object that releasing a Kustomization would create anew, recreate or might prune | yes |

## Its resources

The recipe file declares these entries of `procedureCatalog`, in this order.

1. **Action** `flux-await-ready` ([SwitchoverAction](../../../docs/resources/switchoveraction.v1alpha2.md)). Waits
   until every selected Kustomization is Ready for its generation and not suspended, with its last applied revision
   holding the commit when one is given. It reads through the binding `api` (`kubernetes-api`). Its `check` is the
   same command with `--timeout 0s`, so a step that already took effect is not run again. It is `idempotent`.
2. **Action** `flux-diff-gate`. The gate described [below](#the-diff-gate). Binding `api`; its `check` is the same
   command, since it only reads; `idempotent`.
3. **Runtime** `switchover-flux` ([ClusterBackupRuntime](../../../docs/resources/clusterbackupruntime.v1alpha2.md)).
   The upstream Python image (`python:3.15.2-slim-trixie`, the image of the `cluster-state` procedure) by digest,
   from Docker Hub with the recovery bundle as a second source, with `kube.py` and `flux.py` at `/procedure`.

The binding format `kubernetes-api` comes from the recipe [`kubernetes-api`](../../kubernetes-api/README.md)
([ClusterBindingFormat](../../../docs/resources/clusterbindingformat.v1alpha2.md)).

## Parameters

| Action | Parameter | Default | Meaning |
| --- | --- | --- | --- |
| both | `namespace` | `flux-system` | The Kustomizations' namespace |
| | `kustomizations`, `selector` | `[]`, `""` | Kustomizations by name or label selector; every one of the namespace when both are empty |
| `flux-await-ready` | `revision` | `""` | A commit that `status.lastAppliedRevision` must hold |
| | `timeout` | `10m` | How long to wait |
| `flux-diff-gate` | `stampLabel` | `yoink-backup.org/switchover` | The label the restore stamps the objects it creates with |
| | `protectedCategories` | `[managed, composite, claim]` | Resource categories of the `binding` class |
| | `protectedKinds` | `[core/PersistentVolume]` | `<group>/<Kind>` globs of further protected kinds |

## The diff gate

Flux has no diff of its own in the cluster, so the gate works from what Flux will act on: the inventory in
`status.inventory`, the Kustomization's `prune` and `force`, and the revision of its source. For each inventory entry
it decides what reconciling the released Kustomization would do:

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
    The gate cannot see what a pending revision changes: it blocks every protected object while one is pending. Review
    the commits between the two revisions, and run the gate again once the source and the Kustomization agree, or
    confirm the plan's step after the review.

## Customise it

- Keep or move the image's digest in `sharedRuntimes.switchover-flux`, and point its registry at your mirror of Docker
  Hub if you run one.
- Change a parameter's default key by key, such as `namespace` when Flux runs elsewhere than `flux-system`, or
  `protectedKinds` with the kinds of your identity class; a plan's step sets a parameter for one step with `with`.

To change `flux.py`, change it here and copy it into the recipe file. `kube.py` has its source in
[`../kubernetes`](../kubernetes/README.md); change it there and copy it into every recipe that carries it.

## Install

The chart installs the recipe by default. Opt out with `recipes.switchover-flux.enabled: false`, such as on a cluster
that runs no Flux. It requires the recipe [`kubernetes-api`](../../kubernetes-api/README.md), so keep that one enabled.
See [Recipes](../../../docs/recipes.md) for how entries of your values merge over the recipe's and how to copy it.

!!! note
    `procedure_test.go` checks that the recipe's copies of the scripts equal their sources and that every action is
    valid, and with `YOINK_PROCEDURE_IMAGES=1` runs the actions in the runtime's image against a k3s API server. The
    scripts' unit tests are `tests/test_switchover_flux.py`.
