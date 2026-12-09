# Recovery assets and bundles

## Overview

This page describes how the platform verifies and keeps what a restore needs besides the backups: the retained
recovery assets, the runtimes' images and the recovery bundle.

| Task | Command |
| --- | --- |
| [Check a retained boot or runtime asset](#verify-retained-recovery-assets) | `yoink --offline verify-asset` |
| [Stage a declared runtime's image in the cluster](#acquire-a-declared-runtime-before-capture) | `yoink materialize-runtime` |
| [Check or stage a recovered image on a workstation](#verify-a-recovered-procedure-image) | `yoink --offline verify-runtime`, `stage-runtime` |
| [Keep the program and the runtime images beside the backups](#publish-the-bundle) | `yoink bundle` |
| [Get them back without the platform](#get-and-verify-the-bundle-without-the-platform) | `yoink --offline fetch-bundle`, `verify-bundle` |

## Verify retained recovery assets

Use `yoink --offline verify-asset` to check the publisher and content of a retained boot or runtime asset against an
independently provisioned key ([recovery asset approvals](../recovery-asset-approval.md)).

## Acquire a declared runtime before capture

For an in-cluster acquisition Job, supply a frozen `BackupRuntime` or `ClusterBackupRuntime` and the independently
approved digest of that JSON file:

```sh
yoink materialize-runtime --runtime /plan/runtime.json --digest sha256:<declaration-digest> \
    --bundle /media/primary --bundle /media/remote --stage-in /work
```

The Job needs:

- the platform binary in the pinned registry-tool image, with `crane` on PATH;
- read-only registry credentials scoped to the approved repositories;
- private writable staging storage;
- each retained OCI medium mounted read-only.

What `materialize-runtime` does:

1. It tries `spec.image.sources` in declaration order. `--source-timeout` bounds each acquisition and verification
   attempt.
2. For a registry entry it pulls the exact platform manifest with crane and independently verifies the manifest,
   config and every layer while it builds the output layout.
3. At the retained bundle entry it tries the mounted media in their supplied order.
4. It discards an incomplete source.
5. It prints the path of the first verified layout to stdout and reports each attempted source on stderr.

The caller owns the output directory and retains its blobs with the recovery point. Use a TLS registry DNS name for
addresses that crane would otherwise contact over plain HTTP. The Job stages bytes only: restore execution uses its
separate grant and one-use attempt. The offline reader continues to verify layouts directly with the platform binary.

## Verify a recovered procedure image

Before you import a recovered Linux procedure image, check its local OCI content against a platform-specific manifest
digest obtained from trusted recovery material:

```shell
yoink --offline verify-runtime --layout ./recovered-image --digest sha256:<manifest-digest> --platform linux/amd64
```

- Use the resolved single-platform image digest.
- The command checks the image configuration, the platform, and the size and SHA-256 of every stored layer, without
  fetching missing data. It reads the bytes in their stored compression format.
- The reader preserves the original OCI or Docker Distribution schema 2 manifest and its media type. Docker schema 2
  images must supply ordinary gzip layers in the recovery bundle.

!!! note
    This check assumes the expected digest is already authenticated and does not execute the image. The runtime
    importer must also validate the uncompressed filesystem when it imports the image.

### Stage the image for import

Give the command the recovered layouts in preference order and a private scratch directory on the workstation:

```shell
yoink --offline stage-runtime --layout ./primary-media/image --layout ./offsite-media/image \
  --digest sha256:<manifest-digest> --platform linux/amd64 --stage-in ./private-scratch
```

1. The command copies and checks the pinned manifest, configuration and every layer. It reports rejected sources on
   standard error and stops at the first complete copy.
2. It prints the new OCI layout path. The layout contains only the pinned image and is independent of subsequent
   changes to the source media.
3. Import from the printed path and remove the layout after the restore test. Use access-controlled scratch throughout
   the import.

For a guest that imports OCI archives, add `--format oci-archive`. The printed directory then contains a private
`image.tar`, which you import by its pinned manifest digest. The command writes each distinct blob directly into the
archive as it verifies the bytes, so scratch space only needs to hold the archive. A failed source leaves no archive.
Guest boot media, native replay commands and target isolation are supplied separately.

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

### Publish the bundle

The coordinator keeps the bundle. Declare the stores in the chart's `recoveryBundle` values:

```yaml
recoveryBundle:
  enabled: true
  toolImage: <registry>/crane@sha256:<digest>
  stores: [region-a/<bundle bucket>, region-b/<bundle bucket>]
  endpoints: [region-a=https://s3.region-a.example.com, region-b=https://s3.region-b.example.com]
  credentialsSecret: <secret in the journal namespace>
  extraImages: [<mirror>/yoink:main-<commit>@sha256:<digest>]   # further sources of the platform's image
```

| Value | Meaning |
| --- | --- |
| `stores` | One bucket per failure domain, `<region>/<bucket>` |
| `endpoints` | The stores' endpoints, `<region>=<base URL>` |
| `drivers` | `<region>=<driver>`, for a region of `azureBlob` or `gcs` |
| `namespace` | The bundle Job's namespace; default the journal |
| `credentialsSecret` | A Secret of that namespace whose key may put, get and list in every store: `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` for any driver's key of two parts, or an Azure client identity's `AZURE_TENANT_ID`, `AZURE_CLIENT_ID` and `AZURE_CLIENT_SECRET` |
| `toolImage` | The image the bundle Job runs in, by digest, with `crane` on PATH as for `materialize-runtime` |
| `lockDays` | `<region>=<days>`, for `gcs`: the days the driver sets on each write |
| `every`, `retryAfter` | When the next run starts: a day after the last success, an hour after a failure |

!!! warning
    Use buckets with versioning that lock every write in compliance mode at least as long as the longest retention of
    the points (an S3 Object Lock default retention, an Azure container's locked version-level policy, or `lockDays`
    for `gcs`), and no lifecycle rule that expires current versions.

Google Cloud Storage refuses to write an object anew before its retention ends, so a `gcs` store keeps a blob until
its lock ends and the next run writes it again ([store backends](store-backends.md)).

**When the bundle Job runs.** The coordinator's leader starts it in the journal namespace:

- whenever a runtime's image or `replaces`, the platform's image, this configuration or the set of images that
  succeeded Backups froze changes;
- a day after the last success (`every`);
- an hour after a failure (`retryAfter`).

The Job installs the program into its container of the tool image and runs `yoink bundle` with the cluster's runtimes,
the platform's image (and `extraImages`), and every image a succeeded Backup froze (`Backup.status.runtimeImages`) as
`--require`. The Job needs no ServiceAccount token. A finished bundle Job is removed with its Pod an hour after it ended
(`ttlSecondsAfterFinished`).

**What the coordinator records.**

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

### Run yoink bundle on its own

For a hosting without the chart:

```shell
yoink bundle --cluster staging --bucket region-a/<bundle bucket> --bucket region-b/<bundle bucket> \
  --region-endpoint region-a=https://s3.region-a.example.com --region-endpoint region-b=https://s3.region-b.example.com \
  --stage-in /work [--runtimes runtimes.json] [--require <digest>=<platform>]... [--summary summary.json]
```

A run works in this order:

1. It checks the manifest, config and each layer of every image in every store.
2. It pulls an image if a store lacks any of its blobs or a blob's lock ends within `--relock-within` (default a
   year).
3. It writes each missing or expiring blob using the store's current retention policy. It uploads an image's config
   and layers first and its manifest last, and every blob before the bundle's files.
4. It writes a new bundle directory only when the binary or the images changed, or when the newest bundle's own lock
   ends within that window. Otherwise it keeps the newest bundle.
5. It prints the bundle's `bundle.json` key and its SHA-256.

An image no declared source supplies is left out and named, as is a required image no store holds. The run then fails
after publishing the rest.

**Further images.** Add `--image <repository>[:tag]@sha256:<digest>` for every further image to keep, such as the image
of the platform itself. Its manifest's digest is the one the deployment pins, so a person who has only `sha256sum` and
`tar` checks the binary against that pin (the manifest's SHA-256, then each layer's against the manifest) and extracts
it. Repeat the same digest with another repository for a fallback source. `--image-platform` names their platform
(default the running binary's Linux architecture).

### Get and verify the bundle without the platform

The binary is the first thing a person needs and the only thing they check without the program.

1. Download the binary from a bundle store with the backend's own client (any S3 client, `az storage blob download` or
   `gcloud storage cp`) and the restore key.
2. Compare its SHA-256 with an independent record of the binary's digest, for example the checksums of the build that
   the deployment pins.

```shell
aws s3 cp s3://<bundle bucket>/bundles/<cluster>/ . --recursive --exclude '*' --include '*/bundle.json'   # pick the newest
digest=$(jq -r .binary.digest bundle.json)
aws s3 cp "s3://<bundle bucket>/blobs/sha256/${digest#sha256:}" yoink
echo "${digest#sha256:}  yoink" | sha256sum -c && chmod +x yoink
```

3. Fetch the whole bundle and verify every image with that binary:

```shell
yoink --offline fetch-bundle --cluster <cluster> --to ./bundle --digest sha256:<recorded bundle.json digest> \
  --bucket region-b/<bundle bucket> --region-endpoint region-b=https://s3.region-b.example.com
yoink --offline verify-bundle --bundle ./bundle --digest sha256:<recorded bundle.json digest>
```

- `fetch-bundle` tries each store in turn until one supplies a bundle that verifies.
- With `--bundle bundles/<cluster>/<time>/`, `fetch-bundle` fetches an earlier bundle.
- Without `--digest` both commands verify the bundle's own consistency and print its digest to compare by hand.
- A bundle in a newer format is checked as far as the program understands the format, with a warning.
