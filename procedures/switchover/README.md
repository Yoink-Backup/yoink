# Switchover actions

## Overview

A switchover moves what a cluster runs to another cluster. Its plan (a `SwitchoverPlan`) is a list of steps, and most
steps run a [SwitchoverAction](../../docs/resources/switchoveraction.v1alpha2.md): one reusable command in an upstream
image, with parameters, the bindings it needs, the files it leaves, and optionally a `check` that tells whether it
already took effect and an `undo` that takes it back. The program knows none of the tools these actions drive.

The switchover recipes declare actions for some common tools. They are examples, written exactly as you would write
your own, and starting points to change, not supported targets ([Recipes](../../docs/recipes.md)): a plan may name
them, actions of your own, or both. Each recipe's page walks through its resources and links its definition.

| Recipe | Actions | Definition |
| --- | --- | --- |
| [`switchover-kubernetes`](./kubernetes/README.md) | `wait-rollouts`, `wait-condition`, `apply-manifest`, `smoke-http` | [switchover-kubernetes.yaml](../../deploy/charts/yoink/recipes/switchover-kubernetes.yaml) |
| [`switchover-argo-cd`](./argo-cd/README.md) | `argo-await-synced`, `argo-diff-gate`, `argo-sync`, `argo-register-cluster` | [switchover-argo-cd.yaml](../../deploy/charts/yoink/recipes/switchover-argo-cd.yaml) |
| [`switchover-crossplane`](./crossplane/README.md) | `crossplane-await-ready`, `crossplane-external-names`, `crossplane-observe-check` | [switchover-crossplane.yaml](../../deploy/charts/yoink/recipes/switchover-crossplane.yaml) |
| [`switchover-git`](./git/README.md) | `git-commit-and-wait` | [switchover-git.yaml](../../deploy/charts/yoink/recipes/switchover-git.yaml) |
| [`switchover-flux`](./flux/README.md) | `flux-await-ready`, `flux-diff-gate` | [switchover-flux.yaml](../../deploy/charts/yoink/recipes/switchover-flux.yaml) |
| [`switchover-opentofu`](./opentofu/README.md) | `tofu-plan`, `tofu-destroy-plan`, `tofu-apply-plan` | [switchover-opentofu.yaml](../../deploy/charts/yoink/recipes/switchover-opentofu.yaml) |
| [`switchover-dns`](./dns/README.md) | `dns-await`, `dns-alias` | [switchover-dns.yaml](../../deploy/charts/yoink/recipes/switchover-dns.yaml) |

## Conventions

Each recipe file declares its actions (`procedureCatalog.switchoverActions`) and the
[ClusterBackupRuntime](../../docs/resources/clusterbackupruntime.v1alpha2.md) they run in (`sharedRuntimes`), whose
`files` carry the scripts inline, and any [ClusterBindingFormat](../../docs/resources/clusterbindingformat.v1alpha2.md)
of its own (`sharedBindingFormats`). The directory beside this page holds the scripts, a `README.md` and a
`procedure_test.go`. The actions and runtimes are cluster-scoped, so every plan can name them.

- **Images.** Actions run in the upstream image of the tool they drive, by digest. Actions that only need HTTP, such as
  everything read through a Kubernetes API, run typed Python of the standard library in the upstream Python image.
- **Bindings.** An action signs in with the bindings it declares, mounted at `/bindings/<name>`. A Kubernetes API is a
  binding of the format `kubernetes-api`, declared by the recipe [`kubernetes-api`](../kubernetes-api/README.md),
  which the recipes that use it require: the files `server`, `token` and `ca.crt`. When the person gives the binding as
  a kubeconfig, the switchover renews `token` while the step runs and adds `expires`: read `token` again for every
  request, and after a 401 with `expires` present wait for the renewed token, as `kube.py` does.
- **Summary.** Every action writes what it found or did as JSON to `/work/out/summary.json`, also printed to its
  standard output, with `"ok"` telling whether it succeeded. It exits 1 when what it waits for did not happen in time.
- **Record.** An action with an undo writes, before its first change, what it is about to change and the values
  before to `/work/record.json`. Its `undo` reads that record, so an undo after an interruption takes back exactly what
  happened.
- **Parameters.** A parameter whose script takes only some values names them in `enum` (for a list, each item's), so
  `switchover plan` refuses another value before the run. An action that waits on a condition of a resource names
  the two parameters in `waits: {resource: <parameter>, condition: <parameter>}`, so the review refuses a condition
  the kind never sets ([Review a plan](../../docs/switchover.md#review-a-plan)).
- **Owners.** No action patches a live object that a configuration manager would revert. A change to something an
  owner manages goes through the owner: a commit and a wait, or the owner's documented pause.

[`kubernetes/kube.py`](./kubernetes/kube.py) is the API client of the actions that read a Kubernetes API: the runtimes
of `switchover-kubernetes`, `switchover-argo-cd`, `switchover-crossplane`, `switchover-flux` and `switchover-git` each
carry a copy of it, and each directory's test checks that the copy equals the source. The runtimes of `switchover-dns`
and `switchover-opentofu` reach no Kubernetes API and carry none.

## Install and customise

The chart installs every switchover recipe by default. Opt out of one with `recipes.<recipe>.enabled: false`, such as
`recipes.switchover-flux.enabled: false` on a cluster that runs no Flux. The recipes that read a Kubernetes API require
the recipe `kubernetes-api`, and the chart fails when one of them is enabled without it; `switchover-dns` and
`switchover-opentofu` require none. A switchover reads its actions from files, not
from a cluster: give `switchover plan` and `switchover run` the chart rendered with your values (`helm template`) as one
of their `--plan` files ([Cluster switchover](../../docs/switchover.md)).

An action's parameters are a map, so your values change one parameter's default and keep the rest, such as Argo CD's
namespace:

```yaml
procedureCatalog:
  switchoverActions:
    argo-await-synced:
      parameters:
        namespace: {default: <Argo CD's namespace>}
```

A plan's step sets a parameter for one step with `with`. For a tool no recipe covers, add a `SwitchoverAction` and
its runtime of your own under `procedureCatalog.switchoverActions` and `sharedRuntimes`, on the pattern of these.

## Tests

Each `procedure_test.go` checks always that the recipe's runtime files equal their sources and that every action is
valid: its runtime is declared, its commands name only declared parameters, its bindings have known formats and its
outputs lie below `/work/out`. With `YOINK_PROCEDURE_IMAGES=1` (the pipeline's `procedures` job) it also runs each
action's commands in the runtime's image, under the platform's security context, against the tool it drives. A
Kubernetes cluster there is one k3s container without its agent: the control plane and its controllers, no node. A
test that needs a workload rolled out sets its Pods' status as a kubelet would, and the controllers do the rest.

The scripts' unit tests are `tests/test_switchover_<directory>.py`, against an in-memory API server
(`tests/kube_fake.py`).
