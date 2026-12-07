<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# Resources

## Overview

This page lists every kind of custom resource Yoink! defines. Each kind's page lists every field of its schema
with its type and description. The [concepts](concepts.md) explain how the kinds fit together.

| Kind | API version | Scope | Description |
| --- | --- | --- | --- |
| [Backup](resources/backup.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Namespace |  |
| [BackupEnrollmentPolicy](resources/backupenrollmentpolicy.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster |  |
| [BackupPlan](resources/backupplan.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster |  |
| [BackupProcedure](resources/backupprocedure.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Namespace |  |
| [BackupQuota](resources/backupquota.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster | BackupQuota limits the bytes the platform's repositories hold: of the whole cluster's data sets, or of each namespace it names. |
| [BackupRuntime](resources/backupruntime.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Namespace |  |
| [BackupSite](resources/backupsite.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster |  |
| [BackupStore](resources/backupstore.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster |  |
| [BackupTier](resources/backuptier.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster |  |
| [ClusterBackupGrant](resources/clusterbackupgrant.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster |  |
| [ClusterBackupImport](resources/clusterbackupimport.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster | The right, for at most a day, to restore named data sets of another cluster's repositories into stores of this cluster: a person creates it with their own identity when this cluster succeeds the other in a switchover. |
| [ClusterBackupProcedure](resources/clusterbackupprocedure.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster |  |
| [ClusterBackupRuntime](resources/clusterbackupruntime.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster |  |
| [ClusterBindingFormat](resources/clusterbindingformat.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster |  |
| [ClusterRecoveryService](resources/clusterrecoveryservice.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster |  |
| [ClusterRecoveryTargetProfile](resources/clusterrecoverytargetprofile.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster |  |
| [DataSet](resources/dataset.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Namespace | One data set of the backup platform, named after its store: the overrides of its tier's defaults, which the consumer's chart renders, and the status the controller writes (its schedules, its last backup and restore test). |
| [ExternalPointPolicy](resources/externalpointpolicy.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster | ExternalPointPolicy observes the recovery points someone else makes of a kind of store, such as the snapshots a provider takes of every managed database: it names the stores, the procedure that lists the points and the credential the listing runs with. |
| [RecoveryService](resources/recoveryservice.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Namespace |  |
| [RecoveryTargetProfile](resources/recoverytargetprofile.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Namespace |  |
| [Restore](resources/restore.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Namespace | One person's request to restore a data set of this namespace, created with their own token so that the cluster's access rules decide and its audit log names them: a drill or a copy beside the live data. |
| [RetentionStrategy](resources/retentionstrategy.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster |  |
| [Switchover](resources/switchover.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster |  |
| [SwitchoverAction](resources/switchoveraction.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster |  |
| [SwitchoverPlan](resources/switchoverplan.v1alpha2.md) | `backup.yoink-backup.org/v1alpha2` | Cluster |  |
