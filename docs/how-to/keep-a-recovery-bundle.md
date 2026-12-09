# Keep a recovery bundle

This guide shows how to make the platform keep the program and every runtime image beside the backups, as a recovery
bundle, so that a restore still works when the cluster, its registry and its forge are gone. You set this up once per
cluster, when you install the platform or add its first stores.

## Before you start

- One bucket (or container) per failure domain for the bundle. Use buckets with versioning that lock every write in
  compliance mode at least as long as the longest retention of the points (an S3 Object Lock default retention, an
  Azure container's locked version-level policy, or `lockDays` for `gcs`), and no lifecycle rule that expires current
  versions.
- A key that may put, get and list in every bundle store.
- An image with `crane` on `PATH`, by digest, for the bundle Job to run in.
- The right to change the chart's values and upgrade the release ([upgrade](upgrade.md)).

## Keep the bundle with the chart

1. Create a Secret with the key in the bundle Job's namespace, which is the journal namespace unless you set
   `recoveryBundle.namespace`. Use the keys `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` for any driver's key of
   two parts, or `AZURE_TENANT_ID`, `AZURE_CLIENT_ID` and `AZURE_CLIENT_SECRET` for an Azure client identity.

2. Declare the stores in the chart's `recoveryBundle` values:

    ```yaml
    recoveryBundle:
      enabled: true
      toolImage: <registry>/crane@sha256:<digest>
      stores: [region-a/<bundle bucket>, region-b/<bundle bucket>]
      endpoints: [region-a=https://s3.region-a.example.com, region-b=https://s3.region-b.example.com]
      credentialsSecret: <secret in the journal namespace>
      extraImages: [<mirror>/yoink:main-<commit>@sha256:<digest>]   # further sources of the platform's image
    ```

    If a region is an `azureBlob` or `gcs` store, name its driver in `drivers`, and for `gcs` the lock in `lockDays`
    ([every value](../reference/recovery-assets.md#chart-values)).

3. Upgrade the release. The coordinator's leader starts the bundle Job in the journal namespace.

4. Check that a run succeeded. Read the record the coordinator keeps:

    ```shell
    kubectl -n <journal namespace> get configmap yoink-recovery-bundle -o jsonpath='{.data.state\.json}'
    ```

    The record names the bundle's directory, its SHA-256, its images and what was missing.

5. Write the bundle's SHA-256 into your recovery records, away from the cluster, beside an independent record of
   the binary's digest, for example the checksums of the build that the deployment pins.
   [Fetch the recovery bundle](fetch-the-recovery-bundle.md) checks against both.

6. Watch the bundle from then on. With `metrics.prometheusRules` the chart adds alerts for missing images and for a
   bundle without a success for two days ([records and metrics](../reference/recovery-assets.md#records-and-metrics)).

## Keep the bundle without the chart

If your hosting does not use the chart, run `yoink bundle` yourself, in an image with `crane` on `PATH` and with the
key in the environment:

```shell
yoink bundle --cluster <cluster> --bucket region-a/<bundle bucket> --bucket region-b/<bundle bucket> \
  --region-endpoint region-a=https://s3.region-a.example.com --region-endpoint region-b=https://s3.region-b.example.com \
  --stage-in /work [--runtimes runtimes.json] [--require <digest>=<platform>]... [--summary summary.json]
```

- Add `--image <repository>[:tag]@sha256:<digest>` for every further image to keep, such as the image of the platform
  itself. Repeat the same digest with another repository for a fallback source.
- Without the chart nothing runs the command for you. The chart's Job runs it on the events that
  [the bundle Job](../reference/recovery-assets.md#the-bundle-job) lists.

The command prints the key of the bundle's `bundle.json` and its SHA-256. Record the SHA-256.

## If it fails

| Sign | Cause | Fix |
| --- | --- | --- |
| The run fails and names an image it left out | No declared source supplies the image, or no store holds an image a point needs. The run publishes the rest first | Make a declared source supply the image again; the next run publishes it |
| A DataSet's condition `RecoveryBundle` is `False` (`ImagesMissing`) | The stores lack images that the data set's points froze; the DataSet's console page names them | Make a declared source supply each image again; the next run publishes it |
| A DataSet's condition `RecoveryBundle` is `Unknown` (`IncompleteBundleReport`) | The last report lists only some missing images | None until a complete report establishes coverage; fix the images that the report names |
| A `gcs` store still holds an old blob after a run | Google Cloud Storage refuses to write an object anew before its retention ends | None needed: the next run after the lock ends writes the blob again |

## Related

- [Recovery assets and bundles](../reference/recovery-assets.md#recovery-bundles): the bundle's layout, the chart
  values, the Job, the records and `yoink bundle`.
- [Fetch the recovery bundle](fetch-the-recovery-bundle.md).
- [Store backends](../reference/store-backends.md): the drivers and their locks.
