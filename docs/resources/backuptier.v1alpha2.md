<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# BackupTier

## Overview

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `BackupTier`
- Plural: `backuptiers`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

| Field | Type | Description |
| --- | --- | --- |
| `spec.captureEvery` | string | Required. |
| `spec.compression` | object | How the seal compresses the tier's points: zstd at level 3 for every DataSet when unset. |
| `spec.compression.algorithms` | list of string | The algorithms a DataSet or a procedure may choose; the default's alone when unset. |
| `spec.compression.default` | object | The compression of a DataSet that chooses none. Required. |
| `spec.compression.default.algorithm` | string | Required. One of `none`, `zstd`. |
| `spec.compression.default.level` | integer (int32) |  |
| `spec.compression.maxLevel` | integer (int32) | The highest zstd level a DataSet or a procedure may choose; 22 when unset. |
| `spec.compression.minLevel` | integer (int32) | The lowest zstd level a DataSet or a procedure may choose; 1 when unset. |
| `spec.externalPoints` | object | The restore tests of the external points of the tier's stores: the points someone else makes of them, such as a provider's snapshots, which an ExternalPointPolicy lists. Each rule restores a point as a copy at its maker, reads it and removes it again. A store without a tier gets none: its external points are observed only. |
| `spec.externalPoints.restoreTests` | list of object | Required. |
| `spec.externalPoints.restoreTests[].copies` | string | Required. One of `onlineOnly`. |
| `spec.externalPoints.restoreTests[].every` | string | Required. |
| `spec.externalPoints.restoreTests[].select` | list of string | Required. |
| `spec.planRef` | string | Required. |
| `spec.requiredDomainsByAge` | list of object |  |
| `spec.requiredDomainsByAge[].min` | integer | Required. |
| `spec.requiredDomainsByAge[].through` | string | Required. |
| `spec.restoreTests` | list of object | Required. |
| `spec.restoreTests[].copies` | string | Required. One of `onlineOnly`. |
| `spec.restoreTests[].every` | string | Required. |
| `spec.restoreTests[].select` | list of string | Required. |
| `spec.retentionRef` | string | Required. |
