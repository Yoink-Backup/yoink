<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# BackupEnrollmentPolicy

## Overview

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `BackupEnrollmentPolicy`
- Plural: `backupenrollmentpolicies`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

| Field | Type | Description |
| --- | --- | --- |
| `spec.defaultEnrollment` | object | Required. |
| `spec.defaultEnrollment.enabledWhen` | object |  |
| `spec.defaultEnrollment.enabledWhen.clusterNameIn` | list of string | Required. |
| `spec.defaultEnrollment.otherwise` | string | Required. One of `enabled`, `disabled`, `explicitDataSet`. |
| `spec.instanceAnnotation` | object |  |
| `spec.instanceAnnotation.key` | string | Required. |
| `spec.instanceAnnotation.values` | list of string | Required. |
| `spec.instanceTierAnnotation` | object |  |
| `spec.instanceTierAnnotation.key` | string | Required. |
| `spec.namespaceAnnotation` | object |  |
| `spec.namespaceAnnotation.key` | string | Required. |
| `spec.namespaceAnnotation.values` | list of string | Required. |
| `spec.namespaceTierAnnotation` | object |  |
| `spec.namespaceTierAnnotation.key` | string | Required. |
| `spec.procedureRef` | object | Required. |
| `spec.procedureRef.kind` | string | Required. One of `BackupProcedure`, `ClusterBackupProcedure`. |
| `spec.procedureRef.name` | string | Required. |
| `spec.procedureRef.namespace` | string |  |
| `spec.subjects` | list of object | Required. |
| `spec.subjects[].apiVersion` | string | Required. |
| `spec.subjects[].bindingRef` | string |  |
| `spec.subjects[].dataSetNamespace` | string |  |
| `spec.subjects[].kind` | string | Required. |
| `spec.subjects[].labelSelector` | string | Kubernetes label selector applied to resource instances during discovery. |
| `spec.subjects[].name` | string |  |
| `spec.subjects[].namespace` | string |  |
| `spec.subjects[].scope` | string | One of `Namespaced`, `Cluster`. |
| `spec.tierAssignment` | object | Required. |
| `spec.tierAssignment.byCluster` | map of string |  |
| `spec.tierAssignment.otherwise` | string | Required. |
