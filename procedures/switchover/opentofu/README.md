# OpenTofu switchover actions

## Overview

The recipe `switchover-opentofu` declares actions that plan an OpenTofu configuration to a file, show the plan for a
confirmation, and apply exactly that file. It is an example of the
[SwitchoverAction](../../../docs/resources/switchoveraction.v1alpha2.md) mechanism, declared exactly as you would
declare your own: a starting point to change, not a part of Yoink! ([Recipes](../../../docs/recipes.md)). The program
knows none of these actions.

Use them for infrastructure that no pipeline owns; where a pipeline owns a unit, ask the pipeline with
`git-commit-and-wait` instead, so that the unit's state has one writer.

They run `tofu.sh` in the OpenTofu project's image by digest. That image has no interpreter but its BusyBox shell, so
the script is a POSIX shell script; it leaves the parsing to `tofu` itself. The actions reach no Kubernetes API, so the
runtime carries no `kube.py`.

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/switchover-opentofu.yaml`](../../../deploy/charts/yoink/recipes/switchover-opentofu.yaml) |
| Script of the runtime `switchover-opentofu` | [`tofu.sh`](./tofu.sh) |

| Action | What it does | Changes | `check` |
| --- | --- | --- | --- |
| `tofu-plan` | Plans the configuration with the variables; fails on a plan that destroys or replaces, unless `allowDestroy` | nothing | no |
| `tofu-destroy-plan` | Plans the destruction of everything the configuration manages | nothing | no |
| `tofu-apply-plan` | Applies exactly the plan of its binding `plan` | what the plan says | yes |

## Its resources

The recipe file declares these entries of `procedureCatalog`, in this order.

1. **Binding format** `opentofu-environment`
   ([ClusterBindingFormat](../../../docs/resources/clusterbindingformat.v1alpha2.md)). Environment variables for
   OpenTofu, one file of `/bindings/<binding>` per variable, named as the variable: the backend's and the providers'
   credentials as they document them. `tofu.sh` exports every file of the binding `backend` as a variable.
2. **Binding format** `opentofu-plan`. A plan of `tofu-plan` or `tofu-destroy-plan`, the file `plan.tfplan`, for
   `tofu-apply-plan`.
3. **Action** `tofu-plan` ([SwitchoverAction](../../../docs/resources/switchoveraction.v1alpha2.md)). Runs
   `tofu.sh plan`: copies the configuration from the module source, initialises it with the backend it declares,
   signed in with the binding `backend` (`opentofu-environment`), and plans it with the variables. It fails when the
   plan destroys or replaces a resource, unless `allowDestroy` is `"true"`. Its outputs are described
   [below](#planning-and-applying); `planFile` is a binding output. It has no `check` and no `undo`, changes nothing
   and is `idempotent`.
4. **Action** `tofu-destroy-plan`. Runs `tofu.sh destroy-plan`: plans the destruction of everything the configuration
   manages, with the same binding and outputs as `tofu-plan`. A destroy plan may always destroy. It changes nothing
   and is `idempotent`.
5. **Action** `tofu-apply-plan`. Runs `tofu.sh apply`: applies exactly the plan of its binding `plan`
   (`opentofu-plan`), signed in with `backend`. Its `check` (`tofu.sh check`) plans afresh, a destroy plan when
   `destroy` is `"true"`, and passes when nothing is left to change. It has no `undo` and is not marked `idempotent`.
6. **Runtime** `switchover-opentofu` ([ClusterBackupRuntime](../../../docs/resources/clusterbackupruntime.v1alpha2.md)).
   The OpenTofu project's image (`ghcr.io/opentofu/opentofu:1.13.9`) by digest, from `ghcr.io` with the recovery
   bundle as a second source, with `tofu.sh` at `/procedure`.

## Parameters and bindings

| Action | Parameter | Default | Meaning |
| --- | --- | --- | --- |
| all | `module` | required | The configuration, as a source `tofu init -from-module` takes: an HTTPS archive, a registry module, an object store |
| all | `vars` | `[]` | `<name>=<value>` for the configuration's variables (for `tofu-apply-plan`, only its `check` uses them) |
| `tofu-plan` | `allowDestroy` | `"false"` | `"true"` lets the plan destroy or replace resources |
| `tofu-apply-plan` | `destroy` | `"false"` | `"true"` when the plan is a destroy plan, so that `check` plans a destruction |

| Binding | Format | Files |
| --- | --- | --- |
| `backend` | `opentofu-environment` | One file per environment variable, named as the variable: the backend's and the providers' credentials (`TF_HTTP_PASSWORD`, `AWS_ACCESS_KEY_ID`, ...) |
| `plan` (`tofu-apply-plan`) | `opentofu-plan` | `plan.tfplan`, the output `planFile` of `tofu-plan` or `tofu-destroy-plan` |

The configuration declares its backend itself. The actions copy it into a scratch directory, run `tofu init` with the
backend's credentials from the binding, and keep nothing between steps but the plan.

## Planning and applying

`tofu-plan` and `tofu-destroy-plan` leave four outputs:

| Output | What it holds |
| --- | --- |
| `summary` | Whether the plan changes anything, and how many resources it creates, updates, deletes and replaces |
| `planText` | The plan as `tofu show` prints it, for the confirmation's `show` |
| `plan` | The plan as `tofu show -json` writes it |
| `planFile` | A binding output: the plan file itself |

A plan maps `planFile` to a binding of its own, which the `tofu-apply-plan` step binds as `plan`:

```yaml
bindings:
  - {name: dnsPlan, formatRef: opentofu-plan, from: {phase: activate, step: plan-dns, output: planFile}}
phases:
  activate:
    steps:
      - {name: plan-dns, type: action, actionRef: tofu-plan, bind: {backend: tofuBackend},
         with: {module: "https://config.example.com/units/dns.tar.gz", vars: ["target=stg-dr"]}, network: default}
      - {name: review-dns, type: confirm, message: Apply this plan?, show: [plan-dns.planText]}
      - {name: apply-dns, type: action, actionRef: tofu-apply-plan, bind: {backend: tofuBackend, plan: dnsPlan},
         with: {module: "https://config.example.com/units/dns.tar.gz", vars: ["target=stg-dr"]}, network: default}
```

`tofu apply` refuses a plan whose state changed after it was made, so the apply step changes exactly what the person
confirmed, or nothing. Its `check` plans afresh and finds nothing to change once the plan was applied, so a resumed run
does not apply twice.

!!! warning
    `tofu-apply-plan` has no undo. To take a change back, plan the earlier configuration and apply that plan, or plan
    the destruction of what the change created.

## Customise it

- Keep or move the image's digest in `sharedRuntimes.switchover-opentofu`, for example to the OpenTofu release your
  configurations need, and point its registry at your mirror of `ghcr.io` if you run one.
- Change a parameter's default key by key; a plan's step sets a parameter for one step with `with`, as the `module`
  and `vars` above.

To change the script, change it here and copy it into the recipe file.

## Install

The chart installs the recipe by default. Opt out with `recipes.switchover-opentofu.enabled: false`. It requires no
other recipe. See [Recipes](../../../docs/recipes.md) for how entries of your values merge over the recipe's and how to
copy it.

!!! note
    `procedure_test.go` checks the recipe itself always: that its copy of `tofu.sh` equals this file and that every
    action is valid. With `YOINK_PROCEDURE_IMAGES=1` it runs the actions in the runtime's image against a configuration
    of OpenTofu's built-in provider (`testdata/module`), served as an archive, with its state in an HTTP backend
    (`testdata/server.py`).
