# Recover an attested point

This guide shows how to restore one exact point of a data set from a point attestation that you hold independently
of the repositories. You do this when a recovery must use a specific point, for example the point of a named Restore,
and when the current object versions of that point may have disappeared: the restore finds the signed manifest and
its encrypted parts among the versions that the sites retain.

## Before you start

- The recovery authority attests the verified manifest of each point at capture or import. Distribute the authority's
  verification key independently of the repositories, before you need it.
- You hold the point attestation (a signed envelope), the authority's public key, a signed site inventory and the
  inventory signing public key ([formats](../reference/s3-recovery-stores.md#point-attestations)).
- You have what every restore without the cluster needs: the program, the provider keys of the inventory's sites in
  the environment, the escrowed key and an existing directory on an encrypted disk
  ([restore without the cluster](restore-without-the-cluster.md)).

## Restore the point

1. Run `restore` with the data set, the attestation, its key, the inventory, its key and the output directory:

    ```shell
    yoink --offline restore <namespace>/<data set> --point point.dsse.json --point-key capture-authority.pem \
      --inventory sites.dsse.json --inventory-key placement-authority.pem --to /recovery
    ```

    If you also give `--run` or `--cluster`, they must agree with the attestation.

2. Check the report. `restore` names the run it restored and the file it wrote, as for any
   [restore without the cluster](restore-without-the-cluster.md#restore-a-point).

## Restore the point of a named Restore

If you recover the point of a named Restore, add `--point-id` with the SHA-256 ID of the Restore's signed point. The
program compares the digest of the attestation's payload with the ID before it opens the recovery stores:

```shell
yoink --offline restore <namespace>/<data set> --point point.dsse.json --point-key capture-authority.pem \
  --point-id sha256:<hex> --inventory sites.dsse.json --inventory-key placement-authority.pem --to /recovery
```

## Restore from an exported Restore

A retained Kubernetes Restore can name the point for you.

1. Export the Restore while the API is available, and keep the export with the recovery material. Either choose
   **Download recovery request** on the Restore's console record, or use kubectl:

    ```shell
    kubectl -n <namespace> get restore <restore> -o json > restore.json
    ```

2. Run `restore` with the export, the signed history of the Restore's data set and the point attestation:

    ```shell
    yoink --offline restore --restore-request restore.json \
        --history history.json --receipt history.dsse --history-key history-authority.pem \
        --point point.dsse --point-key point-authority.pem \
        --inventory sites.dsse --inventory-key inventory-authority.pem --to /recovery
    ```

    If you also name the data set or the cluster on the command line, they must agree with the export.

The export selects the point only. You still supply the provider keys and the escrowed key
([what the program checks](../reference/s3-recovery-stores.md#an-exported-restore)).

## Test one site's copy

To prove that one site alone holds everything the point needs, add `--data-site <inventory site ID>`. Use the
immutable point that the restore test selected:

```shell
yoink --offline restore <namespace>/<data set> --point point.dsse.json --point-key capture-authority.pem \
  --inventory sites.dsse.json --inventory-key placement-authority.pem --data-site <inventory site ID> --verify-only
```

The program then reads only the named site, and the check fails on a part that is missing there even when another
site could supply it ([one site's copy](../reference/s3-recovery-stores.md#one-sites-copy)).

## If it fails

| Message | Cause | Fix |
| --- | --- | --- |
| `signed point differs from requested DataSet, cluster or run` | The data set, `--cluster` or `--run` on the command line is not the attestation's | Name the attestation's data set, or leave `--cluster` and `--run` out |
| `exact point selection needs --point and --point-key and cannot use --at` | A point ID stands without `--point` and `--point-key`, or the command names `--at` | Give the attestation and its key, and remove `--at` |
| `authenticated recovery point differs from the selected digest` | The attestation is not the one `--point-id` names | Take the attestation of the Restore's point |
| `no readable version matches the signed manifest at any requested site` | No site that the program could read retains the signed manifest | Read the warnings before the message, which name each unavailable site; add the missing provider keys, or an inventory that lists the site |
| `--data-site requires an exact signed --point` or `--data-site requires a signed inventory` | `--data-site` stands without a signed point or without `--inventory` | Give both |
| `requested point is absent from the signed DataSet history` | The exported Restore's point is not in the history you gave | Take the history and receipt of the Restore's original data set |

## Related

- [Generic S3 recovery stores](../reference/s3-recovery-stores.md): the formats of the inventory, the attestation and
  the history receipt.
- [Restore a coordinated set](restore-a-coordinated-set.md): `--point-id`, `--restore-request` and `--data-site` apply
  there too.
- [Plan a restore test](plan-a-restore-test.md).
