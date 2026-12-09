# Recovery asset approvals, version 1

## Overview

A recovery operator can check a retained launcher, library, kernel, guest filesystem, guest executor or procedure image
manifest on a disconnected workstation. This page gives the command and the format of the approval the command checks.

## Verify an asset

Supply the expected role and platform and one or more public keys from the recovery authority of the trust zone:

```shell
yoink --offline verify-asset --asset ./kernel --approval ./kernel.dsse.json \
  --role kernel --platform linux/amd64 --trusted-key /escrow/runtime-publisher.pem
```

The command reads and checks one file and reports its digest.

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
| role | One of `launcher`, `launcher-library`, `kernel`, `guest-rootfs`, `guest-executor`, `oci-manifest` |
| platform | OS and architecture, including any declared variant |
| digest | Literal `sha256:` followed by the lowercase SHA-256 of the entire asset |
| size | Asset length in bytes |

## Trusted keys

Use a PKIX public key in PEM format for each independently trusted issuer. One valid signature from the supplied keys
suffices.

| Situation | What to do |
| --- | --- |
| A planned rotation | Provision the public keys that recovery should still trust |
| A compromised key | Withdraw it from the trusted set supplied to the verifier |

A signing key for capture records or storage attestations belongs to a different trust set.

## What an approval does not establish

An individual asset approval covers one file. To replay a particular recovery point, a launcher also needs:

- the exact asset digests and layout selected by that point;
- the full verified dependency closure;
- private, immutable staging of the verified bytes until execution.
