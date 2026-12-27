<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# BackupPlan

## Overview

Where a tier's points lie: the copy the worker writes at the cluster's capture site, the copies the copier makes of it at other sites, each in a store class of its site, the sites the records are copied to, and how many independent failure domains must hold a point. A BackupTier names its plan.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `BackupPlan`
- Plural: `backupplans`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

Where the tier's points lie: the copies at the capture site and at other sites, the sites the records are copied to, and how many independent failure domains must hold a point.

| Field | Type | Description |
| --- | --- | --- |
| `spec.copies` | list of object | The point's copies: exactly one reads from capture, every other from earlier copies of the plan. Required. |
| `spec.copies[].from` | list of string | Where the copier reads the copy from, in order of preference: capture, or the names of earlier copies. Required. |
| `spec.copies[].name` | string | The copy's name, unique in the plan; capture is reserved. Required. |
| `spec.copies[].siteRef` | string | The BackupSite the copy lies at. Required. |
| `spec.copies[].storeClass` | string | The store class of the site, which the site maps to a BackupStore. Required. |
| `spec.preservation` | list of object | Where a person may preserve a point of the plan beyond its retention (Preservation), by class. The store of a class must lock longer than the tier retains any copy, and no copy or record of a plan may use its bucket. |
| `spec.preservation[].name` | string | The class's name, which a Preservation names. Required. |
| `spec.preservation[].siteRef` | string | The BackupSite whose store keeps the preserved points. Required. |
| `spec.preservation[].storeClass` | string | The store class of that site that holds them, points and the objects they reference alike. Required. |
| `spec.recordCopies` | list of object | The sites and store classes the restore records are copied to. Required. |
| `spec.recordCopies[].siteRef` | string | The BackupSite the records are copied to. Required. |
| `spec.recordCopies[].storeClass` | string | The store class of that site that holds them. Required. |
| `spec.requiredIndependentDomains` | integer | How many failure domains (a BackupSite's failureDomain) must hold a complete copy of each point. Required. |
