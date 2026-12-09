# Plan a restore test

This guide shows how to select the points and sites of a scheduled restore test from a signed history, and how to
read each selected target. You do this when a scheduler outside the platform must prove, at a fixed cutoff, that the
copies a data set is expected to have are readable. The planner needs no credentials and no network access.

## Before you start

- The history issuer gave you the expected placement history of the data set (`history.json`), its signed receipt and
  the history authority's public key ([formats](../reference/s3-recovery-stores.md#restore-test-plans)).
- You know the data set's cluster, its UID and the scheduled cutoff, as the receipt binds them.
- For reading a target: the signed point or set, a signed site inventory, their keys, the provider key of the
  selected site and the escrowed key ([recover an attested point](recover-an-attested-point.md)).

## Plan the test

1. Run the planner with the selectors of the test, `latest`, `oldest` or both:

    ```shell
    yoink --offline plan-drill <namespace>/<data set> --cluster <cluster> --dataset-uid "$dataset_uid" \
      --cutoff "$scheduled_cutoff" --history history.json --receipt history.dsse \
      --history-key history-authority.pem --select latest --select oldest
    ```

    The planner prints the plan as JSON: a target for each selected point and applicable site, the gaps between the
    expected online source times, and the latest safe start for each selected site.

2. Check the exit code. If it is not 0, the plan has a gap or a selected site is past its latest safe start. The
   planner still prints the plan; record the failure with it.

3. Keep the original cutoff, the plan, the inputs and the failures with the scheduler's records.

## Read a selected target

1. For each target of the plan, select an eligible online site from the tier policy.

2. Run the signed-point `restore` (or the signed `restore-set`) with the target's `pointID` as `--selection-digest`
   and its `site` as `--data-site`:

    ```shell
    yoink --offline restore <namespace>/<data set> --point point.dsse --point-key point-authority.pem \
      --inventory sites.dsse --inventory-key inventory-authority.pem \
      --selection-digest <pointID> --data-site <site> --verify-only
    ```

    The program checks the pin before it asks for the provider key, and reads the point's data from the selected
    site alone.

3. Record the actual site access, the native replay, the application checks and the cleanup separately. The plan
   and the read prove neither ([what the plan does not cover](../reference/s3-recovery-stores.md#restore-test-plans)).

## If it fails

| Message | Cause | Fix |
| --- | --- | --- |
| `history receipt differs from requested DataSet identity or cutoff` | The data set, `--cluster`, `--dataset-uid` or `--cutoff` is not the receipt's | Use the values the receipt binds, or the receipt of this cutoff |
| `expected online recovery history has uncovered intervals` | The history has a gap between expected online source times | The plan is printed; report the gap, which the plan's `coverageGaps` lists |
| `a selected site is past its latest safe start` | The test started too late for a selected site | The plan is printed; report the target, whose `windowMissed` is true |
| `a restore test selection needs its --data-site` | `--selection-digest` stands without `--data-site` | Add the target's `site` |
| `authenticated recovery point differs from the selected digest` | The signed point is not the one the plan selected | Take the point whose payload digest is the target's `pointID` |

## Related

- [Generic S3 recovery stores](../reference/s3-recovery-stores.md#restore-test-plans): the receipt, the history and
  what the planner does.
- [Back up and test now](back-up-and-test-now.md): a restore test that the platform runs in the cluster.
- [Recall archived versions](recall-archived-versions.md): cold-only placements do not trigger a recall.
