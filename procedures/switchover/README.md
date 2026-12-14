# Switchover actions

## Overview

A [cluster switchover](../../docs/switchover.md)'s plan lists the steps of each phase, and a step of the type `action`
runs a [SwitchoverAction](../../docs/resources/switchoveraction.v1alpha2.md): one reusable command in an upstream
image, with parameters, the bindings it needs, its outputs, and optionally a `check` that tells whether the action
already took effect and an `undo` that takes its effect back. The program knows none of the tools these actions drive.

The switchover recipes declare actions for the tools in the table below. The actions are examples, written exactly as
you would write your own, and starting points to change, not supported targets ([Recipes](../../docs/recipes.md)): a
plan may name them, actions of your own, or both.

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

Each recipe file declares up to three kinds of entries under `procedureCatalog`. All three resources are
cluster-scoped, so every plan can name them.

| Entry | Resource | What it holds |
| --- | --- | --- |
| `switchoverActions` | [SwitchoverAction](../../docs/resources/switchoveraction.v1alpha2.md) | The recipe's actions |
| `sharedRuntimes` | [ClusterBackupRuntime](../../docs/resources/clusterbackupruntime.v1alpha2.md) | The runtime the actions run in: the image by digest, and the scripts inline in its `files`, mounted at `/procedure` |
| `sharedBindingFormats` | [ClusterBindingFormat](../../docs/resources/clusterbindingformat.v1alpha2.md) | Any binding format of the recipe's own |

Each recipe's directory beside this page holds the recipe's scripts, a `README.md` and a `procedure_test.go`. Every
action follows the same rules:

| Rule | What it means |
| --- | --- |
| Images | An action runs in the upstream image of the tool it drives, by digest, from its upstream registry (Docker Hub, or `ghcr.io` for OpenTofu) with the recovery bundle as a second source. Actions that only need HTTP, such as those that read a Kubernetes API, run typed Python of the standard library in the upstream Python image (`python:3.15.2-slim-trixie`, the image of the `cluster-state` procedure) |
| Bindings | An action signs in with the bindings it declares, mounted at `/bindings/<name>` |
| Summary | Every action writes what it found or did as JSON to `/work/out/summary.json` (the output `summary`), also printed to its standard output, with `"ok"` telling whether it succeeded. A failed action also prints the summary on one line of its standard error, which `yoink switchover` passes on to its own, so that the run's output says why the step failed. It exits 1 when what it waits for did not happen in time |
| Check | Where an action that only waits has a `check`, it is the same command with `--timeout 0s`, so a step that already took effect is not run again |
| Record | An action with an undo writes, before its first change, what it is about to change and the earlier values to `/work/record.json`. Its `undo` reads that record, so an undo after an interruption takes back exactly what happened |
| Parameters | A parameter for which the script accepts only certain values lists them in `enum` (for a list parameter, the values of each item), so `switchover plan` refuses another value before the run. An action that waits on a condition of a resource names the two parameters in `waits: {resource: <parameter>, condition: <parameter>}`, so the review refuses a condition the kind never sets ([Problems the review reports](../../docs/reference/switchover-plans.md#problems-the-review-reports)) |
| Owners | No action patches a live object that a configuration manager would revert. A change to something an owner manages goes through the owner: a commit and a wait, or the owner's documented pause |

### The Kubernetes API binding

An action reaches a Kubernetes API through a binding of the format `kubernetes-api`, which the recipe
[`kubernetes-api`](../kubernetes-api/README.md) declares: the files `server`, `token` and `ca.crt`. When the person
gives the binding as a kubeconfig, the run renews `token` while the step runs and adds `expires`. Read `token` again for
every request, and after a 401 with `expires` present wait for the renewed token, as `kube.py` does
([How the run renews an API binding's token](../../docs/switchover.md#how-the-run-renews-an-api-bindings-token)).

[`kubernetes/kube.py`](./kubernetes/kube.py) is the API client of the actions that read a Kubernetes API.

| Recipes | `kube.py` | Requires `kubernetes-api` |
| --- | --- | --- |
| `switchover-kubernetes`, `switchover-argo-cd`, `switchover-crossplane`, `switchover-flux`, `switchover-git` | Each runtime carries a copy, and each directory's test checks that the copy equals the source | Yes: the chart fails when one of them is enabled without it |
| `switchover-dns`, `switchover-opentofu` | None: they reach no Kubernetes API | No |

## Install and customise

The chart installs every switchover recipe by default. A switchover reads its actions from files, not from a cluster:
give `switchover plan` and `switchover run` the chart rendered with your values (`helm template`) as one of their
`--plan` files ([Run a switchover](../../docs/how-to/switchover/run.md)).

```yaml
recipes:
  switchover-flux:
    enabled: false            # opt out of a recipe, such as on a cluster that runs no Flux
procedureCatalog:
  switchoverActions:
    argo-await-synced:
      parameters:
        namespace: {default: <Argo CD's namespace>}   # change one parameter's default and keep the rest
```

| To change | Do this |
| --- | --- |
| A parameter for one step | Set it in the plan step's `with` |
| A parameter's default | Set it in your values, key by key, as above: an action's parameters are a map |
| The image | Set its digest in `sharedRuntimes.<recipe>`, and point its registry at your mirror if you run one |
| A script | Change it in the recipe's directory and copy it into the recipe file; for `kube.py`, change [`kubernetes/kube.py`](./kubernetes/kube.py) and copy it into every recipe that carries it |
| A tool no recipe covers | Add a `SwitchoverAction` and its runtime of your own under `procedureCatalog.switchoverActions` and `sharedRuntimes`, written as the recipes' are |

[Recipes](../../docs/recipes.md) says how entries of your values merge over a recipe's and how to copy a recipe.

## Tests

| Test | When | What it checks |
| --- | --- | --- |
| Each `procedure_test.go` | Always | The recipe's runtime files equal their sources, and every action is valid: its runtime is declared, its commands name only declared parameters, its bindings have known formats and its outputs lie below `/work/out` |
| Each `procedure_test.go` | With `YOINK_PROCEDURE_IMAGES=1` (the pipeline's `procedures` job) | Each action's commands run in the runtime's image, under the platform's security context, against the tool the action drives |
| `tests/test_switchover_<directory>.py` | Always | The scripts' unit tests, against an in-memory API server (`tests/kube_fake.py`) |

A Kubernetes cluster in the image tests is one k3s container without its agent: the control plane and its
controllers, no node. A test that needs a workload rolled out sets its Pods' status as a kubelet would, and the
controllers do the rest.
