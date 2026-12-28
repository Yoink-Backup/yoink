# Recover a store

This guide describes how to bring a lost or damaged store back to a point with `yoink restore --mode recover`. A
recover overwrites the live store. You do it only for kinds whose procedure declares a recover, and only when the
store's present content may be lost; to get the data without overwriting anything, follow
[Restore a data set](restore.md).

## Before you start

- The `yoink` program on your workstation reaches the cluster ([install](install.md#the-kubeconfig-the-program-reads)).
- You may create Restores in the data set's namespace and scale the workloads the procedure names as stopped
  (`spec.recover.stopped`): the command stops and starts them as you.
- You chose the point, from the console's **Recovery points** or `kubectl get recoverypoints -n <namespace>`.

## Steps

1. Run the command without `--confirm`. It requests nothing: it prints what the recover overwrites and what is lost,
   in the procedure's words with the point's time.

    ```shell
    yoink restore <namespace>/<data set> --cluster <cluster> --mode recover --request-name <name> --point <id> --reason <why>
    ```

2. If the store holds nothing to keep, such as an empty volume after a rebuild, decide to add `--skip-final-point`.
   Without it the coordinator first takes a final point of what the store holds, so that the recover can be undone.

3. Run the command again with your confirmation:

    ```shell
    yoink restore <namespace>/<data set> --cluster <cluster> --mode recover --request-name <name> --point <id> --reason <why> --confirm <namespace>/<data set> [--skip-final-point]
    ```

4. Wait for the command to end. If the command is interrupted, run it again with the same `--request-name` to wait
   for that Restore.

    A recover that passed ends with the workloads started again.

## Recover through the console or an AI client

With the console's [actions turned on](run-the-console.md#turn-on-the-actions), you can recover without the command
line:

1. On the data set's page, choose **Recover** and the point. The form is the plan: what is overwritten and lost, what is
   stopped and the final point taken first. An AI client gets the same from the MCP tool `plan_recover`, and shows it to
   you.
2. Give your reason and choose **Overwrite the live store** (`recover`).
3. Look at the form again (`recover_status`) until the recover ended.
4. Once it passed, choose **Start the stopped workloads** (`finish_recover`).

The console always takes the final point; to skip it, use the command line.
[Recover](../reference/web-status-and-api.md#recover) says how the console differs from the command line.

## What happens once you confirm

![The order of a recover, from your confirmation to the workloads' restart](../figures/ops-recover.svg)

1. The command stops the workloads the procedure names as stopped (`spec.recover.stopped`), as you, and waits until
   they run no Pod. While the recover runs, admission refuses scaling them up or rolling them out, naming the Restore,
   and the coordinator checks again before each recover step that they run no Pod.
2. The coordinator takes a final point of what the store holds. With `--skip-final-point` it takes none.
3. The coordinator restores the chosen point into a throwaway target and verifies it there, as a restore test does,
   and removes that target.
4. Only then does the coordinator run the procedure's recover steps against the store.
5. The command waits for the end and starts the workloads again once the recover passed.

## If it fails

!!! warning
    A failed recover leaves the stopped workloads stopped, so that nothing writes onto a store that may hold a partial
    restore.

The command prints the commands that start the workloads anyway and the recover command that rolls back to the final
point. Find the cause in the Restore's status and the console's **Runs** first
([troubleshoot](troubleshoot.md)), then run the one that fits.

## Related

- [Restore a data set](restore.md): the other modes, and choosing a point.
- [Runs](../reference/procedure-runs.md): what a Restore does, step by step.
