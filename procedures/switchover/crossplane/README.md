# crossplane.io switchover actions

## Overview

These actions read crossplane.io's managed resources, composites and claims. In `adopt` mode they are the gates of
the release waves: before a wave unpauses the restored managed resources, and after it, they prove that every
resource still binds the external resource it bound in the source and that no provider created one anew. They run
`crossplane.py` in the upstream Python image with a binding `api` of the format `kubernetes-api` (see
[the conventions](../README.md#conventions)), and none of them writes.

| Action | What it does | `check` | Outputs |
| --- | --- | --- | --- |
| `crossplane-await-ready` | Waits until every selected object is `Synced` and `Ready` | yes | `summary` |
| `crossplane-external-names` | Lists the selected objects' external names | no | `summary`, `names` |
| `crossplane-observe-check` | Fails on any selected object that is not `Synced`, bound another name, is new or gone, or was created by its provider | yes | `summary` |

## Selection

Every action takes the same selection parameters:

| Parameter | Default | Meaning |
| --- | --- | --- |
| `categories` | `[managed]` | The resources of these categories; use `[composite]` or `[claim]` for the other kinds |
| `resources` | `[]` | `<group>/<resource>` to select instead of categories |
| `namespace` | `""` | The namespace of namespaced resources, all when empty |
| `selector` | `""` | A label selector, such as the label of one release wave |

`crossplane-await-ready` also takes `timeout` (`10m`).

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
