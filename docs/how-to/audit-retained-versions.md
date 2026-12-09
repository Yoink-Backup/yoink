# Audit retained versions

This guide shows how to check, as an independent party, that one site still holds the object versions of a point and
that their locks fit the point's recovery and disposal deadlines. You do this for each site that must hold the point,
at the dates your retention evidence requires. The audit works on sites of the `s3` driver only.

## Before you start

- The issuer gave you a signed receipt of the lock requirements for one batch, the detached list of the batch's
  exact object versions (`versions.json`) and the public key of the requirements authority
  ([format](../reference/s3-recovery-stores.md#version-audits)). Versions whose deadlines differ come in separate
  batches.
- A signed site inventory and its signing public key.
- A provider key for the site, in the environment variables of the site's credential profile, that may read exact
  version metadata, each version's legal hold and the version listing for the required keys
  ([keys](../reference/offline-restore.md#keys)).

## Audit a batch

1. Run the audit for the point's digest and the site:

    ```shell
    yoink --offline audit-versions --point-digest "$point" \
      --inventory sites.dsse --inventory-key sites.pub --data-site site-b \
      --receipt audit.dsse --audit-key verifier-policy.pub --objects versions.json
    ```

    The command prints one JSON line for each version, with the point, the site, both input digests, the object's
    index, the observed state and the observation times.

2. Check the exit code. It is 0 when every version is verified. Otherwise read the lines: a version that stays
   unverified names the lookup that failed, and a finding names its state
   ([observations](../reference/s3-recovery-stores.md#version-audits)).

3. Keep the dated output. Retain the results of each required site independently.

4. Repeat the audit for every batch of the point and for every required site.

## If it fails

| Message | Cause | Fix |
| --- | --- | --- |
| `invalid or mismatched version audit requirements` | The receipt is for another point or site than `--point-digest` and `--data-site` name, or its deadlines are invalid | Use the receipt of this point and site |
| `audit site origin, bucket or region differs from signed requirements` | The inventory's site is not the store that the receipt names | Use the inventory and the receipt that refer to the same store |
| `audit-versions reads S3 Object Lock legal holds and S3 archive recalls; site <site> is of driver <driver>` | The site is no `s3` store | None: the audit works on `s3` sites only |
| `missing credentials for profile <profile>` | The environment lacks the key of the site's credential profile | Set `YOINK_STORE_<profile>_ACCESS_KEY` and `YOINK_STORE_<profile>_SECRET_KEY` |
| `<n> version audit findings` | The audit ran, and versions are unverified or violate the requirements | Read the JSON lines |

## Related

- [Generic S3 recovery stores](../reference/s3-recovery-stores.md#version-audits): the receipt, what the audit
  requires and what a passing observation does not establish.
- [Recall archived versions](recall-archived-versions.md).
