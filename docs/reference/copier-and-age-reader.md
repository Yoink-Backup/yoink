# The copier and the age reader

## Overview

The copier and the age reader follow the administrator's placement (`internal/placement`), which they read
from the API server on every pass, so a changed plan needs no restart: each `BackupTier` names a `BackupPlan`, whose
copies each name a `BackupSite` and a store class, which the site maps to a `BackupStore`, a bucket with its lock. A
plan's one copy that reads from `capture` lies at the cluster's capture site, where the worker writes it; every other
copy reads from earlier copies of the plan. A plan the runtime cannot follow (a missing site or store, no objects store
at a copy's site, a retention longer than a store's lock) fails only the tiers that name it. The chart renders the
cluster's part in `platform.json` (`internal/config`): the `cluster`, the `captureSite`, the `defaultTier` (for a point
whose tier is gone), the `objectsClass` (the store class of the objects that points reference) and the copier's `copyBudgetSeconds`; a
key it does not know fails the load. Their ServiceAccounts need `get` and `list` on `backuptiers`, `backupplans`, `backupsites`,
`backupstores` and `retentionstrategies`. `yoink copier --check-placement <manifests>` reads the placement from a
file of the cluster's rendered manifests instead, prints the work it plans per site and writes nothing; it fails when a
plan cannot be followed.

`yoink copier` (`internal/copier`, a CronJob) writes every copy of a point that its tier's plan names beyond the
capture copy, unchanged, with its own key of the copy's site, its checksum and `If-None-Match: *`. It routes a point by
the tier its manifest names (without case; a tier that is gone takes the cluster's default tier and counts as
unplanned), and reads it from the first of the copy's sources that holds it complete. It sends no lock headers: the
copy's bucket locks it with its default COMPLIANCE retention from the copier's write, and the reader checks that lock as
at the capture site. A point is copied only once its manifest is at a source: its parts first, then, for shared bucket
objects, every part of each object it references into the copy's site's objects store, then its manifest: the manifest
gives the encrypted part count for each opaque object ID. It checks and changes no lock: a copy's lock starts with the
copier's write, so it never ends before its source's, and a run references only copies within the reuse window, which the
objects store's 60 days outlast by the run's retention. An older manifest that names only IDs can use counts from
another source manifest of the same DataSet that reuses those IDs. Without a recorded count the replica stays pending:
a listing alone cannot distinguish a complete object from one that lost its final part. Published historical points remain
readable through their encrypted indexes. It never deletes or replaces an object: a write that finds its key taken
(412, such as by a pass that ended at its deadline) checks the object in the bucket's listing, counts it as written when
it has the same size and MD5 (its ETag) and fails naming both checksums when it holds other bytes. A copy that fails holds back only the
copies that read from it alone. The records at the capture site go to every record copy of the plans. A copy added to a
plan gets every point its sources still hold; a copy removed is no longer written, and what it holds expires under its
locks. Each pass logs, per plan copy and site, how many points it copied, found present, left waiting, failed and
deferred, and how many seconds it took.

