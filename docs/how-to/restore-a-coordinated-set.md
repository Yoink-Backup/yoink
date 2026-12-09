# Restore a coordinated set

This guide shows how to restore the points of several data sets that belong together, such as a database and the
files it refers to, from a signed set. You do this when the recovery procedure of an application requires its data
sets at one compatible cut. `yoink --offline restore-set` publishes the members' files together or not at all.

## Before you start

- You hold the signed set envelope, the public key of an independently trusted consistency authority, the set's ID
  and the coordinator's receipt that the set refers to ([format](../reference/s3-recovery-stores.md#set-attestations)).
- You know the member list that the recovery procedure requires.
- You have a signed site inventory with its key, or the buckets or store profiles of the sites, and their provider
  keys ([restore without the cluster](restore-without-the-cluster.md)).
- You have the escrowed key of each escrow scope that the members are encrypted to.
- An existing private directory on encrypted recovery storage.

## Restore the set

1. Run `restore-set` with the set, its ID and key, the receipt, every expected member and the output parent:

    ```shell
    yoink --offline restore-set --set paired.dsse.json --set-id <set ID> \
      --set-key consistency-authority.pem --evidence coordinator-receipt.json \
      --member <cluster>/<namespace>/<data set> --member <cluster>/<namespace>/<data set> \
      --inventory sites.dsse.json --inventory-key placement-authority.pem --to /recovery
    ```

    If the members are encrypted to different escrow scopes, add one `--identity <file>` for each scope. Without
    `--identity` the program asks for one shared escrowed key.

2. Note the directory that the command prints. It ends in `ready` and holds the member list and one numbered
   directory for each member, in the signed order.

3. Apply the application's restore procedure to the files and verify its target. `restore-set` writes files only.

To pin the set of a named Restore or of a restore test's plan, add `--point-id`, `--restore-request` or
`--selection-digest` with `--data-site`, as for a single point
([recover an attested point](recover-an-attested-point.md), [plan a restore test](plan-a-restore-test.md)).

## If it fails

| Message or state | Cause | Fix |
| --- | --- | --- |
| `signed set identity or member count differs from request` | `--set-id` is not the set's ID, or the number of `--member` flags is not the number of members | Give the set's ID and every member of the recovery procedure's list |
| `duplicate or unexpected signed set member` | A `--member` names a data set that the signed set does not hold | Correct the member list |
| `consistency evidence differs from the signed set` | The file `--evidence` names is not the receipt that the set was signed over | Take the literal coordinator receipt |
| `no supplied escrow identity matches member <member>` | No escrowed key you gave is a recipient of that member | Add the `--identity` file of the member's escrow scope |
| A directory named `partial` below the output parent | The process was interrupted. A failed restore removes its scratch, an interrupted one cannot | Do not use the directory: remove it and run the command again |

## Related

- [Generic S3 recovery stores](../reference/s3-recovery-stores.md#set-attestations): the signed set's format, the
  flags and the order of the checks.
- [Recover an attested point](recover-an-attested-point.md).
