# Object sets recipe

## Overview

The recipe `object-sets` declares how to back up the exact current object versions of a versioned S3 bucket as one
archive in a point, how to restore-test a sample of them in a private S3 store per Restore, and how a person restores
them beside the live bucket or into an empty one. Use it when your hosting provisions buckets as a custom resource
with Secrets of a read-only and a writer key.

The recipe is an example of the [procedure](../../docs/procedures.md) mechanism and a starting point to change, not a
part of Yoink! ([Recipes](../../docs/recipes.md)). For another object store, or to keep more than the current versions,
change the script or write a procedure of your own on the same pattern
([Write a procedure](../../docs/write-a-procedure.md)).

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/object-sets.yaml`](../../deploy/charts/yoink/recipes/object-sets.yaml) |
| Script of the runtime `object-sets` | [`object_sets.py`](./object_sets.py) |

## What it does

Every step runs `object_sets.py` in Python's upstream image. The script uses the Python standard library alone (no S3
SDK) and reads and writes the buckets through their bindings.

| Phase | Step | What it does |
| --- | --- | --- |
| capture | `object_sets.py capture` | Lists the bucket's object versions through its read-only key and takes each key's current version (none for a key whose current version is a delete marker). Reads four objects at a time by version ID: an object under 64 MiB through `/work`, a larger one twice, first for its SHA-256 and then streamed into the archive. Writes one uncompressed archive, the artifact `objects`, which streams into the seal: neither the run's volume nor `/work` holds the bucket |
| restore | `object_sets.py restore` | Reads the archive and checks every object against the index and its SHA-256. Creates the bucket in the private store and writes a sample of at most 64 objects and 512 MiB, chosen by the SHA-256 of their keys, with their metadata. Lists the written keys in `/work/written.json` |
| verify | `object_sets.py verify` | Reads the archive again and fails unless the store holds exactly the written keys, each with the archive's size, SHA-256 and metadata. Prints how many objects it checked, the output `verified` |
| into | `object_sets.py restore --existing` | Writes every object of the final point into the existing bucket, which must be empty, through its writer key |
| | `object_sets.py verify` | Checks every object there |

The `into` steps run on a person's request only: a Restore of `mode` `into` or `beside`. The script never writes over
an object: the bucket it writes into must be empty.

The capture fails on a bucket without a current object. If your bucket may be empty, add `--allow-empty` to the
capture's command: the point then holds `index.json` with no objects, and its restore test and `into` steps succeed
with a count of 0, the outcome reason `RestoredNothing`.

A read of an object goes on over a new connection, from the byte it reached, when its connection fails or delivers less
than 256 KiB/s in 60 seconds of waiting for the store. The step fails when five connections in a row do.

The archive holds `index.json` (the bucket, and each object's key, version, size, Last-Modified, metadata and
SHA-256), then every object in key order. The platform knows no object store and stores the archive like any file:
the seal cuts it into chunks by its content and reuses the chunks the data set's newest point holds. The same version
always makes the same archive member, so an unchanged object costs the next point next to nothing.

!!! warning
    The capture writes the archive uncompressed on purpose: the platform compresses each chunk itself, and a
    compressed archive would share no chunk with the next point.

### The directory variant

The procedure `object-set-directory-v1` backs up the same objects as `object-set-v1`, with the same restore, verify
and `into` steps, but keeps them as a directory of files: its artifact `objects` is declared `directory: true`, and its
capture runs `object_sets.py capture --directory`.

| | `object-set-v1` | `object-set-directory-v1` |
| --- | --- | --- |
| The point holds | One archive, `objects.tar` | One file per object version, `objects/<SHA-256 of key and version>`, and `index.json` |
| An unchanged object at a later point | Read from the bucket again; the seal uploads none of its chunks the newest point holds | Neither read from the bucket nor uploaded: the capture carries the newest point's file |
| A large object | Read twice, first for its SHA-256 | Read once, hashed as it streams |
| `index.json` | First, format 1 | Last, format 2, with each object's SHA-256 |

Before the capture runs, the platform lists the files of the data set's newest point under the directory, with their
sizes and digests, in the file `YOINK_CARRYABLE` names. The capture writes an object whose file is listed with the
object's size as a carry member: a member without bytes that references the listed file. The same version always
makes the same file name, and a version never changes, so a listed file of the same size holds the same bytes. The
capture reads only the metadata of a carried object (HEAD). A step that reads the artifact gets every file of the
directory as one stream, `index.json` first, and the script checks every object against the SHA-256 in the index:
by comparing that SHA-256 with the file's in the listing `YOINK_STDIN_LISTING` names, which the platform checked
against the point's record and checks every byte it hands on against, or by hashing the object where the platform
gives no listing, as a replay does.

Pick `object-set-directory-v1` for a large bucket of which few objects change between points. `object-set-v1` keeps
a point a single file.

## Install

The chart installs the recipe by default ([install the chart](../../docs/how-to/install.md)).

The recipe declares no enrollment policy. Register your buckets as DataSets with `procedureRef` `object-set-v1` or
`object-set-directory-v1`, or
add a [BackupEnrollmentPolicy](../../docs/resources/backupenrollmentpolicy.v1alpha2.md) as the recipe `postgres`
does.

Opt out with `recipes.object-sets.enabled: false`. No other recipe requires it.
[Recipes](../../docs/recipes.md) explains how entries of your values merge over the recipe's and how to copy it.

## Its declaration

The head of the procedure `object-set-v1` and its capture action, abridged from the recipe file:

```yaml
procedureCatalog:
  sharedProcedures:
    object-set-v1:
      subjectTypes:
        - {apiVersion: stores.example.com/v1, kind: Bucket}
      runtimeRef: {kind: ClusterBackupRuntime, name: object-sets}
      targetProfileRef: private-bucket
      captureBindings:
        bucketReader: {from: subjectRef, grantRef: read-object-versions, configRef: s3-environment}
      artifacts:
        # the archive of the bucket's current versions: index.json, then every object (object_sets.py)
        objects: {path: /point/objects.tar}
      # how many objects the restore test wrote and found again in the private store, which verify prints
      restoredCount: {output: verified}
      actions:
        # every current version, read through the bucket's read-only key, four at a time through /work
        capture:
          - bind: bucketReader
            exec: [python3, /procedure/object_sets.py, capture, --workers, "4", --scratch, /work]
            stdout: {artifact: objects}
