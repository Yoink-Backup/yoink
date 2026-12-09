# Verify recovery assets

This guide shows how to check, on a workstation, the files that a recovery needs besides the backups before you use
them: a retained boot or runtime asset against its signed approval, and a recovered procedure image against its
pinned digest. You do this in a disaster or an exercise, before you import an image or start anything from retained
media.

## Before you start

- The program ([fetch the recovery bundle](fetch-the-recovery-bundle.md)).
- For an asset: its approval and one or more public keys of the recovery authority of the trust zone, which you hold
  independently of the asset.
- For an image: its platform-specific manifest digest from trusted recovery material, and a private,
  access-controlled scratch directory on the workstation.

## Verify an asset against its approval

1. Run `verify-asset` with the expected role and platform and the trusted keys:

    ```shell
    yoink --offline verify-asset --asset ./kernel --approval ./kernel.dsse.json \
      --role kernel --platform linux/amd64 --trusted-key /escrow/runtime-publisher.pem
    ```

    You see `verified kernel for linux/amd64 at sha256:<digest>`.

2. If a key is compromised, leave it out of the keys you pass. If a key rotation is planned, pass every public key
   that recovery should still trust ([trusted keys](../recovery-asset-approval.md#trusted-keys)).

## Verify a recovered procedure image

1. Before you import a recovered Linux procedure image, check its local OCI layout against the resolved
   single-platform image digest:

    ```shell
    yoink --offline verify-runtime --layout ./recovered-image --digest sha256:<manifest-digest> --platform linux/amd64
    ```

    You see `verified runtime image sha256:<manifest-digest> for linux/amd64 (<n> layers)`.

!!! note
    This check assumes the expected digest is already authenticated and does not execute the image. The runtime
    importer must also validate the uncompressed filesystem when it imports the image.

## Stage the image for import

1. Give `stage-runtime` the recovered layouts in the order of your preference and the scratch directory:

    ```shell
    yoink --offline stage-runtime --layout ./primary-media/image --layout ./offsite-media/image \
      --digest sha256:<manifest-digest> --platform linux/amd64 --stage-in ./private-scratch
    ```

    The command prints the path of a new OCI layout that holds only the pinned image. It reports each source it
    rejected on standard error.

    If the guest imports OCI archives, add `--format oci-archive`. The printed directory then holds a private
    `image.tar`.

2. Import from the printed path. Import an `image.tar` by its pinned manifest digest. Use access-controlled scratch
   throughout the import.

3. Remove the layout after the restore test.

Guest boot media, native replay commands and target isolation are not part of this command: supply them separately.

## If it fails

| Message | Cause | Fix |
| --- | --- | --- |
| `approved role or platform differs from the requested asset` | The approval is for another role or platform than `--role` and `--platform` name | Use the approval of this asset, and name its role and platform |
| `asset type or size differs from approval` or `asset digest or size differs from approval` | The file is not the approved one | Do not use the file; take another retained copy |
| `none of the runtime sources supplied the complete pinned image` | No `--layout` holds the whole image of that digest and platform | Read the lines on standard error, one per source; add a layout from other media |
| `verify-runtime takes one --layout` | The command names several layouts | Verify one layout at a time, or use `stage-runtime` for fallbacks |

## Related

- [Recovery asset approvals](../recovery-asset-approval.md): the approval's format and what it does not establish.
- [Recovery assets and bundles](../reference/recovery-assets.md#recovered-procedure-images): what `verify-runtime`
  and `stage-runtime` check.
- [Replay a point on a workstation](replay-a-point.md): a replay verifies and loads the images of a recovery bundle
  itself.
