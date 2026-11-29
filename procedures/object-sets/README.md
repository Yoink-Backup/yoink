# Object-set definitions

## Overview

`values.yaml` holds what an object-set procedure needs besides its own steps: the grant `read-object-versions`, by
which a capture step reads a versioned bucket through its read-only key, the binding format `s3-reader`, which hands
that key to the AWS SDK's variables, and the recovery service `private-s3`, a private S3 gateway per Restore into which a
materialize step writes the point's exact object versions. Use them when you back up buckets: the platform seals the
object versions the capture inventoried, and a restore test checks every one of them against the point and writes a
sample of them into the private store, never into a live bucket. The store needs room for the sample only, so give
the recovery service a small volume; a procedure's verify steps compare the store against the step's
`writtenInventory`, which lists the sample.

## Install

1. Pin the digest of the versitygw release you run in `procedureCatalog.sharedRuntimes.object-store-server`.
2. Replace `stores.example.com/v1 Bucket` and the Secret suffix `-readonly` with your hosting's bucket kind and its
   read-only key's Secret.
3. Install the chart with this file before your own values, beside your object-set procedure:

```shell
helm upgrade --install yoink oci://ghcr.io/yoink-backup/charts/yoink --version <version> \
  --namespace yoink-system -f procedures/object-sets/values.yaml -f <your values>
```

!!! note
    The gateway sends nothing anywhere, and the target's network policy admits no egress, so a restored set of objects
    reaches nothing outside its Restore.
