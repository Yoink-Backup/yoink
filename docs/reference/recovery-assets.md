# Recovery assets and bundles

## Overview

This page describes how the platform verifies and keeps what a restore needs besides the backups: the retained
recovery assets, the runtimes' images and the recovery bundle.

## Verify retained recovery assets

Use the offline verifier to check the publisher and content of a retained boot or runtime asset against an independently provisioned key. [Recovery asset approvals](../recovery-asset-approval.md)

## Acquire a declared runtime before capture

For an in-cluster acquisition Job, supply a frozen `BackupRuntime` or `ClusterBackupRuntime` and the independently approved digest of that JSON file. Run the platform binary in the pinned registry-tool image with `crane` on PATH, read-only registry credentials scoped to the approved repositories, and private writable staging storage. Mount each retained OCI medium read-only.

```sh
yoink materialize-runtime --runtime /plan/runtime.json --digest sha256:<declaration-digest> \
    --bundle /media/primary --bundle /media/remote --stage-in /work
```

The job tries `spec.image.sources` in declaration order. For a registry entry it pulls the exact platform manifest with crane and independently verifies the manifest, config and every layer while building the output layout. At the retained bundle entry it tries the mounted media in their supplied order. An incomplete source is discarded. The command prints the first verified layout path to stdout and reports each attempted source on stderr. The caller owns the output directory and retains its blobs with the recovery point. `--source-timeout` bounds each acquisition and verification attempt. Use a TLS registry DNS name for addresses that crane would otherwise contact over plain HTTP. The job stages bytes only. Restore execution uses its separate grant and one-use attempt. The offline reader continues to verify layouts directly with the platform binary.

## Verify a recovered procedure image

Before importing a recovered Linux procedure image, the notebook binary can check its local
OCI content against a platform-specific manifest digest obtained from trusted recovery material:

```shell
yoink --offline verify-runtime --layout ./recovered-image --digest sha256:<manifest-digest> --platform linux/amd64
```

Use the resolved single-platform image digest. The reader preserves the original OCI or Docker Distribution schema 2
manifest and its media type. Docker schema 2 images must supply ordinary gzip layers in the recovery bundle.
The command checks the image configuration, platform and size and SHA-256 of every stored layer
without fetching missing data. It reads the bytes in their stored compression format. The runtime
importer must also validate the uncompressed filesystem when it imports the image. This check
assumes the expected digest is already authenticated and does not execute the image.

To prepare bytes for import, give the notebook the recovered layouts in preference order and a private scratch directory on the recovery machine.

```shell
yoink --offline stage-runtime --layout ./primary-media/image --layout ./offsite-media/image \
  --digest sha256:<manifest-digest> --platform linux/amd64 --stage-in ./private-scratch
```

The command prints the new OCI layout path after it has copied and checked the pinned manifest, configuration and every layer. It reports rejected sources on standard error and stops at the first complete copy. The layout contains only the pinned image and is independent of subsequent changes to the source media. Import from the returned path and remove it after the drill. Use access-controlled scratch throughout the import.

For a guest that imports OCI archives, add `--format oci-archive` to the same command. The returned directory contains a private `image.tar`. The binary writes each distinct blob directly into the archive as it verifies the bytes, so scratch space only needs to hold the archive. A failed source leaves no archive. Import the archive by its pinned manifest digest. Guest boot media, native replay commands and target isolation are supplied separately.

## Recovery bundles

A restore without the platform needs the program, and replaying a point needs the runtime images its procedures froze.
In a disaster the cluster, its registry and its forge may be gone with them. A recovery bundle keeps both beside the
backups: one OCI image layout that holds every runtime image the cluster's `BackupRuntime` and `ClusterBackupRuntime`
objects declare, each by its pinned platform-specific manifest digest, and the `yoink` binary that made it as a plain
blob. `bundle.json` lists them:

```json
{"version": 1, "cluster": "staging", "created": "2026-11-30T12:00:00Z",
 "binary": {"platform": "linux/amd64", "digest": "sha256:<hex>", "size": 61234567},
 "images": [{"digest": "sha256:<hex>", "mediaType": "application/vnd.oci.image.manifest.v1+json", "size": 1234,
             "platform": "linux/amd64", "ref": "registry.example/library/postgres"}]}
```

`index.json` lists the same images with their platform and the annotation `org.opencontainers.image.ref.name`, so
`--offline verify-runtime`, `--offline stage-runtime` and any OCI tool read the bundle as an ordinary layout.

### Publish the bundle

