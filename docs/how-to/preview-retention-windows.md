# Preview retention windows

This guide shows how to calculate, on a workstation, which points of a data set a tier's retention strategy keeps at
a cutoff, and on which copy. You do this to review a retention strategy against a data set's real seal journal before
a placement relies on it. The command reads two files and contacts nothing.

## Before you start

- kubectl access to the cluster that holds the tier, to export the policies.
- The complete seal journal of the data set through the cutoff, including points that subsequently disappeared from
  storage ([format](../reference/s3-recovery-stores.md#retention-previews)).
- The data set's cluster and UID.

## Preview the windows

1. Export the BackupTier, its BackupPlan and its RetentionStrategy together as one Kubernetes JSON List:

    ```shell
    kubectl get backuptiers,backupplans,retentionstrategies -o json > policies.json
    ```

2. Run the preview for the tier and the cutoff:

    ```shell
    yoink --offline plan-retention <namespace>/<data set> --cluster <cluster> --dataset-uid "$dataset_uid" \
      --tier <tier> --catalog policies.json --journal seals.json --cutoff 2026-11-30T23:59:59Z
    ```

    The command prints one JSON document: the tier, its plan and strategy, the SHA-256 of both input files and, for
    each retention window, the copy with its site and store class.

3. Check the exit code. If it is 1, a window conflicts with a point's disposal ceiling or elapsed before the point
   was sealed; the JSON marks each such window with `ceilingConflict` or `missedBeforeSeal`.

The command calculates from the files you give it and authenticates neither. Before a placement writes, an issuer
must authenticate the journal's completeness and the policies' provenance, and a placement controller must verify
each store's locks, replication lag and disposal bounds.

## If it fails

| Message | Cause | Fix |
| --- | --- | --- |
| `expected a Kubernetes v1 List of policy resources` | The catalog is no JSON List | Export the three kinds with one `kubectl get ... -o json` |
| `missing BackupTier <name>`, `missing BackupPlan <name>` or `missing RetentionStrategy <name>` | The List lacks the tier, or the plan or strategy that the tier refers to | Export all three kinds, and check `--tier` |
| `seal journal differs from requested DataSet identity or format` | The journal is of another data set, cluster or UID | Use the journal of this data set, and the `--cluster` and `--dataset-uid` it records |
| `retention strategy names unknown plan copy "<name>"` | A window of the strategy names a copy that the plan does not have | Correct the strategy or the plan |

## Related

- [Generic S3 recovery stores](../reference/s3-recovery-stores.md#retention-previews): the journal's format and how
  the calendar/v1 engine counts.
- [Resources](../resources.md): BackupTier, BackupPlan and RetentionStrategy.
