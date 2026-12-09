<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# ExternalPointPolicy

## Overview

ExternalPointPolicy observes the recovery points someone else makes of a kind of store, such as the snapshots a provider takes of every managed database: it names the stores, the procedure that lists the points and the credential the listing runs with. Enrollment registers one External DataSet per resource the stores name, and the coordinator runs the procedure's list action once per poll for all of them together.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `ExternalPointPolicy`
- Plural: `externalpointpolicies`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

ExternalPointPolicySpec is what an ExternalPointPolicy declares.

| Field | Type | Description |
| --- | --- | --- |
| `spec.copyAccess` | object | Who a restore's copy may admit: a copy whose access list admits only these addresses is restricted, reachable but not exposed, and passes to verify. The restore and close steps read them as $(copy.allowedAddresses): an argument that is nothing else becomes one argument per address, anywhere else they are joined by commas. |
| `spec.copyAccess.allowedAddresses` | list of string | CIDRs, each at most a /24 of IPv4 or a /56 of IPv6: never every address. Required. |
| `spec.copyAccess.releaseExposedAfter` | string | How long the coordinator's listing may show a copy admitting addresses beyond these before the coordinator ends the copy's restore and releases the copy; 1m when unset. It reads each copy's access list where the procedure's externalPoints.copies.restricted says, every 30 seconds while a copy is not dealt with. |
| `spec.credentials` | object | The credential the list steps run with: a Secret of the platform's namespace for external points, whose keys become the steps' environment variables. A read-only key is enough for listing. No data namespace holds it. |
| `spec.credentials.restoreMaxAge` | string | How old the restore credential may grow before the policy's condition RestoreCredentialFresh turns False: the credential is meant to be minted anew for every run or every few hours, never to lie in the cluster for good. 2h when unset. |
| `spec.credentials.restoreSecretRef` | object | The credential the restore and release steps run with: a second Secret of the platform's namespace for external points, whose keys become those steps' environment variables. It may create and delete what the points' maker holds, so it is meant to be short-lived: minted by the hosting for each run or every few hours, such as by a secret generator, with an expiry at its issuer. The list and verify steps never see it. Without it the policy's points are observed only. |
| `spec.credentials.restoreSecretRef.name` | string | The Secret's name. Required. |
| `spec.credentials.secretRef` | object | The list and verify steps' credential: a Secret of the platform's namespace for external points, whose keys become their environment variables. Required. |
| `spec.credentials.secretRef.name` | string | The Secret's name. Required. |
| `spec.dataSetName` | object | How each store's External DataSet is named. |
| `spec.dataSetName.suffix` | string | What follows the store's name, so the DataSet stands beside the store's Sealed one. Default: `"-external"`. |
| `spec.pollEvery` | string | How often the points are listed. Default: `"15m"`. |
| `spec.procedureRef` | object | The procedure of External points whose list action lists them. Its steps run in the platform's own namespace, so it is a cluster procedure. Required. |
| `spec.procedureRef.kind` | string | ClusterBackupProcedure, the one kind a policy names. Required. One of `ClusterBackupProcedure`. |
| `spec.procedureRef.name` | string | The ClusterBackupProcedure's name; it declares the list, restore, verify and release actions. Required. |
| `spec.resources` | list of object | Resources at the points' maker that no Kubernetes object stands for, such as a database another tool manages: each gets an External DataSet of the name it gives, kept like a subject's and deleted when the entry goes. Reading them needs no right on any store kind. A resource whose DataSet a subject's also is gets none, and the policy's condition ResourceConflict names it. |
| `spec.resources[].dataSet` | object | The External DataSet of the resource, by its own name: no suffix is added. Required. |
| `spec.resources[].dataSet.name` | string | The DataSet's name. Required. |
| `spec.resources[].dataSet.namespace` | string | The DataSet's namespace. Required. |
| `spec.resources[].resourceID` | string | The resource as its points name it (a listed point's resource). Required. |
| `spec.resources[].tier` | string | The tier whose externalPoints.restoreTests test the resource's points, as a store's tierAnnotation names one; observed only when unset. |
| `spec.source` | map of string | What one listing covers, as the list steps read it: $(source.&lt;name&gt;) in a step's arguments and environment, such as the project whose points to list. |
| `spec.subjects` | list of object | The stores whose points the policy observes, by their Kubernetes objects. |
| `spec.subjects[].apiVersion` | string | The store kind's API version. Required. |
| `spec.subjects[].dataSetNamespace` | string | The namespace of a cluster-scoped store's DataSet. |
| `spec.subjects[].dataSetNamespaceFrom` | string | The field of a cluster-scoped store that holds the namespace of its DataSet. |
| `spec.subjects[].kind` | string | The store's kind. Required. |
| `spec.subjects[].labelSelector` | string | Selects only stores with these labels, as a Kubernetes label selector. |
| `spec.subjects[].notOwnerWhen` | object | Marks a store that names a resource it does not own, such as one that only reads another store's database: it gets no DataSet, and the resource's points belong to the store that owns it. |
| `spec.subjects[].notOwnerWhen.equals` | string | The value the field at path must have. Required. |
| `spec.subjects[].notOwnerWhen.path` | string | ExternalPointsPath is where a field stands within one item of the tool's JSON: keys joined by dots. A key that is a number names the item at that position of a list, counted from 0. Required. |
| `spec.subjects[].resourceIDFrom` | string | The field of the store that holds the resource its points belong to at their maker's, as a point's resource names it. A store that does not say yet gets its DataSet once it does. Required. |
| `spec.subjects[].resourceIDPattern` | string | A regular expression (RE2) with exactly one capture group, for a store that names its resource with more than the points do, such as "&lt;region&gt;/&lt;id&gt;" where a point's resource is the bare ID: the group's match within the value at resourceIDFrom is the resource. A value it does not match names no resource yet. A pattern that does not compile or has other than one group fails the policy. Unset, the whole value is the resource. |
| `spec.subjects[].scope` | string | Whether the kind is Namespaced or Cluster-scoped; a Cluster store names its DataSet's namespace. One of `Namespaced`, `Cluster`. Default: `"Namespaced"`. |
| `spec.subjects[].tierAnnotation` | string | The annotation of these stores that names their tier, in place of the policy's tierAnnotation. |
| `spec.tierAnnotation` | string | The annotation of a store that names its tier, such as yoink-backup.org/tier, for every subject that names none of its own. A store that no Sealed DataSet registers gets its External DataSet's points restore-tested on the externalPoints.restoreTests of the tier its annotation names; the tier of a Sealed registration always wins. Without the annotation, or with an empty value, the points are observed only. A tier that does not exist is the DataSet's condition TierKnown and yoink\_external\_tier\_unknown, and no test. |

## status

ExternalPointPolicyStatus is what the coordinator saw of the policy's newest listing.

| Field | Type | Description |
| --- | --- | --- |
| `status.conditions` | list of object | RestoreCredentialFresh: whether the restore credential changed within restoreMaxAge. False names a credential that looks long-lived, or one that is missing. ResourceConflict: True while a resource names a DataSet a subject's store also has; the resource then gets none. |
| `status.conditions[].lastTransitionTime` | string (date-time) | When the condition's status last changed. Required. |
| `status.conditions[].message` | string | What the condition says, in words for people. Required. |
| `status.conditions[].observedGeneration` | integer (int64) | The generation the status is of. |
| `status.conditions[].reason` | string | Why the condition has its status, in a form for programs to match. Required. |
| `status.conditions[].status` | string | Whether the condition holds: True, False or Unknown. Required. One of `True`, `False`, `Unknown`. |
| `status.conditions[].type` | string | What the condition is about, such as Ready. Required. |
| `status.lastListed` | string (date-time) | When the points were last listed with success. |
| `status.lastPoll` | string (date-time) | The newest poll the coordinator started a list Job for: the poll's time, a multiple of pollEvery. |
| `status.listError` | string | Why the newest listing failed; unset after one that succeeded. |
| `status.observedGeneration` | integer (int64) | The policy's generation the status is of. |
| `status.points` | integer (int64) | How many points the newest successful listing holds, of all resources. |
| `status.unattributedPoints` | integer (int64) | How many points the newest successful listing holds that name no resource, such as those of a store their maker deleted: they belong to no data set and are not among points. |
