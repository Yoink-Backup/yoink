# Object sets

## Overview

`values.yaml` is the object-set recipe: the procedure `object-set-v1`, which keeps the exact object versions of a
versioned S3 bucket in a point, with the runtime, grants, binding format, recovery service and target profile it uses.
The platform knows no object store. The recipe's own steps (`object_sets.py`, standard library only, in Python's
upstream image) read and write the buckets through their bindings, and the platform stores what they write like any
file:

- **Capture** reads the bucket through its read-only key and writes one archive to standard output, the artifact
  `objects`: `index.json` (each object's key, version, size, Last-Modified, metadata and SHA-256), then every current
  version as a member named after its key and version. The seal cuts the archive into chunks by its content, so an
  unchanged object costs the next point next to nothing.
- **Restore test** reads the archive back, checks every object against its SHA-256, writes a sample of at most 64
  objects and 512 MiB into a private S3 store per Restore (versitygw's POSIX gateway), and the verify step checks that
  the store holds exactly the sample with its bytes and metadata.
- **Beside and into** write the final point's every object into an existing, empty bucket through its writer key and
  check all of them there.

## Install

1. Pin the digests of the Python and versitygw releases you run in `procedureCatalog.sharedRuntimes`.
2. Replace `stores.example.com/v1 Bucket` and the Secret suffixes `-readonly` and `-writer` with your hosting's bucket
   kind and its keys' Secrets.
3. Install the chart with this file before your own values:

```shell
helm upgrade --install yoink oci://ghcr.io/yoink-backup/charts/yoink --version <version> \
  --namespace yoink-system -f procedures/object-sets/values.yaml -f <your values>
```

`object_sets.py` is embedded in `values.yaml`; edit the script, and the recipe's test (`procedure_test.go`) fails until
the embedded copy matches it.

!!! note
    The gateway sends nothing anywhere, and the target's network policy admits no egress, so a restored set of objects
    reaches nothing outside its Restore.
