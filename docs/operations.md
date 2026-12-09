# Operations

The guides below describe the tasks of running Yoink!, one task per page, for platform admins and app operators. They
assume the terms of [Concepts](concepts.md) and a hosting that meets the [hosting contract](hosting-contract.md).

| Task | Guide |
| --- | --- |
| Install the chart and get the workstation program | [Install Yoink!](how-to/install.md) |
| Move a cluster to a newer build | [Upgrade Yoink!](how-to/upgrade.md) |
| Define tiers and policies, and choose a tier for a store | [Enroll data](how-to/enroll-data.md) |
| Limit what a cluster, a namespace or a data set stores | [Set storage quotas](how-to/set-storage-quotas.md) |
| Watch runs and wire the metrics and alerts | [Monitor backups and restore tests](how-to/monitor.md) |
| Start a backup or a restore test outside the schedule, or stop a run | [Back up and test now](how-to/back-up-and-test-now.md) |
| Test a point you choose, or get a copy beside the live data | [Restore a data set](how-to/restore.md) |
| Overwrite a lost or damaged store with a point | [Recover a store](how-to/recover-a-store.md) |
| Restore from object storage when the cluster is gone | [Restore without the cluster](how-to/restore-without-the-cluster.md) |
| Remove the platform and keep the backups | [Uninstall Yoink!](how-to/uninstall.md) |
| Get from a symptom to its cause and fix, and find the logs | [Troubleshoot](how-to/troubleshoot.md) |

For the facts the guides rest on, see [Commands](reference/commands.md), [Alerts](reference/alerts.md),
[the CRDs](reference/crds.md), the rest of the [reference](reference.md) and the
[security model](security-model.md).
