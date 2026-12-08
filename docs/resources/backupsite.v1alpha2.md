<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# BackupSite

## Overview

One site of the platform's object storage, its own failure domain unless it shares one: its store classes, each mapped to a BackupStore, and whether points read from it at once (online). A BackupPlan places its copies at sites.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `BackupSite`
- Plural: `backupsites`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

The site: its failure domain, how points are read from it, and the BackupStore each of its store classes maps to.

| Field | Type | Description |
| --- | --- | --- |
| `spec.access` | string | online: the copier writes copies here and a restore reads them at once. asynchronousRecall: an archival site, whose objects must be recalled before they are read, which no plan's copy may name. Required. One of `online`, `asynchronousRecall`. |
| `spec.catalogClass` | string | An archival site's storage class for what must stay online (the manifests and catalogs); distinct from storageClass. |
| `spec.failureDomain` | string | The failure domain the site belongs to: sites of one domain fail together, and a plan's requiredIndependentDomains counts domains. Required. |
| `spec.storageClass` | string | An archival site's storage class for the points' parts. |
| `spec.stores` | map of string | Admin-owned mapping of logical store classes to BackupStore names. Required. |
