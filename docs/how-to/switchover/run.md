# Run a switchover

This guide shows how to run a reviewed plan with `switchover run`, follow it, and resume it after a stop. You run it
from your workstation, outside both clusters, with your own identity and credentials.

## Before you start

- A plan whose [review](review-a-plan.md) names no problem, and the files of its actions, runtimes and binding
  formats.
- An empty private directory on an encrypted disk for the run.
- Podman or docker on the workstation. On a workstation that is not Linux, also the Linux `yoink` binary, which the
  procedure steps run: name it with `--worker`, or give a `--bundle` that carries one.
- A directory of key files for each binding the plan does not take from a step's output. For a cluster's API binding,
  either a token that lasts the whole run or a kubeconfig whose user is an exec credential plugin
  ([Forms of a Kubernetes API binding](../../reference/switchover-plans.md#forms-of-a-kubernetes-api-binding)).
- Read access to the plan's repositories, as `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, and the escrowed key
  the points are fetched with.
- A `yoink` on the workstation whose release fits the Yoink! of each cluster the run acts on
  ([What a run checks on the clusters](../../switchover.md#what-a-run-checks-on-the-clusters)).

## Run the plan

1. If an API binding is a kubeconfig, check that its plugin signs in through a browser or a device code, and that the
   kubeconfig names its files by absolute path or embeds the CA as `certificate-authority-data`.
2. Start the run. To stop after an earlier phase than `verify`, add `--until <phase>`:

    ```shell
    yoink --offline switchover run --plan <plan>.yaml --plan <actions>.yaml --in <private dir> \
      --bind <binding>=<directory of key files>... [--until precheck]
    ```

    The run prints its ID and then a line per step. A new run first checks the newest point of the objects' data set
    against the plan's policy, and stops with the problems before its first step. To see every failing check of a run
    instead of only the first, add `--keep-going`: the run then goes on past a failed check with the checks after it
    and stops before the next step that may change something
    ([Keep going past failed checks](../../reference/switchover-plans.md#keep-going-past-failed-checks)).

3. At each confirmation, read the message and the outputs it shows, then type the phrase it asks for: the run's ID
   unless the step sets another. If another tool drives the run, give the confirmation ahead with
   `--confirm <phase>.<step>=<phrase>`.
4. Follow the run from a second terminal:

    ```shell
    yoink --offline switchover status --in <private dir>
    ```

    Each step's output is in `<private dir>/logs/<phase>-<nn>-<step>.log`.

5. Check the last lines. `run <ID>: Succeeded` means every phase up to `verify` ran; `Stopped` means the run ended at
   `--until`. A step that restored nothing is named again below that line, and so is each failed step, with its error
   and its log.

[Commands](../../reference/switchover-plans.md#commands) lists every option.

## Resume a run

1. Run the same command again with the same `--in`. Give each binding that came from a secret output again with
   `--bind`: such a binding is gone once the program exits.
2. If the run stops at a step that was interrupted and can neither check whether it took effect nor run twice, look
   at what the step did, then run again with `--resolve <phase>.<step>=done` or `=redo`.
3. If a step failed for a reason in the plan, such as a policy that missed objects, fix the plan and run again with
   `--accept-plan-change`. The run takes a plan that changed only in what it has not done
   ([A changed plan](../../reference/switchover-plans.md#a-changed-plan)).

Ctrl-C or SIGTERM stops a run as `Interrupted`, not `Failed`.
[What a resumed run does with a step](../../reference/switchover-plans.md#what-a-resumed-run-does-with-a-step) lists
what happens to each step.

## Run another attempt on the same target

A `fresh` drill whose restore or checks failed can run again on the target it built, without building it again:
`switchover rerun` undoes the attempt's actions after `provision`, resets the held stores and runs the phases after
`provision` again. Use it while you fix a drill; the scheduled drill runs from a new target.

1. Check that the plan has a `reset` phase whose `reset` steps select every pair its `data` steps restore, and,
   before them, the steps that hold the target's namespaces again if the attempt's undo does not
   ([Hold a fresh target's writers](hold-writers.md)). [Reset steps](../../reference/switchover-plans.md#reset-steps)
   says what a reset step does.
2. Check that the target's chart sets `switchover.drillTarget: true`. A rerun refuses every other cluster.
3. Start the attempt in the run's directory. Add `--accept-plan-change` when you changed the plan in the phases after
   `provision`:

    ```shell
    yoink --offline switchover rerun --plan <plan>.yaml --plan <actions>.yaml --in <run dir> \
      --bind <binding>=<directory of key files>... [--accept-plan-change]
    ```

4. Read the confirmation, which names the target and the namespaces whose stores the attempt resets, and type the
   run's ID.
5. Follow and resume the attempt as a run: `switchover run` with the same `--in` resumes it, the undo of the closed
   attempt first if the rerun stopped in it. `switchover status` shows the earlier attempts under `attempts`.

[Reruns](../../reference/switchover-plans.md#reruns) lists what a rerun refuses.

## If it fails

| What you see | Cause | Fix |
| --- | --- | --- |
| The run refuses a cluster and names the cluster's release, this program's and what differs | The cluster's Yoink! does not accept what this program writes there | Run the switchover with the yoink of the cluster's release, or update the cluster first |
| The run refuses a cluster and names a holder | Another run holds the Lease `yoink-switchover` in that cluster | Wait for that run to end, or [abandon](end-a-run.md#abandon-a-run) it if it cannot go on |
| The run refuses a kubeconfig's plugin | The plugin's `interactiveMode` is `Always`, or the plugin hands out client certificates | Use a plugin that signs in through a browser or a device code and hands out tokens |
| `before provision:` and a list of problems | The newest point of the objects' data set does not restore under the plan's policy | Fix the policy, [review](review-a-plan.md) the plan, and run again |
| A data step fails, and a failed Restore's store is no longer empty | A Restore never runs twice, and a `Restore` with `mode: into` needs an empty store | Have the store's owner empty the store, then resume |
| A data step refuses because the target store is not empty in a `fresh` target | The target's own apps wrote before the data step | [Hold the target's writers](hold-writers.md) |
| A rerun refuses: the target declares itself no drill target | The target's chart does not set `switchover.drillTarget`, or the binding reaches another cluster | Check the binding; set the value only on a cluster that serves nobody |
| A reset step refuses: the restore hold does not keep a namespace | The attempt's undo or its earlier steps did not hold the namespace again | Hold it again ([Hold a fresh target's writers](hold-writers.md)), then resume with `switchover run` |
| The run refuses a changed plan, with `--accept-plan-change` too | The plan changed in what already took effect | Run with the plan the run ran, [roll back or discard](end-a-run.md) the run with `--accept-plan-change`, or [abandon](end-a-run.md#abandon-a-run) it |

## Related

- [End a run](end-a-run.md): roll back, retire the source, discard the target, abandon
- [How a switchover works](../../switchover.md)
- [Switchover plans and runs](../../reference/switchover-plans.md)
