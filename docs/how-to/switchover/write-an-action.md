# Write an action for your own tool

This guide shows how to declare a `SwitchoverAction` and a policy document for a tool for which the repository ships
no recipe, so that a plan's steps can drive that tool. You need no change to the program: the
[switchover recipes'](../../../procedures/switchover/README.md) actions and the cluster-state procedure's `policies/`,
which classify the objects of the tools they are named after, are written the same way as your own.

## Before you start

- The tool's upstream image, by digest. An action runs in the image the tool's own project publishes.
- The command that does what the step needs, and, where the tool has them, a command that tells whether the step
  already took effect and one that takes its effect back.
- A plan to name the action in ([Write a switchover plan](write-a-plan.md)).

## Declare the action

1. Declare the runtime, a `ClusterBackupRuntime` with the image's digest and registry. Put a script the action needs
   inline in the runtime's `files`; the step sees the files read-only at the runtime's mount path.
2. Declare the `SwitchoverAction` with its `runtimeRef`, its `parameters` and the `bindings` it needs, each binding
   with the `ClusterBindingFormat` of its keys. The step finds each binding's keys at `/bindings/<name>`. Mark a
   binding `optional: true` when the command can do its work without it, such as a check for leftovers that needs the
   target's API only when a step of the run provided it; the command then tests whether `/bindings/<name>` exists
   ([Bindings](../../reference/switchover-plans.md#bindings)).
   [What the complete plan needs of your hosting](write-a-plan.md#what-the-complete-plan-needs-of-your-hosting) shows
   a runtime, three binding formats and an action.
3. Write the command in `run.exec`, with `$(parameters.<name>)` where a parameter's value goes. For a parameter that
   takes only certain values, list them in `enum`, so that the review refuses another value before the run.
4. Declare each file the command writes below `/work/out` as an output. Mark an output that later steps bind as
   `binding: true`, and one that must not reach the journal as `secret: true`
   ([Action steps](../../reference/switchover-plans.md#action-steps)).
5. Make the step resumable: declare a `check` that exits 0 when what `run` does is done already, or set
   `idempotent: true` when `run` may be repeated after an interruption. Without either, an interrupted step stops
   the run until a person says what happened.
6. If the action changes something, declare an `undo`. Have `run` write what it is about to change and the earlier
   values to `/work/record.json` before its first change, and have `undo` read that record. If it only reads, waits
   or reports, set `readOnly: true` instead: its steps are then checks, which a run with `--keep-going` goes on past
   when they fail ([Keep going past failed checks](../../reference/switchover-plans.md#keep-going-past-failed-checks)).
7. If the action waits on a condition of a resource, name the two parameters in
   `waits: {resource: <parameter>, condition: <parameter>}`. Add the annotation
   `backup.yoink-backup.org/condition-types` to your tool's CRDs and give them with `--plan`, so that the review
   refuses a condition the kind never sets
   ([Problems the review reports](../../reference/switchover-plans.md#problems-the-review-reports)).
8. Give the file with the action, its runtime and its binding formats to `switchover plan` and `switchover run` as a
   `--plan` file, or add the action and the runtime to your chart values under `procedureCatalog.switchoverActions`
   and `sharedRuntimes`.
9. [Review the plan](review-a-plan.md) that names the action. The review shows the step with what it runs and its
   undo.

!!! note
    An action that changes something a configuration manager owns must ask that manager: with a commit and a wait
    (`git-commit-and-wait`), the manager's documented pause, or a person's confirmation. It must never patch a live
    object the manager would revert.

An action that runs as a Pod in a cluster (`where: target` or `where: source`) declares no file outputs: its output
goes to the step's log.

## Sign in to a Kubernetes API

A step cannot run the exec credential plugin of your kubeconfig, so the run renews the binding's `token` file while the
step runs ([How the run renews an API binding's token](../../switchover.md#how-the-run-renews-an-api-bindings-token)).
Make the action's command follow two rules, as the procedures' scripts do:

1. Read `token` again for every request. The binding's environment variables keep the values the step started with.
2. After a 401 while `expires` is present, wait up to three minutes for the renewed token.

[`kube.py`](../../../procedures/switchover/kubernetes/kube.py), the API client of the shipped actions, follows both.

## Classify your tool's objects

1. Write a policy document with the classes of your tool's objects and the transforms they need, in the format of the
   shipped [policy documents](../../../procedures/cluster-state/README.md#policy-documents).
2. List the document in the plan's `objects.policy`, before the shipped documents when its rules must win
   ([The `objects` settings](../../reference/switchover-plans.md#the-objects-settings)).
3. [Review the plan](review-a-plan.md) against a real point, and check the classes of your tool's objects.

## If it fails

| The review names | Cause | Fix |
| --- | --- | --- |
| An action that runs in a runtime the files do not declare | The runtime is in no `--plan` file | Give the file that declares the `ClusterBackupRuntime` |
| A default that its parameter does not take | The parameter's `default` is none of its `enum` | Change the default or the `enum` |
| A parameter that names no values it takes | `enum` on a parameter that is neither a string nor a list | Remove the `enum`, or change the parameter's type |
| A `waits` that names no string parameter of the action | `waits.resource` or `waits.condition` names a parameter the action lacks, or one of another type | Name two string parameters |

## Related

- [Switchover actions](../../../procedures/switchover/README.md): the conventions of the shipped recipes
- [SwitchoverAction](../../resources/switchoveraction.v1alpha2.md): every field of an action
- [How an action step runs](../../switchover.md#how-an-action-step-runs)
