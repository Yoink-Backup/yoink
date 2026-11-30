# OpenTofu switchover actions

## Overview

These actions plan an OpenTofu configuration to a file, show the plan for a confirmation, and apply exactly that file.
Use them for infrastructure that no pipeline owns; where a pipeline owns a unit, ask the pipeline with
`git-commit-and-wait` instead, so that the unit's state has one writer.

They run `tofu.sh` in the OpenTofu project's image by digest. That image has no interpreter but its BusyBox shell, so
the script is a POSIX shell script; it leaves the parsing to `tofu` itself.

| Action | What it does | Changes | `check` |
| --- | --- | --- | --- |
| `tofu-plan` | Plans the configuration with the variables; fails on a plan that destroys or replaces, unless `allowDestroy` | nothing | no |
| `tofu-destroy-plan` | Plans the destruction of everything the configuration manages | nothing | no |
| `tofu-apply-plan` | Applies exactly the plan of its binding `plan` | what the plan says | yes |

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
