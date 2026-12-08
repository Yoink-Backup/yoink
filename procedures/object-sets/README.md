# Object sets recipe

## Overview

The recipe `object-sets` backs up the exact current object versions of a versioned S3 bucket as one archive in a
point, restore-tests a sample of them in a private S3 store per Restore, and lets a person restore them beside the
live bucket or into an empty one. It is an example of the [procedure](../../docs/procedures.md) mechanism, declared
exactly as you would declare your own: a starting point to change, not a part of Yoink! ([Recipes](../../docs/recipes.md)).

The platform knows no object store. The recipe's own steps read and write the buckets through their bindings with
`object_sets.py`, a script of the Python standard library alone (no S3 SDK), in Python's upstream image, and the
platform stores the archive they write like any file: the seal cuts it into chunks by its content and reuses the
chunks the data set's newest point holds, so an unchanged object costs the next point next to nothing.

Use it when your hosting provisions buckets as a custom resource with Secrets of a read-only and a writer key. For
another object store, or to keep more than the current versions, change the script or write a procedure of your own
on the same pattern ([Write a procedure](../../docs/write-a-procedure.md)).

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/object-sets.yaml`](../../deploy/charts/yoink/recipes/object-sets.yaml) |
| Script of the runtime `object-sets` | [`object_sets.py`](./object_sets.py) |

## What it does

| Phase | Steps |
| --- | --- |
| capture | `object_sets.py capture` lists the bucket's object versions through its read-only key, takes each key's current version (none for a key whose current version is a delete marker), reads four at a time by version ID through `/work` and writes one uncompressed archive to standard output, the artifact `objects`: `index.json` (the bucket, and each object's key, version, size, Last-Modified, metadata and SHA-256), then every object in key order. The same version always makes the same archive member, so the chunks of the previous point match |
| restore | `object_sets.py restore` reads the archive, checks every object against the index and its SHA-256, creates the bucket in the private store and writes a sample of at most 64 objects and 512 MiB, chosen by the SHA-256 of their keys, with their metadata; it lists the written keys in `/work/written.json` |
| verify | `object_sets.py verify` reads the archive again and fails unless the store holds exactly the written keys, each with the archive's size, SHA-256 and metadata; it prints how many objects it checked, the output `verified` |
| into | on a person's request only, a Restore of `mode` `into` or `beside`: `restore --existing` writes the final point's every object into the existing bucket, which must be empty, through its writer key, and `verify` checks all of them there |

The script never writes over an object: the bucket it writes into must be empty.

## Its resources

The recipe file declares these entries of `procedureCatalog`, in the order a run needs them.

1. **Runtimes** ([ClusterBackupRuntime](../../docs/resources/clusterbackupruntime.v1alpha2.md)). `object-sets` is the
   Python image by digest with `object_sets.py` at `/procedure`: every step runs there. `object-store-server` is
   versitygw's image by digest, the private store's server. Each lists the recovery bundle as a second source, from
   which an offline restore takes its copy of the image.
2. **Grants** ([ClusterBackupGrant](../../docs/resources/clusterbackupgrant.v1alpha2.md)). `read-object-versions`
   reads the Secret `<bucket>-readonly`, a key that lists, reads and reads versions but cannot change or delete
   objects: the capture reads through it. `bucket-writer` reads `<bucket>-writer`, which only the `into` steps get, and
   only on their target. Both take the keys `endpoint`, `region`, `bucket`, `access-key-id` and `secret-access-key`.
3. **Binding format** `s3-environment` ([ClusterBindingFormat](../../docs/resources/clusterbindingformat.v1alpha2.md)).
   It hands a grant's keys to the steps as the variables the script reads (`AWS_ACCESS_KEY_ID`,
   `AWS_SECRET_ACCESS_KEY`, `AWS_REGION`, `AWS_ENDPOINT_URL_S3`, `S3_BUCKET`), so no step names a host or a key.
4. **Recovery service** `private-s3`
   ([ClusterRecoveryService](../../docs/resources/clusterrecoveryservice.v1alpha2.md)). versitygw's POSIX gateway on
   the Restore's request-scoped volume, configured by environment alone, with a key pair generated per Restore, ready
   once `/health` answers. It sends nothing anywhere, and the target's network policy admits no egress. Its output
   `bucket` is the binding of a bucket `restore` in it.
5. **Target profile** `private-bucket`
   ([ClusterRecoveryTargetProfile](../../docs/resources/clusterrecoverytargetprofile.v1alpha2.md)). A private,
   encrypted target with that one service, whose output becomes the binding `targetBucket` the restore and verify steps
   use.
6. **Procedure** `object-set-v1` ([ClusterBackupProcedure](../../docs/resources/clusterbackupprocedure.v1alpha2.md)).
   Its capture binding `bucketReader` joins the grant `read-object-versions` and the format `s3-environment`; its one
   artifact is the archive `/point/objects.tar`; `restoredCount` names the verify step's output `verified`, so a
   restore that wrote nothing says so; its actions are the phases above. `into` names the kinds of bucket a Restore
   `into` may write to, and `intoBindings` the writer key it writes with. `beside` lets a person restore a point next
   to the live bucket: a Restore with `mode: beside` creates a new bucket of the subject's kind and restores into it
   with the `into` steps.

The recipe declares no enrollment policy: register your buckets as DataSets with `procedureRef` `object-set-v1`, or
add a [BackupEnrollmentPolicy](../../docs/resources/backupenrollmentpolicy.v1alpha2.md) as the recipe `postgres` does.

## Customise it

The recipe names a placeholder kind of bucket, `stores.example.com/v1 Bucket`. Replace it with the kind your hosting
provisions buckets as, and the Secret suffixes `-readonly` and `-writer` with the names its keys' Secrets have. Lists
replace the recipe's whole, so give each one complete:

```yaml
procedureCatalog:
  sharedProcedures:
    object-set-v1:
      subjectTypes: [{apiVersion: <group>/<version>, kind: <kind>}]
      into: {targetTypes: [{apiVersion: <group>/<version>, kind: <kind>}]}
      # the fields of your kind that place a bucket, which a Restore beside copies
      beside: {store: {copy: [spec.<placement field>]}}
  sharedGrants:
    read-object-versions:
      subjects:
        - apiVersion: <group>/<version>
          kind: <kind>
          secret: {nameFrom: metadata.name, suffix: <suffix of the read-only key's Secret>}
          keys: [endpoint, region, bucket, access-key-id, secret-access-key]
    bucket-writer:
      subjects:
        - apiVersion: <group>/<version>
          kind: <kind>
          secret: {nameFrom: metadata.name, suffix: <suffix of the writer key's Secret>}
          keys: [endpoint, region, bucket, access-key-id, secret-access-key]
```

Then:

- Keep or move the images' digests in `sharedRuntimes`, and point their registries at your mirror if you run one.
- Change the restore step's sample (`--sample-objects`, `--sample-bytes`) and the capture's `--workers` and the
  steps' `resources` to your buckets' size; give the recovery service a volume as large as the sample.
- Capture a part of a bucket with `capture --prefix <prefix>`.

!!! warning
    The capture writes the archive uncompressed on purpose: the platform compresses each chunk itself, and a
    compressed archive would share no chunk with the next point.

## Install

The chart installs the recipe by default; opt out with `recipes.object-sets.enabled: false`. No other recipe requires
it. See [Recipes](../../docs/recipes.md) for how entries of your values merge over the recipe's and how to copy it.

!!! note
    `procedure_test.go` runs the procedure's steps in their runtimes' images against S3 stores in containers; it runs with `YOINK_PROCEDURE_IMAGES=1` and a docker-compatible CLI. The script's
    unit tests are `tests/test_object_sets.py`. The recipe file embeds `object_sets.py`; after you change it, copy it
    there too, and `procedure_test.go` checks that the copy is equal.
