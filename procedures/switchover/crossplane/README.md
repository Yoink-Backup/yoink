# crossplane.io switchover actions

## Overview

The recipe `switchover-crossplane` declares actions that read crossplane.io's managed resources, composites and
claims. The recipe is an example to change, not a part of Yoink!: the program knows none of these actions.
[Switchover actions](../README.md) covers what all switchover recipes share: how actions are declared, their
conventions, how to install and change a recipe, and the recipes' tests.

| | |
| --- | --- |
| Recipe | [`deploy/charts/yoink/recipes/switchover-crossplane.yaml`](../../../deploy/charts/yoink/recipes/switchover-crossplane.yaml) |
| Runtime `switchover-crossplane` | The upstream Python image, with [`crossplane.py`](./crossplane.py) and a copy of [`kube.py`](../kubernetes/kube.py) |
| Requires | The recipe [`kubernetes-api`](../../kubernetes-api/README.md) |
| Unit tests | `tests/test_switchover_crossplane.py` |

In `adopt` mode the actions are the gates of the release waves: before a wave unpauses the restored managed
resources, and after it, they check that every resource still binds the external resource it bound in the source and
that no provider created an external resource anew.

## Actions

All three are `idempotent`, take the binding `api` (`kubernetes-api`) and write nothing to the cluster.

| Action | What it does | `check` | Outputs |
| --- | --- | --- | --- |
| `crossplane-await-ready` | Waits until every selected object is `Synced` and `Ready` | yes | `summary` |
| `crossplane-external-names` | Lists the selected objects' external names | no | `summary`, `names` (`/work/out/external-names.json`) |
| `crossplane-observe-check` | The gate of a release wave: fails when a selected object is not `Synced`, has another external name than expected or is new, when an expected object is gone, or when a provider created an external resource | yes: the same command | `summary` |

## Parameters

| Action | Parameter | Default | Meaning |
| --- | --- | --- | --- |
| all | `categories` | `[managed]` | The resources of these categories; use `[composite]` or `[claim]` for the other kinds |
| | `resources` | `[]` | `<group>/<resource>` to select instead of categories |
| | `namespace` | `""` | The namespace of namespaced resources, all when empty |
| | `selector` | `""` | A label selector, such as the label of one release wave |
| `crossplane-await-ready` | `timeout` | `10m` | How long to wait |
| `crossplane-observe-check` | `expected` | required | The external names, as `crossplane-external-names` writes them |

## Example

A step of the [complete plan](../../../docs/how-to/switchover/write-a-plan.md#a-complete-plan) that waits in
`provision` until the target's composites are ready:

```yaml
- name: stores-ready
  type: action
  actionRef: crossplane-await-ready
  with: {categories: [composite], timeout: 30m}
  bind: {api: targetApi}
  network: default
```

The output `names` of `crossplane-external-names`, for the two buckets of the recipe's test:

```json
{"example.org/Bucket data": "bucket-123", "example.org/Bucket logs": "bucket-456"}
```

## The external names and the observe check

`names` is a JSON object that maps `"<group>/<Kind> [<namespace>/]<name>"` to the value of `crossplane.io/external-name`
(`null` for an object without one). Take `names` in the source before the freeze, or from the restored objects while
they are still paused, and pass it to `crossplane-observe-check` as the parameter `expected`.

`crossplane-observe-check` fails, and names the object and the reason, when a selected object:

- is not `Synced`;
- has another external name than `expected` gives it, or is not in `expected` at all (a new object);
- carries `crossplane.io/external-create-pending`, which a provider sets before it creates an external resource;
- has an event with the reason `CreatedExternalResource`, which a provider records after it created one.

It also fails when an object of `expected` is gone.

!!! note
    Events expire (an hour by default in Kubernetes). Run the check right after the wave it gates, as the plan's
    `release` does, so that a create shows as an event.
