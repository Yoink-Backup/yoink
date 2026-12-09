# OpenTofu switchover actions

## Overview

The recipe `switchover-opentofu` declares actions that plan an OpenTofu configuration into a plan file, write the plan
as text for a confirmation to show, and apply exactly that file. The recipe is an example to change, not a part of
Yoink!: the program knows none of these actions. [Switchover actions](../README.md) covers what all switchover recipes
share: how actions are declared, their conventions, how to install and change a recipe, and the recipes' tests.

| | |
| --- | --- |
| Recipe | [`deploy/charts/yoink/recipes/switchover-opentofu.yaml`](../../../deploy/charts/yoink/recipes/switchover-opentofu.yaml) |
| Runtime `switchover-opentofu` | The OpenTofu project's image (`ghcr.io/opentofu/opentofu:1.13.9`) by digest, with [`tofu.sh`](./tofu.sh). Move the digest to the OpenTofu release your configurations need |
| Requires | No other recipe: the actions reach no Kubernetes API |
| Image test | Against a configuration of OpenTofu's built-in provider (`testdata/module`), served as an archive, with its state in an HTTP backend (`testdata/server.py`) |

Use the actions for infrastructure that no pipeline owns. Where a pipeline owns a unit, ask the pipeline with
`git-commit-and-wait` instead, so that the unit's state has one writer.

The OpenTofu image has no interpreter but its BusyBox shell, so `tofu.sh` is a POSIX shell script; it leaves the
parsing to `tofu` itself.

## Actions

| Action | What it does | Bindings | Changes | `check` | `undo` | `idempotent` |
| --- | --- | --- | --- | --- | --- | --- |
| `tofu-plan` | Plans the configuration with the variables. Fails when the plan destroys or replaces a resource, unless `allowDestroy` is `"true"` | `backend` | nothing | no | no | yes |
| `tofu-destroy-plan` | Plans the destruction of everything the configuration manages. A destroy plan may always destroy | `backend` | nothing | no | no | yes |
| `tofu-apply-plan` | Applies exactly the plan of its binding `plan` | `backend`, `plan` | what the plan says | yes: plans afresh, a destroy plan when `destroy` is `"true"`, and passes when nothing is left to change | no | no |

The recipe declares both binding formats:

| Binding | Format | Files of `/bindings/<binding>` |
| --- | --- | --- |
| `backend` | `opentofu-environment` | One file per environment variable, named as the variable: the backend's and the providers' credentials as they document them (such as `TF_HTTP_PASSWORD` or `AWS_ACCESS_KEY_ID`). `tofu.sh` exports every file as a variable |
| `plan` | `opentofu-plan` | `plan.tfplan`, the output `planFile` of `tofu-plan` or `tofu-destroy-plan` |

The configuration declares its backend itself. The actions copy the configuration from the module source into a
scratch directory,
run `tofu init` with the backend's credentials from the binding, and keep nothing between steps but the plan.

## Parameters

| Action | Parameter | Default | Meaning |
| --- | --- | --- | --- |
| all | `module` | required | The configuration, as a source `tofu init -from-module` takes: an HTTPS archive, a registry module, an object store |
| all | `vars` | `[]` | `<name>=<value>` for the configuration's variables (for `tofu-apply-plan`, only its `check` uses them) |
| `tofu-plan` | `allowDestroy` | `"false"` | `"true"` lets the plan destroy or replace resources |
| `tofu-apply-plan` | `destroy` | `"false"` | `"true"` when the plan is a destroy plan, so that `check` plans a destruction |

`tofu-plan` and `tofu-destroy-plan` leave four outputs:

| Output | What it holds |
| --- | --- |
| `summary` | Whether the plan changes anything, and how many resources it creates, updates, deletes and replaces |
| `planText` | The plan as `tofu show` prints it, for the confirmation's `show` |
| `plan` | The plan as `tofu show -json` writes it |
| `planFile` | A binding output: the plan file itself |

## Example

A plan maps `planFile` to a binding of its own, which the `tofu-apply-plan` step binds as `plan`:

```yaml
bindings:
  - {name: tofuBackend, formatRef: opentofu-environment}   # the directory you pass with --bind tofuBackend=<dir>
  - {name: dnsPlan, formatRef: opentofu-plan, from: {phase: activate, step: plan-dns, output: planFile}}
phases:
  activate:
    steps:
      - {name: plan-dns, type: action, actionRef: tofu-plan, bind: {backend: tofuBackend},
         with: {module: "https://config.example.com/units/dns.tar.gz", vars: ["target=stg-dr"]}, network: default}
      - {name: review-dns, type: confirm, message: "Apply this plan?", show: [plan-dns.planText]}
      - {name: apply-dns, type: action, actionRef: tofu-apply-plan, bind: {backend: tofuBackend, plan: dnsPlan},
         with: {module: "https://config.example.com/units/dns.tar.gz", vars: ["target=stg-dr"]}, network: default}
```

`tofu apply` refuses a plan whose state changed after it was made, so the apply step changes exactly what the person
confirmed, or nothing. The action's `check` finds nothing to change once the plan was applied, so a resumed run does not
apply twice.

!!! warning
    `tofu-apply-plan` has no undo. To take a change back, plan the earlier configuration and apply that plan, or plan
    the destruction of what the change created.
