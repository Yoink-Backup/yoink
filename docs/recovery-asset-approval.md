# Recovery asset approvals, version 1

## Overview

A recovery asset approval is a signed statement that one retained file (a launcher, a library, a kernel, a guest
filesystem, a guest executor or a procedure image manifest) is the file a recovery authority approved for a role and
a platform. `yoink --offline verify-asset` checks a file against its approval on a disconnected workstation. This page
gives the command, the approval's format and what an approval establishes. It is for the person who issues approvals
or checks assets with them; [verify recovery assets](how-to/verify-recovery-assets.md) has the steps.

## Synopsis

```text
yoink --offline verify-asset --asset <file> --approval <envelope> --role <role> --platform <os/arch> --trusted-key <PEM>
```

| Flag | Value |
| --- | --- |
| `--asset <file>` | The local retained asset, a regular file |
| `--approval <envelope>` | The asset's approval |
| `--role <role>` | The expected role, one of the roles below |
| `--platform <os/arch>` | The expected OS and architecture |
| `--trusted-key <PEM>` (repeatable) | A public key of the recovery authority of the trust zone, provisioned independently of the asset |

The command reads and checks one file and reports its digest. It accepts the file when the approval carries a valid
signature of a trusted key, the approval's role and platform are the expected ones, and the file has the approved
size and SHA-256.

!!! warning
    The asset bundle cannot designate its own trusted keys.

## The approval

The approval is a [DSSE envelope](https://github.com/secure-systems-lab/dsse/blob/master/protocol.md):

| Part | Value |
| --- | --- |
| Payload type | `application/vnd.yoink.recovery-asset.v1+json` |
| Signed payload | The exact UTF-8 JSON byte sequence containing the fields below |
| Signature | Ed25519 over the DSSE pre-authentication encoding |
| Encoding | The payload and the signatures in base64 in the envelope |

The payload's fields:

| Field | Meaning |
| --- | --- |
| `role` | One of `launcher`, `launcher-library`, `kernel`, `guest-rootfs`, `guest-executor`, `oci-manifest` |
| `platform` | OS and architecture, including any declared variant |
| `digest` | Literal `sha256:` followed by the lowercase SHA-256 of the entire asset |
| `size` | Asset length in bytes |

## Trusted keys

A trusted key is a PKIX public key in PEM format, one for each independently trusted issuer. One valid signature from
the supplied keys suffices.

| Situation | The trusted set |
| --- | --- |
| A planned rotation | Holds every public key that recovery should still trust |
| A compromised key | No longer holds that key |

A signing key for capture records or storage attestations belongs to a different trust set.

## What an approval does not establish

An individual asset approval covers one file. To replay a particular recovery point, a launcher also needs:

- the exact asset digests and layout selected by that point;
- the full verified dependency closure;
- private, immutable staging of the verified bytes until execution.
