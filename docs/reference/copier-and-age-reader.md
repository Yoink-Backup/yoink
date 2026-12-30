# The copier and the reader

## Overview

`yoink copier` writes every copy of a point beyond the capture copy, and `yoink reader` checks every copy and serves
the metrics on the backups' age, locks, copies, restore tests and sizes. This page lists what the two read, do and
serve, for whoever operates the platform, writes a placement or builds alerts on the reader's metrics. It also covers
what the scheduler holds back: held namespaces and a first backup that waits for its subject.

## The placement they read

Both work from the administrator's placement (`internal/placement`), which they read from the API server on every
pass, so a changed plan needs no restart:

```text
BackupTier  →  BackupPlan  →  copies, each a BackupSite and a store class  →  BackupStore (a bucket with its lock)
```

- The one copy of a plan whose source is `capture` lies at the cluster's capture site, where the worker writes it.
  The copier writes every other copy from earlier copies of the plan.
- A plan that cannot be carried out fails only the tiers that name it: a missing site or store, no objects store at a
  copy's site, a retention longer than a store's lock.
- The copier's and the reader's ServiceAccounts need `get` and `list` on `backuptiers`, `backupplans`, `backupsites`,
  `backupstores` and `retentionstrategies`.

The chart renders the cluster's part in `platform.json` (`internal/config`). A key the program does not know fails the
load.

| Key | Meaning |
| --- | --- |
| `cluster` | The cluster |
| `captureSite` | The capture site |
| `defaultTier` | The tier for a point whose tier is gone |
| `objectsClass` | The store class of the objects that points reference |
| `copyBudgetSeconds` | The copier's: how much later than its source a copy may arrive |

`yoink copier --check-placement <manifests>` checks a plan before it is applied. The command reads the placement
from a file of the cluster's rendered manifests instead of the API server, prints the work it plans per site and
writes nothing. It fails when a plan cannot be carried out:

```text
yoink copier --check-placement <manifests>
```

## The copier

`yoink copier` (`internal/copier`, a CronJob) writes every copy of a point that its tier's plan names beyond the
capture copy: unchanged, with the copier's own key for the copy's site, the object's checksum and `If-None-Match: *`.

### How a point is copied

1. The copier routes a point by the tier its manifest names, ignoring case. A point whose tier is gone takes the
   cluster's default tier and counts as unplanned.
2. It copies a point only once the point's manifest is at a source, and reads the point from the first of the copy's
   sources that holds it complete.
3. It writes the point's parts first.
4. For shared bucket objects it then writes every part of each object the point references into the copy's site's
   objects store. The manifest gives the encrypted part count for each opaque object ID.
5. It writes the manifest last.

### Which points are too old to copy

The copier writes a point into a copy only while the point is younger than the days the copy's store locks for, and
than the days its source's store locks for. The age counts from the start of the point's run, which the manifest's key
names, so the copier reads nothing more to judge it. Past that age a lifecycle rule may have removed the point from one
store and not yet from the other, and a copy written then would be locked for the store's days once more. The pass
counts such a point as `expired`.

- A record is judged the same way, by the time its source was written.
- A point copied shortly before that age is locked for almost the store's days once more. No margin is kept: a point
  inside its retention gets every copy its plan names. This happens only to a point copied late, such as to a copy added
  to a plan or after the copier could not write for a long time.
