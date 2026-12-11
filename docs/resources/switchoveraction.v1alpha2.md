<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# SwitchoverAction

## Overview

SwitchoverAction is one reusable step of a switchover: a runtime, a command, its parameters, the bindings it needs, its outputs, and optionally a check and an undo (docs/switchover.md).

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `SwitchoverAction`
- Plural: `switchoveractions`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

The action: its runtime, parameters, bindings and outputs, the command it runs, and its check and undo.

| Field | Type | Description |
| --- | --- | --- |
| `spec.bindings` | map of object | The bindings the action needs, by its own names, which a plan step maps to the plan's. |
| `spec.bindings.*.formatRef` | string | The ClusterBindingFormat of its keys. Required. |
| `spec.bindings.*.optional` | boolean | Whether a step runs without it when the plan's binding it names comes from a step's output (from) and that step has not succeeded in the run: the step then sees no /bindings/&lt;name&gt;. A succeeded step's secret output that the run does not hold is still given with --bind, and a binding given with --bind always reaches the step. |
| `spec.check` | object | Exits 0 when what run does is done already, which makes the step resumable. |
| `spec.check.exec` | list of string | The program and its arguments, with $(parameters.&lt;name&gt;) and $(parameters.&lt;name&gt;\[\*\]) expanded. Required. |
| `spec.description` | string | What the action does, and how it asks the owner of what it changes. |
| `spec.idempotent` | boolean | Whether run may be repeated after an interruption. |
| `spec.outputs` | list of object | What the action reports, each a file of /work/out: a value later steps name, or a binding. |
| `spec.outputs[].binding` | boolean | A binding for later steps: a directory of key files. |
| `spec.outputs[].name` | string | The output's name, which a plan's binding (from.output) and a confirmation's show name. Required. |
| `spec.outputs[].path` | string | The file of /work/out the action writes it to. Required. |
| `spec.outputs[].secret` | boolean | Never journalled in plain text. |
| `spec.parameters` | map of object | The action's parameters, by name. |
| `spec.parameters.*.default` | any | The value when a step sets none; without one the parameter is required. |
| `spec.parameters.*.description` | string | What the parameter means, for the plan's review. |
| `spec.parameters.*.enum` | list of string | The values the action takes: a string parameter's value, or each item of a list parameter, is one of them. |
| `spec.parameters.*.type` | string | The JSON type a step's value must have: string, list (an array), bool, number or object. Required. One of `string`, `list`, `bool`, `number`, `object`. |
| `spec.readOnly` | boolean | Whether the action changes nothing: it only reads, waits and reports. A plan step of it is a check (its kind) unless the step says otherwise. A readOnly action has no undo. |
| `spec.run` | object | The command that does what the action does. Required. |
| `spec.run.exec` | list of string | The program and its arguments, with $(parameters.&lt;name&gt;) and $(parameters.&lt;name&gt;\[\*\]) expanded. Required. |
| `spec.runtimeRef` | object | The runtime whose upstream image runs the action. Required. |
| `spec.runtimeRef.kind` | string | ClusterBackupRuntime, the one kind an action names. Required. One of `ClusterBackupRuntime`. |
| `spec.runtimeRef.name` | string | The runtime's name. Required. |
| `spec.undo` | object | Takes back what run did, from run's record (/work/record.json). |
| `spec.undo.exec` | list of string | The program and its arguments, with $(parameters.&lt;name&gt;) and $(parameters.&lt;name&gt;\[\*\]) expanded. Required. |
| `spec.waits` | object | The parameters that name what the action waits for, so that a plan's review refuses a wait on a condition the resource's kind never sets. |
| `spec.waits.condition` | string | The parameter that names the condition, as &lt;type&gt;=&lt;status&gt; or &lt;type&gt;; an empty value waits on none. Required. |
| `spec.waits.resource` | string | The parameter that names the resource, as &lt;group&gt;/&lt;resource&gt; (core/&lt;resource&gt; for the core group). Required. |