The coordinator keeps the bundle. Declare the stores in the chart's `recoveryBundle` values: one bucket per failure
domain (`stores`, `<region>/<bucket>`, with their `endpoints`, and `drivers`, `<region>=<driver>`, for a region of
`azureBlob` or `gcs`), a Secret of the bundle Job's namespace (`namespace`, default the journal) whose key may put, get
and list in every store (`credentialsSecret`: `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` for any driver's key of
two parts, or an Azure client identity's `AZURE_TENANT_ID`, `AZURE_CLIENT_ID` and `AZURE_CLIENT_SECRET`), and the image
the bundle Job runs in (`toolImage`, by digest, with `crane` on PATH as for `materialize-runtime`). Use buckets with
versioning that lock every write in compliance mode at least as long as the longest retention of the points (an S3
Object Lock default retention, an Azure container's locked version-level policy, or for `gcs` the days in `lockDays`,
`<region>=<days>`, which the driver sets on each write), and no lifecycle rule that expires current versions.
Google Cloud Storage refuses to write an object anew before its retention ends, so a `gcs` store keeps a blob until its
lock ends and the next run writes it again ([store backends](store-backends.md)).

```yaml
recoveryBundle:
  enabled: true
  toolImage: <registry>/crane@sha256:<digest>
  stores: [region-a/<bundle bucket>, region-b/<bundle bucket>]
  endpoints: [region-a=https://s3.region-a.example.com, region-b=https://s3.region-b.example.com]
  credentialsSecret: <secret in the journal namespace>
  extraImages: [<mirror>/yoink:main-<commit>@sha256:<digest>]   # further sources of the platform's image
```

The coordinator's leader starts the bundle Job in the journal namespace whenever a runtime's image or `replaces`, the
platform's image, this configuration or the set of images that succeeded points froze changes, a day after the last
success (`every`) and an hour after a failure (`retryAfter`). The Job installs the program into the tool image and runs
`yoink bundle` with the cluster's runtimes, the platform's image (and `extraImages`), and every image a succeeded
Backup froze (`Backup.status.runtimeImages`) as `--require`. It needs no ServiceAccount token. The coordinator records
each run in the ConfigMap `yoink-recovery-bundle` of the journal (`state.json`: the bundle's directory and SHA-256, its
images, what was missing, and per data set the frozen images the stores lack), sets the condition `RecoveryBundle` of
each such DataSet, and serves the metrics below. A finished bundle Job goes with its Pod an hour after it ended
(`ttlSecondsAfterFinished`); the ConfigMap keeps its record. The condition is `False` (`ImagesMissing`) for confirmed missing images, which the DataSet’s console page names.
If the report lists only some missing images, a DataSet with no named match is `Unknown` (`IncompleteBundleReport`)
until a complete report establishes coverage.

| Metric | Meaning |
| --- | --- |
| `yoink_recovery_bundle_success_timestamp_seconds` | When a bundle run last succeeded |
| `yoink_recovery_bundle_images_missing` | Declared runtime images the last run could not pull |
| `yoink_recovery_bundle_point_images_missing{dataset}` | Confirmed missing images for the data set (`<namespace>/<name>`). A partial report yields a lower bound for known misses and omits the series when coverage is unknown |

With `metrics.prometheusRules` the chart adds the alerts `YoinkRecoveryBundlePointImagesMissing`,
`YoinkRecoveryBundleImagesMissing` and `YoinkRecoveryBundleStale` (no success for two days).

`yoink bundle` runs on its own too, for a hosting without the chart:

```shell
yoink bundle --cluster staging --bucket region-a/<bundle bucket> --bucket region-b/<bundle bucket> \
  --region-endpoint region-a=https://s3.region-a.example.com --region-endpoint region-b=https://s3.region-b.example.com \
  --stage-in /work [--runtimes runtimes.json] [--require <digest>=<platform>]... [--summary summary.json]
```

Every blob lies once under `blobs/sha256/<hex>`, shared by all bundles and clusters; each bundle's `bundle.json`,
`index.json` and `oci-layout` lie under `bundles/<cluster>/<yyyymmddThhmmssZ>/`. An image goes up config and layers first
and its manifest last, every blob before the bundle's files. A run checks the manifest, config and each layer in every store.
It pulls an image if a store lacks any of its blobs or a blob's lock ends within
`--relock-within` (default a year). It writes each missing or expiring blob using the store’s current retention policy.
It writes a new bundle directory only when the binary or the images changed, or when the newest bundle's own lock ends
within that window; otherwise it keeps the newest one. An image no declared source supplies is left out and named, as
is a required image no store holds; the run then fails after publishing the rest. It prints the bundle's `bundle.json`
key and its SHA-256.

Add `--image <repository>[:tag]@sha256:<digest>` for every further image to keep, such as the image of the platform
itself: its manifest is the digest the deployment pins, so a person who has only `sha256sum` and `tar` checks the
binary against that pin (the manifest's SHA-256, then each layer's against the manifest) and extracts it. Repeat the
same digest with another repository for a fallback source; `--image-platform` names their platform (default the
running binary's Linux architecture).

### Get and verify the bundle without the platform

The binary is the first thing a person needs and the only one they check without it. Download it from a bundle store
with the backend's own client (any S3 client, `az storage blob download` or `gcloud storage cp`) and the restore key, and compare its SHA-256 with an independent record of the binary's digest, for
example the checksums of the build that the deployment pins:

```shell
aws s3 cp s3://<bundle bucket>/bundles/<cluster>/ . --recursive --exclude '*' --include '*/bundle.json'   # pick the newest
digest=$(jq -r .binary.digest bundle.json)
aws s3 cp "s3://<bundle bucket>/blobs/sha256/${digest#sha256:}" yoink
echo "${digest#sha256:}  yoink" | sha256sum -c && chmod +x yoink
```

Then fetch the whole bundle and verify every image with that binary:

```shell
yoink --offline fetch-bundle --cluster <cluster> --to ./bundle --digest sha256:<recorded bundle.json digest> \
  --bucket region-b/<bundle bucket> --region-endpoint region-b=https://s3.region-b.example.com
yoink --offline verify-bundle --bundle ./bundle --digest sha256:<recorded bundle.json digest>
```

`fetch-bundle` tries each store in turn until one supplies a bundle that verifies; `--bundle bundles/<cluster>/<time>/`
fetches an earlier one. Without `--digest` both commands verify the bundle's own consistency and print its digest to
compare by hand. A bundle in a newer format is checked as far as the program knows it, with a warning.
