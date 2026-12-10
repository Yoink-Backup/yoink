# Review a switchover plan

This guide shows how to check a plan with `switchover plan` before any run. The command changes nothing: it checks
the plan against the plan's actions, runtimes and binding formats and prints the review document. Review a plan after
you [wrote](write-a-plan.md) or changed it, and again before the first run with a real point.

## Before you start

- The plan's file, and the files of its actions, runtimes and binding formats, such as the chart rendered with your
  values.
- Podman or docker on the workstation: the review classifies a point in the procedure's image.
- Read access to the plan's repositories, as `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, and the escrowed key
  the point is fetched with. Without them, a point of the objects' data set that you restored before
  (`--offline restore`).

## Review the plan

1. Run the review:

    ```shell
    yoink --offline switchover plan --plan <plan>.yaml --plan <actions>.yaml [--json]
    ```

    The review fetches the newest point of the objects' data set as a new run does and asks for a key it lacks. If
    you have a point's `.tar` already, add `--point <point>.tar`. To review the plan without classifying a point, add
    `--point none`.

2. If you have the clusters' API bindings at hand, add `--bind <binding>=<dir>` for each. The review then also checks
   that each cluster's Yoink! accepts what this program writes there.
3. Read the review document. It lists every step with what it runs and its undo, every confirmation point, and the
   bindings to give with `--bind`. Under a step, it names each optional binding that the step runs without when the
   step providing it has not succeeded.
4. Read the object classes, the unmatched objects and each transform's changes against what you expect of the point.
   The classification is only as good as the policy.
5. Fix each problem the review names, and run the review again until it exits 0.

To have the waits on your own tools' kinds checked too, add the annotation
`backup.yoink-backup.org/condition-types` to their CRDs and give the CRDs with `--plan`
([Problems the review reports](../../reference/switchover-plans.md#problems-the-review-reports)).

## If it fails

`switchover plan` exits 1 when the plan cannot run, and names each problem.

| The review names | Cause | Fix |
| --- | --- | --- |
| An action, runtime or binding format the files do not declare | None of the `--plan` files declares it | Give the file that declares it with `--plan` |
| A step that binds too little, or a binding of another format | The step's `bind` does not match the action's bindings | Bind each of the action's bindings to a plan binding of the same format |
| A parameter the action lacks or of the wrong type, or a value the parameter's `enum` does not take | The step's `with` does not match the action's parameters | Set the parameters as the action declares them |
| A binding used before the step that provides it | The step that writes the binding's output runs later | Move the providing step before its first user |
| A mode's rule broken | A `fresh` target with the source's cluster name or with `freeze` steps, or an `adopt` target with another cluster name | Fix the cluster name, or remove the `freeze` phase |
| A condition a waited-for kind never sets | The kind's CRD does not set that condition | Wait on a condition the kind sets, or with `field` on its status. A DataSet sets no `Ready` condition: wait on its `status.enrollment.state=Registered`, and for a Backup on its `status.phase` |
| A point the review cannot fetch | The fetch of the newest point failed; the problem carries the reason | Give the repositories' credential and the escrowed key (`--identity`), or `--point <point>.tar` |
| An object no policy class takes | The policy has a gap, and the plan sets `unmatched: fail` | Add a rule for the object to a policy document of your own |
| A transform that failed | The classifying action reports why the object does not restore | Fix the policy: the plan cannot run until then, under any `unmatched` setting |
| A cluster whose Yoink! does not fit | The cluster runs another release than this program | Use the yoink of the cluster's release, or update the cluster first |

## Related

- [Run a switchover](run.md)
- [Problems the review reports](../../reference/switchover-plans.md#problems-the-review-reports), with the rules for
  waits
- [The object restore](../../switchover.md#the-object-restore), which says why a new run checks the same again
