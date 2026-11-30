# Flux switchover actions

## Overview

These actions read Flux's Kustomizations and their sources. `flux-await-ready` waits for Flux to apply what it should,
and `flux-diff-gate` checks, before a held Kustomization is released in `adopt` mode, that Flux will not destroy or
make anew what the restore brought back. They run `flux.py` in the upstream Python image with a binding `api` of the
format `kubernetes-api` (see [the conventions](../README.md#conventions)). Neither writes: the hold itself is the
policy's `spec.suspend` and its release, and changes go through Git (`git-commit-and-wait`).

| Action | What it does | `check` |
| --- | --- | --- |
| `flux-await-ready` | Waits until Kustomizations are Ready for their generation, not suspended, at a revision | yes |
| `flux-diff-gate` | Fails on a protected object that releasing a Kustomization would create anew, recreate or might prune | yes |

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
