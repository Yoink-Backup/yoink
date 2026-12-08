<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# BackupQuota

## Overview

BackupQuota limits the bytes the platform's repositories hold: of the whole cluster's data sets, or of each namespace it names. It counts stored bytes, all copies at all sites, compressed and encrypted, and never the points the platform did not make (an External data set's). The repositories lock every object, so a quota deletes nothing: it warns at 80 % of its limit, is exceeded at the limit and, only with enforcement Refuse, refuses new captures and the enrollment of new data sets in its scope while it is exceeded. Every quota that applies to a data set applies at once, with a data set's own (DataSet spec.quota); the one with the least room left binds.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `BackupQuota`
- Plural: `backupquotas`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

BackupQuotaSpec is a part of the BackupQuota schema.

| Field | Type | Description |
| --- | --- | --- |
| `spec.enforcement` | string | What an exceeded quota does. Warn (the default) only reports: backups go on. Refuse also refuses new captures and, for a cluster's or namespace's quota, the enrollment of new data sets, until the scope is below the limit again. Neither deletes anything. One of `Warn`, `Refuse`. Default: `"Warn"`. |
| `spec.namespaces` | list of string | The namespaces a quota of scope Namespace applies to, each with the whole limit for itself; every namespace when unset. |
| `spec.scope` | string | What the limit counts. Cluster: every data set of the cluster together. Namespace: the data sets of one namespace, for each namespace of namespaces on its own. Required. One of `Cluster`, `Namespace`. |
| `spec.storedBytes` | integer or string | The limit: the bytes the platform's repositories may hold of the scope, all copies at all sites, as stored (compressed and encrypted), as a quantity such as 500Gi. Required. |

## status

BackupQuotaStatus is what the coordinator found of the quota.

| Field | Type | Description |
| --- | --- | --- |
| `status.measured` | string (date-time) | When the sizes the status rests on were measured: the oldest listing among the repositories. |
| `status.observedGeneration` | integer (int64) | The quota's generation the status is of. |
| `status.scopes` | list of object | The quota's use per scope: the cluster (no namespace), or each namespace it applies to that holds a data set. |
| `status.scopes[].dataSets` | integer | How many data sets count. Required. |
| `status.scopes[].namespace` | string | The namespace; unset for the cluster. |
| `status.scopes[].projectedBytes` | integer (int64) | The stored bytes expected once as much expires as is written. Required. |
| `status.scopes[].refusing` | boolean | Whether the quota refuses new captures and enrollments in the scope now. |
| `status.scopes[].state` | string | Ok, Warning from 80 % of the limit or projected over it, Exceeded at the limit. Required. One of `Ok`, `Warning`, `Exceeded`. |
| `status.scopes[].usedBytes` | integer (int64) | The stored bytes of the scope's data sets. Required. |
| `status.state` | string | The worst state among the quota's scopes. One of `Ok`, `Warning`, `Exceeded`. |
