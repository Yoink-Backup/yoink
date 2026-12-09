# How-to guides

Each guide below gives the steps of one task, for platform admins and app operators. The guides assume the terms of
[Concepts](concepts.md) and a hosting that meets the [hosting contract](hosting-contract.md).

## Run the platform

| Task | Guide |
| --- | --- |
| Install the chart and get the workstation program | [Install Yoink!](how-to/install.md) |
| Move a cluster to a newer build | [Upgrade Yoink!](how-to/upgrade.md) |
| Define tiers and policies, and choose a tier for a store | [Enroll data](how-to/enroll-data.md) |
| Limit what a cluster, a namespace or a data set stores | [Set storage quotas](how-to/set-storage-quotas.md) |
| Watch runs and wire the metrics and alerts | [Monitor backups and restore tests](how-to/monitor.md) |
| Deploy the console for one cluster or a fleet | [Run the console](how-to/run-the-console.md) |
| List the recovery points someone else makes of your stores | [Observe external points](how-to/observe-external-points.md) |
| Change, copy or opt out of a shipped recipe | [Change a recipe](how-to/change-a-recipe.md) |
| Get from a symptom to its cause and fix, and find the logs | [Troubleshoot](how-to/troubleshoot.md) |
| Remove the platform and keep the backups | [Uninstall Yoink!](how-to/uninstall.md) |

## Back up and restore

| Task | Guide |
| --- | --- |
| Start a backup or a restore test outside the schedule, or stop a run | [Back up and test now](how-to/back-up-and-test-now.md) |
| Test a point you choose, or get a copy beside the live data | [Restore a data set](how-to/restore.md) |
| Overwrite a lost or damaged store with a point | [Recover a store](how-to/recover-a-store.md) |

## Recover without the cluster

| Task | Guide |
| --- | --- |
| Restore from object storage when the cluster is gone | [Restore without the cluster](how-to/restore-without-the-cluster.md) |
| Run a restored point's restore and verify steps on a workstation | [Replay a point on a workstation](how-to/replay-a-point.md) |
| Make the platform keep the program and the runtime images beside the backups | [Keep a recovery bundle](how-to/keep-a-recovery-bundle.md) |
| Get the program and the runtime images back from a recovery bundle store | [Fetch the recovery bundle](how-to/fetch-the-recovery-bundle.md) |
| Check retained assets and recovered images before you use them | [Verify recovery assets](how-to/verify-recovery-assets.md) |
| Restore one exact point from a point attestation you hold | [Recover an attested point](how-to/recover-an-attested-point.md) |
| Restore data sets that belong together from a signed set | [Restore a coordinated set](how-to/restore-a-coordinated-set.md) |
| Calculate which points a retention strategy keeps | [Preview retention windows](how-to/preview-retention-windows.md) |
| Select the points and sites of a scheduled restore test from a signed history | [Plan a restore test](how-to/plan-a-restore-test.md) |
| Check that a site still holds a point's object versions and that their locks fit | [Audit retained versions](how-to/audit-retained-versions.md) |
| Get access to a point's object versions in an archive storage class | [Recall archived versions](how-to/recall-archived-versions.md) |
| Practise or time a recovery without the platform, with PostgreSQL on kind | [Run the cluster-loss exercise](how-to/run-the-cluster-loss-exercise.md) |

## Switch a cluster over

[How a switchover works](switchover.md) explains the design these guides rest on.

| Task | Guide |
| --- | --- |
| Declare the steps that move a cluster's work | [Write a switchover plan](how-to/switchover/write-a-plan.md) |
| Add a step for a tool of your own | [Write an action for your own tool](how-to/switchover/write-an-action.md) |
| Check a plan before a run | [Review a switchover plan](how-to/switchover/review-a-plan.md) |
| Keep a fresh target's writers stopped until its data is restored | [Hold a fresh target's writers](how-to/switchover/hold-writers.md) |
| Carry out the plan | [Run a switchover](how-to/switchover/run.md) |
| Roll back, retire the source or discard the target | [End a switchover run](how-to/switchover/end-a-run.md) |

For the facts the guides rest on, see the [reference](reference.md).
