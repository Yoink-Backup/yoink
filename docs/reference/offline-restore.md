# Offline status and restore

## Overview

`yoink --offline status` lists what the backups' buckets hold, and `yoink --offline restore` fetches a backup, checks
it against its manifest, decrypts it with the escrowed key and writes it into a directory. Both work with nothing but
the program, a provider key and the escrowed key, and need no cluster. This page lists how the two commands name their
stores, where their keys come from, their options and what they check. It is for the person who prepares or runs a
restore without the platform; [restore without the cluster](../how-to/restore-without-the-cluster.md) has the steps.

## Synopsis

```text
yoink --offline status  <stores>
yoink --offline restore <namespace>/<data set> <stores> (--to <dir> | --verify-only)
                        [--at <time> | --run <run ID>] [--since <time>] [--cluster <cluster>]
                        [--identity <file> | --master <file>]
```

`<namespace>/<data set>` is the first argument of `restore`. [Commands](commands.md) lists every offline command.
Exit codes: 0 done (a warning included), 1 failed, 2 usage error.

## Stores

The offline commands that read a repository or a recovery bundle store (`status`, `restore`, `restore-set`,
`fetch-bundle`, `audit-versions` and `archive-recall`) take the stores in one or more of these ways:

| Option | For |
| --- | --- |
| `--bucket <region>/<bucket>` (repeatable) with `--region-endpoint <region>=<base URL>`, and `--driver <region>=<driver>` for an `azureBlob` or `gcs` store | Buckets that one key reads, given in the environment or typed when asked |
| `--object-bucket <region>/<bucket>`, once per region | The objects repository of a `--bucket`'s region |
| `--store <profile.json>` (repeatable) | A bucket that needs its own endpoint or key: a trusted local profile per bucket ([store profiles](s3-recovery-stores.md#store-profiles)) |
| `--inventory <signed sites> --inventory-key <PEM>`, with `--inventory-digest sha256:<hex>` to pin the payload | A signed site inventory, whose every active and retired site is searched ([the signed site inventory](s3-recovery-stores.md#the-signed-site-inventory)) |

`--bucket` and `--store` combine. A signed inventory stands on its own: a command that names `--inventory` beside
`--bucket` or `--store` is refused. `audit-versions` and `archive-recall` take a signed inventory only.

### Drivers and addressing

Every `--bucket <region>/<bucket>` is read at its region's `--region-endpoint` through the region's driver, which
`--driver <region>=<driver>` names as a BackupStore's `spec.backend.driver` does ([store backends](store-backends.md)).
The program has no object storage endpoint built in.

| Driver | Where the bucket lies |
| --- | --- |
| `s3` (the default) | At its own host name (`<bucket>.<host>`), or by path (`<base URL>/<bucket>`) with `--s3-path-style` |
| `azureBlob` | A container below its storage account's blob endpoint |
| `gcs` | A bucket below the XML API's endpoint |

### The objects repository

A point's files lie as chunks in the objects repository of the copy's region. `--object-bucket <region>/<bucket>`
beside that region's `--bucket` names that repository, as does `objectBucket` of a store profile (also a signed
inventory site's), on the profile's endpoint and with its credentials. A restore without one fails at the first chunk.

## Keys

The program uses a key as it is. Neither the provider key nor the escrowed key is printed or written anywhere.

**The provider key of the `--bucket` stores** comes from the first of these that is set:

| Order | Key | Environment |
| --- | --- | --- |
| 1 | Any driver's key of two parts: an S3 access key, a Google Cloud Storage HMAC key, or an Azure storage account's name and key with `--account-key <region>` | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` |
| 2 | An Azure client identity | `AZURE_TENANT_ID`, `AZURE_CLIENT_ID` and `AZURE_CLIENT_SECRET` or `AZURE_FEDERATED_TOKEN_FILE` |
| 3 | None of them | The program asks for the access key and the secret key, without echo |

**The provider key of a `--store` profile or a signed inventory site** comes from the environment variables that the
profile's `credentialProfile` names:

| Key | Environment |
| --- | --- |
| A key of two parts | `YOINK_STORE_<profile>_ACCESS_KEY`, `YOINK_STORE_<profile>_SECRET_KEY` |
| An Azure client identity | `YOINK_STORE_<profile>_TENANT_ID`, `YOINK_STORE_<profile>_CLIENT_ID` and `YOINK_STORE_<profile>_CLIENT_SECRET` or `YOINK_STORE_<profile>_FEDERATED_TOKEN_FILE` |

Buckets that need different keys are named with a `--store` profile each. A profile or a signed inventory site names
its backend with `"driver"` (`s3` when left out; `addressing` only for `s3`, `"accountKey": true` only for
`azureBlob`).

**The escrowed key** comes from the file `--identity <file>` names, else the program asks for it without echo.
`--identity` reads a file, and `/dev/stdin` exists on Linux and macOS only. Without `--identity` the program reads the
escrowed key from its input: a line piped in, or at a terminal a line pasted when asked. When the provider key is not
in the environment, the program asks for the provider key before the escrowed key.

**The restore master** replaces the escrowed key where the cluster's restore master is at hand: `--master <file>`
names a file with the master of the point's cluster, from which the program derives the key of the data set's
namespace, as the cluster's broker does when it encrypts. Every point is encrypted to that key besides the escrowed
key, so the master reads the backups of its own cluster and of no other. `--master` and `--identity` exclude each
other.

## What status does

`status` lists every data set's newest backup per bucket: the data set, its cluster, the region and bucket, the time
and age of the newest backup, the number of backups and their size. With a store profile or an inventory the listing
also names each site's endpoint. When a bucket cannot be listed, `status` prints the others and exits with 1.

`status --preservations` lists the preservations of the preservation buckets named: the UID, cluster, data set, run,
region, bucket, when and by whom the preservation was requested, whether the point's manifest lies in it, and the
reason.

`restore --preserved <uid>` restores from that preservation's copy in the buckets named with `--bucket` or `--store`,
whose objects lie in the same bucket. It takes no `--point`, `--point-id`, `--since`, `--object-bucket` or
`--inventory` ([preserve a recovery point](../how-to/preserve-a-point.md#restore-a-preserved-point)).

## What restore does

`restore` works in this order:

1. It takes the newest complete backup at or before `--at` (default `latest`).
2. It checks every part against the manifest before it decrypts the part.
3. It asks for the escrowed key (or reads it from `--identity <file>`, or derives the namespace's key from
   `--master <file>`) and refuses a backup that is not encrypted to that key.
4. It writes the plaintext (a procedure point's tar, `.tar`) and a copy of the manifest into the directory, readable
   only by the user who runs it. It never overwrites a file.

The files are named `<cluster>-<namespace>-<data set>-<run>.tar` and
`<cluster>-<namespace>-<data set>-<run>.manifest.json`. The directory `--to` names must exist.

Each chunk of the point's files is checked against its size and SHA-256. A chunk is found by its key, as the one
version of that key that is no delete marker, since the second region's copy has version IDs of its own. `restore`
refuses the earlier engine's payload formats, which are retired with it. For a backup in a newer format than the
program knows, `restore` prints a warning and goes on.

### Options of restore

| Option | What changes |
| --- | --- |
| `--to <directory>` | The directory the backup is written into |
| `--verify-only` instead of `--to <directory>` | Nothing decrypted is written. `restore` checks the encrypted parts, decrypts them in memory, and checks the full plaintext size and SHA-256. For the `bucket-index` payload format it also reads and verifies every referenced object, whatever application produced the index |
| `--at <time>` | `latest` (the default) or an RFC 3339 time: the newest backup at or before it |
| `--run <run ID>` | Pins a specific point, for a retry or an exercise. Not with `--at` |
| `--since <time>` | Writes every point from that RFC 3339 time on (up to `--at`), oldest first, each as `restore` writes one. A range needs a complete listing of every requested repository. Not with `--run`, `--point` or a point ID |
| `--cluster <cluster>` | The cluster whose backup is restored, when the buckets hold the data set of several |
| `--identity <file>` | A file with the escrowed key |
| `--master <file>` | A file with the restore master of the point's cluster, instead of `--identity` |
| `--point <signed point> --point-key <PEM>` | One exact, attested point, even from versions the current listing no longer shows ([point attestations](s3-recovery-stores.md#point-attestations)) |
| `--point-id`, `--selection-digest`, `--restore-request`, `--history`, `--receipt`, `--history-key`, `--data-site` | Further selectors of an attested point ([point attestations](s3-recovery-stores.md#point-attestations)) |

### Deltas in a range

When the data set's points are deltas (a procedure's `chain`), `--since` first checks from the manifests that each
delta starts where the delta before it ends, and the first delta where the newest point before the range ends.
`restore` writes nothing on a gap or an overlap.

### Several sites

With `--bucket` repeated and `--cluster` named, `restore`:

- selects the newest visible run across the listed sites;
- reports a listing that fails as a gap, and requires an explicit cluster to avoid an ambiguous selection;
- compares readable copies of the selected manifest before restoring and rejects conflicting manifests;
- tries another copy of the same run if the selected payload fails verification at one site. A different run cannot
  satisfy the request.

The report names the region and bucket of the copy actually restored.

### One site

A verification of several sites can draw parts from different sites. A verification names one site alone either by
that site's bucket only, or by `--data-site` with a signed point and a signed inventory
([one site's copy](s3-recovery-stores.md#one-sites-copy)). A restore test additionally runs the procedure's restore
and verify steps on an isolated target.

## Limits

- `audit-versions` and `archive-recall` work on `s3` sites only: they read S3's own answers, a version's Object Lock
  legal hold (`GetObjectLegalHold`) and the recall of S3's archive storage classes (`RestoreObject`).
- The Google Cloud Storage XML API, which the `gcs` driver speaks, reports no holds, and Google Cloud Storage reads
  every storage class without a recall.
- `restore` does not read a blob in Azure's archive tier before Azure's own tools rehydrated it.
- `restore` writes the files of a point and runs none of the point's steps. [Replay](replay.md) runs the point's
  restore and verify steps.
