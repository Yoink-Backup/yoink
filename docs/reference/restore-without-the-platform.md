# Restore without the platform

## Overview

With nothing but a provider key that may read the bucket (the restore identity's one-day key) and the escrowed key, which
goes in through a pipe from the hosting's escrow and is never shown:
`<print the escrowed key of the zone> | yoink --offline restore … --identity /dev/stdin`.

```shell
export AWS_ACCESS_KEY_ID=… AWS_SECRET_ACCESS_KEY=…   # or leave them out and type them when asked, without echo
stores="--region-endpoint region-a=https://s3.region-a.example.com --region-endpoint region-b=https://s3.region-b.example.com"
yoink --offline status $stores --bucket region-a/<bucket> --bucket region-b/<bucket>
yoink --offline restore <namespace>/<data set> $stores --bucket region-b/<bucket> --object-bucket region-b/<objects bucket> \
  --to <dir on an encrypted disk> [--at <time>]
```

Every `--bucket <region>/<bucket>` is read at its region's `--region-endpoint <region>=<base URL>` through the region's
driver, which `--driver <region>=<driver>` names: `s3` (the default), `azureBlob` or `gcs`, as a BackupStore's
`spec.backend.driver` does ([store backends](store-backends.md)). An `s3` bucket is addressed by its own host name
(`<bucket>.<host>`), or by path (`<base URL>/<bucket>`) with `--s3-path-style`; an Azure container lies below its
storage account's blob endpoint and a Google Cloud Storage bucket below the XML API's endpoint. The program knows no
object storage of its own. A point's files lie as chunks in the objects repository of the same region, which
`--object-bucket <region>/<bucket>` names beside that region's `--bucket`; a restore without it fails at the first chunk.

```shell
# a container of an Azure storage account, read with a client identity, and a Google Cloud Storage bucket with an HMAC key
export AZURE_TENANT_ID=… AZURE_CLIENT_ID=… AZURE_CLIENT_SECRET=…   # or AZURE_FEDERATED_TOKEN_FILE=<file>
yoink --offline restore <namespace>/<data set> --bucket region-b/<container> --object-bucket region-b/<objects container> \
  --region-endpoint region-b=https://<account>.blob.core.windows.net --driver region-b=azureBlob --to <dir>
export AWS_ACCESS_KEY_ID=<HMAC key ID> AWS_SECRET_ACCESS_KEY=<HMAC secret>
yoink --offline restore <namespace>/<data set> --bucket region-c/<bucket> --object-bucket region-c/<objects bucket> \
  --region-endpoint region-c=https://storage.googleapis.com --driver region-c=gcs --to <dir>
```

The key comes from `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` for every driver's key of two parts (an S3 access
key, a Google Cloud Storage HMAC key, or an Azure storage account's name and key with `--account-key <region>`), else
from `AZURE_TENANT_ID`, `AZURE_CLIENT_ID` and `AZURE_CLIENT_SECRET` or `AZURE_FEDERATED_TOKEN_FILE` for an Azure client
identity, else it is asked for. A store profile (`--store`) or a signed inventory site names its backend with
`"driver"` (`s3` when left out; `addressing` only for `s3`, `"accountKey": true` only for `azureBlob`), and its key
comes from `YOINK_STORE_<profile>_ACCESS_KEY` and `_SECRET_KEY`, or `_TENANT_ID`, `_CLIENT_ID` and `_CLIENT_SECRET` or
`_FEDERATED_TOKEN_FILE`. `fetch-bundle` reads a recovery bundle store of any driver the same way.

!!! note
    `audit-versions` and `archive-recall` work on `s3` sites only: they read S3's own answers, a version's Object Lock
    legal hold (`GetObjectLegalHold`) and the recall of S3's archive storage classes (`RestoreObject`). The Google
    Cloud Storage XML API, which the `gcs` driver speaks, reports no holds, and Google Cloud Storage reads every
    storage class without a recall. A blob in Azure's archive tier must be rehydrated with Azure's own tools before
    `restore` reads it.

To verify a stored copy without writing decrypted files, replace `--to <directory>` with `--verify-only`. The reader checks the encrypted parts, decrypts them in memory, and checks the full plaintext size and SHA-256. For the `bucket-index` payload format it also reads and verifies every referenced object, whatever application produced the index. To qualify one site independently, select only its bucket or supply its `--data-site` with a signed point and inventory. A multi-site verification can draw parts from different sites. An application restore test additionally runs the procedure's restore and verification steps on an isolated target.

For recovery from multiple sites, repeat `--bucket` and specify `--cluster`. The reader selects the newest
visible run across the listed sites. Use `--run <run ID>` to pin a specific point for a retry or a drill.
When one listing fails, the reader reports the gap and requires an explicit cluster to avoid an ambiguous selection.
It compares readable copies of the selected manifest before restoring and rejects conflicting manifests. If the
selected payload fails verification at one site, it tries another copy of that same run. A different run cannot
satisfy the request. Check the reported region and bucket for the copy actually restored.

`restore --since <time>` writes every point from that time on (up to `--at`), oldest first, each as `restore` writes one;
when the data set's points are deltas (a procedure's `chain`), it first checks from the manifests that each starts where
the one before it ends, the first where the newest point before the range ends, and writes nothing on a gap or an
overlap. A range needs every requested repository listed.

