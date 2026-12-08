# Recovery asset approvals, version 1

## Overview

A recovery operator can check a retained launcher, library, kernel, guest filesystem, guest executor or procedure image manifest on a disconnected notebook. Supply the expected role and platform and one or more public keys from the recovery authority for that trust zone. The asset bundle cannot designate its own trusted keys.

```sh
yoink --offline verify-asset --asset ./kernel --approval ./kernel.dsse.json \
  --role kernel --platform linux/amd64 --trusted-key /escrow/runtime-publisher.pem
```

The approval uses a [DSSE envelope](https://github.com/secure-systems-lab/dsse/blob/master/protocol.md). The payload type is `application/vnd.yoink.recovery-asset.v1+json`. The signed payload is the exact UTF-8 JSON byte sequence containing these fields.

| Field | Meaning |
| --- | --- |
| role | One of `launcher`, `launcher-library`, `kernel`, `guest-rootfs`, `guest-executor`, `oci-manifest` |
| platform | OS and architecture, including any declared variant |
| digest | Literal `sha256:` followed by the lowercase SHA-256 of the entire asset |
| size | Asset length in bytes |

Sign the DSSE pre-authentication encoding using Ed25519. Encode the payload and signatures in base64 in the envelope. Use a PKIX public key in PEM format for each independently trusted issuer. One valid signature from the supplied keys suffices. During a planned rotation, provision the public keys that recovery should still trust. For a compromised key, withdraw it from the trusted set supplied to the verifier. A signing key for capture records or storage attestations belongs to a different trust set.

The command reads and checks one file and reports its digest. To replay a particular recovery point, a launcher also needs the exact asset digests and layout selected by that point, the full verified dependency closure and private, immutable staging of the verified bytes until execution. An individual asset approval alone does not establish those relationships.
