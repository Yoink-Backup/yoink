<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# BackupTier

## Overview

What an app operator chooses for a data set: how often it is backed up, the plan that places its points, the retention strategy that keeps them and the rules of its restore tests. An administrator defines the tiers; the annotation yoink-backup.org/tier or an enrollment policy names one.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `BackupTier`
- Plural: `backuptiers`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

What the tier chooses: how often a data set is backed up, the plan that places its points, the retention strategy that keeps them, their compression and the rules of its restore tests.

| Field | Type | Description |
| --- | --- | --- |
| `spec.captureEvery` | string | How often a point is taken: a number and m, h or d, such as 6h; the slots are counted from midnight UTC. Required. |
| `spec.compression` | object | How the seal compresses the tier's points: zstd at level 3 for every DataSet when unset. |
| `spec.compression.algorithms` | list of string | The algorithms a DataSet or a procedure may choose; the default's alone when unset. |
| `spec.compression.default` | object | The compression of a DataSet that chooses none. Required. |
| `spec.compression.default.algorithm` | string | none, or zstd. Required. One of `none`, `zstd`. |
| `spec.compression.default.level` | integer (int32) | zstd's level, 1 to 22; 3 when unset. none takes none. |
| `spec.compression.maxLevel` | integer (int32) | The highest zstd level a DataSet or a procedure may choose; 22 when unset. |
| `spec.compression.minLevel` | integer (int32) | The lowest zstd level a DataSet or a procedure may choose; 1 when unset. |
| `spec.externalPoints` | object | The restore tests of the external points of the tier's stores: the points someone else makes of them, such as a provider's snapshots, which an ExternalPointPolicy lists. Each rule restores a point as a copy at its maker, reads it and removes it again. A store without a tier gets none: its external points are observed only. |
| `spec.externalPoints.restoreTests` | list of object | The rules, as for the tier's own points. They name no siteRef: an external point lies at its maker's. Required. |
| `spec.externalPoints.restoreTests[].copies` | string | onlineOnly: the test reads a copy at an online site. Required. One of `onlineOnly`. |
| `spec.externalPoints.restoreTests[].every` | string | How often the rule runs: a number and m, h or d, such as 7d. Required. |
| `spec.externalPoints.restoreTests[].select` | list of string | Which points each run restores: the latest, the oldest the repository surely still keeps for the test, a random one of those, or several of these. A data set's tests of a tier that selects more than the latest run one after the other, and selections that come to the same point are tested once. Required. |
| `spec.externalPoints.restoreTests[].siteRef` | string | The BackupSite whose copy of the selected point the test reads, and no other copy: it waits for one that has not arrived yet, and fails without it. The site holds one of the plan's copies, and the broker holds a read-only key for it (chart values broker.testSites). Unset, the test reads the copy at the capture site. |
| `spec.planRef` | string | The BackupPlan that places the tier's points. Required. |
| `spec.requiredDomainsByAge` | list of object | How many failure domains must hold a point up to an age. The program does not read it: the reader judges every point against the plan's requiredIndependentDomains. |
| `spec.requiredDomainsByAge[].min` | integer | The fewest failure domains that hold the point. Required. |
| `spec.requiredDomainsByAge[].through` | string | The age up to which min holds. Required. |
| `spec.restoreTests` | list of object | The scheduled restore tests: each rule restores the points it selects in mode drill every so often. Required. |
| `spec.restoreTests[].copies` | string | onlineOnly: the test reads a copy at an online site. Required. One of `onlineOnly`. |
| `spec.restoreTests[].every` | string | How often the rule runs: a number and m, h or d, such as 7d. Required. |
| `spec.restoreTests[].select` | list of string | Which points each run restores: the latest, the oldest the repository surely still keeps for the test, a random one of those, or several of these. A data set's tests of a tier that selects more than the latest run one after the other, and selections that come to the same point are tested once. Required. |
| `spec.restoreTests[].siteRef` | string | The BackupSite whose copy of the selected point the test reads, and no other copy: it waits for one that has not arrived yet, and fails without it. The site holds one of the plan's copies, and the broker holds a read-only key for it (chart values broker.testSites). Unset, the test reads the copy at the capture site. |
| `spec.retentionRef` | string | The RetentionStrategy that keeps the tier's points. Required. |
