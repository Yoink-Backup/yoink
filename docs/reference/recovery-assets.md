# Recovery assets and bundles

## Overview

This page describes how the platform verifies and keeps what a restore needs besides the backups: the retained
recovery assets, the runtimes' images and the recovery bundle. It lists what each command checks, the bundle's layout,
the chart values of the bundle Job and what the coordinator records. It is for the person who sets up or audits a
cluster's recovery material.

| Command | What it does | Guide |
| --- | --- | --- |
| `yoink --offline verify-asset` | Checks a retained boot or runtime asset against its approval | [Verify recovery assets](../how-to/verify-recovery-assets.md) |
| `yoink materialize-runtime` | Stages a declared runtime's image in the cluster | None: an in-cluster Job runs it |
| `yoink --offline verify-runtime`, `stage-runtime` | Check or stage a recovered image on a workstation | [Verify recovery assets](../how-to/verify-recovery-assets.md) |
| `yoink bundle` | Keeps the program and the runtime images beside the backups | [Keep a recovery bundle](../how-to/keep-a-recovery-bundle.md) |
| `yoink --offline fetch-bundle`, `verify-bundle` | Get them back without the platform | [Fetch the recovery bundle](../how-to/fetch-the-recovery-bundle.md) |

## Retained asset approvals

`yoink --offline verify-asset` checks the publisher and content of a retained boot or runtime asset against an
independently provisioned key ([recovery asset approvals](../recovery-asset-approval.md)).

## Runtime acquisition in the cluster

`yoink materialize-runtime` stages the image of a frozen `BackupRuntime` or `ClusterBackupRuntime` in an in-cluster
acquisition Job, before capture:

```text
yoink materialize-runtime --runtime /plan/runtime.json --digest sha256:<declaration-digest> \
    --bundle /media/primary --bundle /media/remote --stage-in /work
```

| Flag | Value |
| --- | --- |
| `--runtime <file>` | The frozen runtime's JSON |
| `--digest sha256:<hex>` | The independently approved digest of that JSON file |
| `--bundle <OCI layout>` (repeatable, in fallback order) | A retained OCI medium |
| `--stage-in <dir>` | A private parent directory for the verified image layout |
| `--source-timeout <duration>` | The bound of each acquisition and verification attempt; default `10m` |

The Job needs:

- the platform binary in the pinned registry-tool image, with `crane` on PATH;
- read-only registry credentials scoped to the approved repositories;
- private writable staging storage;
- each retained OCI medium mounted read-only.

What `materialize-runtime` does:

1. It tries `spec.image.sources` in declaration order.
2. For a registry entry it pulls the exact platform manifest with crane and independently verifies the manifest,
   config and every layer while it builds the output layout.
3. At the retained bundle entry it tries the mounted media in their supplied order.
4. It discards an incomplete source.
5. It prints the path of the first verified layout to stdout and reports each attempted source on stderr.

The caller owns the output directory and retains its blobs with the recovery point. crane contacts some addresses
over plain HTTP; a TLS registry DNS name avoids that. The Job stages bytes only: restore execution uses its separate
grant and one-use attempt. The offline commands verify layouts directly with the platform binary and start no registry
client.

## Recovered procedure images

`yoink --offline verify-runtime` checks the local OCI content of a recovered Linux procedure image against a
platform-specific manifest digest obtained from trusted recovery material. `yoink --offline stage-runtime` copies the
verified image into a private scratch directory for an import.

```text
yoink --offline verify-runtime --layout <dir> --digest sha256:<manifest> --platform linux/<arch>
yoink --offline stage-runtime --layout <dir> [--layout <fallback>] --digest sha256:<manifest> --platform linux/<arch>
      --stage-in <private-parent> [--format layout|oci-archive]
```

What `verify-runtime` checks:

- The digest is the resolved single-platform image digest.
- The command checks the image configuration, the platform, and the size and SHA-256 of every stored layer, without
  fetching missing data. It reads the bytes in their stored compression format.
- The command preserves the original OCI or Docker Distribution schema 2 manifest and its media type. Docker schema 2
  images must supply ordinary gzip layers in the recovery bundle.
- The check assumes the expected digest is already authenticated and does not execute the image. It does not
  validate the uncompressed filesystem, which is the runtime importer's part.

What `stage-runtime` does:

1. It takes the layouts in the order of the `--layout` flags. It copies and checks the pinned manifest, configuration
   and every layer, reports rejected sources on standard error and stops at the first complete copy.
