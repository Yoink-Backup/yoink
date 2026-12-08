# Kubernetes switchover actions

## Overview

The recipe `switchover-kubernetes` declares actions that wait for a cluster, change it where no configuration manager
owns what changes, and test what it serves. It is an example of the
[SwitchoverAction](../../../docs/resources/switchoveraction.v1alpha2.md) mechanism, declared exactly as you would
declare your own: a starting point to change, not a part of Yoink! ([Recipes](../../../docs/recipes.md)). The program
knows none of these actions.

The actions run `kubernetes.py` in the upstream Python image, sign in with a binding `api` of the format
`kubernetes-api`, and write their summary to `/work/out/summary.json` (see [the conventions](../README.md#conventions)).

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/switchover-kubernetes.yaml`](../../../deploy/charts/yoink/recipes/switchover-kubernetes.yaml) |
| Scripts of the runtime `switchover-kubernetes` | [`kubernetes.py`](./kubernetes.py), [`kube.py`](./kube.py) |

| Action | What it does | Changes | `check` | `undo` |
| --- | --- | --- | --- | --- |
| `wait-rollouts` | Waits until every Deployment, StatefulSet and DaemonSet of the namespaces is rolled out | nothing | yes | no |
| `wait-condition` | Waits until the named or selected objects have a condition and a field value | nothing | yes | no |
| `apply-manifest` | Applies objects with server-side apply | the objects | yes | yes |
| `smoke-http` | Requests a URL until it answered as expected several times in a row | nothing | no | no |

## Its resources

The recipe file declares these entries of `procedureCatalog`, in this order.

1. **Action** `wait-rollouts` ([SwitchoverAction](../../../docs/resources/switchoveraction.v1alpha2.md)). Waits until
   every Deployment, StatefulSet and DaemonSet of the namespaces is rolled out: its controller observed its generation
   and every replica runs the current revision and is available. It reads through the binding `api`
   (`kubernetes-api`). Its `check` is the same command with `--timeout 0s`, so a step that already took effect is not
   run again. It is `idempotent`.
2. **Action** `wait-condition`. Waits until the named object, or every object the label selector matches (at least
   one), has the condition, current for the object's generation, and the field value. It declares
   `waits: {resource: resource, condition: condition}`, so `switchover plan` refuses a condition the resource's kind
   never sets, as its CRD declares. Binding `api`; `check` with `--timeout 0s`; `idempotent`.
3. **Action** `apply-manifest`. Applies a manifest in JSON with server-side apply, as described
   [below](#how-apply-manifest-stays-out-of-an-owners-way). Binding `api`. Its `check` (`apply-manifest check`) passes
   when every object holds the manifest's fields; its `undo` (`apply-manifest undo`) reads the record the
   run wrote. It is `idempotent`.
4. **Action** `smoke-http`. Requests a URL until it answered as expected the given number of times in a row. It has
   no binding, no `check` and no `undo`, and changes nothing.
5. **Runtime** `switchover-kubernetes`
   ([ClusterBackupRuntime](../../../docs/resources/clusterbackupruntime.v1alpha2.md)). The upstream Python image
   (`python:3.15.2-slim-trixie`, the image of the `cluster-state` procedure) by digest, from Docker Hub with the
   recovery bundle as a second source, with `kube.py` and `kubernetes.py` at `/procedure`.

The binding format `kubernetes-api` comes from the recipe [`kubernetes-api`](../../kubernetes-api/README.md)
([ClusterBindingFormat](../../../docs/resources/clusterbindingformat.v1alpha2.md)).

## Parameters

| Action | Parameter | Default | Meaning |
| --- | --- | --- | --- |
| `wait-rollouts` | `namespaces` | `[]` | The namespaces; all of them when empty |
| | `timeout` | `15m` | How long to wait |
| `wait-condition` | `resource` | required | `<group>/<resource>`, `core/<resource>` for the core group |
| | `namespace`, `name`, `selector` | `""` | One object by name, or every object the label selector matches (at least one) |
| | `condition` | `Ready=True` | `<type>=<status>`; a condition written for an older generation does not count |
| | `field` | `""` | `<path>=<value>`, such as `status.phase=Bound` or `metadata.annotations[example.org/key]=a` |
| | `observedGeneration` | `""` | Field path that must equal the object’s current generation, e.g. `status.enrollment.observedGeneration` |
| | `timeout` | `5m` | How long to wait |
| `apply-manifest` | `manifest` | required | One object, an array or a `List`, in JSON |
| | `namespace` | `""` | The namespace of namespaced objects that name none (`default` when empty) |
| | `fieldManager` | `yoink-switchover` | The field manager of the apply |
| | `force` | `"false"` | `"true"` takes fields another manager owns |
| | `refuseManaged` | Argo CD, Flux and Helm tracking keys | Annotations and labels that mark an object a configuration manager tracks |
| `smoke-http` | `url` | required | The URL |
| | `status` | `["200"]` | The status codes that count as success |
| | `contains` | `""` | Text the body must contain |
| | `method`, `headers` | `GET`, `[]` | The request; headers as `<name>: <value>` |
| | `resolve` | `[]` | `<host>:<port>:<address>`: send requests for that host and port to another address |
| | `successes`, `timeout` | `"3"`, `2m` | How many answers in a row count, and how long to try |

## How `apply-manifest` stays out of an owner's way

`apply-manifest` is for objects that no configuration manager declares, such as a `carried` object the plan adds or a
setting the target needs before its own configuration management runs. Before it changes anything it:

1. Refuses an existing object that carries a key `refuseManaged` names. A GitOps controller would revert the change,
   so change that object through its owner instead, with `git-commit-and-wait`.
2. Applies every object as a dry run. A field another field manager owns is a conflict, and the run fails without a
   change unless `force` is `"true"`.
3. Writes `/work/record.json`: for every object, whether it existed and its content before.

Its `undo` deletes the objects the run created and puts back the earlier content of those it changed.

!!! note
    `smoke-http` reaches only what its container can reach. Run it where the URL is served from, with `where: target`
    and `network: default` in the plan step. With `resolve`, you test the target under the name it will answer to
    before DNS points there.

## Customise it

- Keep or move the image's digest in `sharedRuntimes.switchover-kubernetes`, and point its registry at your mirror of
  Docker Hub if you run one.
- Change a parameter's default key by key, such as `refuseManaged` when your configuration managers mark their objects
  with other keys, or the timeouts; a plan's step sets a parameter for one step with `with`.

`kube.py` is the source of every switchover runtime's copy (see [the conventions](../README.md#conventions)). To
change a script, change it here and copy it into the recipe file, and into the other recipes' copies for `kube.py`.

## Install

The chart installs the recipe by default. Opt out with `recipes.switchover-kubernetes.enabled: false`. It requires the
recipe [`kubernetes-api`](../../kubernetes-api/README.md), so keep that one enabled. See
[Recipes](../../../docs/recipes.md) for how entries of your values merge over the recipe's and how to copy it.

!!! note
    `procedure_test.go` checks that the recipe's copies of the scripts equal these files and that every action is
    valid, and with `YOINK_PROCEDURE_IMAGES=1` runs the actions in the runtime's image against a k3s API server. The
    scripts' unit tests are `tests/test_switchover_kubernetes.py`.
