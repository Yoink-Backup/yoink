<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# BackupEnrollmentPolicy

## Overview

An administrator's rule that registers a DataSet for every subject it selects: the subjects (instances of a store kind), the procedure that backs them up, whether they are enrolled by default, which annotations may opt a subject or its namespace in or out, and the tier each gets. The enrollment reads every policy on each pass and records its decision in the DataSet's status.enrollment.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `BackupEnrollmentPolicy`
- Plural: `backupenrollmentpolicies`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

Which subjects the policy registers, the procedure that backs them up, how a subject or its namespace opts in or out, and the tier each gets.

| Field | Type | Description |
| --- | --- | --- |
| `spec.defaultEnrollment` | object | Whether a selected subject without an enrollment annotation is enrolled: by the cluster's name, else otherwise. Required. |
| `spec.defaultEnrollment.enabledWhen` | object | Enrolls every selected subject without an annotation in the clusters it names. |
| `spec.defaultEnrollment.enabledWhen.clusterNameIn` | list of string | The installations' cluster names (the enrollment's --cluster) where the condition holds. Required. |
| `spec.defaultEnrollment.otherwise` | string | The decision elsewhere: enabled registers the subject, disabled does not, explicitDataSet leaves it to a DataSet a person writes. Required. One of `enabled`, `disabled`, `explicitDataSet`. |
| `spec.instanceAnnotation` | object | The annotation on a subject that enrolls it (enabled) or not (disabled); it wins over the namespace's. |
| `spec.instanceAnnotation.key` | string | The annotation's key. Required. |
| `spec.instanceAnnotation.values` | list of string | The values the annotation may take; another value is a finding, not a decision. Required. |
| `spec.instanceTierAnnotation` | object | The annotation on a subject whose value chooses its tier by a BackupTier's exact name; it wins over the namespace's. |
| `spec.instanceTierAnnotation.key` | string | The annotation's key. A value that names no BackupTier leaves the DataSet InvalidAnnotation. Required. |
| `spec.namespaceAnnotation` | object | The annotation on a subject's namespace that enrolls its subjects (enabled) or not (disabled). |
| `spec.namespaceAnnotation.key` | string | The annotation's key. Required. |
| `spec.namespaceAnnotation.values` | list of string | The values the annotation may take; another value is a finding, not a decision. Required. |
| `spec.namespaceTierAnnotation` | object | The annotation on a subject's namespace whose value chooses the tier of its subjects by a BackupTier's exact name. |
| `spec.namespaceTierAnnotation.key` | string | The annotation's key. A value that names no BackupTier leaves the DataSet InvalidAnnotation. Required. |
| `spec.procedureRef` | object | The procedure that backs up every subject the policy registers. Required. |
| `spec.procedureRef.kind` | string | BackupProcedure or ClusterBackupProcedure. Required. One of `BackupProcedure`, `ClusterBackupProcedure`. |
| `spec.procedureRef.name` | string | The procedure's name. Required. |
| `spec.procedureRef.namespace` | string | A BackupProcedure's namespace; a ClusterBackupProcedure takes none. |
| `spec.subjects` | list of object | The subjects the policy selects: instances of a store kind, found through the metadata API. Required. |
| `spec.subjects[].apiVersion` | string | The subject kind's API group and version, such as apps/v1. Required. |
| `spec.subjects[].bindingRef` | string | The binding the registration records in the DataSet's status.enrollment.bindingRef. |
| `spec.subjects[].dataSetNamespace` | string | For a cluster-scoped kind: the namespace its DataSets are registered in. |
| `spec.subjects[].kind` | string | The subject kind; the policy selects its instances. Required. |
| `spec.subjects[].labelSelector` | string | Kubernetes label selector applied to resource instances during discovery. |
| `spec.subjects[].name` | string | Selects only the instance of this name. |
| `spec.subjects[].namespace` | string | Selects only instances in this namespace; a cluster-scoped kind takes none. |
| `spec.subjects[].scope` | string | Whether the kind is Namespaced (the default) or Cluster-scoped; a Cluster kind needs dataSetNamespace. One of `Namespaced`, `Cluster`. |
| `spec.tierAssignment` | object | The tier of a subject that no tier annotation names: the cluster's, else otherwise. Required. |
| `spec.tierAssignment.byCluster` | map of string | The tier by the installation's cluster name. |
| `spec.tierAssignment.otherwise` | string | The tier in every other cluster. Required. |
