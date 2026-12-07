<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# ClusterBackupGrant

## Overview

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `ClusterBackupGrant`
- Plural: `clusterbackupgrants`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

| Field | Type | Description |
| --- | --- | --- |
| `spec.description` | string |  |
| `spec.subjects` | list of object | Required. |
| `spec.subjects[].apiServerToken` | object | A short-lived token of the subject, a ServiceAccount of the DataSet's namespace, for the API server itself: the one way a step signs in to the cluster, for a procedure whose store is the cluster's own state. The coordinator requests it per step, bound to a Secret of the step's Job and expiring with the step, only for an account whose annotation yoink-backup.org/api-server-token names this grant and that the platform lets it request tokens of. The step gets the keys token and ca.crt. |
| `spec.subjects[].apiServerToken.expirationSeconds` | integer | At most how long the token lives; it expires with the step's deadline before that. Default: `3600`. |
| `spec.subjects[].apiVersion` | string | Required. |
| `spec.subjects[].files` | map of list of object | Groups of read-only files, each from named Secrets and ConfigMaps of the DataSet's namespace. |
| `spec.subjects[].files.*[].configMap` | string |  |
| `spec.subjects[].files.*[].items` | list of object | Required. |
| `spec.subjects[].files.*[].items[].key` | string | Required. |
| `spec.subjects[].files.*[].items[].mode` | integer | 0400 to 0555: readable, never writable |
| `spec.subjects[].files.*[].items[].path` | string | Required. |
| `spec.subjects[].files.*[].secret` | string |  |
| `spec.subjects[].keys` | list of string |  |
| `spec.subjects[].kind` | string | Required. |
| `spec.subjects[].secret` | object | The Secret in the DataSet's namespace: the string field nameFrom of the subject, followed by suffix. |
| `spec.subjects[].secret.nameFrom` | string | Required. |
| `spec.subjects[].secret.suffix` | string |  |
| `spec.subjects[].serviceAccountToken` | object | A projected token of the step's own account for this audience alone, which a store's own authentication reviews; the coordinator refuses the API server's audiences. |
| `spec.subjects[].serviceAccountToken.audience` | string | Required. |
| `spec.subjects[].serviceAccountToken.expirationSeconds` | integer | Default: `600`. |
| `spec.subjects[].volumeSnapshot` | object | A frozen, read-only copy of the subject's claim prefix + &lt;claim.nameFrom&gt; + suffix, taken as a VolumeSnapshot of snapshotClassName when the step is prepared and restored into a claim of its own. |
| `spec.subjects[].volumeSnapshot.claim` | object | Required. |
| `spec.subjects[].volumeSnapshot.claim.nameFrom` | string | Required. |
| `spec.subjects[].volumeSnapshot.claim.prefix` | string |  |
| `spec.subjects[].volumeSnapshot.claim.suffix` | string |  |
| `spec.subjects[].volumeSnapshot.snapshotClassName` | string | Required. |
