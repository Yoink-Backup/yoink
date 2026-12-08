<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# RecoveryTargetProfile

## Overview

What a restore runs against, for this namespace's procedures: the private recovery services of its target and the bindings its restore and verify steps take from their outputs.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `RecoveryTargetProfile`
- Plural: `recoverytargetprofiles`
- Scope: one namespace

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

The target: its recovery services, the bindings the restore and verify steps take from their outputs, its isolation, its storage and what it requires.

| Field | Type | Description |
| --- | --- | --- |
| `spec.bindings` | map of object | The bindings the restore and verify steps use, by name: each takes a service's output (from). Required. |
| `spec.bindings.*.configRef` | string | The ClusterBindingFormat the step receives the binding's keys through. |
| `spec.bindings.*.from` | string | The output the binding takes: &lt;service&gt;.&lt;output&gt;. |
| `spec.bindings.*.grant` | list of string | Not read by the program yet. |
| `spec.bindings.*.inputs` | list of string | Not read by the program yet. |
| `spec.bindings.*.volumes` | list of object | Not read by the program yet. |
| `spec.bindings.*.volumes[].access` | string | readOnly or readWrite. Required. One of `readOnly`, `readWrite`. |
| `spec.bindings.*.volumes[].name` | string | The volume's name. Required. |
| `spec.isolation` | string | private: the target reaches nothing, which an isolation check proves before anything is restored. Required. One of `private`. |
| `spec.requires` | map of object | Points of other data sets the target needs. Not read by the program yet. |
| `spec.requires.*.dataSetRef` | object | The data set whose point is needed. Required. |
| `spec.requires.*.dataSetRef.name` | string | The data set's name. Required. |
| `spec.requires.*.from` | string | recoveryPointSet: the point comes from the same recovery point set. Required. One of `recoveryPointSet`. |
| `spec.requires.*.match` | string | recordedCompatiblePoint: the point the restored point recorded as compatible. Required. One of `recordedCompatiblePoint`. |
| `spec.services` | map of object | The recovery services the target runs, by name. Required. |
| `spec.services.*.configRef` | string | Not read by the program yet. |
| `spec.services.*.imageRef` | string | The recovery service the target runs, by name. Required. |
| `spec.services.*.initializeFrom` | string | Not read by the program yet. |
| `spec.services.*.inputs` | list of string | Not read by the program yet. |
| `spec.services.*.kind` | string | The kind of the recovery service imageRef names: ClusterRecoveryService, or RecoveryService, a service of the profile's namespace. One of `ClusterRecoveryService`, `RecoveryService`. Default: `"ClusterRecoveryService"`. |
| `spec.services.*.outputs` | list of string | Not read by the program yet. |
| `spec.services.*.volumes` | list of object | Not read by the program yet. |
| `spec.services.*.volumes[].access` | string | readOnly or readWrite. Required. One of `readOnly`, `readWrite`. |
| `spec.services.*.volumes[].name` | string | The volume's name. Required. |
| `spec.storage` | object | The target's volumes: encrypted, and removed with the Restore. Required. |
| `spec.storage.encryption` | string | required: the target's volumes are encrypted. Required. One of `required`. |
| `spec.storage.lifetime` | string | request: the target's volumes live as long as the Restore. Required. One of `request`. |
