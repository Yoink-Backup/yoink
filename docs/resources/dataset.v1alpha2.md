<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# DataSet

## Overview

One data set of the backup platform: a subject the enrollment controller enrolled through a BackupEnrollmentPolicy (or one an operator registers), the procedure that backs it up, the overrides of its tier's defaults, and the status the platform writes (its enrollment, schedules, last backup and restore test).

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `DataSet`
- Plural: `datasets`
- Scope: one namespace

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

The data set's subject and procedure, the further objects its steps bind and its overrides of the tier's defaults; for an observed data set, the source its points are found at.

| Field | Type | Description |
| --- | --- | --- |
| `spec.compression` | object | How the seal compresses this DataSet's points, within its tier's range; the procedure's, else the tier's default, when unset. |
| `spec.compression.algorithm` | string | none, or zstd. Required. One of `none`, `zstd`. |
| `spec.compression.level` | integer (int32) | zstd's level, 1 to 22; 3 when unset. none takes none. |
| `spec.inputs` | map of object | Further objects of the namespace that the procedure's steps bind besides the subject (captureBindings from inputs.&lt;name&gt;), by the procedure's input names. |
| `spec.inputs.*.apiVersion` | string | The object's API group and version, such as apps/v1. Required. |
| `spec.inputs.*.kind` | string | The object's kind. Required. |
| `spec.inputs.*.name` | string | The object's name. Required. |
| `spec.interval` | string | Between two backups, whole hours that divide a day; the tier's when unset. One of `1h`, `2h`, `3h`, `4h`, `6h`, `8h`, `12h`, `24h`. |
| `spec.points` | string | Whose the data set's recovery points are. Sealed: the platform's own, which it captures, seals into its locked stores, copies and retains. External: someone else's, such as the snapshots a store's provider makes on its own schedule. The platform never captures, copies or retains an External data set's points, they hold no lock of the platform's and count as no copy of any plan, and its DataSet registers no protection of its subject. One of `Sealed`, `External`. Default: `"Sealed"`. |
| `spec.procedureRef` | object | The procedure that runs the data set's steps, with its subject (subjectRef). A data set that is only observed (source) binds none. |
| `spec.procedureRef.kind` | string | BackupProcedure, a procedure of the DataSet's namespace, or ClusterBackupProcedure. Required. One of `BackupProcedure`, `ClusterBackupProcedure`. |
| `spec.procedureRef.name` | string | The procedure's name. Required. |
| `spec.quota` | object | The data set's own storage quota: the bytes the platform's repositories may hold of it, all copies at all sites. It applies beside the cluster's and the namespace's quotas (BackupQuota), never instead of them: the one with the least room binds, so an own quota allows nothing beyond the namespace's. No quota means no limit of its own. |
| `spec.quota.enforcement` | string | What an exceeded quota does. Warn (the default) only reports: backups go on. Refuse also refuses new captures and, for a cluster's or namespace's quota, the enrollment of new data sets, until the scope is below the limit again. Neither deletes anything. One of `Warn`, `Refuse`. Default: `"Warn"`. |
| `spec.quota.storedBytes` | integer or string | The limit: the bytes the platform's repositories may hold of the scope, all copies at all sites, as stored (compressed and encrypted), as a quantity such as 500Gi. Required. |
| `spec.readinessRefs` | list of object | Objects of the data set's namespace besides its subject that must be Ready before its first backup: a service that writes or serves the subject's data, or a seed that fills it, when the subject turns Ready before them. The first backup, a scheduled one or a change test's capture, waits for each as for the subject (status subjectReadySince); later backups never do. |
| `spec.readinessRefs[].apiVersion` | string | The object's API group and version, such as apps/v1. Required. |
| `spec.readinessRefs[].kind` | string | The object's kind. Required. |
| `spec.readinessRefs[].name` | string | The object's name. Required. |
| `spec.restoreTest` | object | How often the restore is tested and the tables a restored copy must hold rows in; a DataSet with a subject takes both from its tier and procedure instead. |
| `spec.restoreTest.interval` | string | How often the restore is tested, daily or weekly; the tier's when unset. One of `24h`, `168h`. |
| `spec.restoreTest.requireTables` | list of string | Tables (schema.table, lower case) that a restored copy must hold rows in. |
| `spec.source` | object | Where an observed data set's points are found: the platform only reads there how old the newest is, and serves the data set's age and expected interval as it does a Sealed data set's. An observed data set has no procedure, so nothing of it is ever tested or restored. |
| `spec.source.objectPrefix` | object | The newest object under a prefix of a bucket. |
| `spec.source.objectPrefix.backend` | object | The bucket and how to reach it. Required. |
| `spec.source.objectPrefix.backend.addressing` | string | How the s3 driver addresses the bucket: by path or by host name. One of `path`, `virtualHosted`. |
| `spec.source.objectPrefix.backend.bucket` | string | The bucket (or container). Required. |
| `spec.source.objectPrefix.backend.credential` | string | The key the reader holds for the bucket: a client identity (identity, the default), or a key of the whole account (accountKey, azureBlob only). One of `identity`, `accountKey`. |
| `spec.source.objectPrefix.backend.driver` | string | The backend kind: s3, azureBlob or gcs. Required. One of `s3`, `azureBlob`, `gcs`. |
| `spec.source.objectPrefix.backend.endpoint` | string | HTTPS origin of the object storage. Required. |
| `spec.source.objectPrefix.backend.region` | string | The region the s3 driver signs requests for. |
| `spec.source.objectPrefix.expectedEvery` | string | How often a new object is expected: the data set's interval, which its age is judged against. Required. |
| `spec.source.objectPrefix.prefix` | string | The prefix the objects lie under. It may name the time's parts in UTC: %Y the year, %m the month, %d the day, %H the hour, and %% a percent sign. The reader lists the prefix of the current time and, where that holds no object, the one of the period before (the hour, day, month or year, whichever is the finest part named). Required. |
| `spec.source.objectPrefix.siteRef` | string | The BackupSite whose key the reader lists the bucket with, and the location the data set's series carry. Required. |
| `spec.subjectRef` | object | The object the data set backs up, of a kind the procedure's subjectTypes names, in the DataSet's namespace. |
| `spec.subjectRef.apiVersion` | string | The object's API group and version, such as apps/v1. Required. |
| `spec.subjectRef.kind` | string | The object's kind. Required. |
| `spec.subjectRef.name` | string | The object's name. Required. |

