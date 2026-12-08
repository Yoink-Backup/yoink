# Operations

## Overview

This page covers the day-to-day tasks of running Yoink!: install and upgrade it, enroll data, watch runs, stop them,
restore, and recover without the cluster. It assumes the terms of [Concepts](concepts.md) and a platform that meets the
[hosting contract](hosting-contract.md). Commands that act on a cluster use your own kubeconfig, so the cluster's RBAC
decides what you may do and its audit log names you.

## Install and upgrade

Set the Helm value `workloadPriorityClassName` to an existing Kubernetes PriorityClass to schedule backup steps,
restore steps and target Pods, recovery tests, external-point Jobs, recovery bundles, and the copier and enrollment
CronJobs at that priority. The coordinator accepts the same setting through `--workload-priority-class-name`. Leaving
it empty uses cluster defaults. Changes take effect for newly created workloads. Kubernetes resolves the numeric
priority and preemption policy from the class.

Install the chart from a snapshot build of `main`, pinned by version:

```shell
helm upgrade --install yoink oci://ghcr.io/yoink-backup/charts/yoink --version 0.0.0-main.g<short commit> \
  --namespace yoink-system --create-namespace --values <your-values.yaml>
```

The values name your stores, sites, tiers and keys, the network isolation provider and the images; see
`deploy/charts/yoink/values.yaml` for every key. Before you deploy a new build, check your rendered manifests against
its binary:

```shell
helm template yoink oci://ghcr.io/yoink-backup/charts/yoink --version 0.0.0-main.g<short commit> --values <your-values.yaml> > rendered.yaml
yoink check-deployment --image ghcr.io/yoink-backup/yoink@sha256:<digest> rendered.yaml
```

`check-deployment` fails on a container whose command, flags or mounted files the build does not accept, and on a
policy or procedure of external points with a step the coordinator would refuse, and on a rendered CRD whose schema
lacks a field of the build's own CRDs (which the API server would prune from what the build writes), so a chart and an image that do not
fit are caught before they run. Each image carries the roles its build needs at
`/permissions.yaml` (`yoink permissions` prints the same).

The notebook program is the same binary: copy `/yoink` out of the snapshot's image you install and check it with
`gh attestation verify ./yoink --owner Yoink-Backup`; only the pipeline builds it ([releasing](releasing.md)). `yoink version` prints its version, the system it was built for and the newest
backup format it reads, without a network call.

!!! note
    Upgrades keep every existing point restorable: a newer program reads every older backup format, and a backup in a
    newer format only gets a warning.

### The custom resources

The platform's CRDs are generated from the Go types in `internal/api/v1alpha2` with controller-gen and ship unchanged
in `deploy/charts/yoink/files/crds`. The chart installs and upgrades them with the release (`crds.install`) and keeps
them when the release is uninstalled (`crds.keep`), since deleting a CRD deletes every object of its kind. To apply them
another way, for example before the chart in a separate step, turn `crds.install` off and apply the `crds.yaml` of the
same build (the `crds-<version>` artifact of its publish run) with `kubectl apply --server-side -f crds.yaml`.
`crds.annotations` adds annotations to each; by default Argo CD applies them before everything else and never prunes
them.

Apply the CRDs before or together with the program. At start the coordinator compares the CRDs the cluster serves with
its build's: it refuses to start while a kind or a served version it needs is missing, and it reports a schema that
merely differs, which is normal while a rollout is halfway, as a warning, a `CRDSchemaDiffers` Event on the CRD and the
metric `yoink_crd_schema_differs`. A difference that outlasts the rollout means the CRDs and the program are of
different builds.

!!! note
    The API is `v1alpha2`. A compatible change adds fields to it; an incompatible one becomes a new version that is
    served beside the old one, with exactly one storage version, until the stored objects are migrated and the old
    version is dropped.

### Upgrade

Upgrade in this order, one snapshot build at a time:

