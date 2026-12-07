<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# BackupSite

## Overview

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `BackupSite`
- Plural: `backupsites`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

| Field | Type | Description |
| --- | --- | --- |
| `spec.access` | string | Required. One of `online`, `asynchronousRecall`. |
| `spec.catalogClass` | string |  |
| `spec.failureDomain` | string | Required. |
| `spec.storageClass` | string |  |
| `spec.stores` | map of string | Admin-owned mapping of logical store classes to BackupStore names. Required. |
