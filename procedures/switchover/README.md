# Switchover actions

## Overview

A switchover moves what a cluster runs to another cluster. Its plan (a `SwitchoverPlan`) is a list of steps, and most
steps run a `SwitchoverAction`: one reusable command in an upstream image, with parameters, the bindings it needs, the
files it leaves, and optionally a `check` that tells whether it already took effect and an `undo` that takes it back.
The program knows none of the tools these actions drive. Each directory here ships the actions for one tool, written
exactly as you would write your own.

| Directory | Actions |
| --- | --- |
| [`kubernetes`](./kubernetes/README.md) | `wait-rollouts`, `wait-condition`, `apply-manifest`, `smoke-http` |
| [`argo-cd`](./argo-cd/README.md) | `argo-await-synced`, `argo-diff-gate`, `argo-sync`, `argo-register-cluster` |
| [`crossplane`](./crossplane/README.md) | `crossplane-await-ready`, `crossplane-external-names`, `crossplane-observe-check` |
| [`git`](./git/README.md) | `git-commit-and-wait` |
| [`flux`](./flux/README.md) | `flux-await-ready`, `flux-diff-gate` |
| [`opentofu`](./opentofu/README.md) | `tofu-plan`, `tofu-destroy-plan`, `tofu-apply-plan` |
| [`dns`](./dns/README.md) | `dns-await`, `dns-alias` |

## Conventions

Every directory holds a `manifests.yaml` with its `SwitchoverAction` objects and the `ClusterBackupRuntime` they run
in, the scripts that runtime carries inline, a `README.md` and a `procedure_test.go`. The actions and runtimes are
cluster-scoped, so every plan can name them.

- **Images.** Actions run in the upstream image of the tool they drive, by digest. Actions that only need HTTP, such as
  everything read through a Kubernetes API, run typed Python of the standard library in the upstream Python image of
  the cluster-state procedure.
- **Bindings.** An action signs in with the bindings it declares, mounted at `/bindings/<name>`. A Kubernetes API is a
  binding of the format `kubernetes-api` (declared in [`../cluster-state/manifests.yaml`](../cluster-state/manifests.yaml)):
  the files `server`, `token` and `ca.crt`. When the person gives the binding as a kubeconfig, the switchover renews
  `token` while the step runs and adds `expires`: read `token` again for every request, and after a 401 with
  `expires` present wait for the renewed token, as `kube.py` does.
- **Summary.** Every action writes what it found or did as JSON to `/work/out/summary.json`, also printed to its
  standard output, with `"ok"` telling whether it succeeded. It exits 1 when what it waits for did not happen in time.
- **Record.** An action with an undo writes, before its first change, what it is about to change and the values
  before to `/work/record.json`. Its `undo` reads that record, so an undo after an interruption takes back exactly what
  happened.
- **Parameters.** A parameter whose script takes only some values names them in `enum` (for a list, each item's), so
  `switchover plan` refuses another value before the run. An action that waits on a condition of a resource names
  the two parameters in `waits: {resource: <parameter>, condition: <parameter>}`, so the review refuses a condition
  the kind never sets (docs/switchover.md "Review a plan").
- **Owners.** No action patches a live object that a configuration manager would revert. A change to something an
  owner manages goes through the owner: a commit and a wait, or the owner's documented pause.

`kubernetes/kube.py` is the API client every Python runtime here shares. Each runtime carries a copy of it, and each
directory's test checks that the copy equals the source.

## Tests

Each `procedure_test.go` checks always that the runtime's inline files equal their sources and that every action is
valid: its runtime is declared, its commands name only declared parameters, its bindings have known formats and its
outputs lie below `/work/out`. With `YOINK_PROCEDURE_IMAGES=1` (the pipeline's `procedures` job) it also runs each
action's commands in the runtime's image, under the platform's security context, against the tool it drives. A
Kubernetes cluster there is one k3s container without its agent: the control plane and its controllers, no node. A
test that needs a workload rolled out sets its Pods' status as a kubelet would, and the controllers do the rest.

The scripts' unit tests are `tests/test_switchover_<directory>.py`, against an in-memory API server
(`tests/kube_fake.py`).