2. It prints the new OCI layout path. The layout contains only the pinned image and is independent of subsequent
   changes to the source media.

With `--format oci-archive` the printed directory contains a private `image.tar` instead, for a guest that imports OCI
archives by the pinned manifest digest. The command writes each distinct blob directly into the archive as it verifies
the bytes, so scratch space only needs to hold the archive. A failed source leaves no archive. Guest boot media,
native replay commands and target isolation are no part of the command.

## Recovery bundles

A restore without the platform needs the program, and replaying a point needs the runtime images its procedures froze.
In a disaster the cluster, its registry and its forge may be gone with them. A recovery bundle keeps both beside the
backups, as one OCI image layout:

| The bundle holds | How |
| --- | --- |
| Every runtime image the cluster's `BackupRuntime` and `ClusterBackupRuntime` objects declare | By its pinned platform-specific manifest digest |
| The `yoink` binary that made it | As a plain blob |

```text
blobs/sha256/<hex>                             every blob once, shared by all bundles and clusters
bundles/<cluster>/<yyyymmddThhmmssZ>/          one bundle: bundle.json, index.json, oci-layout
```

`bundle.json` lists the binary and the images:

```json
{"version": 1, "cluster": "staging", "created": "2026-11-30T12:00:00Z",
 "binary": {"platform": "linux/amd64", "digest": "sha256:<hex>", "size": 61234567},
 "images": [{"digest": "sha256:<hex>", "mediaType": "application/vnd.oci.image.manifest.v1+json", "size": 1234,
             "platform": "linux/amd64", "ref": "registry.example/library/postgres"}]}
```

`index.json` lists the same images with their platform and the annotation `org.opencontainers.image.ref.name`, so
`--offline verify-runtime`, `--offline stage-runtime` and any OCI tool read the bundle as an ordinary layout.

### Chart values

The coordinator keeps the bundle when the chart's `recoveryBundle` values declare the stores:

| Value | Meaning |
| --- | --- |
| `enabled` | Whether the coordinator keeps a bundle; default `false` |
| `stores` | One bucket per failure domain, `<region>/<bucket>` |
| `endpoints` | The stores' endpoints, `<region>=<base URL>` |
| `drivers` | `<region>=<driver>`, for a region of `azureBlob` or `gcs` |
| `accountKeys` | The `azureBlob` regions whose key is the storage account's instead of a client identity |
| `namespace` | The bundle Job's namespace; default the journal |
| `credentialsSecret` | A Secret of that namespace whose key may put, get and list in every store: `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` for any driver's key of two parts, or an Azure client identity's `AZURE_TENANT_ID`, `AZURE_CLIENT_ID` and `AZURE_CLIENT_SECRET` |
| `toolImage` | The image the bundle Job runs in, by digest, with `crane` on PATH as for `materialize-runtime` |
| `extraImages` | Further sources of the platform's image, which the bundle keeps beside the chart's own, and other images |
| `lockDays` | `<region>=<days>`, for `gcs`: the days the driver sets on each write |
| `every`, `retryAfter` | When the next run starts: a day after the last success, an hour after a failure |

The stores are buckets with versioning that lock every write in compliance mode at least as long as the longest
retention of the points (an S3 Object Lock default retention, an Azure container's locked version-level policy, or
`lockDays` for `gcs`), with no lifecycle rule that expires current versions.

Google Cloud Storage refuses to write an object anew before its retention ends, so a `gcs` store keeps a blob until
its lock ends and the next run writes it again ([store backends](store-backends.md)).

### The bundle Job

The coordinator's leader starts the bundle Job in the journal namespace:

- whenever a runtime's image or `replaces`, the platform's image, this configuration or the set of images that
  succeeded Backups froze changes;
- a day after the last success (`every`);
- an hour after a failure (`retryAfter`).

The Job installs the program into its container of the tool image and runs `yoink bundle` with the cluster's runtimes,
the platform's image (and `extraImages`), and every image a succeeded Backup froze (`Backup.status.runtimeImages`) as
`--require`. The Job needs no ServiceAccount token. A finished bundle Job is removed with its Pod an hour after it ended
(`ttlSecondsAfterFinished`).

### Records and metrics

| Where | What |
| --- | --- |
| The ConfigMap `yoink-recovery-bundle` of the journal (`state.json`) | Each run: the bundle's directory and SHA-256, its images, what was missing, and per data set the frozen images the stores lack. The record stays after the Job is gone |
| The condition `RecoveryBundle` of each such DataSet | `False` (`ImagesMissing`) for confirmed missing images, which the DataSet's console page names. `Unknown` (`IncompleteBundleReport`) for a DataSet with no named match while the report lists only some missing images, until a complete report establishes coverage |

