# Back up and test now

This guide describes how to start a backup or a restore test of one data set outside the schedule, and how to stop a
running Backup or Restore. You do this when you need a backup or a restore test before the schedule's next one, or
when a run must not go on.

## Before you start

- The `yoink` program on your workstation reaches the cluster ([install](install.md#the-kubeconfig-the-program-reads)).
- The cluster's RBAC lets you start and stop runs in the data set's namespace.
- The data set is registered ([enroll data](enroll-data.md)).

## Start a backup

1. Start the data set's backup, with your reason in your words. The run shows the reason to everyone who may read the
   run:

    ```shell
    yoink backup <namespace>/<data set> --cluster <cluster> --reason <why>
    ```

2. Follow the Backup until its phase shows its end ([monitor](monitor.md#watch-runs)):

    ```shell
    kubectl get backups -n <namespace>
    ```

## Start a restore test

1. Request a restore test of the data set's newest sealed point:

    ```shell
    yoink test <namespace>/<data set> --cluster <cluster> --reason <why>
    ```

2. Follow the Restore until its phase shows its end:

    ```shell
    kubectl get restores -n <namespace>
    ```

To test another point than the newest, follow [Restore a data set](restore.md).

## Stop a run

1. Stop a running Backup or Restore that must not go on:

    ```shell
    yoink stop <namespace>/<run> --cluster <cluster> --reason <why>
    ```

    The platform ends the run's running step and removes what the run made. The run's page in the console then says
    who stopped the run and why. A stopped Backup leaves no point.

## If it fails

A failed run names a class of the failure catalog in `reason`. [Troubleshoot](troubleshoot.md) lists the classes with
their causes and fixes.

## Related

- [Restore a data set](restore.md)
- [Monitor backups and restore tests](monitor.md)
- [Commands](../reference/commands.md)
