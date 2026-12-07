<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# Switchover

## Overview

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `Switchover`
- Plural: `switchovers`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

| Field | Type | Description |
| --- | --- | --- |
| `spec.ended` | string (date-time) |  |
| `spec.mode` | string | Required. One of `fresh`, `adopt`. |
| `spec.outcome` | string | Required. |
| `spec.phases` | list of object |  |
| `spec.phases[].name` | string | Required. |
| `spec.phases[].state` | string | Required. |
| `spec.phases[].steps` | list of object |  |
| `spec.phases[].steps[].action` | string |  |
| `spec.phases[].steps[].attempts` | integer |  |
| `spec.phases[].steps[].confirmations` | list of object |  |
| `spec.phases[].steps[].confirmations[].at` | string (date-time) | Required. |
| `spec.phases[].steps[].confirmations[].by` | string | Required. |
| `spec.phases[].steps[].confirmations[].point` | string | before, after or step. Required. |
| `spec.phases[].steps[].error` | string |  |
| `spec.phases[].steps[].name` | string | Required. |
| `spec.phases[].steps[].outputs` | map of string | Its plain outputs. |
| `spec.phases[].steps[].state` | string | Required. |
| `spec.phases[].steps[].type` | string | Required. |
| `spec.plan` | string | Required. |
| `spec.planDigest` | string |  |
| `spec.points` | map of string | The points the run took, by data set. |
| `spec.runBy` | string | The person who ran it, as the workstation names them. |
| `spec.runID` | string | Required. |
| `spec.source` | string | Required. |
| `spec.started` | string (date-time) |  |
| `spec.target` | string | Required. |
