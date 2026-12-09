# Recall archived versions

This guide shows how to get temporary access to the object versions of a point that lie in an archive storage class
of an S3 store, so that a restore can read them. You do this for an explicitly selected archive site only: ordinary
restores and scheduled online restore tests never request a recall.

## Before you start

- The archive site is assigned. Leave an archive site unassigned until its region and a locked-version recall have
  been qualified.
- The batch issuer gave you a signed recall batch for the point and the site, the detached list of the exact object
  versions (`versions.json`) and the recall authority's public key
  ([format](../reference/s3-recovery-stores.md#archive-recalls)). You need every batch of the point.
- A signed site inventory and its signing public key.
- A provider key for the site, in the environment variables of the site's credential profile, that is authorized for
  S3 RestoreObject ([keys](../reference/offline-restore.md#keys)).

## Recall the versions

1. Check the state of the versions. Without `--request-days` the command requests nothing:

    ```shell
    yoink --offline archive-recall --inventory sites.dsse --inventory-key sites.pem \
      --data-site archive --point-digest "$selected_point_digest" --objects versions.json \
      --receipt recall.dsse --recall-key recall-authority.pem
    ```

    The command prints one JSON line for each version with its state. The exit code is 0 only when every version is
    available.

2. Request temporary retrieval of the versions that are reported as archived. Add the number of days, at most the
   batch's `maxDays` and before its `requestBefore`:

    ```shell
    yoink --offline archive-recall --inventory sites.dsse --inventory-key sites.pem \
      --data-site archive --point-digest "$selected_point_digest" --objects versions.json \
      --receipt recall.dsse --recall-key recall-authority.pem --request-days 2
    ```

    A version whose recall the provider accepted, or whose recall is already in progress, is reported as `pending`.

3. Run the command of step 1 again until every version is available and the exit code is 0. If the request of step 2
   failed for some versions, the recalls that the provider accepted stay visible here.

4. Repeat steps 1 to 3 for every batch of the point.

5. Verify the exact recovered contents with the signed-point restore
   ([recover an attested point](recover-an-attested-point.md)).

## If it fails

| Message | Cause | Fix |
| --- | --- | --- |
| `archive recall scope or requested days differ from the signed policy` | The batch is for another point or site, or `--request-days` exceeds the batch's `maxDays` | Use the batch of this point and site, and request at most `maxDays` |
| `archive recall request window closed` | The time is past the batch's `requestBefore` | Ask the recall authority for a new batch |
| `recall site origin, bucket or region differs from signed inventory` | The inventory's site is not the store that the batch names | Use the inventory and the batch that refer to the same store |
| A line with the state `denied` | The provider key may not read the version or request its recall | Use a key that is authorized for S3 RestoreObject |
| A line with the state `missing` | The site does not hold the version | None at this site: a recall cannot supply the version |

## Related

- [Generic S3 recovery stores](../reference/s3-recovery-stores.md#archive-recalls): the batch's format and the
  results.
- [Audit retained versions](audit-retained-versions.md): lock evidence comes from the version audit.