```

The recipe file declares these entries of `procedureCatalog`:

| Entry | Kind | What it declares |
| --- | --- | --- |
| `object-sets` | [ClusterBackupRuntime](../../docs/resources/clusterbackupruntime.v1alpha2.md) | The Python image by digest with `object_sets.py` at `/procedure`. Every step runs in it |
| `object-store-server` | ClusterBackupRuntime | versitygw's image by digest, the private store's server |
| `read-object-versions` | [ClusterBackupGrant](../../docs/resources/clusterbackupgrant.v1alpha2.md) | The Secret `<bucket>-readonly`, a key that lists, reads and reads versions but cannot change or delete objects. The capture reads with it |
| `bucket-writer` | ClusterBackupGrant | The Secret `<bucket>-writer`, which only the `into` steps get, and only on their target |
| `s3-environment` | [ClusterBindingFormat](../../docs/resources/clusterbindingformat.v1alpha2.md) | Maps a grant's keys to the variables the script reads (`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_REGION`, `AWS_ENDPOINT_URL_S3`, `S3_BUCKET`), so no step names a host or a key |
| `private-s3` | [ClusterRecoveryService](../../docs/resources/clusterrecoveryservice.v1alpha2.md) | versitygw's POSIX gateway on the Restore's request-scoped volume, configured by environment alone, with a key pair generated per Restore, ready once `/health` answers. It sends nothing anywhere, and the target's network policy admits no egress. Its output `bucket` is the binding of a bucket `restore` in it |
| `private-bucket` | [ClusterRecoveryTargetProfile](../../docs/resources/clusterrecoverytargetprofile.v1alpha2.md) | A private, encrypted target with that one service, whose output becomes the binding `targetBucket` of the restore and verify steps |
| `object-set-v1` | [ClusterBackupProcedure](../../docs/resources/clusterbackupprocedure.v1alpha2.md) | The procedure above. `restoredCount` names the verify step's output `verified`, so a restore that wrote nothing says so |
| `object-set-directory-v1` | ClusterBackupProcedure | The [directory variant](#the-directory-variant) of `object-set-v1`: the same steps, the artifact `objects` declared `directory: true` and the capture `capture --directory` |

Both grants take the keys `endpoint`, `region`, `bucket`, `access-key-id` and `secret-access-key`. Each runtime lists
the recovery bundle as a second source, from which an offline replay takes its copy of the image.

Three keys of `object-set-v1`, and of `object-set-directory-v1` alike, let a person restore outside the restore test:

| Key | What it allows |
| --- | --- |
| `into` | Names the kinds of bucket a Restore with `mode: into` may write to |
| `intoBindings` | Names the writer key such a Restore writes with |
| `beside` | A Restore with `mode: beside` creates a new bucket of the subject's kind next to the live one and restores into it with the `into` steps |

## Adapt it to your hosting

The recipe names a placeholder kind of bucket, `stores.example.com/v1 Bucket`, and the Secret suffixes `-readonly` and
`-writer`. Replace them with the kind your hosting provisions buckets as and the names its keys' Secrets have. Lists
replace the recipe's whole, so give each one complete:

```yaml
procedureCatalog:
  sharedProcedures:
    object-set-v1:
      subjectTypes: [{apiVersion: <group>/<version>, kind: <kind>}]
      into: {targetTypes: [{apiVersion: <group>/<version>, kind: <kind>}]}
      # the fields of your kind that place a bucket, which a Restore beside copies
      beside: {store: {copy: [spec.<placement field>]}}
    # the same three keys for the directory variant, if you register buckets with it
    object-set-directory-v1:
      subjectTypes: [{apiVersion: <group>/<version>, kind: <kind>}]
      into: {targetTypes: [{apiVersion: <group>/<version>, kind: <kind>}]}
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

| What | Where |
| --- | --- |
| Keep or move the images' digests, and point their registries at your mirror if you run one | `sharedRuntimes` |
| Size the restore test's sample for your buckets | The restore step's `--sample-objects` and `--sample-bytes`; give the recovery service a volume as large as the sample |
| Size the capture and the steps for your buckets | The capture's `--workers` and the steps' `resources` |
| Capture a part of a bucket | `capture --prefix <prefix>` |

## How it is tested

| Test | What it checks | Runs |
| --- | --- | --- |
| `tests/test_object_sets.py` | The script's unit tests | Always |
| `procedure_test.go` | The recipe file embeds `object_sets.py` unchanged | Always |
| `procedure_test.go` | The steps of `object-set-v1` in their runtimes' images against S3 stores in containers | With `YOINK_PROCEDURE_IMAGES=1` |

```shell
pytest tests/test_object_sets.py
YOINK_PROCEDURE_IMAGES=1 go test -count=1 -v ./procedures/object-sets/
```

The test with images needs a container engine (docker or podman). After you change the script, copy it into the
recipe file too.
