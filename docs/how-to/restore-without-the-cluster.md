# Restore without the cluster

This guide shows how to restore a point from object storage on a workstation when the cluster is gone. You need
nothing but the program, a provider key that may read the buckets and the escrowed key: no cluster, registry, forge or
sign-in. It is for the person who restores in a disaster or in an exercise.

!!! note
    Practise this regularly on a workstation that never had access to the cluster. It is the one path that must work
    when everything else is down.

## Before you start

Keep these with your recovery material, away from the cluster, before you need them:

- the SHA-256 of the program's binary and of the recovery bundle's `bundle.json`
  ([fetch the recovery bundle](fetch-the-recovery-bundle.md));
- the endpoint of each region, the name of each repository bucket and of each objects bucket;
- a signed site inventory, so that you know every site that may hold a point. Escrow the inventory, and keep the
  inventory signing public key in an independent recovery kit. Keep former locations in the inventory while they can
  hold recovery points. When you approve an inventory, record the SHA-256 of its payload with the independently
  maintained recovery instructions
  ([the signed site inventory](../reference/s3-recovery-stores.md#the-signed-site-inventory)).

For the restore you need:

- a workstation with an encrypted disk;
- a provider key that may read the buckets: the restore identity's one-day key;
- the escrowed key of the zone, from the hosting's escrow.

## Restore a point

1. Get the program. If the registry and the forge are gone, take the program from the recovery bundle that the
   coordinator keeps beside the backups ([fetch the recovery bundle](fetch-the-recovery-bundle.md)).

2. Give the program the provider key. Set the key in the environment, or leave the variables out and type the key
   when the program asks for it, without echo:

    ```shell
    export AWS_ACCESS_KEY_ID=<key> AWS_SECRET_ACCESS_KEY=<secret>
    ```

3. List what the buckets hold:

    ```shell
    stores="--region-endpoint region-a=https://s3.region-a.example.com --region-endpoint region-b=https://s3.region-b.example.com"
    yoink --offline status $stores --bucket region-a/<bucket> --bucket region-b/<bucket>
    ```

    You see one row for each data set in each bucket, with the time of its newest backup, the number of its backups
    and their size.

4. Restore the data set's point into a directory that exists on the encrypted disk. Pipe the escrowed key in from the
   hosting's escrow, so that it is never shown:

    ```shell
    <print the escrowed key of the zone> | yoink --offline restore <namespace>/<data set> $stores \
      --bucket region-b/<bucket> --object-bucket region-b/<objects bucket> \
      --to <dir on an encrypted disk> --identity /dev/stdin
    ```

    Without further options `restore` takes the newest complete backup. Add `--at <time>` for the newest backup at or
    before a time, or `--run <run ID>` for one exact run.

    On Windows, where `/dev/stdin` does not exist, leave `--identity` out and pipe the key in the same way, or paste
    it when the program asks for it at a terminal. Set the provider key in the environment first, or the program asks
    for the provider key first.

5. Check the report. `restore` prints the region and bucket of the copy it restored, the run and the path of the
   file it wrote:

    ```text
    wrote <dir>/<cluster>-<namespace>-<data set>-<run>.tar (<size>, checked against its manifest)
    ```

    The directory now holds the point's tar and a copy of its manifest
    (`<cluster>-<namespace>-<data set>-<run>.manifest.json`), both readable only by you.

6. Run the point's restore and verify steps against a target on the workstation
   ([replay a point](replay-a-point.md)), or extract the tar as the last line of the report says.

## Check a copy without writing it

Replace `--to <dir>` with `--verify-only`. `restore` then checks the copy, the full plaintext included, and writes no
decrypted file ([what `--verify-only` checks](../reference/offline-restore.md#options-of-restore)):

```shell
<print the escrowed key of the zone> | yoink --offline restore <namespace>/<data set> $stores \
  --bucket region-b/<bucket> --object-bucket region-b/<objects bucket> --identity /dev/stdin --verify-only
```

To check the copy of one site alone, name only that site's bucket.

## Restore from several sites

Repeat `--bucket` for every site that may hold the point, and name the cluster with `--cluster`:

```shell
<print the escrowed key of the zone> | yoink --offline restore <namespace>/<data set> $stores --cluster <cluster> \
  --bucket region-a/<bucket> --object-bucket region-a/<objects bucket> \
  --bucket region-b/<bucket> --object-bucket region-b/<objects bucket> \
  --to <dir on an encrypted disk> --identity /dev/stdin
```

The report names the region and bucket of the copy actually restored; check them
([how `restore` chooses among sites](../reference/offline-restore.md#several-sites)).

## Restore from other stores

**An Azure container or a Google Cloud Storage bucket.** Name the region's driver with `--driver`, and give the key
that driver takes ([keys](../reference/offline-restore.md#keys)):

```shell
# a container of an Azure storage account, read with a client identity
export AZURE_TENANT_ID=<tenant> AZURE_CLIENT_ID=<client> AZURE_CLIENT_SECRET=<secret>   # or AZURE_FEDERATED_TOKEN_FILE=<file>
yoink --offline restore <namespace>/<data set> --bucket region-b/<container> --object-bucket region-b/<objects container> \
  --region-endpoint region-b=https://<account>.blob.core.windows.net --driver region-b=azureBlob --to <dir>

# a Google Cloud Storage bucket, read with an HMAC key
export AWS_ACCESS_KEY_ID=<HMAC key ID> AWS_SECRET_ACCESS_KEY=<HMAC secret>
yoink --offline restore <namespace>/<data set> --bucket region-c/<bucket> --object-bucket region-c/<objects bucket> \
  --region-endpoint region-c=https://storage.googleapis.com --driver region-c=gcs --to <dir>
```

If a blob lies in Azure's archive tier, rehydrate it with Azure's own tools before `restore` reads it.

**Buckets that need different keys or endpoints.** Write a store profile for each site that may hold the point, set
each profile's key in the environment and pass each profile with `--store`
([store profiles](../reference/s3-recovery-stores.md#store-profiles)):

```shell
export YOINK_STORE_REMOTE_ACCESS_KEY=<key> YOINK_STORE_REMOTE_SECRET_KEY=<secret>
yoink --offline restore <namespace>/<data set> --store /path/to/remote.json --to <dir>
```

!!! warning
    Distribute endpoint profiles through a trusted recovery channel: they determine where the program sends signed
    requests.

If a site uses a private certificate authority, add the authority to the workstation's trust store.

**Every site of a signed inventory.** Pass the inventory and its signing public key instead of buckets and profiles.
Pass the payload digest you recorded with `--inventory-digest`, so that the program rejects an older signed inventory
that omits a site:

```shell
yoink --offline status --inventory sites.dsse.json --inventory-key recovery-root.pem --inventory-digest sha256:<hex>
yoink --offline restore shop/orders --inventory sites.dsse.json --inventory-key recovery-root.pem \
  --inventory-digest sha256:<hex> --cluster staging --run 20261126t120000z --to /recovery/orders
```

The program prints the inventory's signed issuance time and the SHA-256 of its payload. The pin is only as fresh as
the independent record: keep the record current.

## If it fails

| Message | Cause | Fix |
| --- | --- | --- |
| `run <run> is not encrypted to this key (…)` | The escrowed key you gave is not a recipient of the backup | Take the escrowed key of the data set's zone; the message lists the fingerprints of the backup's recipients |
| `the objects repository of <region> is not named` | The point's files lie in the region's objects repository, which the command does not name | Add `--object-bucket <region>/<bucket>`, or `objectBucket` to the site's store profile |
| `partial catalog: name the DataSet's cluster with --cluster` | A bucket could not be listed, so the newest run cannot be chosen without the cluster | Add `--cluster <cluster>`; the warnings before the message name the bucket and the reason |
| `<namespace>/<data set> has backups of several clusters: name one with --cluster` | The buckets hold the data set of more than one cluster | Add `--cluster <cluster>` |
| `no complete backup matches the requested point` | No reachable repository holds a complete backup that fits `--at`, `--run` and `--cluster` | Check the three values against the output of `status`, and name every site that may hold the point |
| `conflicting manifests for <backup> at <site> and <site>` | Two sites hold different manifests of the same run | Name one site's bucket alone to read that site's copy, and find out which manifest is the original before you use either |
| `--to <dir> is no directory` | The directory does not exist | Create it on the encrypted disk |
| An error that the file exists | An earlier restore wrote the same run into the directory; `restore` never overwrites a file | Use an empty directory, or remove the earlier files |
| `run <run> holds the earlier engine's payload format` | The backup is of a format that is retired with the earlier engine | None: `restore` restores only procedure points and archive buckets |
| `use a signed inventory on its own` | The command names `--bucket` or `--store` beside `--inventory` | Name the stores in one of the two ways |

## Related

- [Offline status and restore](../reference/offline-restore.md): every option, how the stores are named, the keys
  and what `restore` checks.
- [Recover an attested point](recover-an-attested-point.md): one exact point, even from versions the current listing
  no longer shows.
- [Restore a coordinated set](restore-a-coordinated-set.md): points of several data sets that belong together.
- [Replay a point on a workstation](replay-a-point.md).
- [Commands](../reference/commands.md).
