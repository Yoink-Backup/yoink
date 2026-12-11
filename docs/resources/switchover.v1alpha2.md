<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# Switchover

## Overview

Switchover is the record of one switchover run, which the run writes into its target cluster when it ends: its phases and steps as they ran, who confirmed what, and its outcome, without any output marked secret. The console lists it as it lists restores.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `Switchover`
- Plural: `switchovers`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

The run as it ran: its plan, clusters, outcome and points, and its phases and steps.

| Field | Type | Description |
| --- | --- | --- |
| `spec.ended` | string (date-time) | When the run ended. |
| `spec.mode` | string | The plan's mode, fresh or adopt. Required. One of `fresh`, `adopt`. |
| `spec.outcome` | string | How the run ended or stands: Running, Succeeded, Failed, Interrupted, Stopped (it ended at an earlier phase, --until), RolledBack, Discarded, Abandoned, or Retired once its retire succeeded. Required. |
| `spec.phases` | list of object | The phases as they ran, in order. |
| `spec.phases[].name` | string | The phase, such as provision or verify. Required. |
| `spec.phases[].state` | string | How the phase ended or stands, such as Running, Succeeded, Failed or Interrupted. Required. |
| `spec.phases[].steps` | list of object | The phase's steps as they ran. |
| `spec.phases[].steps[].action` | string | The action or the procedure's action the step ran. |
| `spec.phases[].steps[].attempts` | integer | How often the step ran. |
| `spec.phases[].steps[].confirmations` | list of object | Who confirmed the step, and when. |
| `spec.phases[].steps[].confirmations[].at` | string (date-time) | When they confirmed. Required. |
| `spec.phases[].steps[].confirmations[].by` | string | The person who confirmed, as the workstation names them, with (--confirm) when the phrase was given ahead. Required. |
| `spec.phases[].steps[].confirmations[].point` | string | before, after or step. Required. |
| `spec.phases[].steps[].error` | string | Why the step failed. |
| `spec.phases[].steps[].name` | string | The step's name in its phase. Required. |
| `spec.phases[].steps[].outputs` | map of string | Its plain outputs. |
| `spec.phases[].steps[].state` | string | How the step ended or stands, such as Succeeded, Failed, Skipped, Undone or Interrupted. Required. |
| `spec.phases[].steps[].type` | string | The step's type: action, procedure, data, backup, confirm or reset. Required. |
| `spec.plan` | string | The SwitchoverPlan's name. Required. |
| `spec.planDigest` | string | The SHA-256 of the plan the run ran. |
| `spec.points` | map of string | The points the run took, by data set. |
| `spec.runBy` | string | The person who ran it, as the workstation names them. |
| `spec.runID` | string | The run's ID, sw-&lt;its start in UTC as yyyymmddthhmmssz&gt;-&lt;four hex digits&gt;, which also names the object. Required. |
| `spec.source` | string | The source cluster, as the plan names it. Required. |
| `spec.started` | string (date-time) | When the run started. |
| `spec.target` | string | The target cluster, as the plan names it. Required. |
