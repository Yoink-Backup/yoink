<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# BackupPlan

## Overview

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `BackupPlan`
- Plural: `backupplans`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

| Field | Type | Description |
| --- | --- | --- |
| `spec.copies` | list of object | Required. |
| `spec.copies[].from` | list of string | Required. |
| `spec.copies[].name` | string | Required. |
| `spec.copies[].siteRef` | string | Required. |
| `spec.copies[].storeClass` | string | Required. |
| `spec.recordCopies` | list of object | Required. |
| `spec.recordCopies[].siteRef` | string | Required. |
| `spec.recordCopies[].storeClass` | string | Required. |
| `spec.requiredIndependentDomains` | integer | Required. |
