# End a switchover run

This guide shows how to close a run: take back what it did (`rollback`), remove the source after the target took over
(`retire`), remove a `fresh` target instead (`discard`), or give up a run that cannot go on (`abandon`). A run that
was retired, discarded, rolled back or abandoned does not run again.

## Before you start

- The run's private directory (`--in`) and the plan's files (`--plan`), as for [the run](run.md).
- The bindings of the clusters the command reaches, with `--bind`. A binding that came from a secret output is gone
  once the program exits: give it again.
- For `retire` and `discard`, steps in the plan's `retire` or `discard` phase.

!!! warning
    Delete a cluster as a whole, through its provisioning owner, never its objects one by one: their finalizers would
    delete external resources and records.

## Choose the command

| Command | Runs | When |
| --- | --- | --- |
| `switchover rollback` | Each action's `undo`, newest first, then the plan's `rollback` steps. A step without an undo is left as it is and reported | Until the source is retired |
| `switchover retire` | The plan's `retire` steps, which remove the source, behind their own confirmation | After the run succeeded and was not rolled back; in `adopt` mode only once the run froze the source, so the source cannot act on what the target took over while the source is removed |
| `switchover discard` | A `fresh` plan's `discard` steps, which remove the target instead, behind their own confirmation; the source was never touched | `fresh` mode, until the source is retired |
| `switchover abandon` | No step: it gives back the run's Leases and closes the run | A run that cannot go on |
| `switchover release-lease` | No step: it gives back the run's Leases and leaves the run open | A run that stops for now, or whose directory is gone |

