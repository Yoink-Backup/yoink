<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# ClusterBackupImport

## Overview

The right, for at most a day, to restore named data sets of another cluster's repositories into stores of this cluster: a person creates it with their own identity when this cluster succeeds the other in a switchover. It names the other cluster's repositories, a Secret of the platform's namespace with a reader credential for them, a Secret with the decryption keys of the mapped namespaces only, and each pair of the other cluster's data set and this cluster's data set it may restore into. A Restore into a data set's store names it (spec.import); the broker serves that Restore's reads of the other cluster's point with the import's credential and keys until it expires, and refuses every read after that, for a pair it does not list, and once it is gone.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `ClusterBackupImport`
- Plural: `clusterbackupimports`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

ClusterBackupImportSpec names the other cluster's repositories, the Secrets that read and decrypt them, the pairs of data sets it serves and when it expires.

| Field | Type | Description |
| --- | --- | --- |
| `spec.credentialsRef` | object | A Secret of the platform's namespace with the keys access\_key and secret\_key: a reader credential for the repositories, issued for this import, which never writes or deletes. Required. |
| `spec.credentialsRef.name` | string | The Secret's name. Required. |
| `spec.dataSets` | list of object | Each pair of the other cluster's data set and this cluster's data set a Restore may restore into through the import, each as &lt;namespace&gt;/&lt;name&gt;. Required. |
| `spec.dataSets[].from` | string | The other cluster's data set, &lt;namespace&gt;/&lt;name&gt;. Required. |
| `spec.dataSets[].to` | string | This cluster's data set it may restore into, &lt;namespace&gt;/&lt;name&gt;. Required. |
| `spec.expires` | string (date-time) | When the import ends: at most a day after it was created. After it, the broker serves no read through it. Required. |
| `spec.keysRef` | object | A Secret of the platform's namespace whose keys are the other cluster's namespaces of the mapped data sets and whose values are each namespace's decryption key (an age identity), and no other namespace's. Required. |
| `spec.keysRef.name` | string | The Secret's name. Required. |
| `spec.repositories` | list of object | The other cluster's repositories, read in this order: the first that holds a point serves it. Required. |
| `spec.repositories[].bucket` | string | The backups' repository, &lt;region&gt;/&lt;bucket&gt;: its region signs the requests. Required. |
| `spec.repositories[].endpoint` | string | The object storage's S3 endpoint, an HTTPS base URL. Required. |
| `spec.repositories[].objectBucket` | string | The objects repository of the same region, &lt;region&gt;/&lt;bucket&gt;: where the objects that points reference lie. |
| `spec.repositories[].pathStyle` | boolean | Address buckets by path (&lt;endpoint&gt;/&lt;bucket&gt;) instead of by host name (&lt;bucket&gt;.&lt;host&gt;). |
| `spec.repositories[].site` | string | The site the repository belongs to, a name for messages. Required. |
| `spec.sourceCluster` | string | The other cluster, as its repositories name it: the first path element of its points' keys. Required. |

## status

ClusterBackupImportStatus is what the coordinator found of the import: Ready while it serves, Expired once it ended.

| Field | Type | Description |
| --- | --- | --- |
| `status.conditions` | list of object | Ready while the import serves; Expired once it ended. |
| `status.conditions[].lastTransitionTime` | string (date-time) | When the condition's status last changed. Required. |
| `status.conditions[].message` | string | What the condition says, in words for people. Required. |
| `status.conditions[].observedGeneration` | integer (int64) | The generation the status is of. |
| `status.conditions[].reason` | string | Why the condition has its status, in a form for programs to match. Required. |
| `status.conditions[].status` | string | Whether the condition holds: True, False or Unknown. Required. One of `True`, `False`, `Unknown`. |
| `status.conditions[].type` | string | What the condition is about, such as Ready. Required. |
| `status.observedGeneration` | integer (int64) | The import's generation the status is of. |
