# Observe external points

This guide shows how to make Yoink! list the recovery points someone else makes of your stores, such as a provider's
snapshots of a managed database, so that their age, their schedule and early removals show and alert as a backup's
do. Do this for stores whose maker's points you rely on besides your own backups. External points are never a backup
of record ([security model](../security-model.md#external-points)). Every field named here is described in
[external points](../reference/external-points.md).

## Before you start

- You are a platform admin: you may create `ClusterBackupProcedure`, `ClusterBackupRuntime` and
  `ExternalPointPolicy` objects and Secrets in the namespace for external points (the chart's
  `externalPoints.namespace`).
- The maker's own command-line tool is published as an image, which a `ClusterBackupRuntime` pins by digest.
- You hold a credential of the maker that may list the points and nothing more.
- Each store names its resource at the maker in a field, or you know the resource's ID.
- Your hosting provides what the [hosting contract](../hosting-contract.md#external-points) lists for external points.

## List the points

1. Write a `ClusterBackupProcedure` with `points: External`, the store kinds in `subjectTypes`, and an `actions.list`
   whose steps run the maker's tool and write its JSON into files of `/work`. In `externalPoints.points` (and
   `externalPoints.schedule`), name where each field of a point stands in those files. The
   [list action](../reference/external-points.md#the-list-action) shows a complete procedure.
2. Apply the procedure:

    ```shell
    kubectl apply -f <procedure>.yaml
    ```

3. Create the list credential as a Secret in the namespace for external points. Its keys become the list steps'
   environment:

    ```shell
    kubectl -n <external points namespace> create secret generic <lister-key> --from-literal=<VARIABLE>=<value>
    ```

## Choose the stores

1. Write an `ExternalPointPolicy` that names the procedure, the credential, `pollEvery` and the stores: `subjects`
   for stores that are Kubernetes objects, `resources` for stores no object stands for. The
   [policy](../reference/external-points.md#the-policy) lists every field and rule.
2. Apply the policy:

    ```shell
    kubectl apply -f <policy>.yaml
    ```

3. Check the first listing:

    ```shell
    kubectl get externalpointpolicies <policy>
    ```

    After the first poll you see the number of points and when they were last listed. Each store has an External
    DataSet `<store><suffix>` in its namespace, whose `status.external` shows `points`, `newest` and `schedule`. The
    console shows these data sets as **Observed**.

## Make the points restorable

Skip this section when you only want the points observed.

1. Add `actions.restore`, `verify`, `release` and `inspect` to the procedure, and `externalPoints.copy`, as
   [restore, verify and release a copy](../reference/external-points.md#restore-verify-and-release-a-copy)
   describes.
    - Write each release command so that it does not fail for a copy that is already gone, or use the tool's own
      "ignore missing" option: a release step may run again after it succeeded.
    - Write the public condition as what a private endpoint has, with `absent: true`, rather than what a public one
      has.
    - If the maker's listing can show copies, declare `externalPoints.copies`, so that the platform finds a copy its
      restore steps did not report.
    - If the copy needs a credential the live store must not hand out, declare a run secret
      (`externalPoints.runSecrets`) and read it from the environment. If the tool takes a password only as an
      argument, call its API with a client that reads the password from the environment instead.
2. Create a short-lived restore credential as a Secret in the namespace for external points and name it in the
   policy's `credentials.restoreSecretRef`.
3. For regular restore tests, add `externalPoints.restoreTests` to the stores' tier
   ([restore tests by tier](../reference/external-points.md#restore-tests-by-tier)).
4. For a short exposure limit, alert on `yoink_external_copy_exposed_seconds`.
5. Request a restore test of one point:

    ```yaml
    apiVersion: backup.yoink-backup.org/v1alpha2
    kind: Restore
    metadata: {namespace: <namespace>, generateName: <store>-snapshots-}
    spec:
      dataSetRef: {name: <store>-snapshots}
      mode: drill
      recoveryPointRef: {id: <point id>}
      reason: "<why>"
    ```

    The Restore's steps `list`, `restore`, `verify` and `release` succeed, and its `status.external.released` is set.
    For a copy that stays, request the Restore with `mode: beside` and a reason.

## If it fails

- **The policy's `listError` is set, or `YoinkExternalListFailed` fires.** The listing failed; the DataSets keep what
  the last successful listing showed. The list Job stays for an hour in the
  namespace for external points with its steps' logs.
- **`status.unattributedPoints` is above zero.** Points name no resource, such as snapshots the maker keeps of a
  deleted store. They belong to no DataSet.
- **A store has no DataSet.** The store names no resource yet at `resourceIDFrom`, `resourceIDPattern` does not match
  the value, `notOwnerWhen` marks the store, or another store by an earlier name owns the same resource.
- **The policy's condition `ResourceConflict` is True.** An entry of `resources` names the DataSet of a subject's
  store. Give the two DataSets different names.
- **A Restore is refused.** The policy names no restore credential or the procedure declares no restore action: the
  points are observed only.
- **The policy's condition `RestoreCredentialFresh` is False.** The restore credential is missing or older than
  `restoreMaxAge`. Write a fresh one into its Secret.
- **The DataSet's condition `ExternalCopyUnreleased` stays True.** A copy may still exist that the platform cannot
  release itself: one its restore steps did not report where the procedure declares no `externalPoints.copies`, or
  one of a Restore that was deleted while it ran. Confirm the copy gone:
    1. Look for the name `yoink-copy-<the Restore's UID, 12 hex digits>` at the points' maker, and remove the copy
       there. The Restore's `status.external.unreleased` and the DataSet's `status.external.openCopies` name it.
    2. Name the copy in the DataSet's annotation `yoink-backup.org/external-copies-gone` (the copies' names,
       separated by commas or spaces).
    3. Wait until the copy has left `status.external.openCopies`: the coordinator has then recorded the confirmation
       in the journal. Remove the annotation.

    A copy whose Restore still runs cannot be confirmed.

## Related

- [External points](../reference/external-points.md)
- [Monitor](monitor.md)
- [Restore a data set](restore.md)
