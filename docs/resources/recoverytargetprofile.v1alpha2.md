<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# RecoveryTargetProfile

## Overview

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `RecoveryTargetProfile`
- Plural: `recoverytargetprofiles`
- Scope: one namespace

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

| Field | Type | Description |
| --- | --- | --- |
| `spec.bindings` | map of object | Required. |
| `spec.bindings.*.configRef` | string |  |
| `spec.bindings.*.from` | string |  |
| `spec.bindings.*.grant` | list of string |  |
| `spec.bindings.*.inputs` | list of string |  |
| `spec.bindings.*.volumes` | list of object |  |
| `spec.bindings.*.volumes[].access` | string | Required. One of `readOnly`, `readWrite`. |
| `spec.bindings.*.volumes[].name` | string | Required. |
| `spec.isolation` | string | Required. One of `private`. |
| `spec.requires` | map of object |  |
| `spec.requires.*.dataSetRef` | object | Required. |
| `spec.requires.*.dataSetRef.name` | string | Required. |
| `spec.requires.*.from` | string | Required. One of `recoveryPointSet`. |
| `spec.requires.*.match` | string | Required. One of `recordedCompatiblePoint`. |
| `spec.services` | map of object | Required. |
| `spec.services.*.configRef` | string |  |
| `spec.services.*.imageRef` | string | Required. |
| `spec.services.*.initializeFrom` | string |  |
| `spec.services.*.inputs` | list of string |  |
| `spec.services.*.kind` | string | One of `ClusterRecoveryService`, `RecoveryService`. Default: `"ClusterRecoveryService"`. |
| `spec.services.*.outputs` | list of string |  |
| `spec.services.*.volumes` | list of object |  |
| `spec.services.*.volumes[].access` | string | Required. One of `readOnly`, `readWrite`. |
| `spec.services.*.volumes[].name` | string | Required. |
| `spec.storage` | object | Required. |
| `spec.storage.encryption` | string | Required. One of `required`. |
| `spec.storage.lifetime` | string | Required. One of `request`. |