Each command takes the options of `switchover run`
([Commands](../../reference/switchover-plans.md#commands)).

## Roll back a run

1. Run the rollback:

    ```shell
    yoink --offline switchover rollback --plan <plan>.yaml --plan <actions>.yaml --in <private dir> \
      --bind <binding>=<directory of key files>...
    ```

2. Read the lines `<phase>.<step>: no undo, left as it is`: the rollback leaves what those steps did in place. A line
   `<phase>.<step>: undo, as the plan now defines it` names a failed or interrupted action whose definition changed
   since it ran, which a rollback with `--accept-plan-change` undoes with the plan's undo as it is now.
3. Check the last line: `run <ID>: RolledBack`.

In `adopt` mode, a rollback cannot undo what the target did to the external stores
([Limits](../../switchover.md#limits)).

## Retire the source

1. Run the retirement:

    ```shell
    yoink --offline switchover retire --plan <plan>.yaml --plan <actions>.yaml --in <private dir> \
      --bind <binding>=<directory of key files>...
    ```

2. Confirm before the first step with the phrase the run asks for.
3. Check the last line: `run <ID>: Succeeded`. The run's record shows the outcome `Retired`.

## Discard a fresh target

1. In the plan, mark the discard step that deletes the target cluster as a whole with `removesTarget: true`. Once
   that step is done, the run's Lease is gone with the cluster, so the discard does not try to give the Lease back,
   and a resumed discard does not try to take one through an API name that may still answer for a while after the
   cluster is gone.
2. Give that step a check that proves the cluster is gone:

    ```yaml
    goneWhen: {actionRef: <your action>, with: {<parameter>: <value>}, bind: {<its binding>: <the plan's binding>}}
    ```

    The action's run command must exit 0 only on your hosting's positive answer that the cluster does not exist, such
    as a lookup of the cluster by its ID that finds none. An authorization error is no such answer. The check binds
    your hosting's credentials. It may bind the target's API binding to read what that binding records, such as an
    address that names the cluster by its ID; an answer of the target's API is never the proof.

3. Run the discard, and confirm before the first step:

    ```shell
    yoink --offline switchover discard --plan <plan>.yaml --plan <actions>.yaml --in <private dir> \
      --bind <binding>=<directory of key files>...
    ```

4. Check the last line: `run <ID>: Discarded`. Once the target is gone, the run's record stays only in the source,
   where the plan's `records` is `source` or `both` and the run has the source's API binding
   ([The run's record](../../switchover.md#the-runs-record)).

The check matters for a target that was removed before the `removesTarget` step ran, by a discard interrupted after
its delete or by hand. Such a target no longer answers. An unanswered API is no proof that the cluster is gone, so
without a check the discard fails, as it does on a target that is only unreachable for a while
([The check that a target is gone](../../reference/switchover-plans.md#the-check-that-a-target-is-gone)).

If a discard step needs a fix of an action's code after an earlier step used the action, or the plan changed in a
failed action with an undo, run the discard with `--accept-plan-change`
([A changed plan](../../reference/switchover-plans.md#a-changed-plan)).

## Abandon a run

Abandon a run that cannot go on, such as an `adopt` run whose plan changed in a step that succeeded and whose undo a
rollback would run, which neither `run` nor `rollback` takes, and `discard` takes only in `fresh` mode.

1. If the run has actions whose undo has not run, take their effects back with `rollback`, or remove a fresh run's
   target with `discard`, instead. `abandon` refuses such a run and names the actions: those that succeeded, failed
   or were interrupted, as a rollback would undo them.
2. Run the abandonment, with `--bind` for each cluster whose binding came from a secret output:

    ```shell
    yoink --offline switchover abandon --plan <plan>.yaml --plan <actions>.yaml --in <private dir> \
      --bind <binding>=<directory of key files>...
    ```

    `abandon` runs no step and takes the plan of the run's name as it is now. It gives back the Leases the run holds
    in every cluster, each only while this run holds it; a Lease another run holds stays.

3. If you must give the run up with the effects of its actions in place, add `--leave-effects`. The journal records
   the actions whose effects it left, and `switchover status` shows them.
4. Check with `switchover status --in <private dir>` that the run shows as `Abandoned`. `run`, `rollback`, `retire`
   and `discard` refuse the run from then on.

## Give back a run's Leases

A run's Leases expire 15 minutes after the last renewal of its last command (by default) ([What a run checks on the clusters](../../switchover.md#what-a-run-checks-on-the-clusters)).
Give them back at once when another run must start sooner, or when the run's Leases come from a release before Leases
expired, which never expire.

- With the run's directory, give back every Lease its journal records. The run stays open, and its next command takes
  the Leases again:

    ```shell
    yoink --offline switchover release-lease --plan <plan>.yaml --plan <actions>.yaml --in <private dir> \
      --bind <binding>=<directory of key files>...
    ```

- Without it, as when the directory was deleted, give the run's ID and the API binding of each cluster:

    ```shell
    yoink --offline switchover release-lease --run <run ID> \
      --bind <source binding>=<directory of key files> --bind <target binding>=<directory of key files>
    ```

    Each line names what it found: `gave back the Lease … of <holder>, renewed <time>`, `left the Lease … alone: <holder>
    holds it`, or `no Lease`. A Lease another run holds stays. The run's ID is in the refusal of the next run
    (`another switchover holds this cluster: <run ID> <person>`) and in the run's record.

!!! warning
    `--run` gives back the Lease even while a command of that run still runs elsewhere. That command then stops
    before its next step, because its renewal finds the Lease gone. Use `--run` only for a run you know has ended.

## If it fails

| What you see | Cause | Fix |
| --- | --- | --- |
| `retire` says the run has not succeeded | The run stopped at `--until` or failed | Run it to the end first |
| `retire` says the run did not freeze its source | An `adopt` run whose `freeze` phase did not succeed | Run the plan with its `freeze` phase to the end first |
| `discard` says only a fresh run discards its target | The plan is `adopt` | Roll back instead |
| `rollback` or `discard` says the run retired its source | Nothing is left to go back to | None: the target is all there is |
| `discard` fails on a target that does not answer | No `goneWhen` check, or the check did not exit 0 | Wait until the target answers, or give the step a check that proves the cluster gone |
| `abandon` keeps the run open and names a Lease it cannot give back | The cluster refuses, or its keys are not given | Run `abandon` again once it can, with `--bind` for that cluster |
| A new run is refused: `another switchover holds this cluster` | Another run's Lease, renewed within its duration, or one without a duration | Wait until that run ends, or, once you know it has ended, give back its Lease with `release-lease` |
| A command stops: `the run no longer holds the cluster's switchover Lease` | Another run took the Lease over after this command could not renew it for its duration, or a person gave it back | Find out which run holds the cluster now; resume this run only after that one ended |
| `rollback` refuses a changed plan | The plan changed in a step whose undo the rollback would run | Roll back with the plan the run ran |

## Related

- [Run a switchover](run.md)
- [States](../../reference/switchover-plans.md#states) of runs and steps
- [The journal and resuming](../../switchover.md#the-journal-and-resuming)
- [The run's record](../../switchover.md#the-runs-record), which says where the console finds a run