- A [preservation](#preservations) is not bound by the age: it takes any point a source still holds whole.
- The days are those the `BackupStore` declares now. A bucket whose default retention is lengthened makes the copier
  write points again that the bucket had already let go, if a source still holds them.

The copier writes the records at the capture site to every record copy of the plans. A copy that fails holds back only
the copies that read from it alone.

**Part counts.** For an older manifest that names only IDs, the copier takes the counts from another source manifest of
the same DataSet that reuses those IDs. Without a recorded count the copy stays pending: a listing alone cannot
distinguish a complete object from one that lost its final part. Published historical points remain readable through
their encrypted indexes.

### Locks and write-once

- **The copier sends no lock headers.** The copy's bucket locks each object with its default COMPLIANCE retention from
  the copier's write, and the reader checks that lock as at the capture site.
- **The copier checks and changes no lock.** A copy's lock starts with the copier's write, so the copy's lock never
  ends before its source's. A run references only copies within the reuse window, which the objects store's 60 days
  outlast by the run's retention ([which chunks a seal stores](repository.md#which-chunks-a-seal-stores)).
- **The copier deletes and replaces nothing.** After a write that finds its key taken (412, such as by a pass that
  ended at its deadline), the copier checks the object in the bucket's listing. The object counts as written when it
  has the same size and MD5 (its ETag). The write fails, naming both checksums, when the object holds other bytes.

### When a plan changes

| Change | Effect |
| --- | --- |
| A copy is added to a plan | It gets the points its sources still hold that are [young enough](#which-points-are-too-old-to-copy), each locked for the store's days from the copier's write, so longer than at its source |
| A copy is removed | It is no longer written, and what it holds expires under its locks |

### Workers and the pass's budget

| Flag | Chart value | Meaning |
| --- | --- | --- |
| `--copy-workers` | `copier.copyWorkers`, default 32 | How many stored objects a pass streams at once into their copies. A single stream between regions moves a few MB/s, so many at once fill the link |
| `--budget` | `copier.passSeconds`, below the Job's hour | How long the pass may start work |

- The copier holds no object whole: it sends an object as it reads it, under the SHA-256 the source stored with the
  object, which the receiving store verifies. When the source keeps no SHA-256, the copier reads the object once more
  to compute one.
- Each task of the pass (each plan copy, and the records) gets an equal share of the time left when it starts, so a
  backlog in one task does not keep the others from their copies.
- While time is left, the pass goes round the tasks that deferred work again, each with a share of what is left, so
  the time a task did not need goes to the backlogs.
- What a task does not start counts as deferred, not failed, and the next pass takes it.

Each pass logs, per plan copy and site, how many points it copied, found present, left waiting, failed, deferred and
found expired, and how many seconds it took.

### Preservations

Where a plan declares a preservation class (`spec.preservation`), a pass first works on the unfinished
[`Preservation`](../how-to/preserve-a-point.md) objects, oldest first. The copy lies below
`<cluster>/<namespace>/<uid>/` of the class's bucket, with the keys the repositories use below that, so two
preservations share no object.

1. The copier reads the point's manifest and checks from listings that one source holds the whole point: every part the
   manifest names at its size and every part of each object it references. A source is a copy of any plan, or another
   `Preserved` preservation of the point. Without such a source it writes nothing.
2. It writes `preservation.json`, then the point's parts, then the referenced objects, then the manifest.
3. It lists the preservation again and checks that the listing holds the whole point.
4. It reads back the lock of every object with a `HEAD`. Each must be compliance mode until at least the object's write
   plus the class's days, within the reader's `--tolerance` (chart value `reader.tolerance`, 15 minutes). A shorter lock or another mode ends the preservation as
   `NotPreserved`. A lock that cannot be read, or an object without one, leaves it `Copying` for the next pass.

**Time.** The preservations are one task of the pass, which gets an equal share like every other task. It starts no
write and no lock read after its share; the next round or pass writes only what the listing lacks, and the lock check
resumes after the last key it read (`status.lockCheck`). The check reads every object once: one `HEAD` per object,
`--copy-workers` at a time.

**Requests made during a pass.** A pass works on the requests it finds when it starts, since it judges them by listings
from then; a later one waits for the next pass.

**Memory.** A pass keeps sizes with its listings only while a preservation is unfinished.

The copier sends no lock headers here either, and it deletes nothing. Preserved bytes count toward no quota: the reader
measures [preserved copies](#preserved-copies) apart from the repositories.

### Buckets of other writers

The copier copies no bucket of another writer. Such a bucket, like a log archive or a search engine's snapshot
repository, is backed up like every store: as a DataSet whose procedure captures it, with restore tests of its own.

`--offline restore` still restores the points the copier of earlier versions made of such buckets:

| Kind | Restored as |
| --- | --- |
| `archive-bucket` | Its tar, each entry one version with its source version ID in the PAX record `YOINK.source-version`, counted against its manifest (`--verify-only` counts without writing) |
| `snapshot-repository` | Its files, like a bucket point |

## The reader

`yoink reader` (`internal/reader`) serves its metrics from the stored backups and writes nothing. It finds the stores
through the placement. The chart's rules alert on these metrics ([alerts](alerts.md)).

### Age and locks

| Metric | Meaning |
| --- | --- |
| `yoink_newest_timestamp_seconds`, `yoink_interval_seconds` | Per data set and `location` (the site): the newest point and the interval it is judged against |
| `yoink_object_lock_wrong{dataset, location, kind}` | The objects whose lock is `shorter`, `longer`, of another `mode`, or under a `legal_hold`. No series names an object key |

The reader checks the lock of every new object of every store of the plans with a HEAD: COMPLIANCE mode, retained
until its write plus its store's days within `--tolerance`, and no legal hold.

### The newest point's copies

On each poll the reader checks the current listing for each candidate manifest's payload keys and ciphertext lengths,
and for every counted shared-object part. Per site it reports the newest point whose parts are all present there.

| Metric | Meaning |
| --- | --- |
| `yoink_latest_point_visible` | The latest published candidate's own location status: 1 `Visible`, 0 `MissingParts`, -1 `Unverified` |
| `yoink_copy_planned{dataset, location}` | The sites the plan of the data set's tier keeps copies at |
| `yoink_copy_delay_budget_seconds` | How much later than its capture a point may reach each site: the number of copier writes between the capture and that site, times `copyBudgetSeconds` of `platform.json` |
| `yoink_point_domains` | How many failure domains hold a complete copy of the data set's newest point |
| `yoink_required_domains` | How many failure domains the plan requires. An alert compares the two without naming a site |

The reader serves neither of the two counts for a newest point that is
[too old to copy](#which-points-are-too-old-to-copy): a lifecycle rule may have removed one of its copies.

- A missing current part can still exist as a retained version.
- For an older bucket manifest the reader takes counts from another currently listed manifest of the same DataSet at
  that site. An unknown count leaves the candidate unverified.
- A malformed or inaccessible manifest leaves older runs eligible for inspection.
- During a store outage the reader rechecks the last confirmed candidate against the current listing and its cached
  manifest before it reports that candidate.

!!! note
    A complete listing establishes presence. Only a restore test decrypts the point and checks the recovered data.

### Preserved copies

Where a plan declares a preservation class, each poll also lists the `Preservation` objects. Nothing of a preserved copy
reaches another series or the findings. Without a declared class the reader lists none and serves no series of them.

| Series | Says |
| --- | --- |
| `yoink_preservation_failed{namespace, preservation, dataset, phase}` | A preservation ended `Refused` or `NotPreserved` |
| `yoink_preservation_copying_since_timestamp_seconds` | When an unfinished preservation was requested |
| `yoink_preservation_complete` | 1 while the copy's prefix holds at least `status.objects` objects of `status.bytes` |
| `yoink_preservation_lock_wrong` | The objects not in compliance mode until `status.until`, within `--tolerance` |
| `yoink_preservation_measured_timestamp_seconds` | When the copy was last listed with every lock known; the reader's first sight of it before that |
| `yoink_preservations_listed_timestamp_seconds` | When the `Preservation` objects were last listed |

- A poll reads preserved copies last, after it has served everything of the repositories, and for at most half of
  `--every`. What it read by then is kept, and the next poll goes on with the copy tried longest ago.
- A copy is measured while it is `Preserved` and `status.until` is not reached. Then its series end, so its expiry is no
  finding.
- The lock is judged against `status.until`, not against the class's current days, so a class that is changed later
  leaves older copies as they were promised.
- A list of the `Preservation` objects that fails keeps the series as they were, and their times age.
- A lock that cannot be read, or an answer without one, is not a wrong lock: the copy counts as not measured. An object
  that carries no lock at all answers like a key without `GetObjectRetention`.
- A poll lists each copy's prefix once and reads the lock of an object once per run of the reader, 16 at a time. A
  lock it could not read is tried again at every poll. It holds about 40 bytes per preserved object.

### Restores and restore tests

The reader serves each data set's newest finished run of each type from the
[restore records](procedure-runs.md#restore-records) that the coordinator keeps in the DataSet's `status.restores`:

| `type` | The newest finished |
| --- | --- |
| `drill` | Restore test: a scheduled one, a change test's, or a person's of the newest point, per selection and site of the tier's rules |
| `restore` | Restore a person asked for: a separate copy or an `into` |
| `replacement` | Replacement check: a restore test of an older point with the procedure that replaces its frozen one. It never counts as the data set's restore test |

A restore test a person asked for of a point that was not the newest one at the request has no series: its record and
`status.restores` carry `check: olderPoint`. The newest point is, for a data set the platform captures, the newest one
a `Backup` had sealed when the test was requested, and for external points the newest one the DataSet's status names
when the test starts. Without a known newest point, a person's restore test counts as one of an older point.

| Metric | Meaning |
| --- | --- |
| `yoink_restore_passed` | Whether the run passed, 1 or 0 |
| `yoink_restore_timestamp_seconds` | When the run ended |
| `yoink_restore_seconds` | How long the run took from its request to its end |
| `yoink_restore_data_age_seconds` | How old the restored data was at the request, from the point's time: the data a restore at that moment loses |
| `yoink_restore_test_interval_seconds{dataset, tier}` | How often the data set's restore test is due: the cadence of the tier rule the scheduler runs for it, from the DataSet's `status.restoreTestCadences`, else `status.nextRestoreTest`. A data set no rule tests has none |

- The first four carry `dataset`, `type` and `tier` (the tier the record names).
- A restore test whose rule [names a site](procedure-runs.md#which-copy-a-restore-test-reads) has series of its own:
  all five carry the site as `location`. Every other restore and restore test carries no `location`.
- A scheduled restore test of the oldest or a random point has series of its own: all five carry `select="oldest"` or
  `select="random"`. Restore tests of the newest point, a person's, change tests, restores and replacement checks carry
  no `select` label. A test that covers several selections counts for each of their series.
- The series with `select` or `location` exist only while a rule of the tier asks for them: the interval from the data
  set's first sealed point, the four others from the first finished test.
- The data of an oldest or random point is old on purpose. A recovery point objective on
  `yoink_restore_data_age_seconds` selects `select=""`, and `location=""` where a rule names a site.
- The coordinator writes the record before the Restore reports its end, so the series follow at the reader's next
  poll.
- A restore whose record holds no duration or data age, such as one that failed before it found its point, has no
  series for the missing value.
- The reader serves no series from the records that earlier versions wrote into the records' repository: nothing
  writes them any more, so the newest one would stand for the newest restore test for good. The reader still checks
  their locks.

### Stored sizes

From the same listings the reader measures what each repository holds of each data set, by `dataset`, `location` (the
site) and `repository` (the `BackupStore`'s name). No series names a point. The findings the reader serves at
`/v1/findings` carry the same sizes per data set, site and repository, and the copy budget per copier write
(`copyBudgetSeconds`), which [the audit report](report.md) judges with.

| Metric | Meaning |
| --- | --- |
| `yoink_stored_bytes` | Every object of the data set in the repository, as stored (compressed and encrypted): its points' parts and manifests, the objects they reference, its records. Objects of runs that never sealed count too, since they stay locked |
| `yoink_logical_bytes` | What the data set's newest complete point in the repository captured, before compression and encryption; only for a repository that holds points |
| `yoink_projected_stored_bytes` | The stored bytes expected once as much expires as is written |
| `yoink_stored_bytes_measured_timestamp_seconds` | When the repository was last listed (by `location` and `repository`). A repository that cannot be listed keeps its last sizes and this time |

The projection rests on the repositories' own rule: every object stays for its repository's lock and is disposed of
after it.

| Data set in a repository | Projection |
| --- | --- |
| Its oldest object is as old as the lock | Its stored size: it holds what it will keep holding |
| Younger | Its stored size plus its recent growth for the days left: what was written in the last 7 days, without the data set's first day, which is its first full copy |
| In an objects repository, younger than the reuse window (30 days) | Also the rounds still to come |

An objects repository stores unchanged data again: a point references a stored chunk or object only while it was
written within the reuse window, so everything the newest point references is stored once more per window. At the
steady state that data lies there as many times as the lock holds windows (twice with 60 days). After a round the
last 7 days may hold the round itself, which is no growth: the rate is then what the data set wrote in its whole life
after its first day, less the rounds it has stored.

!!! note
    The projection is an estimate. It takes what the newest point references for what each round stores, counts a
    round once the reuse window has passed, and does not foresee a change of the data's own size or of its tier.

## Observed data sets

The reader also observes the External data sets that name a source (`spec.source`), which it finds by listing the
DataSets (ClusterRole `yoink-reader`). Such a data set serves where another system writes on a schedule, such as a
log archive's ingest, and the age of what it wrote is to be judged like a backup's. An observed data set has no
procedure, so
nothing of it is tested or restored, and it is no copy of any plan.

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

On every poll the reader:

1. lists the prefix of the current time and takes the newest object's write time;
2. where that prefix holds no object, lists the one of the period before (the hour, day, month or year before, by the
   finest part the prefix names), so the age does not turn unknown at a period's start;
3. serves `yoink_newest_timestamp_seconds` and `yoink_interval_seconds` (`expectedEvery`) with the labels `dataset`
   (`<namespace>/<name>`) and `location` (the site), and none of the plans' series.

A data set without any object has an interval and no age. After a listing that fails, the reader keeps the age the
last successful listing found.

!!! note
    The reader lists with its own key of `siteRef` (`--key-dir`), never with a Secret of the data set's namespace, so
    the bucket's owner must admit that key for listing the prefix. The reader reads no object.

The coordinator records what the reader found in the DataSet's `status.external`:

| Field | Meaning |
| --- | --- |
| `resource.location` | Where the points lie |
| `newest` | When the newest was made |
| `lastListed` | When the prefix was last listed with success |
| `listError` | Why the newest listing failed |

## Stores and keys

Each component learns its stores' backends in its own way:

| Component | Backend of its stores |
| --- | --- |
| The broker | Its in-region repositories: `--driver` (default `s3`), `--endpoint <base URL>`, `--region` (for `s3` the region it signs for) and `--site` (the capture site, whose directory of `--key-dir` holds its key; default: `--region`), with `--path-style` for an `s3` store addressed by path and `--account-key` for an `azureBlob` store with an account key |
| The copier, the reader | Each store's driver, endpoint, region and addressing from its `BackupStore` |
| The archive API | A site's repositories by `--driver <site>=<driver>` and `--account-key <site>` at the endpoint of the site's region; its log bucket, which may lie on any driver, at `--log-site` (default: `--region`) |

Every identity's `--key-dir` (and `yoink api`'s `--catalog-key-dir`) holds one directory per site, named after the
site, each with the key files of the site's driver: `access_key` and `secret_key` for `s3`, see
[keys of each driver](store-backends.md#keys-of-each-driver).

```text
<key-dir>/site-a/access_key
<key-dir>/site-a/secret_key
<key-dir>/site-b/access_key
<key-dir>/site-b/secret_key
```

| Identity | Directories |
| --- | --- |
| The copier, the reader | One per site of the plans |
| The broker's writer | Only its `--site`'s, the capture site |
| The archive API's catalog (`--catalog-key-dir`) | One per site of its `--points`, whose region `--site <site>=<region>` names |
| The archive API's log bucket (`--log-key-dir`) | The directory of its `--log-site` |

The hosting composes each site's key as its object storage needs it. The program uses the key as it is and reads the
key files at every use, so a rotated key needs no restart. A Kubernetes Secret mounted with `items`
(`path: site-a/access_key`) gives that layout.

## The inventory

`yoink status` prints the inventory with the caller's kubeconfig.
[Back up and test now](../how-to/back-up-and-test-now.md) shows the commands that start a backup or a restore test
(`yoink backup`, `yoink test`).

| Command | Does |
| --- | --- |
| `yoink status --cluster <cluster>` | Prints an inventory of registered DataSets and retained Restore requests: text on a terminal, JSON otherwise or with `--format json`. It needs the permission to list those two resources |
| `yoink status --cluster <cluster> --namespace payments` | Lists only the DataSets and Restores in that namespace, with the caller's identity, for operators with a namespace Role |

In the inventory a procedure-bound DataSet shows its subject, inputs, procedure and current enrollment state. A
registered procedure still needs a verified backup and restore test before it can report recovery coverage.

Operators with a namespace Role get the same namespace view on the web status page, from
`/api/v1/status?namespace=payments`, and from the MCP tool `backup_status` with `{"namespace":"payments"}`.

## Held namespaces

A namespace labelled `yoink-backup.org/hold` (any value) is held:

- The scheduler starts no Backup and no restore test of its DataSets. It records why in `status.refusedBackup` or
  `status.refusedRestoreTest` (class `NamespaceHeld`), with the namespace's annotation of the same key as the message.
- A person's Backup or Restore is not held.
- Scheduled runs start again with the next slot once the label is gone.

The label is meant for a namespace whose writers something else holds, so that no run's Pods meet that hold and
fail.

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
   condition's `lastTransitionTime`), which stays. From then on no scheduled Backup waits: a Backup of a subject that is
   not Ready runs and fails as any backup does, since that is when a backup matters. A data set that already has a point
   counts as one whose subject has been Ready.

| Run | Waits? |
| --- | --- |
| A scheduled Backup while the subject has never been Ready | Yes |
| A change test's capture (a DataSet labelled `change-test`) while the subject has never been Ready | Yes, as a first backup: it is not made, the coordinator logs why, and `yoink_procedure_tested` serves the change test with `result="subjectNotReady"`. It is made at the pass after the subject turns Ready |
| A person's Backup | Never |
| Any other run of the data set | No: a waiting first backup holds up none |

### When a subject is Ready

The subject is Ready as generic Kubernetes tools read it: its `Ready` condition is `True`, its controller has observed
its current generation (`status.observedGeneration` and the condition's own), and it is not being deleted. A subject
that does not exist is not Ready.

Kubernetes' own workloads report no `Ready` condition and are Ready once they have rolled out:

| Kind | Ready when |
| --- | --- |
| Deployment | Every replica is updated and available and no old one is left |
| StatefulSet | Every replica is updated and ready |
| DaemonSet | Every scheduled Pod is updated and ready |
| Job | It completed |
| Any other kind that reports no `Ready` condition | Always |

### Readiness refs

A subject can turn Ready before its data can be captured: a database before the application that writes it, a token
before the service it opens, a store before a seed fills it. The DataSet's `spec.readinessRefs` names those objects:

- up to 8 objects of its namespace, each with `apiVersion`, `kind` and `name`;
- the first backup waits until the subject and every one of them are Ready, by the same rules, and
  `status.subjectReadySince` records the latest of their times;
- the coordinator reads a readiness ref of a kind besides the subjects' only where the chart grants it
  (`coordinator.readinessReads`, API group and plural resource each, `get` alone).

!!! note
    A data set whose first slots pass without its subject turning Ready has no point, so an alert on the age of its
    newest point (`yoink_newest_timestamp_seconds`) has no series to fire on, as for any data set without a backup.
    The coordinator serves `yoink_backup_subject_not_ready{namespace, data_set, state}`: 1 with `state="Waiting"` while
    a first slot waits, and 1 with `state="Ended"` while the newest finished scheduled Backup ended `SubjectNotReady`,
    until the subject has been Ready. The chart's rules (`metrics.prometheusRules`) alert on the `Ended` state
    (`YoinkBackupSubjectNotReady`). A waiting or ended Backup seals no point, so it never changes the age series.
