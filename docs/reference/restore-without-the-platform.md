# Restore without the platform

## Overview

`yoink --offline` restores a point with nothing but the program, a provider key that may read the bucket (the restore
identity's one-day key) and the escrowed key. It needs no cluster. This page is for the person who restores in a
disaster or an exercise.

```shell
export AWS_ACCESS_KEY_ID=… AWS_SECRET_ACCESS_KEY=…   # or leave them out and type them when asked, without echo
stores="--region-endpoint region-a=https://s3.region-a.example.com --region-endpoint region-b=https://s3.region-b.example.com"
yoink --offline status $stores --bucket region-a/<bucket> --bucket region-b/<bucket>
yoink --offline restore <namespace>/<data set> $stores --bucket region-b/<bucket> --object-bucket region-b/<objects bucket> \
  --to <dir on an encrypted disk> [--at <time>]
```

The escrowed key goes in through a pipe from the hosting's escrow and is never shown:

```shell
<print the escrowed key of the zone> | yoink --offline restore … --identity /dev/stdin
```

!!! note
    `--identity` reads a file, and `/dev/stdin` exists on Linux and macOS only. On Windows leave `--identity` out:
    the program then reads the escrowed key from its input, a line piped in the same way or, at a terminal, pasted
    when asked, without echo. Set the provider key in the environment first, or the program asks for it first.

## Get the program and the recovery bundle

The cluster, its registry and its forge may be gone, so take the program from the recovery bundle the coordinator keeps
beside the backups ([recovery bundles](recovery-assets.md#recovery-bundles)):

1. Download the bundle's binary with any S3 client and compare its SHA-256 with your recovery records
   ([how](recovery-assets.md#get-and-verify-the-bundle-without-the-platform)).
2. Fetch and verify the whole bundle, which holds the runtime images a replay needs:

```shell
yoink --offline fetch-bundle --cluster <cluster> --to ./bundle --digest sha256:<recorded bundle.json digest> \
  --bucket region-b/<bundle bucket> --region-endpoint region-b=https://s3.region-b.example.com
```

`fetch-bundle` reads a recovery bundle store of any driver the same way as `restore` reads a repository.

## Name the stores

Every command takes the stores in one or more of these ways:

| Option | Use it when |
| --- | --- |
| `--bucket <region>/<bucket>` with `--region-endpoint <region>=<base URL>`, `--driver <region>=<driver>` for an `azureBlob` or `gcs` store (and `--object-bucket`) | One key reads every bucket, given in the environment or typed when asked |
| `--store <profile.json>` (repeatable) | A bucket needs its own endpoint or key: a trusted local profile per bucket ([generic S3 recovery stores](s3-recovery-stores.md)) |
| `--inventory <signed sites> --inventory-key <PEM>` | You keep a signed site inventory, so every active and retired site is searched ([generic S3 recovery stores](s3-recovery-stores.md)) |
| `--point <signed point> --point-key <PEM>` | You must restore one exact, attested point, even from versions the current listing no longer shows ([recover an attested repository point](s3-recovery-stores.md#recover-an-attested-repository-point)) |

### Drivers and addressing

Every `--bucket <region>/<bucket>` is read at its region's `--region-endpoint` through the region's driver, which
`--driver <region>=<driver>` names as a BackupStore's `spec.backend.driver` does
([store backends](store-backends.md)). The program has no object storage endpoint built in.

| Driver | Where the bucket lies |
| --- | --- |
| `s3` (the default) | At its own host name (`<bucket>.<host>`), or by path (`<base URL>/<bucket>`) with `--s3-path-style` |
| `azureBlob` | A container below its storage account's blob endpoint |
| `gcs` | A bucket below the XML API's endpoint |

A point's files lie as chunks in the objects repository of the copy's region. Name that repository with
`--object-bucket <region>/<bucket>` beside that region's `--bucket`, or as `objectBucket` of a store profile (also a
signed inventory site's), on its endpoint and with its credentials. A restore without one fails at the first chunk.

### Keys

The key is used as it is. For the stores named with `--bucket`, the key comes from the first of these that is set:

| Order | Key | Environment |
| --- | --- | --- |
| 1 | Any driver's key of two parts: an S3 access key, a Google Cloud Storage HMAC key, or an Azure storage account's name and key with `--account-key <region>` | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` |
| 2 | An Azure client identity | `AZURE_TENANT_ID`, `AZURE_CLIENT_ID` and `AZURE_CLIENT_SECRET` or `AZURE_FEDERATED_TOKEN_FILE` |
| 3 | None of them | The program asks for the key |

Buckets that need different keys are named with a `--store` profile each. A profile or a signed inventory site names
its backend with `"driver"` (`s3` when left out; `addressing` only for `s3`, `"accountKey": true` only for
`azureBlob`). Its key comes from `YOINK_STORE_<profile>_ACCESS_KEY` and `_SECRET_KEY`, or from `_TENANT_ID`,
`_CLIENT_ID` and `_CLIENT_SECRET` or `_FEDERATED_TOKEN_FILE`.

```shell
# a container of an Azure storage account, read with a client identity, and a Google Cloud Storage bucket with an HMAC key
export AZURE_TENANT_ID=… AZURE_CLIENT_ID=… AZURE_CLIENT_SECRET=…   # or AZURE_FEDERATED_TOKEN_FILE=<file>
yoink --offline restore <namespace>/<data set> --bucket region-b/<container> --object-bucket region-b/<objects container> \
  --region-endpoint region-b=https://<account>.blob.core.windows.net --driver region-b=azureBlob --to <dir>
export AWS_ACCESS_KEY_ID=<HMAC key ID> AWS_SECRET_ACCESS_KEY=<HMAC secret>
yoink --offline restore <namespace>/<data set> --bucket region-c/<bucket> --object-bucket region-c/<objects bucket> \
  --region-endpoint region-c=https://storage.googleapis.com --driver region-c=gcs --to <dir>
```

!!! note
    `audit-versions` and `archive-recall` work on `s3` sites only: they read S3's own answers, a version's Object Lock
    legal hold (`GetObjectLegalHold`) and the recall of S3's archive storage classes (`RestoreObject`). The Google
    Cloud Storage XML API, which the `gcs` driver speaks, reports no holds, and Google Cloud Storage reads every
    storage class without a recall. A blob in Azure's archive tier must be rehydrated with Azure's own tools before
    `restore` reads it.

## What status and restore do

`status` lists every data set's newest backup per bucket.

`restore` works in this order:

1. It takes the newest complete backup at or before `--at`.
2. It checks every part against the manifest before it decrypts the part.
3. It asks for the escrowed key (or reads it from `--identity <file>`) and refuses a backup that is not encrypted to
   that key.
4. It writes the plaintext (a procedure point's tar, `.tar`) and a copy of the manifest into the directory, readable
   only by you. It never overwrites a file.

Each chunk of the point's files is checked against its size and SHA-256. A chunk is found by its key, as the one
version of that key that is no delete marker, since the second region's copy has version IDs of its own. `restore`
refuses the earlier engine's payload formats, which are retired with it.

| Option | What changes |
| --- | --- |
| `--verify-only` instead of `--to <directory>` | Nothing decrypted is written. `restore` checks the encrypted parts, decrypts them in memory, and checks the full plaintext size and SHA-256. For the `bucket-index` payload format it also reads and verifies every referenced object, whatever application produced the index |
| `--run <run ID>` | Pins a specific point, for a retry or an exercise |
| `--since <time>` | Writes every point from that time on (up to `--at`), oldest first, each as `restore` writes one. A range needs a complete listing of every requested repository |

**Deltas in a range.** When the data set's points are deltas (a procedure's `chain`), `--since` first checks from the
manifests that each delta starts where the delta before it ends, and the first delta where the newest point before the
range ends. `restore` writes nothing on a gap or an overlap.

**Verify one site.** To qualify one site independently, select only its bucket or supply its `--data-site` with a
signed point and inventory. A multi-site verification can draw parts from different sites. A restore test additionally
runs the procedure's restore and verify steps on an isolated target.

### Restore from several sites

Repeat `--bucket` and specify `--cluster`. `restore` then:

- selects the newest visible run across the listed sites;
- reports a listing that fails as a gap, and requires an explicit cluster to avoid an ambiguous selection;
- compares readable copies of the selected manifest before restoring and rejects conflicting manifests;
- tries another copy of the same run if the selected payload fails verification at one site. A different run cannot
  satisfy the request.

The report names the region and bucket of the copy actually restored; check them.

## Replay the restored point

`restore` writes the point's tar and its manifest. `--offline replay` then runs the point's frozen restore and verify
steps against a target on the workstation with podman or docker, each step in its runtime's image from the bundle
([replay](replay.md)):

```shell
yoink --offline replay <dir>/<cluster>-<namespace>-<data set>-<run>.tar --in <private dir on an encrypted disk> \
  --bundle ./bundle --bind <binding>=<key file> [--value <binding>=<value>]
```
