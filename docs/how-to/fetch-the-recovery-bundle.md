# Fetch the recovery bundle

This guide shows how to get the program and the runtime images back from a recovery bundle store when the cluster,
its registry and its forge are gone. You do this first in a restore without the cluster: the binary is the first
thing you need and the only thing you check without the program.

## Before you start

- The restore key: a provider key that may read the bundle store.
- The backend's own client: any S3 client, `az storage blob download` or `gcloud storage cp`. The example uses the
  `aws` client, `jq` and `sha256sum`.
- An independent record of the binary's digest, for example the checksums of the build that the deployment pins.
- The recorded SHA-256 of the bundle's `bundle.json`.

## Fetch and verify the bundle

1. Download the newest `bundle.json` of the cluster and the binary it names from a bundle store:

    ```shell
    aws s3 cp s3://<bundle bucket>/bundles/<cluster>/ . --recursive --exclude '*' --include '*/bundle.json'   # one <time>/bundle.json per bundle
    digest=$(jq -r .binary.digest <newest time>/bundle.json)
    aws s3 cp "s3://<bundle bucket>/blobs/sha256/${digest#sha256:}" yoink
    ```

2. Compare the digest that `bundle.json` names (`echo "$digest"`) with your independent record of the binary's
   digest. Then check the binary against it and make the binary executable:

    ```shell
    echo "${digest#sha256:}  yoink" | sha256sum -c && chmod +x yoink
    ```

    You see `yoink: OK`.

3. Fetch the whole bundle into an empty directory with that binary:

    ```shell
    ./yoink --offline fetch-bundle --cluster <cluster> --to ./bundle --digest sha256:<recorded bundle.json digest> \
      --bucket region-b/<bundle bucket> --region-endpoint region-b=https://s3.region-b.example.com
    ```

    Name every bundle store you have: `fetch-bundle` tries each store in turn until one supplies a bundle that
    verifies. To fetch an earlier bundle, replace `--cluster <cluster>` with `--bundle bundles/<cluster>/<time>/`.

4. Verify the bundle's binary and every image:

    ```shell
    ./yoink --offline verify-bundle --bundle ./bundle --digest sha256:<recorded bundle.json digest>
    ```

    You see `verified bundle sha256:<digest> of cluster <cluster>` with the binary and the number of images, and one
    line for each image.

If you have no recorded digest of `bundle.json`, leave `--digest` out. Both commands then verify the bundle's own
consistency and print its digest with a warning; compare the digest by hand with whatever record you have.

## If it fails

| Message | Cause | Fix |
| --- | --- | --- |
| `--to <dir> must be an existing empty directory` | The directory is missing or holds files | Create an empty directory |
| `no store supplied a bundle that verifies` | Every named store failed; the lines after the message give each store's reason | Name another bundle store, check the provider key, or fetch an earlier bundle with `--bundle` |
| `warning: the bundle has format <n>, newer than this program writes` | The bundle is of a newer format | None needed: the program checks what it knows of the format and goes on |

## Related

- [Recovery assets and bundles](../reference/recovery-assets.md#recovery-bundles): the bundle's layout and
  `bundle.json`.
- [Restore without the cluster](restore-without-the-cluster.md): the next step.
- [Keep a recovery bundle](keep-a-recovery-bundle.md): how the bundle gets into the store.
