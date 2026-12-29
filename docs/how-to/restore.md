# Restore a data set

This guide describes how to restore a point of a data set while the cluster runs: as a restore test of a point you
choose, or as a copy beside the live data. To overwrite a lost or damaged store, follow
[Recover a store](recover-a-store.md). When the cluster is gone, follow
[Restore without the cluster](restore-without-the-cluster.md).

## Before you start

- The `yoink` program on your workstation reaches the cluster ([install](install.md#the-kubeconfig-the-program-reads)).
- You may create Restores in the data set's namespace. For a restore test that is enough. The restore reviewer
  decides every other Restore as its requester, so you restore only what you may change.
- You know which mode fits what must happen to the live data:

| Mode | Use it to |
| --- | --- |
| `drill` | Prove that a point restores, without touching the live data |
| `beside` | Get a copy of the data next to the live data, for kinds whose procedure allows it |
| `into` | Move an app's data into another, empty store of its namespace |
| `recover` | Bring a lost or damaged store back to a point, overwriting what it holds, for kinds whose procedure declares it ([recover a store](recover-a-store.md)) |

## Steps

1. Choose a point from the console's **Recovery points** or with:

    ```shell
    kubectl get recoverypoints -n <namespace>
    ```

2. Choose a request name. Reuse the same `--request-name` when you retry.

3. Request the restore in the mode you chose.

    For a restore test, mode `drill`. Without `--point` it tests the newest sealed point:

    ```shell
    yoink restore <namespace>/<data set> --cluster <cluster> --mode drill --request-name <name> [--point <id>]
    ```

    For a copy beside the live data, mode `beside`, with the point and your reason:

    ```shell
    yoink restore <namespace>/<data set> --cluster <cluster> --mode beside --request-name <name> --point <id> --reason <why>
    ```

    For mode `into`, create a `Restore` with `mode: into`, its `spec.target` and your reason, with `kubectl`
    ([Restore](../resources/restore.v1alpha2.md)).

4. Follow the Restore until its phase shows its end, in the console's **Runs** or with:

    ```shell
    kubectl get restores -n <namespace>
    ```

5. After a restore beside or into, switch the app to the restored data yourself. Switching the app is your change,
   never the platform's.

!!! warning
    A restore beside puts restored data where the namespace's apps can reach it. It is refused for kinds whose restore
    runs the restored service itself (a secrets store, an identity provider); restore those in mode `drill`.

## If it fails

| What you see | Cause | What to do |
| --- | --- | --- |
| A restore beside is refused | The kind's procedure does not allow it, or its restore runs the restored service itself | Restore in mode `drill` |
| A restore test fails with `TargetNotIsolated` | The throwaway target reached something | See [troubleshoot](troubleshoot.md#symptoms-causes-and-fixes) |
| The Restore fails with another `reason` | A class of the failure catalog | See [troubleshoot](troubleshoot.md#symptoms-causes-and-fixes) |

## Related

- [Back up and test now](back-up-and-test-now.md): a restore test of the newest point with one command, and stopping
  a run.
- [Recover a store](recover-a-store.md)
- [Runs](../reference/procedure-runs.md): what a Restore does, step by step.
