# crossplane.io switchover actions

## Overview

The recipe `switchover-crossplane` declares actions that read crossplane.io's managed resources, composites and
claims. It is an example of the [SwitchoverAction](../../../docs/resources/switchoveraction.v1alpha2.md) mechanism,
declared exactly as you would declare your own: a starting point to change, not a part of Yoink!
([Recipes](../../../docs/recipes.md)). The program knows none of these actions.

In `adopt` mode they are the gates of the release waves: before a wave unpauses the restored managed resources, and
after it, they prove that every resource still binds the external resource it bound in the source and that no provider
created one anew. They run `crossplane.py` in the upstream Python image with a binding `api` of the format
`kubernetes-api` (see [the conventions](../README.md#conventions)), and none of them writes.

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/switchover-crossplane.yaml`](../../../deploy/charts/yoink/recipes/switchover-crossplane.yaml) |
| Scripts of the runtime `switchover-crossplane` | [`crossplane.py`](./crossplane.py), [`kube.py`](../kubernetes/kube.py) |

| Action | What it does | `check` | Outputs |
| --- | --- | --- | --- |
| `crossplane-await-ready` | Waits until every selected object is `Synced` and `Ready` | yes | `summary` |
| `crossplane-external-names` | Lists the selected objects' external names | no | `summary`, `names` |
| `crossplane-observe-check` | Fails on any selected object that is not `Synced`, bound another name, is new or gone, or was created by its provider | yes | `summary` |

## Its resources

The recipe file declares these entries of `procedureCatalog`, in this order.

1. **Action** `crossplane-await-ready` ([SwitchoverAction](../../../docs/resources/switchoveraction.v1alpha2.md)).
   Waits until every selected object is `Synced` and `Ready`. It reads through the binding `api` (`kubernetes-api`).
   Its `check` is the same command with `--timeout 0s`, so a step that already took effect is not run again. It is
   `idempotent`.
2. **Action** `crossplane-external-names`. Writes the selected objects' external names to the output `names`
   (`/work/out/external-names.json`) beside `summary`, for the gates that compare them later. Binding `api`; no
   `check`; `idempotent`.
3. **Action** `crossplane-observe-check`. The gate of a release wave, described
   [below](#the-external-names-and-the-observe-check). Binding `api`; its `check` is the same command, since it only
   reads; `idempotent`.
4. **Runtime** `switchover-crossplane`
   ([ClusterBackupRuntime](../../../docs/resources/clusterbackupruntime.v1alpha2.md)). The upstream Python image
   (`python:3.15.2-slim-trixie`, the image of the `cluster-state` procedure) by digest, from Docker Hub with the
   recovery bundle as a second source, with `kube.py` and `crossplane.py` at `/procedure`.

The binding format `kubernetes-api` comes from the recipe [`kubernetes-api`](../../kubernetes-api/README.md)
([ClusterBindingFormat](../../../docs/resources/clusterbindingformat.v1alpha2.md)).

## Selection

Every action takes the same selection parameters:

| Parameter | Default | Meaning |
| --- | --- | --- |
| `categories` | `[managed]` | The resources of these categories; use `[composite]` or `[claim]` for the other kinds |
| `resources` | `[]` | `<group>/<resource>` to select instead of categories |
| `namespace` | `""` | The namespace of namespaced resources, all when empty |
| `selector` | `""` | A label selector, such as the label of one release wave |

`crossplane-await-ready` also takes `timeout` (`10m`), and `crossplane-observe-check` the required `expected`.

## The external names and the observe check

`crossplane-external-names` writes the output `names`, `/work/out/external-names.json`: a JSON object from
`"<group>/<Kind> [<namespace>/]<name>"` to the value of `crossplane.io/external-name` (`null` for an object without
one). Take it in the source before the freeze, or from the restored objects while they are still paused, and pass it
to `crossplane-observe-check` as the parameter `expected`.

`crossplane-observe-check` fails, and names the object and the reason, when a selected object:

- is not `Synced`;
- has another external name than `expected` gives it, or is not in `expected` at all (a new object);
- carries `crossplane.io/external-create-pending`, which a provider sets before it creates an external resource;
- has an event with the reason `CreatedExternalResource`, which a provider records after it created one.

It also fails when an object of `expected` is gone.

!!! note
    Events expire (an hour by default in Kubernetes). Run the check right after the wave it gates, as the plan's
    `release` does, so that a create shows as an event.

## Customise it

- Keep or move the image's digest in `sharedRuntimes.switchover-crossplane`, and point its registry at your mirror of
  Docker Hub if you run one.
- Change a parameter's default key by key, such as `categories` when your plans gate composites or claims, or
  `timeout`; a plan's step sets a parameter for one step with `with`.

To change `crossplane.py`, change it here and copy it into the recipe file. `kube.py` has its source in
[`../kubernetes`](../kubernetes/README.md); change it there and copy it into every recipe that carries it.

## Install

The chart installs the recipe by default. Opt out with `recipes.switchover-crossplane.enabled: false`, such as on a
cluster that runs no crossplane.io. It requires the recipe [`kubernetes-api`](../../kubernetes-api/README.md), so keep
that one enabled. See [Recipes](../../../docs/recipes.md) for how entries of your values merge over the recipe's and how
to copy it.

!!! note
    `procedure_test.go` checks that the recipe's copies of the scripts equal their sources and that every action is
    valid, and with `YOINK_PROCEDURE_IMAGES=1` runs the actions in the runtime's image against a k3s API server. The
    scripts' unit tests are `tests/test_switchover_crossplane.py`.