| Metric | Meaning |
| --- | --- |
| `yoink_recovery_bundle_success_timestamp_seconds` | When a bundle run last succeeded |
| `yoink_recovery_bundle_images_missing` | Declared runtime images the last run could not pull |
| `yoink_recovery_bundle_point_images_missing{dataset}` | Confirmed missing images for the data set (`<namespace>/<name>`). A partial report yields a lower bound for known misses and omits the series when coverage is unknown |

With `metrics.prometheusRules` the chart adds the alerts `YoinkRecoveryBundlePointImagesMissing`,
`YoinkRecoveryBundleImagesMissing` and `YoinkRecoveryBundleStale` (no success for two days).

### yoink bundle

`yoink bundle` publishes a cluster's bundle. The bundle Job runs it; a hosting without the chart runs it on its own.

```text
yoink bundle --cluster <name> --bucket <region>/<bucket>... --region-endpoint <region>=<base URL>... --stage-in <dir>
      [--runtimes runtimes.json] [--require <digest>=<platform>]... [--image <ref>]... [--summary summary.json]
```

| Flag | Value |
| --- | --- |
| `--cluster <name>` | The cluster's name, the bundles' directory in the stores |
| `--bucket <region>/<bucket>` (repeatable) | A bundle store, at the region's `--region-endpoint`, of its `--driver` |
| `--lock-days <region>=<days>` (repeatable) | The lock a `gcs` region's driver sets on each write |
| `--stage-in <dir>` | A private scratch directory for the pulled images and the assembled bundle |
| `--runtimes <file>` | A JSON array of the runtimes to bundle; default every runtime of the cluster |
| `--require <digest>=<platform>` (repeatable) | An image a point needs, which every store must hold |
| `--image <repository>[:tag]@sha256:<digest>` (repeatable) | A further image to keep, such as the image of the platform itself. The same digest with another repository names a fallback source |
| `--image-platform <platform>` | The platform of the `--image` images; default the running binary's Linux architecture |
| `--relock-within <duration>` | The window before a lock's end in which a blob is written again; default a year |
| `--source-timeout <duration>` | The bound of one image's acquisition and verification from one source; default `10m` |
| `--summary <file>` | Where the run's summary is written as JSON |

The key comes from the environment, as for the offline commands ([keys](offline-restore.md#keys)).

A run works in this order:

1. It checks the manifest, config and each layer of every image in every store.
2. It pulls an image if a store lacks any of its blobs or a blob's lock ends within `--relock-within`.
3. It writes each missing or expiring blob using the store's current retention policy. It uploads an image's config
   and layers first and its manifest last, and every blob before the bundle's files.
4. It writes a new bundle directory only when the binary or the images changed, or when the newest bundle's own lock
   ends within that window. Otherwise it keeps the newest bundle.
5. It prints the bundle's `bundle.json` key and its SHA-256.

An image no declared source supplies is left out and named, as is a required image no store holds. The run then fails
after publishing the rest.

The manifest digest of an `--image` of the platform is the one the deployment pins, so a person who has only
`sha256sum` and `tar` checks the binary against that pin (the manifest's SHA-256, then each layer's against the
manifest) and extracts it.

### fetch-bundle and verify-bundle

```text
yoink --offline fetch-bundle (--cluster <cluster> | --bundle bundles/<cluster>/<time>/) --to <empty dir>
      [--digest sha256:<bundle.json>] <recovery stores>
yoink --offline verify-bundle --bundle <dir> [--digest sha256:<bundle.json>]
```

- `fetch-bundle` reads a recovery bundle store of any driver the same way as `restore` reads a repository
  ([stores](offline-restore.md#stores)).
- `fetch-bundle` tries each store in turn until one supplies a bundle that verifies.
- With `--cluster`, `fetch-bundle` fetches the cluster's newest bundle; with `--bundle bundles/<cluster>/<time>/`, an
  earlier one.
- `verify-bundle` checks the `bundle.json` of a bundle directory, the binary and every image.
- Without `--digest` both commands verify the bundle's own consistency and print its digest to compare by hand.
- A bundle in a newer format is checked as far as the program understands the format, with a warning.
- The binary is the only part of a bundle that a person checks without the program, against an independent record of
  the binary's digest.
