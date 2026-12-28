# Storage quotas

## Overview

A storage quota limits the stored bytes of a scope: a cluster, a namespace or one data set. This page lists how a
quota counts, binds, refuses and is evaluated, with its metrics and alerts, for platform admins and app operators who
set quotas or read their status. [Concepts](../concepts.md#storage-quotas) introduces quotas and their states, and
[set storage quotas](../how-to/set-storage-quotas.md) shows how to set one.

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupQuota                 # cluster-scoped: platform admins only
metadata:
  name: per-namespace
spec:
  scope: Namespace                # Cluster: every data set together. Namespace: each namespace on its own
  namespaces: [<namespace>]       # scope Namespace only; unset: every namespace
  storedBytes: 200Gi              # the limit
  enforcement: Warn               # Warn (default): report only. Refuse: also refuse new captures and enrollments
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: DataSet
metadata: {namespace: <namespace>, name: <data set>}
spec:
  quota: {storedBytes: 50Gi}      # the data set's own quota, set by its app operators
```

Each namespace of `namespaces` has the whole limit for itself.

## What a quota counts

A quota counts stored bytes:

- what the platform's own repositories hold of the scope: all copies at all sites, compressed and encrypted, as the
  reader measures them (`yoink_stored_bytes`);
- every object of the scope's data sets, also those of a data set whose DataSet is deleted, since they stay locked.

Preserved copies ([preserve a recovery point](../how-to/preserve-a-point.md)) are not counted: the reader measures them
apart from the repositories. A `ResourceQuota` on `count/preservations.backup.yoink-backup.org` limits their number.

A quota never counts points the platform did not make. Where an `External` data set's lister reports a size,
`status.external` shows it (`storedBytes`, `resource.location`) as a place of class `External`. The points count
toward no quota.

## Which quota binds

All quotas that apply to a data set apply at once: every cluster quota, every namespace quota that names the data
set's namespace or none, and the data set's own.

- Of each level, the quota with the least room left (limit less use) shows in the DataSet's `status.storage.quotas`.
- The quota with the least room of all carries `binding: true`.
- Room decides, not the limit's size: a namespace's 100 GiB of which 95 are used binds before a data set's own 20 GiB
  of which 5 are used.
- No quota at a level is no limit there. No quota at all leaves `quotas` empty: unlimited.

## States and enforcement

A scope is `Ok`, `Warning` from 80 % of its limit and `Exceeded` from 100 %. A quota deletes nothing. With
`enforcement: Warn` backups go on in every state. With `enforcement: Refuse` an exceeded quota refuses, in its scope:

| What is refused | How it shows |
| --- | --- |
| Scheduled captures | The coordinator creates no Backup for the slot. It records `status.refusedBackup` (class `StorageQuotaExceeded`) and an Event `BackupRefused` on the DataSet, whose `status.storage.captureRefused` names the quota |
| A person's Backup | The Backup fails before it starts, with the same class and message |
| The enrollment of new data sets, for a cluster's or namespace's quota | The subject's state is `StorageQuotaExceeded` in `yoink preview-enrollment` and `yoink_enrollment_subject`, and no DataSet is made. Registered data sets stay registered |

A quota never refuses a restore or a restore test.

!!! note
    A quota refuses only on a measurement at most three hours old. When the reader cannot list a repository, or the
    coordinator cannot reach the reader, backups go on and `YoinkSizesStale` or `YoinkQuotasNotEvaluated` fires.

## Who evaluates

The coordinator's leader reads the reader's findings (`--reader <address>`, the chart's `backup-reader` Service) once
a minute, before it schedules. It writes a status only when that status changed:

| Status | Content |
| --- | --- |
| Each DataSet's `status.storage` | Stored, logical and projected bytes, the bytes per site and repository, the quotas, `captureRefused` |
| Each BackupQuota's `status` | Per scope: used and projected bytes, data sets, state, `refusing` |

Without `--reader` (the chart's `reader.enabled: false`) no size is recorded and no quota evaluated.

| ServiceAccount | Needs |
| --- | --- |
| The coordinator's | `list` on `backupquotas` and `patch` on `backupquotas/status` |
| The enrollment's | `list` on `backupquotas` |

## Metrics

The coordinator serves the metric families below. All but the last two carry these labels:

| Label | Value |
| --- | --- |
| `level` | `cluster`, `namespace` or `dataset` |
| `quota` | The BackupQuota's name, empty for a data set's own |
| `namespace` | Empty for the cluster |
| `dataset` | `<namespace>/<name>`, only for a data set's own quota |

| Metric | Meaning |
| --- | --- |
| `yoink_quota_limit_bytes` | The quota's limit |
| `yoink_quota_used_bytes` | The stored bytes of the quota's scope |
| `yoink_quota_projected_bytes` | The stored bytes the scope is expected to hold once as much expires as is written (the sum of its data sets' `yoink_projected_stored_bytes`) |
| `yoink_quota_refusing` | 1 while the quota refuses new captures: `Refuse` and exceeded |
| `yoink_quota_evaluated_timestamp_seconds` | When the quotas were last evaluated (no labels) |
| `yoink_quota_pending` | 1 while the coordinator waits for the reader's first poll before it evaluates the quotas (the reader answers 503 with the header `Yoink-Findings-State: not-polled` until then); 0 once it has evaluated them (no labels) |

## Alerts

The chart's rules (`metrics.prometheusRules`):

| Alert | Fires when |
| --- | --- |
| `YoinkQuotaNearlyFull` | A scope uses 80 % of its limit or more, for 15 minutes |
| `YoinkQuotaExceeded` | A scope is at or over its limit, for 15 minutes |
| `YoinkQuotaRefusesBackups` | A quota refuses new captures (critical) |
| `YoinkQuotaProjectedBreach` | A scope below its limit is projected over it, and at the growth of the last two days reaches it within `metrics.quotaBreachDays` (14) days |
| `YoinkQuotasNotEvaluated` | No evaluation for an hour |
| `YoinkSizesStale`, `YoinkSizesUnknown` | A repository's sizes were last measured over three hours ago, or none is measured |