1. Read the changelog entries between the two builds ([releasing](releasing.md)).
2. Render the new chart with your values and run the new build's `yoink check-deployment` on it, as above.
3. Apply the new CRDs: `helm upgrade` does with `crds.install`; otherwise apply the build's `crds.yaml` first.
4. `helm upgrade` the chart. It pins its build's image by digest, so the program and the chart change together.
5. Replace the notebook program with the same build. A switchover runs with the yoink of the clusters' release
   ([cluster switchover](switchover.md)).

## Enroll data

As a platform admin, define the tiers (`BackupTier` with its `BackupPlan` and `RetentionStrategy`) and a
`BackupEnrollmentPolicy` per store kind. As an app operator, choose a tier:

```shell
kubectl annotate namespace <namespace> yoink-backup.org/tier=<tier>              # every store of the namespace
kubectl -n <namespace> annotate <kind>/<name> yoink-backup.org/tier=<tier>       # one store, wins over the namespace
```

Preview what a policy would register, without changing anything:

```shell
yoink preview-enrollment --cluster <cluster> --policy <policy.yaml>
```

A DataSet's `status.enrollment` says whether it is registered and why not. `InvalidAnnotation` means the annotation names
no tier.

## Set storage quotas

A quota limits what the platform's repositories hold of a scope, all copies at all sites; without one a scope is
unlimited ([concepts](concepts.md#storage-quotas)). As a platform admin, declare the cluster's and the namespaces'
quotas in the chart's values (`storageQuotas`) or as `BackupQuota` objects:

```yaml
storageQuotas:
  - {name: cluster, scope: Cluster, storedBytes: 2Ti}                 # every data set together
  - {name: per-namespace, scope: Namespace, storedBytes: 200Gi}       # each namespace on its own
  - {name: <namespace>, scope: Namespace, namespaces: [<namespace>], storedBytes: 50Gi, enforcement: Refuse}
```

As an app operator, narrow one data set within its namespace's quota:

```shell
kubectl -n <namespace> patch dataset <data set> --type merge -p '{"spec":{"quota":{"storedBytes":"20Gi"}}}'
```

`kubectl get backupquotas` shows each quota's state, and a DataSet's `status.storage` what it stores, the quotas that
apply to it and which one binds. To size a quota, read the scope's projected bytes
(`yoink_quota_projected_bytes`, or `status.scopes[].projectedBytes`): what it will hold once its retention is full.

!!! warning
    Keep `enforcement: Warn` unless running out of storage is worse than missing backups. `Refuse` stops new recovery
    points of every data set in the quota's scope while it is exceeded, and since locked points cannot be removed
    early, the scope gets below its limit again only when you raise the quota or points expire.

When a quota is exceeded:

1. Find what grew: `yoink_stored_bytes` per data set, site and repository, or the console's sizes.
2. Raise the quota, or lower what the scope keeps from now on (a tier with a shorter retention or a longer interval).
   Stored points stay until their locks end.
3. If the quota refuses and backups must go on meanwhile, set its `enforcement` to `Warn`.

## Watch runs

| Where | What |
| --- | --- |
| `yoink status --cluster <cluster> [--namespace <ns>]` | JSON inventory of DataSets and retained Restores |
| `kubectl get backups,restores -n <namespace>` | Runs with their phase |
| The console (`yoink web`), **Runs** | Every backup, restore test and restore, why it started, its steps and their logs |
| The console, **Data sets** and a data set's page | What each data set, namespace and cluster stores per site and repository, and its storage quotas with the one that binds |
| `kubectl get steplogs -n <namespace>` | Kept step logs, if you may read the namespace's Pod logs |
| The reader's metrics | Age of the newest point per site, copies against the plan, lock findings, restore test results, stored and logical bytes per site and repository |

Alert on `yoink_newest_timestamp_seconds` against the tier's interval, on `yoink_point_domains` below
`yoink_required_domains` and on `yoink_object_lock_wrong`. A data set without any point has no age series; the
chart's `YoinkBackupSubjectNotReady` alerts when its first slot passed while it waited for a subject that has never
been Ready ([reference](reference/copier-and-age-reader.md#the-subjects-readiness)). Read the Backup's `status.message` for the subject's
condition; the next slot waits for it again.

For restore tests the chart's rules (`metrics.prometheusRules`) alert, per data set:

| Alert | When | What to do |
| --- | --- | --- |
| `YoinkRestoreTestFailed` | The newest finished restore test did not pass (`yoink_restore_passed{type="drill"}` is 0) | Open the Restore the DataSet's `status.restores` names: its status and the console's **Runs** say which step failed and why. The alert ends with the next restore test that passes |
| `YoinkRestoreTestMissing` | The newest finished restore test ended longer ago than the cadence of the tier rule the scheduler runs for the data set (`yoink_restore_test_interval_seconds`) plus a margin of a quarter of it, at least an hour | Read the DataSet's `status.nextRestoreTest` and `status.refusedRestoreTest`, and the leading coordinator's log for a failed schedule pass; a restore test that runs far longer than before shows in **Runs** |
| `YoinkRestoreTestNeverFinished` | A tier rule tests the data set, but no restore test of it has finished for a day | As above. The first restore test is created as soon as the data set has a point |

So a restore test that stops arriving alerts as one that fails does; it never reads as healthy. The series come from
the [record](reference/procedure-runs.md#restore-records) the coordinator writes of every Restore before it reports its end. A
restore a person asked for (`type="restore"`) counts as no restore test. A data set whose tier has no restore-test
rule has no `yoink_restore_test_interval_seconds` and none of these alerts.

!!! note
    These rules judge the restore tests' outcome and arrival, not your recovery targets. To hold a tier to its
    targets, alert on `yoink_restore_seconds` and `yoink_restore_data_age_seconds` by `tier` with your own thresholds.

For [external points](reference/external-points.md) the chart's rules alert on a listing that fails
(`YoinkExternalListFailed`, by `source`, the policy), on a schedule the points' maker has switched off
(`YoinkExternalScheduleDisabled`), on a store that names a tier that does not exist (`YoinkExternalTierUnknown`), on
points removed before they expire (`YoinkExternalPointsRemovedEarly`), on a
restore's copy that is not released (`YoinkExternalCopyUnreleased`), on a copy that is reachable publicly
(`YoinkExternalCopyPublic`, and critically `YoinkExternalCopyPublicTooLong` after
`metrics.externalCopyPublicGraceMinutes`, 10 by default) and on a restore credential that has not changed
for a day (`YoinkExternalRestoreCredentialStale`). `YoinkExternalCopyPublic` fires during every restore for the
minutes its steps take to close the copy; route it as information and page on the critical one. Its description is
its runbook: a copy whose restore steps ended without reporting it is found by the platform only where the
procedure's list action shows copies ([reference](reference/external-points.md#copies-that-are-not-dealt-with)). While
a policy's listing fails, the age of its data sets is only what the last listing found. Let your alert on a data
set's age stand back then, so a lister's outage pages once and not once per data set:

```yaml
# the age alert's expression, with the data sets of a policy whose listing fails taken out
expr: |
  (time() - max by (dataset, location) (yoink_newest_timestamp_seconds)
    > 2 * max by (dataset, location) (yoink_interval_seconds) + 3600)
  unless on (dataset)
    (yoink_external_dataset_info * on (source) group_left () (yoink_external_list_up == 0))
```

`yoink_external_dataset_info{dataset, location, source}` joins a data set to its policy. To mute with an Alertmanager
inhibit rule instead, give the age alert the policy as a label with
`* on (dataset) group_left (source) yoink_external_dataset_info` for these data sets and inhibit it by
`YoinkExternalListFailed` on equal `source`.

Watch `yoink_stored_bytes` per data set, site and repository for what your object storage holds, and
`yoink_projected_stored_bytes` for what it will hold once the retention is full. The chart's rules
(`metrics.prometheusRules`) alert when a repository's sizes were last measured over three hours ago
(`YoinkSizesStale`) or no repository is measured at all (`YoinkSizesUnknown`), and on every storage quota that is
nearly full, exceeded, refusing backups or projected to be exceeded
([reference](reference/storage-quotas.md)).

A failed run names a class of the failure catalog in `reason` (for example `OutOfMemory`, `QuotaExceeded`,
`StorageQuotaExceeded`, `AuthenticationFailed`, `TargetNotIsolated`), which the console explains in plain words.

## Back up and test now

```shell
yoink backup <namespace>/<data set> --cluster <cluster> --reason <why>
yoink test <namespace>/<data set> --cluster <cluster> --reason <why>
```

## Stop a run

```shell
yoink stop <namespace>/<run> --cluster <cluster> --reason <why>
```

The run's page then says who stopped it and why. A stopped Backup leaves no point.

## Restore

| Mode | Use it to |
| --- | --- |
| `drill` | Prove a point restores, without touching anything |
| `beside` | Get a copy of the data next to the live data, for kinds whose procedure allows it |
| `into` | Move an app's data into another, empty store of its namespace: a `Restore` with `mode: into`, its `spec.target` and your reason, made with `kubectl` |
| `recover` | Bring a lost or damaged store back to a point, overwriting what it holds, for kinds whose procedure declares it |

```shell
yoink restore <namespace>/<data set> --cluster <cluster> --mode drill --request-name <name> [--point <id>]
yoink restore <namespace>/<data set> --cluster <cluster> --mode beside --request-name <name> --point <id> --reason <why>
```

A recover overwrites the live store, so the command first prints what it overwrites and loses, in the procedure's words
with the point's time, and requests nothing until you run it again with `--confirm <namespace>/<data set>`:

```shell
yoink restore <namespace>/<data set> --cluster <cluster> --mode recover --request-name <name> --point <id> --reason <why> [--confirm <namespace>/<data set>] [--skip-final-point]
```

Once you confirm, the command stops the workloads the procedure names as stopped (`spec.recover.stopped`), as you, and
waits until they run no Pod. While the recover runs, admission refuses scaling them up or rolling them out, naming the
Restore, and the coordinator checks again before each recover step that they run no Pod. The coordinator takes a final point of what the store holds, so the recover can be undone;
`--skip-final-point` takes none, for a store that holds nothing to keep, such as an empty volume after a rebuild. It
restores the chosen point into a private target and verifies it there, as a drill does, removes that target, and only
then runs the procedure's recover steps against the store. The command waits for the end and starts the workloads
again once the recover passed. Run it again with the same `--request-name` to wait for that Restore after an
interruption.

!!! warning
    A failed recover leaves the stopped workloads stopped: the store may hold a partial restore, and nothing writes onto
    it by itself. The command prints the commands that start them anyway and the recover that rolls back to the final
    point.

Choose a point from the console's **Recovery points** or `kubectl get recoverypoints -n <namespace>`. Reuse
`--request-name` when you retry. Switching the app to the restored data is your change, never the platform's.

The program connects with your own kubeconfig: `--kubeconfig`, else `$YOINK_KUBE_DIR/<cluster>.yaml` if that file
exists, else `$KUBECONFIG` or `~/.kube/config` with `--context`, else the context `$YOINK_KUBE_CONTEXT` names with
`{cluster}` replaced by the cluster's name, else the context `<cluster>`.

!!! warning
    A restore beside puts restored data where the namespace's apps can reach it. It is refused for kinds whose restore
    runs the restored service itself (a secrets store, an identity provider); restore those as a drill.

## Restore without the cluster

When the cluster is gone, restore from object storage on a notebook with the escrowed key and a short-lived reading key:

```shell
export AWS_ACCESS_KEY_ID=<key> AWS_SECRET_ACCESS_KEY=<secret>
stores="--region-endpoint region-a=https://s3.region-a.example.com --region-endpoint region-b=https://s3.region-b.example.com"
yoink --offline status $stores --bucket region-a/<bucket> --bucket region-b/<bucket>
<print the escrowed key> | yoink --offline restore <namespace>/<data set> $stores --bucket region-b/<bucket> \
  --object-bucket region-b/<objects bucket> --to <dir on an encrypted disk> --identity /dev/stdin
```

Add `--verify-only` instead of `--to` to check a copy without writing decrypted files. Keep a signed site inventory with
your recovery material so that you know every site that may hold a point
([reference](reference/s3-recovery-stores.md)).

!!! note
    Practise this regularly from a machine that has never seen the cluster. It is the one path that must work when
    everything else is down.

## Logs

Each step's error output is kept as a `StepLog` for as long as its run is kept, encrypted in the log bucket. Read it in
the console or with `kubectl get steplog -n <namespace> <name> -o yaml`. Exclude the step and target containers from your
log shipper: their output may quote data.

## Uninstall

`helm uninstall yoink --namespace yoink-system` removes the program's workloads and stops every schedule. It leaves:

- the CRDs (`crds.keep`) and with them every DataSet, Backup, Restore and placement object;
- the journal namespace (`coordinator.journalNamespace`) with the restore records, and the external points' namespace;
- the Secrets you created (keys, restore master, archive seed) and the escrow key outside the cluster;
- every bucket and every backup in it: no key can delete a locked object, so the backups stay restorable with
  `--offline restore` until their locks end, and your provider's lifecycle disposes of them after.

Delete the CRDs only once no object of their kinds is needed: deleting a CRD deletes all its objects.

## Troubleshooting

A failed run names its class in `reason`; the console explains it, and the run's page shows the step and its log.

| What you see | Cause | What to do |
| --- | --- | --- |
| A drill fails with `TargetNotIsolated` | The network plugin does not enforce the isolation provider's policies, or a probe reached something | Fix the provider (`networkPolicy.provider`) or the plugin, never the check |
| A first backup ends `SubjectNotReady` (alert `YoinkBackupSubjectNotReady`) | The store never reported Ready before the slot passed | Make the store Ready; the next slot runs ([the subject's readiness](reference/copier-and-age-reader.md#the-subjects-readiness)) |
| `status.refusedBackup` names `NamespaceHeld` | The namespace has the label `yoink-backup.org/hold` or is in a switchover's restore hold | Remove the label once the hold is over ([held namespaces](reference/copier-and-age-reader.md#held-namespaces)) |
| `StorageQuotaExceeded`, state **Backups refused** | A storage quota with `enforcement: Refuse` is exceeded | Raise the quota or let points expire ([set storage quotas](#set-storage-quotas)) |
| `QuotaExceeded` | The namespace's Kubernetes ResourceQuota refused a step's object | Raise the ResourceQuota or the step's requests |
| `InputMissing` | A Secret or key a grant names did not exist within the step's deadline | Check that the Secret the grant names exists beside the store with the keys it lists |
| `InvalidDeclaration`, or a DataSet `InvalidAnnotation` | A procedure, grant, binding format or target profile does not fit, or a tier annotation names no BackupTier | Fix the declaration or the annotation; the message names it |
| A copy issue in the console, `yoink_point_domains` below `yoink_required_domains` | The copier could not write a copy | Read the copier's log per plan copy and site; a plan it cannot follow fails only its tiers (`yoink copier --check-placement`) |
| `yoink_object_lock_wrong` above 0 | A bucket locks objects shorter, longer, in another mode or under a legal hold | Fix the bucket's default retention; the reader checks every new object |
| `--offline restore` fails at the first chunk | The objects repository is not named | Add `--object-bucket <region>/<bucket>` beside the region's `--bucket` |
| A `CRDSchemaDiffers` Event after a rollout | The CRDs and the program are of different builds | Apply the program's CRDs ([the custom resources](#the-custom-resources)) |

## Further reading

- [Reference](reference.md): every command and component.
- [Security model](security-model.md)