`status` lists every data set's newest backup per bucket. The key is used as it is; buckets that need different keys are
named with a `--store` profile each. `restore` takes the newest complete backup at or before
`--at`, checks every part against the manifest before it decrypts it, asks for the escrowed key (or reads it from
`--identity <file>`), refuses a backup that is not encrypted to that key, and writes the plaintext (a procedure point's
tar, `.tar`) and a copy of the manifest into the directory, readable only by you; it never overwrites a file. It refuses
a payload of any other format, such as one an earlier engine wrote. A bucket point (an object set's, or a snapshot repository's of earlier versions) writes its index
(`.index.json`) and its objects into `<run>.objects/`, each file checked against its size and SHA-256; its objects come from
the objects repository of the copy's region, named with `--object-bucket <region>/<bucket>` beside that region's
`--bucket`, or as `objectBucket` of a store profile (also a signed inventory site's), on its endpoint and with its
credentials. Files use their keys as paths. If keys collide as paths or a path component exceeds 255 bytes, all files are
numbered starting at `00000001` in index order and the index gives the original keys. A part
is found by its key, since the second region's copy has version IDs of its own, as the one version of that key that is
no delete marker. A key that would lead out of that directory writes nothing at all.

## Get the program and the recovery bundle

The cluster, its registry and its forge may be gone, so take the program from the recovery bundle the coordinator keeps
beside the backups ([recovery bundles](recovery-assets.md#recovery-bundles)). Download its binary with any S3 client and
compare its SHA-256 with your recovery records
([without the platform](recovery-assets.md#get-and-verify-the-bundle-without-the-platform)), then fetch and verify the
whole bundle, which holds the runtime images a replay needs:

```shell
yoink --offline fetch-bundle --cluster <cluster> --to ./bundle --digest sha256:<recorded bundle.json digest> \
  --bucket region-b/<bundle bucket> --region-endpoint region-b=https://s3.region-b.example.com
```

## Name the stores

Every command takes the stores in one of these ways, alone or together:

| Option | Use it when |
| --- | --- |
| `--bucket <region>/<bucket>` with `--region-endpoint <region>=<base URL>`, `--driver <region>=<driver>` for an `azureBlob` or `gcs` store (and `--object-bucket`) | One key reads every bucket, given in `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, as an Azure client identity in `AZURE_TENANT_ID`, `AZURE_CLIENT_ID` and `AZURE_CLIENT_SECRET` or `AZURE_FEDERATED_TOKEN_FILE`, or typed when asked |
| `--store <profile.json>` (repeatable) | A bucket needs its own endpoint or key: a trusted local profile per bucket ([generic S3 recovery stores](s3-recovery-stores.md)) |
| `--inventory <signed sites> --inventory-key <PEM>` | You keep a signed site inventory, so every active and retired site is searched ([generic S3 recovery stores](s3-recovery-stores.md)) |
| `--point <signed point> --point-key <PEM>` | You must restore one exact, attested point, even from versions the current listing no longer shows ([recover an attested repository point](s3-recovery-stores.md#recover-an-attested-repository-point)) |

## Replay the restored point

`restore` writes the point's tar and its manifest; `--offline replay` then runs the point's frozen restore and verify
steps into a target on this machine with podman or docker, each step in its runtime's image from the bundle
([replay](replay.md)):

```shell
yoink --offline replay <dir>/<cluster>-<namespace>-<data set>-<run>.tar --in <private dir on an encrypted disk> \
  --bundle ./bundle --bind <binding>=<key file> [--value <binding>=<value>]
```

!!! note
    `--identity` reads a file, and `/dev/stdin` exists on Linux and macOS only. On Windows leave `--identity` out:
    the program then reads the escrowed key from its input, a line piped in the same way or, at a terminal, pasted
    when asked, without echo. Set the provider key in the environment first, or it is asked for before.