A pass streams `--copy-workers` stored objects at once into their copies (chart `copier.copyWorkers`, default 32): a
copy holds no object whole but sends it as it reads it, under the SHA-256 its source stored it with, or one it reads the object once more for when the source
keeps none, which the second store verifies. A single stream between regions moves a few MB/s, so many at once fill the
link. The pass starts work only for `--budget` (chart `copier.passSeconds`, below the Job's hour). Each part
of the pass (each plan copy and the records) gets an equal share of the time left
when it starts, so a backlog in one does not keep the others from their copies; while time is left, the pass goes
round the parts that deferred work again, each with a share of what is left, so the time a part did not need goes to
the backlogs. What a part does not start counts as deferred, not failed, and the next pass takes it.

The copier only copies points. A bucket of another writer, such as a log archive or a search engine's snapshot
repository, is backed up like every store: as a DataSet whose procedure captures it, with restore tests of its own.
`--offline restore` still restores the points the copier of earlier versions made of such buckets: an archive bucket's
(kind `archive-bucket`) as its tar, each entry one version with its source version ID in the PAX record
`YOINK.source-version`, counted against its manifest (`--verify-only` counts without writing), and a snapshot
repository's (kind `snapshot-repository`) as its files, like a bucket point.

`yoink reader` (`internal/reader`) serves, from the stored backups, `yoink_newest_timestamp_seconds` and
`yoink_interval_seconds` per data set and location (the site), and checks the lock of every new object of every
store of the plans with a HEAD: COMPLIANCE mode, retained until its write plus its store's days within `--tolerance`, and no legal
hold. `yoink_object_lock_wrong{dataset, location, kind}` counts the objects whose lock is `shorter`, `longer`, of
another `mode`, or under a `legal_hold`; no series names an object key.

It serves each data set's newest finished restore test (`type="drill"`: a scheduled one or a person's drill), restore a
person asked for (`type="restore"`: a separate copy or an `into`) and replacement check (`type="replacement"`, a
drill of an older point with the procedure that replaces its frozen one, which never counts as the data set's
restore test) from the [restore's record](procedure-runs.md#restore-records), as the coordinator
keeps it in the DataSet's `status.restores`, with the `tier` the record names: whether it passed
(`yoink_restore_passed`, 1 or 0), when it ended (`yoink_restore_timestamp_seconds`), how long it took from its
request to its end (`yoink_restore_seconds`) and how old the restored data was at the request, from the point's time
(`yoink_restore_data_age_seconds`: the data a restore at that moment loses). The series carry `dataset`, `type` and
`tier` and no `location`: the journal is the cluster's. The coordinator writes the record before the Restore reports
its end, so the series follow at the reader's next poll; a restore whose record knows no duration or data age, as one
that failed before it found its point, has no series of that. `yoink_restore_test_interval_seconds{dataset, tier}` is how
often a data set's restore test is due: the cadence of the tier rule the scheduler runs for it, from the DataSet's
`status.nextRestoreTest` (of rules due at the same time, the more frequent one's); a data set no rule tests has
none. The chart's rules alert on a restore test that failed or stopped arriving
([operations](../operations.md#watch-runs)). The records earlier versions wrote into the records'
repository serve no series: nothing writes them any more, so the newest one would stand for the newest restore test
for good. The reader still checks their locks.

On each poll the reader checks the current listing for each candidate
manifest's payload keys and ciphertext lengths, and for every counted shared-object part. It reports the newest
point with all those parts present at that site. The latest published candidate has its own location status of
`Visible`, `MissingParts` or `Unverified` (`yoink_latest_point_visible` is 1, 0 or -1). A missing current
part can still exist as a retained version. An older bucket manifest can use counts from another currently listed manifest of the same DataSet at that site.
An unknown count leaves the candidate unverified. A malformed or inaccessible manifest leaves older runs eligible for inspection. During a store outage the reader
rechecks the last confirmed candidate against the current listing and its cached manifest before reporting it.
A complete listing establishes presence. A restore test decrypts the point and checks the recovered data. Both find the
stores through the placement. For each data set the reader also serves the sites the plan of its tier keeps copies at
(`yoink_copy_planned{dataset, location}`), how much later than its capture a point may reach each
(`yoink_copy_delay_budget_seconds`: the copier writes after capture there times `copyBudgetSeconds` of
platform.json), and how many failure domains hold a complete copy of its newest point (`yoink_point_domains`) against
how many the plan requires (`yoink_required_domains`): an alert compares them without naming a site.

## Observed data sets

The reader also observes the External data sets that name a source (`spec.source`), which it finds by listing the
DataSets (ClusterRole `yoink-reader`). Use one where something else writes on a schedule and you want its age
judged like a backup's, such as a log archive's ingest. An observed data set has no procedure, so nothing of it is
tested or restored, and it is no copy of any plan.

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: DataSet
metadata:
  name: <name>
  namespace: <namespace>
spec:
  points: External
  source:
    objectPrefix:
      siteRef: <site>                   # the BackupSite whose reader key lists the bucket; the series' location
      backend:                          # as a BackupStore's backend, with the bucket's own name
        driver: s3
        endpoint: https://s3.<region>.example.com
        region: <region>
        bucket: <bucket>
      prefix: "events/%Y/%m/%d/"        # %Y, %m, %d and %H are the current time's parts in UTC, %% a percent sign
      expectedEvery: 30m                # the interval the age is judged against
```

On every poll the reader lists the prefix of the current time and takes the newest object's write time. Where that
prefix holds no object, it lists the one of the period before (the hour, day, month or year before, by the finest
part the prefix names), so the age does not turn unknown at a period's start. It serves
`yoink_newest_timestamp_seconds` and `yoink_interval_seconds` (`expectedEvery`) with the labels `dataset`
(`<namespace>/<name>`) and `location` (the site), and none of the plans' series. A data set without any object has an
interval and no age.

The reader lists with its own key of `siteRef` (`--key-dir`), never with a Secret of the data set's namespace, so
the bucket's owner must admit that key for listing the prefix; the reader reads no object. A listing that fails keeps
the age the last one found.

The reader writes nothing. The coordinator records what it found in the DataSet's `status.external`: where the points
lie (`resource.location`), when the newest was made (`newest`), when the prefix was last listed with success
(`lastListed`) and why the newest listing failed (`listError`).

From the same listings the reader measures what each repository holds of each data set, by `dataset`, `location` (the
site) and `repository` (the `BackupStore`'s name); no series names a point:

| Metric | Meaning |
| --- | --- |
| `yoink_stored_bytes` | Every object of the data set in the repository, as stored (compressed and encrypted): its points' parts and manifests, the objects they reference, its records. Objects of runs that never sealed count too, since they stay locked |
| `yoink_logical_bytes` | What the data set's newest complete point in the repository captured, before compression and encryption; only for a repository that holds points |
| `yoink_projected_stored_bytes` | The stored bytes expected once as much expires as is written |
| `yoink_stored_bytes_measured_timestamp_seconds` | When the repository was last listed (by `location` and `repository`). A repository that cannot be listed keeps its last sizes and this time |

The projection rests on the repositories' own rule: every object stays for its repository's lock and is disposed of
after it. A data set whose oldest object in a repository is as old as the lock holds what it will keep holding, so its
projection is its stored size. A younger one keeps growing until its oldest objects expire: the projection adds its
recent growth (what was written in the last 7 days, without the data set's first day, which is its first full copy)
for the days left.

An objects repository also stores unchanged data again: a point references a stored chunk or object only while it was
written within the reuse window (30 days), so everything the newest point references is stored once more per window
and, at the steady state, lies there as many times as the lock holds windows (twice with 60 days). A data set younger
than the window holds it once, so its projection adds the rounds still to come. After a round the last 7 days may hold
the round itself, which is no growth: the rate is then what the data set wrote in its whole life after its first day,
less the rounds it has stored.

!!! note
    The projection is an estimate. It takes what the newest point references for what each round stores, counts a
    round once the reuse window has passed, and does not foresee a change of the data's own size or of its tier.

The findings the reader serves
at `/v1/findings` carry the same sizes per data set, site and repository.

## Stores and keys

The broker names its in-region repositories' backend by `--driver` (default `s3`), `--endpoint <base URL>` and
`--region` (for `s3` the region it signs for) and `--site` (the capture site, whose directory of `--key-dir` holds its
key; default: `--region`), with
`--path-style` for an `s3` store addressed by path and `--account-key` for an `azureBlob` store with an account key;
the copier and the age reader take each store's driver, endpoint, region and addressing from its `BackupStore`. The
archive API reads a site's repositories by `--driver <site>=<driver>` and `--account-key <site>` at the endpoint of the
site's region, and its log bucket, which may lie on any driver, at `--log-site` (default: `--region`).

Every identity's `--key-dir` (and `yoink api`'s `--catalog-key-dir`) holds one directory per site, named after the site,
each with the key files of the site's driver (`access_key` and `secret_key` for `s3`, see
[keys of each driver](store-backends.md#keys-of-each-driver)): a directory per site of the plans (`<key-dir>/site-a/`,
`<key-dir>/site-b/`; the broker's writer only its `--site`'s, the capture site; the archive API's catalog one per site of
its `--points`, whose region `--site <site>=<region>` names), while `--log-key-dir` holds the log bucket's key in the
directory of its `--log-site`. The hosting composes each site's key as its object storage needs it,
and the program uses it as it is, read at every use, so a rotated key needs no restart. A Kubernetes Secret mounted with
`items` (`path: site-a/access_key`) gives that layout.

## Start runs and read the inventory

With your kubeconfig, `yoink backup|test <namespace>/<data set> --cluster <cluster>` starts a backup or a restore
test now, as a `Backup` or a drill `Restore` made with your sign-in.

Use `yoink status --cluster <cluster>` for a JSON inventory of registered DataSets and retained Restore requests. It reads with the permission to list those two resources. A procedure-bound DataSet shows its subject, inputs, procedure and current enrollment state. A registered procedure still needs a verified backup and restore test before it can report recovery coverage.

Operators with a namespace Role can enter that namespace on the web status page, request `/api/v1/status?namespace=payments`, pass `{"namespace":"payments"}` to the MCP tool `backup_status`, or run `yoink status --cluster <cluster> --namespace payments`. These requests list only DataSets and Restores in that namespace with the caller's identity.

## Held namespaces

A namespace labelled `yoink-backup.org/hold` (any value) is held: the scheduler starts no Backup and no restore
test of its DataSets and records why in `status.refusedBackup` or `status.refusedRestoreTest` (class `NamespaceHeld`),
with the namespace's annotation of the same key as the message. Set it wherever something else holds the namespace's
writers, such as a restore whose data step has not restored their stores yet, so that no run's Pods meet that hold and
fail. Scheduled runs start again with the next slot once the label is gone; a person's Backup or Restore is not held.
The namespaces of a switchover's restore hold (the chart's `switchover.holdNamespaces`, listed in the ConfigMap
`yoink-restore-hold` of the platform's namespace) are held the same way without a label, until the release takes them
off the list.

## The subject's readiness

Only the first backup of a data set waits, and only for its own subject and the objects its DataSet names in
`spec.readinessRefs`:

1. A scheduled Backup of a data set whose subject has never been Ready does not start. Its `status.reason` is
   `SubjectNotReady` while its phase is still unset, its `status.message` names the subject and why it is not Ready,
   and an Event `BackupWaitsForSubject` on the Backup and the DataSet says the same. Each pass reads the subject again,
   and the Backup starts at the pass after the subject turns Ready.
2. When the slot passes first (its start plus the tier's `captureEvery`), the Backup ends with phase `SubjectNotReady`,
   reason `SubjectNotReady` and a Warning Event `BackupSubjectNotReady`. Nothing ran and nothing failed. The next
   slot's Backup waits again under the same rule.
3. The first pass that sees the subject Ready records it on the DataSet as `status.subjectReadySince` (the Ready
   condition's `lastTransitionTime`), which stays. From then on no scheduled Backup waits: one of a subject that is not
   Ready runs and fails as any backup does, since that is when a backup matters. A data set that already has a point
   counts as one whose subject has been Ready.

A change test's capture (a DataSet labelled `change-test`) is a first backup as much as a first slot is: while the
subject has never been Ready it is not made, the coordinator logs why, and `yoink_procedure_tested` serves the change
test with `result="subjectNotReady"`; it is made at the pass after the subject turns Ready. A person's Backup never
waits, and a waiting first backup holds up no other run of its data set.

The subject is Ready as generic Kubernetes tools read it: its `Ready` condition is `True`, its controller has observed
its current generation (`status.observedGeneration` and the condition's own), and it is not being deleted. A subject
that does not exist is not Ready. Kubernetes' own workloads report no `Ready` condition and are Ready once they rolled
out: a Deployment when every replica is updated and available and no old one is left, a StatefulSet when every replica
is updated and ready, a DaemonSet when every scheduled Pod is updated and ready, a Job when it completed. Any other kind
that reports no `Ready` condition counts as Ready.

A subject can turn Ready before its data can be captured: a database before the application that writes it, a token
before the service it opens, a store before a seed fills it. Name those objects in the DataSet's `spec.readinessRefs`
(up to 8 of its namespace, each with `apiVersion`, `kind` and `name`); the first backup waits until the subject and
every one of them are Ready, by the same rules, and `status.subjectReadySince` records the latest of their times. The
coordinator reads a readiness ref of a kind besides the subjects' only where the chart grants it
(`coordinator.readinessReads`, API group and plural resource each, `get` alone).

!!! note
    A data set whose first slots pass without its subject turning Ready has no point, so an alert on the age of its
    newest point (`yoink_newest_timestamp_seconds`) has no series to fire on, as for any data set without a backup.
    The coordinator serves `yoink_backup_subject_not_ready{namespace, data_set, state}`: 1 with `state="Waiting"` while
    a first slot waits, and 1 with `state="Ended"` while the newest finished scheduled Backup ended `SubjectNotReady`,
    until the subject has been Ready. The chart's rules (`metrics.prometheusRules`) alert on the latter
    (`YoinkBackupSubjectNotReady`). A waiting or ended Backup seals no point, so it never changes the age series.
