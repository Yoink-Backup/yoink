# Kubernetes switchover actions

## Overview

The recipe `switchover-kubernetes` declares actions that wait for a cluster, change it where no configuration manager
owns what changes, and test what it serves. The recipe is an example to change, not a part of Yoink!: the program knows none
of these actions.
[Switchover actions](../README.md) covers what all switchover recipes share: how actions are declared, their
conventions, how to install and change a recipe, and the recipes' tests.

| | |
| --- | --- |
| Recipe | [`deploy/charts/yoink/recipes/switchover-kubernetes.yaml`](../../../deploy/charts/yoink/recipes/switchover-kubernetes.yaml) |
| Runtime `switchover-kubernetes` | The upstream Python image, with [`kubernetes.py`](./kubernetes.py) and [`kube.py`](./kube.py) |
| Requires | The recipe [`kubernetes-api`](../../kubernetes-api/README.md) |
| Unit tests | `tests/test_switchover_kubernetes.py` |

## Actions

All four are `idempotent`. Those with a binding take `api` (`kubernetes-api`).

| Action | What it does | Binding | Changes | `check` | `undo` |
| --- | --- | --- | --- | --- | --- |
| `wait-rollouts` | Waits until every Deployment, StatefulSet and DaemonSet of the namespaces is rolled out: its controller observed its generation and every replica runs the current revision and is available | `api` | nothing | yes | no |
| `wait-condition` | Waits until the named object, or every object the label selector matches (at least one), has the condition and the field value | `api` | nothing | yes | no |
| `apply-manifest` | Applies objects with server-side apply | `api` | the objects | yes: every object holds the manifest's fields | yes |
| `smoke-http` | Requests a URL until it has answered as expected several times in a row | none | nothing | no | no |

`wait-condition` declares `waits: {resource: resource, condition: condition}`, so `switchover plan` refuses a
condition the resource's kind never sets, according to the kind's CRD.

## Parameters

| Action | Parameter | Default | Meaning |
| --- | --- | --- | --- |
| `wait-rollouts` | `namespaces` | `[]` | The namespaces; all of them when empty |
| | `timeout` | `15m` | How long to wait |
| `wait-condition` | `resource` | required | `<group>/<resource>`, `core/<resource>` for the core group |
| | `namespace`, `name`, `selector` | `""` | One object by name, or every object the label selector matches (at least one) |
| | `condition` | `Ready=True` | `<type>=<status>`; a condition written for an older generation does not count |
| | `field` | `""` | `<path>=<value>`, such as `status.phase=Bound` or `metadata.annotations[example.org/key]=a` |
| | `observedGeneration` | `""` | Field path that must equal the object's current generation, such as `status.enrollment.observedGeneration` |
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

## Example

A step of the end-to-end test's plan ([`e2e/testdata/fresh/plan.yaml`](../e2e/testdata/fresh/plan.yaml)) that waits
until the target's databases are ready:

```yaml
- name: target-stores
  type: action
  actionRef: wait-condition
  with: {resource: postgresql.sql.crossplane.io/databases, condition: Ready=True}
  bind: {api: targetApi}
  network: $(NETWORK)      # the test rig's network; network: default in a plan of yours
```

## How `apply-manifest` stays out of an owner's way

`apply-manifest` is for objects that no configuration manager declares, such as a `carried` object the plan adds or a
setting the target needs before its own configuration management runs. Before it changes anything it:

1. Refuses an existing object that carries a key `refuseManaged` names. A GitOps controller would revert the change,
   so change that object through its owner instead, with `git-commit-and-wait`.
2. Applies every object as a dry run. A field another field manager owns is a conflict, and the run fails without a
   change unless `force` is `"true"`.
3. Writes `/work/record.json`: for every object, whether it existed and its content before.

Its `undo` deletes the objects the run created and puts back the earlier content of those it changed.

## Where `smoke-http` runs

`smoke-http` reaches only what its container can reach. Run it where the URL is reachable, with `where: target`
or `network: default` in the plan step. With `resolve`, you test the target under the name it will answer to
before DNS points there.
