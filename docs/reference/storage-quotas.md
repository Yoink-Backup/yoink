# Storage quotas

## Overview

A storage quota limits stored bytes: what the platform's own repositories hold of a scope, all copies at all sites,
compressed and encrypted, as the age reader measures them (`yoink_stored_bytes`). It counts every object of the
scope's data sets, also those of a data set whose DataSet is deleted, since they stay locked. It never counts points
the platform did not make: an `External` data set's points show their size, where its lister reports one in
`status.external` (`storedBytes`, `resource.location`), as a place of class `External` and count toward no quota.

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

| Level | Declared in | Counts |
| --- | --- | --- |
| Cluster | `BackupQuota` with `scope: Cluster` | Every data set of the cluster |
| Namespace | `BackupQuota` with `scope: Namespace` | The data sets of one namespace; each namespace of `namespaces` has the whole limit for itself |
| DataSet | `DataSet.spec.quota` | The one data set |

Quotas are a kind of their own because no existing kind fits: a tier or an enrollment policy applies per data set or
per store kind, not to a cluster or a namespace as a whole, and a limit on a namespace's own object could be raised by
the namespace's operators. The data set's own quota is a field of the DataSet, which its app operators already set
(`spec.compression`).

**Which quota binds.** All quotas that apply to a data set apply at once: every cluster quota, every namespace quota
that names its namespace or none, and its own. Of each level the one with the least room left (limit less use) shows
in the DataSet's `status.storage.quotas`, and the one with the least room of all carries `binding: true`. Room
decides, not the limit's size: a namespace's 100 GiB of which 95 are used binds before a data set's own 20 GiB of
which 5 are used. No quota at a level is no limit there, and no quota at all leaves `quotas` empty: unlimited.

**States and enforcement.** A scope is `Ok`, `Warning` from 80 % of its limit and `Exceeded` from 100 %. Nothing is
ever deleted. With `enforcement: Warn` backups go on in every state. With `enforcement: Refuse` an exceeded quota
refuses, in its scope:

- scheduled captures: the scheduler creates no Backup for the slot and records `status.refusedBackup` (class
  `StorageQuotaExceeded`) and an Event `BackupRefused` on the DataSet, whose `status.storage.captureRefused` names the
  quota;
- a person's Backup: it fails before it starts, with the same class and message;
- for a cluster's or namespace's quota, the enrollment of new data sets: the subject's state is
  `StorageQuotaExceeded` in `yoink preview-enrollment` and `yoink_enrollment_subject`, and no DataSet is made.
  Registered data sets stay registered.

Restores and restore tests are never refused. A quota refuses only on a measurement at most three hours old: when the
reader cannot list a repository, or the coordinator cannot read the reader, backups go on and `YoinkSizesStale` or
`YoinkQuotasNotEvaluated` fires.

**Who evaluates.** The coordinator's leader reads the reader's findings (`--reader <address>`, the chart's
`backup-reader` Service) once a minute, before it schedules, and writes each DataSet's `status.storage` (stored,
logical and projected bytes, the bytes per site and repository, the quotas, `captureRefused`) and each BackupQuota's
`status` (per scope: used and projected bytes, data sets, state, `refusing`). It writes a status only when it changed.
Without `--reader` (the chart's `reader.enabled: false`) no size is recorded and no quota evaluated. Its
ServiceAccount needs `list` on `backupquotas` and `patch` on `backupquotas/status`, the enrollment's `list` on
`backupquotas`.

The coordinator serves, with the same labels on each family (`level`: `cluster`, `namespace` or `dataset`; `quota`:
the BackupQuota's name, empty for a data set's own; `namespace`: empty for the cluster; `dataset`:
`<namespace>/<name>`, only for a data set's own quota):

| Metric | Meaning |
| --- | --- |
| `yoink_quota_limit_bytes` | The quota's limit |
| `yoink_quota_used_bytes` | The stored bytes of the quota's scope |
| `yoink_quota_projected_bytes` | The stored bytes the scope is expected to hold once as much expires as is written (the sum of its data sets' `yoink_projected_stored_bytes`) |
| `yoink_quota_refusing` | 1 while the quota refuses new captures: `Refuse` and exceeded |
| `yoink_quota_evaluated_timestamp_seconds` | When the quotas were last evaluated (no labels) |
| `yoink_quota_pending` | 1 while the coordinator waits for the age reader's first poll before it evaluates the quotas (the reader answers 503 with the header `Yoink-Findings-State: not-polled` until then); 0 once it has (no labels) |

The chart's rules (`metrics.prometheusRules`):

| Alert | Fires when |
| --- | --- |
| `YoinkQuotaNearlyFull` | A scope uses 80 % of its limit or more, for 15 minutes |
| `YoinkQuotaExceeded` | A scope is at or over its limit, for 15 minutes |
| `YoinkQuotaRefusesBackups` | A quota refuses new captures (critical) |
| `YoinkQuotaProjectedBreach` | A scope below its limit is projected over it, and at the growth of the last two days reaches it within `metrics.quotaBreachDays` (14) days |
| `YoinkQuotasNotEvaluated` | No evaluation for an hour |
| `YoinkSizesStale`, `YoinkSizesUnknown` | A repository's sizes were last measured over three hours ago, or none is measured |