## status

What the platform records of the data set: its enrollment, its next and refused runs, its newest backups and restores, what the repositories hold of it, and its conditions.

| Field | Type | Description |
| --- | --- | --- |
| `status.conditions` | list of object | The data set's conditions, Ready among them. |
| `status.conditions[].lastTransitionTime` | string (date-time) | When the condition's status last changed. Required. |
| `status.conditions[].message` | string | What the condition says, in words for people. Required. |
| `status.conditions[].observedGeneration` | integer (int64) | The generation the status is of. |
| `status.conditions[].reason` | string | Why the condition has its status, in a form for programs to match. Required. |
| `status.conditions[].status` | string | Whether the condition holds: True, False or Unknown. Required. One of `True`, `False`, `Unknown`. |
| `status.conditions[].type` | string | What the condition is about, such as Ready. Required. |
| `status.enrollment` | object | Registration decisions from the enrollment controller. Execution checks the current policy and grants. |
| `status.enrollment.bindingRef` | string | The binding the policy's subject entry names. |
| `status.enrollment.observedGeneration` | integer (int64) | The generation the status is of. Required. |
| `status.enrollment.policy` | string | The BackupEnrollmentPolicy that registered the data set. |
| `status.enrollment.state` | string | The enrollment's decision: Registered when exactly one policy selects the subject and registers it, otherwise why not, such as Unmatched, Ambiguous, Disabled, NameConflict or SubjectReplaced. Required. |
| `status.enrollment.subjectUID` | string | The UID of the subject as the enrollment found it. |
| `status.enrollment.tier` | string | The tier the policy or an annotation assigned. |
| `status.external` | object | What the platform observes of an External data set's points, which someone else makes: where they lie, how many there are, how old the newest is and what their maker's schedule says. Never a lock or a copy of the platform's. |
| `status.external.lastListed` | string (date-time) | When the points were last listed with success. |
| `status.external.lastRemovedEarly` | string (date-time) | When a listing last detected an increase in the early removal count. |
| `status.external.listError` | string | Why the newest listing failed, in the listing's own words without an object key; unset after one that succeeded. What the status shows is the last successful listing's meanwhile. |
| `status.external.newest` | string (date-time) | When the newest point was made. |
| `status.external.newestPoint` | string | The newest ready point's name at its maker's, which a tier's restore test of the latest point restores. |
| `status.external.oldest` | string (date-time) | When the oldest point was made. |
| `status.external.openCopies` | list of object | The copies restores of the data set's points made that are not dealt with: not released, and reachable publicly, not released after a release was due, or left by a Restore that was deleted before it ended. They come from the journal's ledger of copies, so they stay when their Restores are deleted, until a release or a close is recorded or a person confirms that the copy is gone (the DataSet's annotation yoink-backup.org/external-copies-gone, which names the copies). |
| `status.external.openCopies[].accessUnknown` | string | Why that reading told nothing of the copy, which counts as exposed; unset for a reading of the copy. |
| `status.external.openCopies[].accessed` | string (date-time) | When the newest reading of the copy by the procedure's access action ended. |
| `status.external.openCopies[].copyName` | string | The name the platform gave the copy. Required. |
| `status.external.openCopies[].exposedSince` | string (date-time) | Since when a step's state showed the copy reachable publicly, while no later one showed it private. |
| `status.external.openCopies[].finished` | string (date-time) | When the restore finished; unset while it runs, or when its Restore was deleted before it ended. |
| `status.external.openCopies[].id` | string | The copy's name at its maker's, when the restore reported it or a listing found it. |
| `status.external.openCopies[].observed` | string (date-time) | When the policy's listing last showed the copy, and the copy's ID there. |
| `status.external.openCopies[].observedExposedSeconds` | integer (int64) | How long the listing showed it so in stretches a later listing ended. |
| `status.external.openCopies[].observedExposedSince` | string (date-time) | Since when the policy's listing shows the copy admitting addresses beyond the allowed ones. |
| `status.external.openCopies[].observedID` | string | The copy's ID in that listing. |
| `status.external.openCopies[].publicSince` | string (date-time) | Since when the copy counts as reachable publicly; unset for a copy shown reachable only privately. |
| `status.external.openCopies[].restore` | string | The Restore's name. Required. |
| `status.external.openCopies[].restricted` | boolean | True while the copy's access list admits only the policy's allowed addresses. |
| `status.external.openCopies[].uid` | string | The Restore's UID. Required. |
| `status.external.openCopies[].unreleased` | string | Why the copy may still exist at the points' maker. |
| `status.external.points` | integer (int64) | How many points the listing holds. |
| `status.external.removedEarly` | integer (int64) | How many points two listings in a row lacked before the time their maker said they expire. |
| `status.external.resource` | object | What the points belong to at their maker's. |
| `status.external.resource.id` | string | The maker's name of the resource the points are of. |
| `status.external.resource.location` | string | Where the points lie, as their maker says: its region, or the site of an observed bucket. |
| `status.external.schedule` | object | The schedule the points' maker follows, as it reports it; the platform never sets it. |
| `status.external.schedule.disabled` | boolean | Whether the maker's schedule is switched off. |
| `status.external.schedule.every` | string | Between two points. |
| `status.external.schedule.retention` | string | How long the maker keeps a point. |
| `status.external.storedBytes` | integer (int64) | The bytes the points' maker reports for the listed points together. They count toward no quota. |
| `status.lastBackup` | object | The data set's newest backup Job as the controller saw it; never data, keys or tool output. |
| `status.lastBackup.failed` | string | the step the backup failed at |
| `status.lastBackup.finished` | string (date-time) | When it ended. |
| `status.lastBackup.job` | string | The backup Job's name. Required. |
| `status.lastBackup.phase` | string | Whether the backup runs, succeeded or failed. Required. One of `Running`, `Succeeded`, `Failed`. |
| `status.lastBackup.run` | string | the backup's run, as in the bucket |
| `status.lastBackup.size` | integer (int64) | the backup's payload in bytes |
| `status.lastBackup.started` | string (date-time) | When it started. |
| `status.locations` | list of object | What the reader found of the data set in each location; no object key. |
| `status.locations[].latestPoint` | object | Presence of the newest published run's required parts in this site's current listing. |
| `status.locations[].latestPoint.run` | string | The run, by its time in UTC as yyyymmddthhmmssz. Required. |
| `status.locations[].latestPoint.state` | string | How the run's copy stands in the listing. Visible: the listing holds every part its manifest names, at its size, and every part of each object it references. MissingParts: the manifest names a part the listing lacks or holds at another size. Unverified: the manifest could not be read, or how many parts a referenced object has is unknown or disputed. Required. One of `Visible`, `MissingParts`, `Unverified`. |
| `status.locations[].lockWrong` | map of integer (int64) | kind (shorter, longer, mode, legal\_hold) =&gt; objects whose lock is not their repository's |
| `status.locations[].name` | string | the region Required. |
| `status.locations[].newest` | string (date-time) | when its newest complete backup was stored |
| `status.locations[].run` | string | that backup's run |
| `status.nextBackup` | object | When the next scheduled run is due and the tier rule that decides it: the tier, its cadence as the tier names it and, for a restore test, the rule's number in the tier's restoreTests (from 1) and the points it selects. |
| `status.nextBackup.at` | string (date-time) | When the run is due. Required. |
| `status.nextBackup.every` | string | The cadence as the tier names it. Required. |
| `status.nextBackup.rule` | integer | A restore test's rule: its number in the tier's restoreTests, from 1. |
| `status.nextBackup.select` | string | A restore test's rule: the points it selects, such as latest. |
| `status.nextBackup.site` | string | A restore test's rule: the site whose copy it reads, where it names one. |
| `status.nextBackup.tier` | string | The tier whose rule decides it. Required. |
| `status.nextRestoreTest` | object | When the next scheduled run is due and the tier rule that decides it: the tier, its cadence as the tier names it and, for a restore test, the rule's number in the tier's restoreTests (from 1) and the points it selects. |
| `status.nextRestoreTest.at` | string (date-time) | When the run is due. Required. |
| `status.nextRestoreTest.every` | string | The cadence as the tier names it. Required. |
| `status.nextRestoreTest.rule` | integer | A restore test's rule: its number in the tier's restoreTests, from 1. |
| `status.nextRestoreTest.select` | string | A restore test's rule: the points it selects, such as latest. |
| `status.nextRestoreTest.site` | string | A restore test's rule: the site whose copy it reads, where it names one. |
| `status.nextRestoreTest.tier` | string | The tier whose rule decides it. Required. |
| `status.observedGeneration` | integer (int64) | The generation the status is of. |
| `status.onDemand` | boolean | True while the coordinator starts no scheduled backup or restore test (--periodic-runs=false): only a request or a change test starts one, so no next run is due. Unset otherwise. |
| `status.refusedBackup` | object | The newest scheduled backup the platform refused to start, such as under an exceeded quota that refuses captures, until one starts again. |
| `status.refusedBackup.class` | string | Why it was refused, as a class of yoink's failure catalog, such as StorageQuotaExceeded. Required. |
| `status.refusedBackup.message` | string | The refusal's own message. Required. |
| `status.refusedBackup.rule` | integer | A restore test's rule: its number in the tier's restoreTests, from 1. |
| `status.refusedBackup.slot` | string (date-time) | The slot the refused run was due at. Required. |
| `status.refusedRestoreTest` | object | The newest scheduled restore test the cluster's admission refused to create, until one is admitted again. |
| `status.refusedRestoreTest.class` | string | Why it was refused, as a class of yoink's failure catalog, such as StorageQuotaExceeded. Required. |
| `status.refusedRestoreTest.message` | string | The refusal's own message. Required. |
| `status.refusedRestoreTest.rule` | integer | A restore test's rule: its number in the tier's restoreTests, from 1. |
| `status.refusedRestoreTest.slot` | string (date-time) | The slot the refused run was due at. Required. |
| `status.restoreTestCadences` | list of object | How often each selection of the tier's restore-test rules is tested at each site they name, the shortest cadence of each, where they select more than the newest point or name a site; unset otherwise. |
| `status.restoreTestCadences[].every` | string | The rules' cadence as the tier names it. Required. |
| `status.restoreTestCadences[].select` | string | The selection: latest, oldest or random. Required. |
| `status.restoreTestCadences[].site` | string | The site whose copy is tested, where the rules name one. |
| `status.restoreTestCadences[].tier` | string | The tier. Required. |
| `status.restores` | list of object | The newest finished restores of the data set, oldest first: restore tests and restores a person asked for, with who asked or which tier rule, the point, how it ended, how long it took and how old the data was. Beside the newest 10 it keeps the newest restore test, of each selection and site, and the newest restore of a person when they are older. They stay when their Restores are deleted; the journal keeps the full records. |
| `status.restores[].check` | string | "replacement" for a replacement check: a restore test of an older point with the procedure that replaces its frozen one, whose series carry type="replacement", apart from the restore tests'. "olderPoint" for a restore test a person asked for whose point was not the newest one at the request, which has no series. One of `replacement`, `olderPoint`. |
| `status.restores[].class` | string | Its outcome's class: Verified or RestoredNothing for a restore test that succeeded, Stopped, or the failure's class in the failure catalog. Unset for a restore shown by a version that did not write it. |
| `status.restores[].copy` | string | The copy the restore made: a separate copy's new store, or an external point's copy at its maker's. |
| `status.restores[].dataAgeSeconds` | integer (int64) | How old the restored data was when the restore was requested, from the point's time. |
| `status.restores[].exposedSeconds` | integer (int64) | How long an external point's copy admitted addresses beyond the allowed ones, all stretches summed. |
| `status.restores[].finished` | string (date-time) | When it ended. Required. |
| `status.restores[].mode` | string | drill, beside or into. |
| `status.restores[].phase` | string | How it ended: Succeeded, Failed or Stopped. Required. |
| `status.restores[].point` | string | The point restored: its ID, or an external point's name at its maker's. |
| `status.restores[].reason` | string | Why the person asked for it. |
| `status.restores[].released` | string (date-time) | When a release removed an external point's copy. |
| `status.restores[].requestedBy` | string | The person who asked for it; unset for a tier's restore test. |
| `status.restores[].restore` | string | The Restore's name. Required. |
| `status.restores[].seconds` | integer (int64) | How long it took, from its request to its end. |
| `status.restores[].selects` | list of string | What a scheduled restore test selected, where that was more than the newest point: latest, oldest or random; several where they came to the same point. |
| `status.restores[].site` | string | The site whose copy a scheduled restore test read, where its rule names one. |
| `status.restores[].tier` | string | The tier whose recovery targets it is held to: the rule's of a scheduled restore test, else the data set's. |
| `status.restores[].unreleased` | string | Why an external point's copy may still exist at the points' maker. |
| `status.skippedSlot` | object | A backup slot held up by an unfinished earlier run of the data set (blockedBy, a Backup): the current slot while its Backup waits (waitingSlot), or the newest slot that passed without one (skippedSlot). |
| `status.skippedSlot.blockedBy` | string | The Backup whose unfinished run holds the slot up. Required. |
| `status.skippedSlot.slot` | string (date-time) | The slot's time. Required. |
| `status.storage` | object | What the repositories hold of the data set and the quota that binds it, as the coordinator reads them from the reader's measurements. |
| `status.storage.captureRefused` | string | Why the platform refuses the data set's new captures now: the exceeded quotas whose enforcement is Refuse. |
| `status.storage.locations` | list of object | The bytes per place: a site and one of its repositories. |
| `status.storage.locations[].class` | string | Whose the bytes are. Sealed: the platform's own repositories', which quotas count. External: points the platform observes but did not make, which count toward no quota. One of `Sealed`, `External`. Default: `"Sealed"`. |
| `status.storage.locations[].logicalBytes` | integer (int64) | The bytes the data set's newest complete point there captured. |
| `status.storage.locations[].measured` | string (date-time) | When the place was listed. |
| `status.storage.locations[].name` | string | The site, or for class External where the points' maker says they lie. Required. |
| `status.storage.locations[].projectedBytes` | integer (int64) | The stored bytes expected there once as much expires as is written. |
| `status.storage.locations[].repository` | string | The repository: the BackupStore's name. Unset for class External. |
| `status.storage.locations[].storedBytes` | integer (int64) | The bytes the place holds of the data set, as stored. Required. |
| `status.storage.logicalBytes` | integer (int64) | The bytes the data set's newest complete point captured, before compression and encryption. |
| `status.storage.measured` | string (date-time) | When the sizes were measured: the oldest listing among the data set's repositories. |
| `status.storage.projectedBytes` | integer (int64) | The stored bytes expected once as much expires as is written. Required. |
| `status.storage.quotas` | list of object | The quotas that apply to the data set, per level its most restrictive, the cluster's first; none when it is unlimited. |
| `status.storage.quotas[].binding` | boolean | Whether this quota binds: it has the least room left among those that apply. |
| `status.storage.quotas[].enforcement` | string | The quota's enforcement: Warn only reports, Refuse also refuses new captures while the quota is exceeded. Required. One of `Warn`, `Refuse`. |
| `status.storage.quotas[].level` | string | Whose quota it is: the cluster's, a namespace's (both BackupQuotas) or the data set's own (spec.quota). Required. One of `Cluster`, `Namespace`, `DataSet`. |
| `status.storage.quotas[].limitBytes` | integer (int64) | The quota's limit in stored bytes. Required. |
| `status.storage.quotas[].name` | string | The BackupQuota's name; unset for the data set's own quota. |
| `status.storage.quotas[].projectedBytes` | integer (int64) | The scope's stored bytes expected once as much expires as is written. Required. |
| `status.storage.quotas[].state` | string | Where the scope's stored bytes stand against the limit: Ok, Warning once at most a fifth of it is left, or Exceeded at the limit. Required. One of `Ok`, `Warning`, `Exceeded`. |
| `status.storage.quotas[].usedBytes` | integer (int64) | The stored bytes of the quota's scope: the cluster's, the namespace's or the data set's. Required. |
| `status.storage.storedBytes` | integer (int64) | The bytes the platform's repositories hold of the data set, all copies at all sites, as stored (compressed and encrypted). Places of class External do not count. Required. |
| `status.subjectReadySince` | string (date-time) | When the coordinator first saw the subject report Ready (its Ready condition's lastTransitionTime, else when it saw it). Once set it stays: from then on a scheduled backup never waits for the subject, so one of a subject that is not Ready fails as any backup does. Without it only the first slot waits, ending as SubjectNotReady when it passes first. |
| `status.unavailableRestoreTests` | list of object | The selections of the tier's restore-test rules that cannot be tested now, and why. |
| `status.unavailableRestoreTests[].message` | string | Why, in words. Required. |
| `status.unavailableRestoreTests[].reason` | string | NoEligiblePoint, PickFailed or UnsupportedSelection. Required. |
| `status.unavailableRestoreTests[].rule` | integer (int64) | The tier's rule, from 1. Required. |
| `status.unavailableRestoreTests[].select` | string | The selection. Required. |
| `status.unavailableRestoreTests[].site` | string | The site whose copy the rule tests, where it names one. |
| `status.waitingSlot` | object | A backup slot held up by an unfinished earlier run of the data set (blockedBy, a Backup): the current slot while its Backup waits (waitingSlot), or the newest slot that passed without one (skippedSlot). |
| `status.waitingSlot.blockedBy` | string | The Backup whose unfinished run holds the slot up. Required. |
| `status.waitingSlot.slot` | string (date-time) | The slot's time. Required. |
