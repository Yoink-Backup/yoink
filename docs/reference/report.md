# The audit report

This page describes `yoink report`, the dated statement of whether each data set's protection holds, with the evidence.
It is for platform admins who run it and for the auditors who read it.

## Synopsis

```text
yoink report --cluster <cluster> [--namespace <namespace>] [--format text|json|markdown]
    [--reader <namespace>/<service>:<port>] [--copy-budget <duration>]
```

The command reads with the caller's own kubeconfig and creates nothing in the cluster. It writes the report to standard
output: as text with the verdicts and reasons on a terminal, otherwise as JSON. `--format` chooses the form, and Markdown
has the same content as the JSON. `--reader` names the age reader's Service, by default
`yoink-system/backup-reader:9090`.

## Controls

Every registered data set has five controls. Each ends as `compliant`, `nonCompliant` or `insufficientData`. A control
is compliant only on facts that were read and are current: a fact that is missing, stale or unreadable ends it as
`insufficientData`, unless the facts that were read already show a violation.

| Control | Holds when | Facts |
| --- | --- | --- |
| `registeredUnderTier` | The DataSet's current generation is registered under an existing tier | `status.enrollment`, BackupTier |
| `newestPointAge` | The newest complete point is at most the tier's `captureEvery` old, plus a quarter of it and at least an hour | RecoveryPoints of the [archive API](archive-api.md) |
| `retentionAndLocks` | Every point inside a retention window has each copy of its plan, locked until the window ends, and every object lock the [age reader](copier-and-age-reader.md) read is its store's | BackupPlan, BackupStore, RetentionStrategy, RecoveryPoints, the reader's findings |
| `independentCopies` | The newest point has complete copies in the plan's `requiredIndependentDomains` | BackupPlan, BackupSite, RecoveryPoints |
| `restoreTest` | For each point selection of the tier's `restoreTests`, and each site whose copy a rule names, its last restore test restored and verified data, and is at most that selection's shortest interval old, plus the same allowance | `status.restores`, retained Restores, BackupTier |

A point may still be on its way to a copy for the copy budget per copier write after capture. The budget is the chart's
`copier.copyBudgetSeconds`, which the age reader states with its findings; `--copy-budget` overrides it, and without
either it is 9000 seconds, the chart's default. Until then `independentCopies` judges the newest older point, and `retentionAndLocks` does
not count the copy as missing.

The copier writes a point into no copy once it is
[older than a store of the plan locks it for](copier-and-age-reader.md#which-points-are-too-old-to-copy). If such a point
is the newest and lacks copies, `independentCopies` answers insufficient, not non-compliant.

The age reader's findings are current for an hour after its poll.

Without any recorded restore test, `restoreTest` is `nonCompliant` once the DataSet is older than that limit, and
`insufficientData` before. It is also `insufficientData` where the status may leave out a test that ran: it holds only
stopped ones, or a retained Restore shows a success it does not list.

A restore test a person asked for of an older point
([reader](copier-and-age-reader.md#restores-and-restore-tests)) does not count for `restoreTest`.

`restoreTest` is as bad as the worst of the selections (`latest`, `oldest`, `random`), and a selection listed in the
DataSet's `status.unavailableRestoreTests` is never compliant: its message is in the reason. Where the tier tests more
than the newest point, or a copy at a site its rule names, `restoreTestSelections` holds the status, reason, limit and
test of each.

`restoreTest` reports the test's Restore, when it finished, the point, the duration, the age of the restored data and
the ConfigMap that holds the [full record](procedure-runs.md#restore-records). The platform records a restore test as
passed only after it removed the test's private target, which the report states as the evidence of its removal.

A data set whose points are `External` is listed under `notAssessed`: the platform makes none of its points.

## Rights

The caller needs `list` on DataSets, Restores, RecoveryPoints, BackupTiers, BackupPlans, BackupSites, BackupStores and
RetentionStrategies, and `get` on `services/proxy` of the reader's Service (resource name `http:backup-reader:9090`) in
the platform's namespace. Without the DataSets and Restores the command fails. Every other read that fails is named
under `sources`, and the controls that need it are not compliant.

RecoveryPoints are listed one namespace at a time, only where a data set is assessed. After a list that fails, the
remaining namespaces are not asked for: their points count as not read.

The API server connects to the reader's Pod for the service proxy. Where the cluster's network policies refuse that,
the findings are not read and `retentionAndLocks` is `insufficientData`.

## Format

The JSON's `schemaVersion` is `yoink.report/v1`. Fields may be added; a removed or renamed field, or a changed meaning,
changes the version.

| Field | Content |
| --- | --- |
| `schemaVersion`, `generatedAt`, `cluster`, `programVersion` | The format, when and where the report was made, and by which version |
| `scope` | `namespace` (empty for every namespace) and `inventory`, always `registeredDataSets` |
| `summary` | The data sets counted as `compliant`, `nonCompliant`, `insufficientData` and `notAssessed` |
| `dataSets[]` | `namespace`, `name`, `tier`, `status` (the worst of its controls) and `controls[]` |
| `dataSets[].controls[]` | `id`, `status`, `reason` in words and `evidence` |
| `notAssessed[]` | `namespace`, `name`, `reason` |
| `sources[]` | `name` of each read, and `error` when it failed |

`evidence` holds what concerns its control: `tier`, `enrollmentState`, `point` (`id`, `run`, `taken`, `ageSeconds`),
`limitSeconds`, `copyBudgetSeconds`, `copyBudgetSource` (`option`, `ageReader` or `default`), `pointsChecked`, `locks[]` (`site`, `polled`, `wrong`, `unread`), `findings` (the first 20 violations
and gaps), `failureDomains`, `requiredFailureDomains` and `restoreTest` (`restore`, `record`, `finished`, `phase`,
`class`, `point`, `durationSeconds`, `restoredDataAgeSeconds`, `requestedBy`, `targetRemoved`). `restoreTestSelections` holds `select`,
`site`, `status`, `reason`, `limitSeconds` and `restoreTest` per selection and site whose copy a tier's rule names.

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Every control of every assessed data set is compliant |
| 1 | No report: the cluster could not be reached, or the DataSets or Restores could not be listed |
| 2 | Usage error |
| 3 | At least one control is non-compliant |
| 4 | None is non-compliant, but data is insufficient for one, or no data set was assessed |

## Limits

- A restore that ended before the coordinator kept records, and whose Restore was deleted, is in no status, so a data
  set tested only that way counts as never tested.
- A preserved copy ([preserve a recovery point](../how-to/preserve-a-point.md)) counts as no copy of its point, and the
  report does not check its locks.
- The report covers registered data sets. It does not find data that nothing registered.
- A point of which no repository lists a manifest any more does not appear, so the report does not notice its absence.
- The age reader checks an object's lock when it first sees the object and keeps the result.
- The report does not check how long the store of the objects that points reference locks them; the coordinator's and
  the copier's placement check does.
