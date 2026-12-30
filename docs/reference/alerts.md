# Alerts

This page lists every alert the Yoink! chart ships and the metrics the alerts read. The rules come from the chart's
template `deploy/charts/yoink/templates/alerts.yaml`, which renders them as Prometheus Operator `PrometheusRule`
objects when `metrics.prometheusRules` is on. Whoever routes the alerts or is paged by one consults this page;
[Monitor backups and restore tests](../how-to/monitor.md) describes how to wire them.

## What the chart renders

`metrics.prometheusRules` is off by default. With it on, the chart renders up to nine `PrometheusRule` objects, each with
one rule group of the same name:

| Object and group | Alerts | Also needs |
| --- | --- | --- |
| `yoink-replacements` | 1 | |
| `yoink-enrollment` | 2 | |
| `yoink-backups` | 1 | |
| `yoink-external-points` | 9 | `reader.enabled` |
| `yoink-restore-tests` | 3 | `reader.enabled` |
| `yoink-storage` | 2 | `reader.enabled` |
| `yoink-quota` | 5 | `reader.enabled` |
| `yoink-recovery-bundle` | 3 | `recoveryBundle.enabled` |
| `yoink-preservations` | 6 | `reader.enabled` and a plan with a preservation class |

Two values set thresholds:

| Value | Default | Sets |
| --- | --- | --- |
| `metrics.quotaBreachDays` | 14 | The days within which `YoinkQuotaProjectedBreach` expects the limit to be reached |
| `metrics.externalCopyPublicGraceMinutes` | 10 | The minutes after which `YoinkExternalCopyPublicTooLong` fires |

Every alert is of severity `warning` unless its row says `critical`. "For" is the time the condition must hold before
the alert fires; a dash means it fires at once. The coordinator's leader serves the coordinator's metrics, so each
rule on them takes the maximum over the coordinators.

