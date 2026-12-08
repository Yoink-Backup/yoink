<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# ClusterBackupGrant

## Overview

An administrator's rule for the credentials a procedure's step gets of its subject: per subject kind, which Secret of the DataSet's namespace holds the credential and which of its keys the step receives, and which files, tokens or volume snapshot it gets besides. A procedure's binding names a grant (grantRef); neither the procedure nor the app operator names a Secret.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `ClusterBackupGrant`
- Plural: `clusterbackupgrants`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

The credentials the grant gives a step, per subject kind.

| Field | Type | Description |
| --- | --- | --- |
| `spec.description` | string | What the grant gives, for people. |
| `spec.subjects` | list of object | One rule per subject kind (apiVersion and kind). Required. |
| `spec.subjects[].apiServerToken` | object | A short-lived token of the subject, a ServiceAccount of the DataSet's namespace, for the API server itself: the one way a step signs in to the cluster, for a procedure whose store is the cluster's own state. The coordinator requests it per step, bound to a Secret of the step's Job and expiring with the step, only for an account whose annotation yoink-backup.org/api-server-token names this grant and that the platform lets it request tokens of. The step gets the keys token and ca.crt. |
| `spec.subjects[].apiServerToken.expirationSeconds` | integer | At most how long the token lives; it expires with the step's deadline before that. Default: `3600`. |
| `spec.subjects[].apiVersion` | string | The subject kind's API version. Required. |
| `spec.subjects[].files` | map of list of object | Groups of read-only files, each from named Secrets and ConfigMaps of the DataSet's namespace. |
| `spec.subjects[].files.*[].configMap` | string | The ConfigMap the files come from; one of secret and configMap. |
| `spec.subjects[].files.*[].items` | list of object | The keys that become files, each at its path. Required. |
| `spec.subjects[].files.*[].items[].key` | string | The Secret's or ConfigMap's key. Required. |
| `spec.subjects[].files.*[].items[].mode` | integer | 0400 to 0555: readable, never writable |
| `spec.subjects[].files.*[].items[].path` | string | The file's relative path in its group, unique in it. Required. |
| `spec.subjects[].files.*[].secret` | string | The Secret the files come from; one of secret and configMap. |
| `spec.subjects[].keys` | list of string | The keys of the granted Secret the step receives; required with secret. |
| `spec.subjects[].kind` | string | The subject's kind. Required. |
| `spec.subjects[].secret` | object | The Secret in the DataSet's namespace: the string field nameFrom of the subject, followed by suffix. |
| `spec.subjects[].secret.nameFrom` | string | The subject's string field, a dotted path such as spec.credentialsSecret, whose value starts the Secret's name. Required. |
| `spec.subjects[].secret.suffix` | string | What follows the field's value in the Secret's name. |
| `spec.subjects[].serviceAccountToken` | object | A projected token of the step's own account for this audience alone, which a store's own authentication reviews; the coordinator refuses the API server's audiences. |
| `spec.subjects[].serviceAccountToken.audience` | string | The token's only audience. Required. |
| `spec.subjects[].serviceAccountToken.expirationSeconds` | integer | How long the token lives: 600 to 3600 seconds. Default: `600`. |
| `spec.subjects[].volumeSnapshot` | object | A frozen, read-only copy of the subject's claim prefix + &lt;claim.nameFrom&gt; + suffix, taken as a VolumeSnapshot of snapshotClassName when the step is prepared and restored into a claim of its own. |
| `spec.subjects[].volumeSnapshot.claim` | object | The subject's claim, by name. Required. |
| `spec.subjects[].volumeSnapshot.claim.nameFrom` | string | The subject's string field, a dotted path, whose value is the middle of the claim's name. Required. |
| `spec.subjects[].volumeSnapshot.claim.prefix` | string | What precedes the field's value in the claim's name. |
| `spec.subjects[].volumeSnapshot.claim.suffix` | string | What follows the field's value in the claim's name. |
| `spec.subjects[].volumeSnapshot.snapshotClassName` | string | The VolumeSnapshotClass of the snapshot. Required. |
