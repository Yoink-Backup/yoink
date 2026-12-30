# Troubleshoot

This guide describes how to get from a symptom of a failed or refused run to its cause and its fix, and where the logs
are. You use it when a run failed, an alert fired or a status names a reason you do not know.

## Before you start

- You may read the Backups, Restores and DataSets of the namespace; for the step logs, also the namespace's Pod logs.
- The run's `reason` or the status field that names the problem: [Monitor](monitor.md#watch-runs) says where each
  shows.

## Symptoms, causes and fixes

| What you see | Cause | What to do |
| --- | --- | --- |
| A restore test fails with `TargetNotIsolated` | The network plugin does not enforce the isolation provider's policies, or a probe reached something | Fix the provider (`networkPolicy.provider`) or the plugin, never the check |
| A restore test fails with `CopyUnavailable` | The copy at the site its rule names is missing or could not be read. No other copy is tested instead | For a missing copy, read the copier's last runs. For a missing key, give the broker the site's read-only key (`keys.testReader`, [keys](../hosting-contract.md#keys)) |
| A first backup ends `SubjectNotReady` (alert `YoinkBackupSubjectNotReady`) | The store never reported Ready before the slot passed. The Backup's `status.message` names the subject's condition that is not Ready | Make the store Ready. Each next slot's Backup waits for the subject again and runs once the subject is Ready ([the subject's readiness](../reference/copier-and-age-reader.md#the-subjects-readiness)) |
| `status.refusedBackup` names `NamespaceHeld` | The namespace has the label `yoink-backup.org/hold` | Remove the label once the hold is over ([held namespaces](../reference/copier-and-age-reader.md#held-namespaces)) |
| `StorageQuotaExceeded`, state **Backups refused** | A storage quota with `enforcement: Refuse` is exceeded | Raise the quota or let points expire ([set storage quotas](set-storage-quotas.md#handle-an-exceeded-quota)) |
| `QuotaExceeded` | The namespace's Kubernetes ResourceQuota refused a step's object | Raise the ResourceQuota or the step's requests |
| `InputMissing` | A Secret or key a grant names did not exist within the step's deadline | Check that the Secret the grant names exists beside the store with the keys it lists |
| `InvalidDeclaration`, or a DataSet `InvalidAnnotation` | A procedure, grant, binding format or target profile does not fit, or a tier annotation names no BackupTier | Fix the declaration or the annotation; the message names it |
| A copy issue in the console, `yoink_point_domains` below `yoink_required_domains` | The copier could not write a copy | Read the copier's log per plan copy and site; a plan the copier refuses fails only the tiers that name it (`yoink copier --check-placement`) |
| `yoink_object_lock_wrong` above 0 | A bucket locks objects shorter, longer, in another mode or under a legal hold | Fix the bucket's default retention; the reader checks every new object |
| `yoink --offline restore` fails at the first chunk | The objects repository is not named | Add `--object-bucket <region>/<bucket>` beside the region's `--bucket` ([restore without the cluster](restore-without-the-cluster.md)) |
| A `CRDSchemaDiffers` Event after a rollout | The CRDs and the program are of different builds | Apply the program's CRDs ([upgrade](upgrade.md), step 3) |

For an alert that fired, [alerts](../reference/alerts.md) says where its cause shows.

## Find the logs

The platform keeps each step's error output as a `StepLog` for as long as the step's run is kept.

1. Open the run in the console's **Runs**: the run's page shows its steps and their logs.

2. Or list the namespace's kept step logs and read one:

    ```shell
    kubectl get steplogs -n <namespace>
    kubectl get steplog -n <namespace> <name> -o yaml
    ```

## Related

- [Runs](../reference/procedure-runs.md#why-a-step-failed): the failure catalog.
- [Alerts](../reference/alerts.md)
- [Monitor backups and restore tests](monitor.md)