The chart ships no rule on the age of a data set's newest point (`yoink_newest_timestamp_seconds`), on its copies
(`yoink_point_domains`) or on object locks (`yoink_object_lock_wrong`)
([monitor](../how-to/monitor.md#wire-the-metrics-and-the-alerts)).

## Replacements

| Alert | Fires when | For | Labels | Where the cause shows |
| --- | --- | --- | --- | --- |
| `YoinkReplacementCheckFailed` | A restore test of a point that a runtime or procedure takes over (`spec.replaces`) failed: `yoink_replacement_checks_failed` is above 0 | - | `kind`, `namespace`, `name` | The replacement's status: the condition `ReplacementsVerified` and `replacementChecks` ([replacement checks](procedure-runs.md#replacement-checks)) |

## Enrollment

| Alert | Fires when | For | Labels | Where the cause shows |
| --- | --- | --- | --- | --- |
| `YoinkSubjectUnprotected` | An enrollment policy selects a subject, but its DataSet is in another state than `Registered`, `Disabled` or `ObservedOnly` (`yoink_enrollment_subject`) | 1h | `dataset`, `subject_kind`, `subject_name`, `policy`, `state` | The DataSet's `status.enrollment`, the console's Coverage page, or `yoink preview-enrollment` ([enrollment](enrollment-qualification.md)) |
| `YoinkEnrollmentCoverageStale` | The coordinator has not read the enrollment's coverage for an hour (`yoink_enrollment_coverage_timestamp_seconds`). `YoinkSubjectUnprotected` sees no newly unprotected subject meanwhile | 15m | none | The leading coordinator's log, which names the failed enrollment coverage pass |

## Backups

| Alert | Fires when | For | Labels | Where the cause shows |
| --- | --- | --- | --- | --- |
| `YoinkBackupSubjectNotReady` | The data set's first slot passed while its Backup waited for a subject that has never been Ready, so the data set has no backup yet (`yoink_backup_subject_not_ready{state="Ended"}` is 1). Each next slot's Backup waits for the subject again. The alert ends once the subject has been Ready or a backup of the data set finished | - | `namespace`, `data_set` | The Backup's `status.message`, which names the condition that is not Ready; the DataSet's `status.subjectReadySince` ([the subject's readiness](copier-and-age-reader.md#the-subjects-readiness)) |

A data set without any point has no age series, so no alert on the age of its newest point sees it; this alert does.

## External points

The alerts on [external points](external-points.md):

| Alert | Fires when | For | Labels | Where the cause shows |
| --- | --- | --- | --- | --- |
| `YoinkExternalListFailed` | A policy's newest listing failed (`yoink_external_list_up` is 0). The policy's data sets show what an earlier listing found, and their age is unknown since | 30m | `source` (the policy) | The policy's `status.listError`; the list Job's Pod in the namespace for external points holds its steps' logs for an hour |
| `YoinkExternalScheduleDisabled` | The points' maker reports its schedule as switched off (`yoink_external_schedule_disabled` is 1). The platform reads the schedule and never sets it | 15m | `dataset`, `location` | At the points' maker: whoever declares the store sets the schedule |
| `YoinkExternalTierUnknown` | A store names a tier that no BackupTier declares (`yoink_external_tier_unknown` is 1), so its points are observed only and not restore-tested | 15m | `namespace`, `data_set` | The DataSet's condition `TierKnown`, which names the tier |
| `YoinkExternalPointsRemovedEarly` | Points that two listings in a row lacked before the time their maker said it removes them were counted within the last hour (`yoink_external_points_removed_early_total` increased) | - | `dataset` | The DataSet's `status.external.removedEarly`; the policy's listing in the journal holds the points that remain |
| `YoinkExternalCopyUnreleased` | A restore's copy at the points' maker is not released (`yoink_external_copies_unreleased` is above 0). The coordinator tries a failed release again every 10 minutes | 30m | `dataset` | The DataSet's condition `ExternalCopyUnreleased` and its `status.external.openCopies` |
| `YoinkExternalCopyPublic` | A copy counts as reachable publicly (`yoink_external_copies_public` is above 0): from the start of its restore steps until a step shows it private, it is released, or it is known that none was made. The alert fires during every restore for the minutes the restore's steps take to close the copy | - | `dataset` | The DataSet's condition `ExternalCopyPublic` and its `status.external.openCopies` |
| `YoinkExternalCopyPublicTooLong` (critical) | A copy has been reachable publicly for longer than `metrics.externalCopyPublicGraceMinutes` (`yoink_external_copy_public_seconds`). Deleting the Restore does not end the alert | - | `dataset` | The alert's description, which is its runbook; the DataSet's `status.external.openCopies` |
| `YoinkExternalCopyExposed` (critical) | A copy has admitted addresses beyond its allowed ones (`copyAccess.allowedAddresses`) for more than a minute (`yoink_external_copy_exposed_since_timestamp_seconds`). The coordinator ends such a restore and releases the copy once its listing has seen the exposure for longer than `copyAccess.releaseExposedAfter` | - | `dataset` | At the points' maker: the copy's access list and public endpoint. If the alert stays, the release fails (`YoinkExternalCopyUnreleased`) |
| `YoinkExternalRestoreCredentialStale` | A policy's restore credential has not changed for a day (`yoink_external_restore_credential_age_seconds`) | 1h | `source` | The policy's condition `RestoreCredentialFresh`; beyond `restoreMaxAge` no point of the policy restores |

The platform finds a copy whose restore steps ended without reporting it only where the procedure's list action shows
copies ([copies that are not dealt with](external-points.md#copies-that-are-not-dealt-with)).

## Restore tests

The rules alert per data set, selection (label `select`; none for the newest point) and site whose copy a rule names
(label `location`; none for a rule that names no site), on restore tests that stop arriving as on one that fails:

| Alert | Fires when | For | Labels | Where the cause shows |
| --- | --- | --- | --- | --- |
| `YoinkRestoreTestFailed` | The newest finished restore test did not pass: it failed or was stopped (`yoink_restore_passed{type="drill"}` is 0). The alert ends with the next restore test that passes | - | `dataset`, `tier`, `select`, `location` | The Restore that the DataSet's `status.restores` names: its status and the console's **Runs** say which step failed and why |
| `YoinkRestoreTestMissing` | The newest finished restore test ended longer ago than the cadence of the tier rule the coordinator's scheduler applies to the data set (`yoink_restore_test_interval_seconds`) plus a margin of a quarter of it, at least an hour | 15m | `dataset`, `tier`, `select`, `location` | The DataSet's `status.nextRestoreTest`, `status.refusedRestoreTest` and `status.unavailableRestoreTests`, and the leading coordinator's log for a failed schedule pass; a restore test that runs far longer than before shows in **Runs** |
| `YoinkRestoreTestNeverFinished` | A tier rule tests the data set, but no restore test of it has finished. The coordinator creates the first restore test as soon as the data set has a point | 1d | `dataset`, `tier`, `select`, `location` | As for `YoinkRestoreTestMissing` |

- The series come from the [record](procedure-runs.md#restore-records) the coordinator writes of every Restore before
  the coordinator reports the Restore's end.
- A restore in another mode, which a person asked for (`type="restore"`), counts as no restore test.
- A data set whose tier has no restore-test rule has no `yoink_restore_test_interval_seconds` and none of these
  alerts.
- The rules judge the restore tests' outcome and arrival, not recovery objectives.

## Storage

| Alert | Fires when | For | Labels | Where the cause shows |
| --- | --- | --- | --- | --- |
| `YoinkSizesStale` | A repository's sizes were last measured over three hours ago (`yoink_stored_bytes_measured_timestamp_seconds`). Its data sets' stored bytes, their projection and every quota that counts them show an earlier state | 15m | `location`, `repository` | The reader's log, which names the failed listing; `yoink_reader_up` says whether the location is read at all |
| `YoinkSizesUnknown` | No repository is measured at all: the reader does not run, is not scraped, or follows no plan | 1h | none | The reader's Pod and its scrape |

## Storage quotas

[Storage quotas](storage-quotas.md) has the rules these alerts judge.

| Alert | Fires when | For | Labels | Where the cause shows |
| --- | --- | --- | --- | --- |
| `YoinkQuotaNearlyFull` | A scope uses 80 % of its limit or more and is below the limit. Backups go on | 15m | `level`, `quota`, `namespace`, `dataset` | The quota's status and `yoink_stored_bytes` |
| `YoinkQuotaExceeded` | A scope is at or over its limit. Nothing is deleted, and backups go on unless the quota's enforcement is `Refuse` | 15m | `level`, `quota`, `namespace`, `dataset` | The quota's status and `yoink_stored_bytes` |
| `YoinkQuotaRefusesBackups` (critical) | A quota is exceeded and its enforcement is `Refuse` (`yoink_quota_refusing` is above 0): the data sets of its scope get no new recovery points, and no new data set is enrolled there | 5m | `level`, `quota`, `namespace`, `dataset` | Each DataSet's `status.storage.captureRefused` |
| `YoinkQuotaProjectedBreach` | A scope below its limit is projected over it once its retention is full (`yoink_quota_projected_bytes`), and at the growth of the last two days reaches the limit within `metrics.quotaBreachDays` days | 6h | `level`, `quota`, `namespace`, `dataset` | The quota's `status.scopes[].projectedBytes` |
| `YoinkQuotasNotEvaluated` | The coordinator has not evaluated the storage quotas for an hour (`yoink_quota_evaluated_timestamp_seconds`). A quota that refuses stops refusing once its measurement is three hours old | 15m | none | The leading coordinator's log, which names the failed storage quotas pass |

## Recovery bundle

| Alert | Fires when | For | Labels | Where the cause shows |
| --- | --- | --- | --- | --- |
| `YoinkRecoveryBundlePointImagesMissing` | Points of a data set need runtime images the recovery bundle stores lack (`yoink_recovery_bundle_point_images_missing` is above 0) | 1h | `dataset` | The ConfigMap `yoink-recovery-bundle` of the journal, which names the images |
| `YoinkRecoveryBundleImagesMissing` | The last bundle run could not pull every declared runtime image (`yoink_recovery_bundle_images_missing` is above 0) | 2h | none | The bundle Job's log in the journal |
| `YoinkRecoveryBundleStale` | No recovery bundle run succeeded for two days (`yoink_recovery_bundle_success_timestamp_seconds`) | 1h | none | The ConfigMap `yoink-recovery-bundle` of the journal, which says why the last run failed |

[Recovery bundles](recovery-assets.md#recovery-bundles) describes the bundle.

## Preservations

These watch the copies people [preserved](../how-to/preserve-a-point.md). The series of a copy end at its
`status.until`, so a copy that expires as promised raises none. ClusterRole `yoink-preservation-remover` deletes a
`Preservation`, which ends its alerts and the measuring of its copy
([remove a preservation](../how-to/preserve-a-point.md#remove-a-preservation)).

| Alert | Fires when | For | Labels | Where the cause shows |
| --- | --- | --- | --- | --- |
| `YoinkPreservationFailed` | A preservation ended `Refused` or `NotPreserved` (`yoink_preservation_failed`), until its object is deleted | - | `namespace`, `preservation`, `dataset`, `phase` | The Preservation's `status.message` |
| `YoinkPreservationStuck` | A preservation is not finished a day after its request (`yoink_preservation_copying_since_timestamp_seconds`). The copier starts every 15 minutes by default | 15m | `namespace`, `preservation`, `dataset` | The Preservation's `status.message` and the copier's log |
| `YoinkPreservedCopyIncomplete` (critical) | A preserved copy holds fewer objects or bytes than when it was `Preserved` (`yoink_preservation_complete` is 0) | 15m | `namespace`, `preservation`, `dataset` | The listing of the copy's prefix in the preservation bucket |
| `YoinkPreservedCopyLockTooShort` (critical) | Objects of a preserved copy are not locked in compliance mode until `status.until` (`yoink_preservation_lock_wrong` is above 0) | 15m | `namespace`, `preservation`, `dataset` | The objects' locks and the bucket's default retention |
| `YoinkPreservationNotMeasured` | A preserved copy was not listed with all its locks read for over three hours (`yoink_preservation_measured_timestamp_seconds`), as when the reader's key lacks a right on the bucket, or an object of the copy carries no lock at all, which reads the same | 15m | `namespace`, `preservation`, `dataset` | The reader's log. To tell the two causes apart, HEAD the objects under the copy's prefix with a key that may read retention: an answer without a lock is an unprotected object |
| `YoinkPreservationsNotListed` | The reader has not listed the `Preservation` objects for over three hours (`yoink_preservations_listed_timestamp_seconds`) | 15m | none | The reader's log |

## Transfer workers

| Alert | Fires when | For | Labels | Where the cause shows |
| --- | --- | --- | --- | --- |
| `YoinkTransferMemoryHigh` | A seal, stream or fetch worker's working set (`container_memory_working_set_bytes`) is above 80 % of its memory limit (`kube_pod_container_resource_limits`). Each holds its point's chunk index, which grows with the data set | 5m | `namespace`, `pod`, `container` | The worker's container. `coordinator.transferMemory` raises the limit |

## Metrics the alerts read

| Metric | Served by | Labels the rules use | Described in |
| --- | --- | --- | --- |
| `yoink_replacement_checks_failed` | Coordinator | `kind`, `namespace`, `name` | [Runs](procedure-runs.md#replacement-checks) |
| `yoink_enrollment_subject` | Coordinator | `dataset`, `subject_kind`, `subject_name`, `policy`, `state` | [Enrollment](enrollment-qualification.md#coverage-metrics-and-alerts) |
| `yoink_enrollment_coverage_timestamp_seconds` | Coordinator | none | [Enrollment](enrollment-qualification.md#coverage-metrics-and-alerts) |
| `yoink_backup_subject_not_ready` | Coordinator | `namespace`, `data_set`, `state` | [The subject's readiness](copier-and-age-reader.md#the-subjects-readiness) |
| `yoink_external_list_up` | Coordinator | `source` | [External points](external-points.md#status-and-metrics) |
| `yoink_external_schedule_disabled` | Coordinator | `dataset`, `location` | [External points](external-points.md#status-and-metrics) |
| `yoink_external_tier_unknown` | Coordinator | `namespace`, `data_set` | [External points](external-points.md#restore-tests-by-tier) |
| `yoink_external_points_removed_early_total` (counter) | Coordinator | `dataset` | [External points](external-points.md#status-and-metrics) |
| `yoink_external_copies_unreleased` | Coordinator | `dataset` | [External points](external-points.md#what-is-recorded) |
| `yoink_external_copies_public` | Coordinator | `dataset` | [External points](external-points.md#what-is-recorded) |
| `yoink_external_copy_public_seconds` | Coordinator | `dataset` | [External points](external-points.md#what-is-recorded) |
| `yoink_external_copy_exposed_since_timestamp_seconds` | Coordinator | `dataset` | [External points](external-points.md#watch-the-copies-in-the-listing) |
| `yoink_external_restore_credential_age_seconds` | Coordinator | `source` | [External points](external-points.md#what-is-recorded) |
| `yoink_restore_passed` | Reader | `dataset`, `tier`, `type`, `select`, `location` | [The reader](copier-and-age-reader.md#restores-and-restore-tests) |
| `yoink_restore_timestamp_seconds` | Reader | `dataset`, `type`, `select`, `location` | [The reader](copier-and-age-reader.md#restores-and-restore-tests) |
| `yoink_restore_test_interval_seconds` | Reader | `dataset`, `tier`, `select`, `location` | [The reader](copier-and-age-reader.md#restores-and-restore-tests) |
| `yoink_preservation_failed`, `yoink_preservation_copying_since_timestamp_seconds`, `yoink_preservation_complete`, `yoink_preservation_lock_wrong`, `yoink_preservation_measured_timestamp_seconds` | Reader | `namespace`, `preservation`, `dataset`, and `phase` for a failed one | [The reader](copier-and-age-reader.md#preserved-copies) |
| `yoink_preservations_listed_timestamp_seconds` | Reader | none | [The reader](copier-and-age-reader.md#preserved-copies) |
| `yoink_stored_bytes_measured_timestamp_seconds` | Reader | `location`, `repository` | [The reader](copier-and-age-reader.md#stored-sizes) |
| `yoink_quota_used_bytes`, `yoink_quota_limit_bytes`, `yoink_quota_projected_bytes`, `yoink_quota_refusing` | Coordinator | `level`, `quota`, `namespace`, `dataset` | [Storage quotas](storage-quotas.md#metrics) |
| `yoink_quota_evaluated_timestamp_seconds` | Coordinator | none | [Storage quotas](storage-quotas.md#metrics) |
| `yoink_recovery_bundle_point_images_missing` | Coordinator | `dataset` | [Recovery bundles](recovery-assets.md#recovery-bundles) |
| `yoink_recovery_bundle_images_missing`, `yoink_recovery_bundle_success_timestamp_seconds` | Coordinator | none | [Recovery bundles](recovery-assets.md#recovery-bundles) |

All are gauges unless the row says otherwise.

## Metrics for alerts of your own

The chart ships no rule on these; [monitor](../how-to/monitor.md#wire-the-metrics-and-the-alerts) describes the
alerts to write on them.

| Metric | Served by | Says |
| --- | --- | --- |
| `yoink_newest_timestamp_seconds`, `yoink_interval_seconds` | Reader | Per data set and `location`: the newest point and the interval it is judged against |
| `yoink_point_domains`, `yoink_required_domains` | Reader | How many failure domains hold a complete copy of the data set's newest point, and how many the plan requires |
| `yoink_object_lock_wrong` | Reader | The objects whose lock is wrong, by `dataset`, `location` and `kind` |
| `yoink_restore_seconds`, `yoink_restore_data_age_seconds` | Reader | How long a restore took, and how old the restored data was, by `dataset`, `type` and `tier` |
| `yoink_stored_bytes`, `yoink_projected_stored_bytes` | Reader | What a repository holds of a data set, and what it will hold once the retention is full |
| `yoink_external_dataset_info` | Coordinator | Joins a data set to the policy that lists it, by `dataset`, `location` and `source` |
| `yoink_crd_schema_differs` | Coordinator | 1 for a CRD version the cluster serves whose schema differs from the coordinator's build ([the CRDs](crds.md)) |
