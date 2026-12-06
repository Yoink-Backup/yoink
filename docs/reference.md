# Reference

## Overview

This page is the reference of the program's commands, components and formats, one section per part. For what
the parts are and how they fit, read [Concepts](concepts.md) first; for day-to-day tasks, [Operations](operations.md).

## The backups' repository

The backup platform writes every backup into a repository: a bucket of one region and one retention
class, locked in compliance mode, which is also its catalog (`internal/repository`):

```text
<cluster>/<namespace>/<data set>/backups/<yyyy>/<mm>/<dd>/<run>/data/<nnnnn>.age   the payload in parts of at most 32 MiB
<cluster>/<namespace>/<data set>/backups/<yyyy>/<mm>/<dd>/<run>/manifest.json     written last: what the backup is
<cluster>/<namespace>/<data set>/records/<drill|restore>/<yyyy>/<mm>/<dd>/<run>.json   a restore's record of an earlier version; none is written any more
<cluster>/<namespace>/<data set>/objects/<id>/<nnnnn>.age                          in the objects repository: chunks and object set objects
<cluster>/<namespace>/<data set>/objects/<id>/record.age                           an object set object's record, written after its last part
```

A run is named after its start in UTC (`20261124t101500z`). A backup counts once its manifest exists; nothing is ever
overwritten or deleted. Each part is an [age](https://age-encryption.org/v1) file of its own, encrypted before it leaves
the data's namespace to two recipients: the trust zone's escrow key, whose private half lies only in the hosting's
escrow, and
the namespace's key, which the broker derives from the cluster's restore master with HKDF-SHA-256 and which the
scheduled restore tests use. The manifest holds no data and no secret: the data set, the run, the tier and schedule, the
engine's and tool's versions, the recipients, and each part's size and SHA-256 with the plaintext's.

### Chunks and compression

A procedure point's payload is a tar of its frozen catalog, its object sets' indexes, its chunk index `chunks.json` and
the steps' evidence; it holds no file's bytes. The seal cuts every file of the point into chunks by their content and
stores each chunk as one object `objects/<id>/00000.age` of the data set's place in the objects repository: compressed,
then encrypted to the point's recipients, under a random ID. The chunk index names every chunk once (its size and
SHA-256 as captured, its compression, its stored copy's size, SHA-256, ID, version and write time) and each file's
chunks in order. The manifest vouches for the index (check `chunks`), lists the chunks' IDs among its `references`,
which the copier copies to every other site before the manifest and the reader counts, and records `compression`,
`chunkCount`, `chunksStored`, `chunkBytes` (the distinct chunks' bytes) and `storedBytes` (the bytes the seal stored,
after compression). A fetch, a restore test and `--offline restore` read each chunk by its version, check its stored
copy, decompress it, check it and every file against the index, and hand over the files as before; a restore test
reads every chunk. `--offline restore` of a chunked point needs the region's objects repository beside its
backups (`--object-bucket <region>/<bucket>`) and writes the tar with the files as `point/<path>`, as an earlier
point's. Points sealed before chunking hold their files in the tar and restore as they did.

| Part | Choice | Why |
| --- | --- | --- |
| Chunker | FastCDC: a gear hash with normalized chunking | Finds the chunks after an insertion or deletion again, several times faster than a Rabin fingerprint |
| Chunk sizes | at least 512 KiB, on average 1 MiB, at most 8 MiB | Each chunk costs one write, one age header and one index entry; 1 MiB keeps that near 0.05 % while a changed row still costs about one chunk |
| Gear table | derived per namespace from the restore master (HKDF-SHA-256) | The stored sizes do not reveal a known file by its chunk boundaries; a restore needs no such key |
| Compression | per chunk, before encryption: `zstd` at a level, or `none` | A chunk that compresses to no fewer bytes is stored as it is |

A seal stores only the chunks its data set's newest point lacks. It references a chunk of that point only while the
stored copy is reusable at the run's start (written at most `ReuseDays` less a day before it, as an object set's
object), so the objects repository's lock outlasts the run's retention and no key needs a right to extend a lock.
Extending locks instead would save the copy a seal stores again once per reuse window, but it needs a retention right
(`PutObjectRetention`) that can lock any object for any time, in compliance mode beyond anyone's reach, at every site.
Chunks are never shared between data sets: another data set's points may be encrypted to another namespace's key, and
the broker grants a fetch only the objects of its own data set's points.

The compression comes from the custom resources, the same for every procedure:

| Field | Set by | Meaning |
| --- | --- | --- |
| `BackupTier.spec.compression.default` | platform admin | The compression of the tier's DataSets that choose none |
| `BackupTier.spec.compression.algorithms` | platform admin | The algorithms a procedure or DataSet may choose (`zstd`, `none`); the default's alone when unset |
| `BackupTier.spec.compression.minLevel`, `maxLevel` | platform admin | The zstd levels they may choose; 1 to 22 when unset |
| `BackupProcedure.spec.compression` | procedure author | The compression of the procedure's DataSets, such as `none` for media that is compressed already |
| `DataSet.spec.compression` | app operator | This DataSet's compression, over the procedure's |

The DataSet's choice wins over the procedure's, which wins over the tier's default; without a tier `compression` the
default is `zstd` at level 3. A choice of an algorithm the tier does not allow takes the tier's default, a level outside
its range the nearest level within it. The program's zstd encoder offers four strengths and maps each zstd level to
the nearest: 1 and 2, 3 to 5, 6 to 9, and 10 and above.

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupTier
metadata:
  name: <tier>
spec:
  captureEvery: 6h
  planRef: <plan>
  retentionRef: <retention>
  restoreTests: [...]
  compression:
    default: {algorithm: zstd, level: 3}
    algorithms: [zstd, none]
    minLevel: 1
    maxLevel: 9   # higher levels cost seal CPU for little gain on dumps
```

## Store backends

Every repository is one bucket (or container) of a write-once object storage, its `BackupStore`, which names the driver
that reaches it in `spec.backend.driver`. The broker, the copier, the reader, the drills and the archive API's catalog
use only the drivers' common interface (`internal/store`), so the copies of one plan may lie on backends of different
kinds: the capture copy on S3 and an off-site copy on Azure Blob or Google Cloud Storage, for example. The copier copies between any two drivers,
streaming, with its bounded object workers.

The platform asks five things of a backend, which each driver declares as its capabilities:

| Capability | Why | `s3` | `azureBlob` | `gcs` |
| --- | --- | --- | --- | --- |
| A compliance lock from each write | No key in a cluster can delete or shorten a backup | Object Lock, the bucket's default retention in mode `COMPLIANCE` | Version-level immutability, the container's locked default policy (`locked` is compliance) | Object Retention Lock in mode `COMPLIANCE`, which every write (and every grant) sets for the store's days |
| Grants: one operation on one object for someone without a key | The seal and fetch Jobs never hold a key | Presigned requests (SigV4), at most 7 days | User delegation SAS (service SAS with an account key), at most 7 days | V4 signed URLs (HMAC), at most 7 days |
| A create that fails when the object exists, in a grant too | Nothing is ever replaced | `If-None-Match: *`, signed into the grant | The grant's only permission is create (`c`), which cannot overwrite; `If-None-Match: *` besides | `x-goog-if-generation-match: 0`, signed into the grant |
| A checksum the backend verifies on upload | A part arrives as sealed | `x-amz-checksum-sha256` | `Content-MD5` (Azure verifies no SHA-256) | `x-goog-hash: md5=` (no SHA-256 either) |
| Versions | A restore reads an object part by its version | Bucket versioning, which Object Lock requires | Blob versioning, which version-level immutability requires | Generations, with Object Versioning on |
| Largest object of one write | Parts are at most 32 MiB | 5 GiB | 5000 MiB | 5 TiB |
| The copier's streamed copy | An object moves without being held | Streamed under the source's SHA-256, which the store verifies | Block by block, each under its MD5, committed once the whole matches the SHA-256 | A resumable upload in chunks of 8 MiB, its last chunk sent once the whole matches the SHA-256, with the whole's MD5 |

A BackupStore's `immutability.mechanism` must be its driver's (`s3ObjectLock`, `azureVersionImmutability`,
`gcsObjectRetention`), only the
`s3` driver takes a `region` and an `addressing`, and only `azureBlob` takes `credential: accountKey`: the API server
refuses any other combination. A driver that lacked one of the five would fail every tier whose plan names its stores.

!!! note
    The drivers' tests run against emulators where a trustworthy one exists (Azurite for Azure Blob), which prove the
    requests, the grants' signatures and the conditional creates, but enforce no retention lock and, for Azurite, keep
    no versions. No emulator serves Google Cloud Storage's XML API with V4 signatures, preconditions, hashes and Object
    Retention Lock, so the `gcs` driver's tests run against a stand-in written from Google's documentation
    (`internal/gcs/gcstest`), which proves the driver against that reading of it, not against the service. The reader
    checks the lock of every object on the real backend, so a lock that does not hold shows in
    `yoink_object_lock_wrong`. A driver's status becomes **Verified** with a passing run of the same proofs against
    the service itself, locks and refused deletes included ([real-service CI](real-service-ci.md)); until the
    project's accounts for that run exist, `azureBlob` stands on Azurite and `gcs` on the stand-in.

### A tier across three backends

One tier's copies may lie on three kinds of backends: here the capture copy on S3 at the cluster's site, and copies
of it on Azure Blob and Google Cloud Storage, each in a failure domain of its own. Each site holds the store classes the
platform needs at a copy's site: the points, the objects that points reference and the restore tests' records. The
other two sites' stores look alike, with their own buckets.

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupStore
metadata: {name: points-s3}
spec:
  backend: {driver: s3, endpoint: "https://s3.region-a.example.com", region: region-a, addressing: path, provisionedBucketRef: yoink-points-a}
  access: {writerBindingRef: yoink-writer, verifierBindingRef: yoink-reader, restoreBindingRef: yoink-restore}
  immutability: {mechanism: s3ObjectLock, versioning: Enabled, mode: COMPLIANCE, bucketDefault: {days: 30}, legalHold: "OFF", verify: EveryObjectVersion}
  disposal: {authority: providerLifecycle, afterLockExpiry: true}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupStore
metadata: {name: points-azure}
spec:
  # a container of the storage account, reached with a client identity scoped to it (credential: identity, the default)
  backend: {driver: azureBlob, endpoint: "https://account-b.blob.example.com", provisionedBucketRef: yoink-points-b}
  access: {writerBindingRef: yoink-copier, verifierBindingRef: yoink-reader, restoreBindingRef: yoink-restore}
  immutability: {mechanism: azureVersionImmutability, versioning: Enabled, mode: COMPLIANCE, bucketDefault: {days: 30}, legalHold: "OFF", verify: EveryObjectVersion}
  disposal: {authority: providerLifecycle, afterLockExpiry: true}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupStore
metadata: {name: points-gcs}
spec:
  # a bucket created with object retention enabled, reached with a service account's HMAC key
  backend: {driver: gcs, endpoint: "https://storage.example.com", provisionedBucketRef: yoink-points-c}
  access: {writerBindingRef: yoink-copier, verifierBindingRef: yoink-reader, restoreBindingRef: yoink-restore}
  immutability: {mechanism: gcsObjectRetention, versioning: Enabled, mode: COMPLIANCE, bucketDefault: {days: 30}, legalHold: "OFF", verify: EveryObjectVersion}
  disposal: {authority: providerLifecycle, afterLockExpiry: true}
---
# objects-s3, records-s3, objects-azure, records-azure, objects-gcs and records-gcs alike, with 60 and 730 days
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupSite
metadata: {name: site-s3}
spec: {failureDomain: region-a, access: online, stores: {points: points-s3, objects: objects-s3, records: records-s3}}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupSite
metadata: {name: site-azure}
spec: {failureDomain: region-b, access: online, stores: {points: points-azure, objects: objects-azure, records: records-azure}}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupSite
metadata: {name: site-gcs}
spec: {failureDomain: region-c, access: online, stores: {points: points-gcs, objects: objects-gcs, records: records-gcs}}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupPlan
metadata: {name: three-backends}
spec:
  copies:
    - {name: primary, siteRef: site-s3, storeClass: points, from: [capture]}
    - {name: azure, siteRef: site-azure, storeClass: points, from: [primary]}
    - {name: gcs, siteRef: site-gcs, storeClass: points, from: [primary, azure]}
  recordCopies:
    - {siteRef: site-s3, storeClass: records}
    - {siteRef: site-azure, storeClass: records}
    - {siteRef: site-gcs, storeClass: records}
  requiredIndependentDomains: 3
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupTier
metadata: {name: three-backends}
spec:
  captureEvery: 24h
  planRef: three-backends
  retentionRef: rolling-30d # keeps primary, azure and gcs at most 30 days, within the stores' locks
  restoreTests: [{every: 168h, select: [latest], copies: onlineOnly}]
```

The broker writes the capture copy through grants of the S3 store, the copier copies each point from it to the Azure
container and the Google Cloud Storage bucket (the third from the second when the first is unreachable), and a restore
reads whichever copy it names. The capture site's driver is the broker's (`--driver`), so a plan whose capture copy
lies on Azure or Google Cloud Storage works alike. `internal/e2e` runs this path against VersityGW, Azurite and the
Google Cloud Storage stand-in: a point sealed through grants into the S3 store, copied to both, and fetched through
grants from each copy, restores what was sealed.

### S3-compatible backends

The `s3` driver needs Object Lock in compliance mode, `If-None-Match: *` on PUT in presigned requests and
`x-amz-checksum-sha256`. What the backends' own documentation says of them:

| Backend | Compliance mode | Conditional create | SHA-256 checksum | Status |
| --- | --- | --- | --- | --- |
| AWS S3 | Yes | Yes | Yes | Verified |
| MinIO | Yes | Yes | Yes | Verified |
| VersityGW | Yes | Yes | Yes | Verified (the shipped recovery service's object store) |
| Ceph RGW | Yes | Not documented for PutObject | Yes, with fixes that depend on the version | Unverified |
| SeaweedFS | Claimed, set at bucket creation only | Not documented | Not documented | Unverified |
| Backblaze B2 | Yes | Reported as refused | Reported as refused | Unverified |
| Wasabi | Yes, set at bucket creation only | Not documented | Not documented | Unverified |
| NetApp StorageGRID | Yes | Depends on its configuration (501 or ignored) | Yes | Unverified |
| Dell ECS | Not documented here | Not documented | Not documented | Unverified |
| Garage | No Object Lock, no versioning | | | Not usable |

!!! warning
    A backend that ignores `If-None-Match` lets a grant's holder replace an object it was granted, and one that ignores
    the checksum takes a corrupted part. Before you place copies on an unverified backend, test those two requests and
    its lock against it. The chart warns (it does not refuse) when a BackupStore of the `s3` driver names an endpoint
    below a host of `storageCatalog.unverifiedBackends` (by default Backblaze B2's and Wasabi's); add the hosts of your
    own unverified installations, such as a Ceph RGW or a StorageGRID, which no endpoint gives away.

### Keys of each driver

Each identity's `--key-dir` holds one directory per site (see "The copier and the age reader"). The files depend on the
site's driver:

| Driver | Files | What the key is |
| --- | --- | --- |
| `s3` | `access_key`, `secret_key` | An access key whose policy grants the actions of "Storage permissions" on the site's buckets |
| `azureBlob` (`credential: identity`, the default) | `tenant_id`, `client_id` and `client_secret` or `federated_token` | An Entra ID service principal or a workload identity (its projected token, read at each use), with a role scoped to the site's containers |
| `azureBlob` (`credential: accountKey`) | `access_key` (the account's name), `secret_key` (its key) | The storage account's key: the weaker option, see below |
| `gcs` | `access_key` (the HMAC key's ID), `secret_key` (its secret) | An HMAC key of a service account whose IAM role is granted on the site's bucket only |

The `azureBlob` driver signs its requests with a bearer token of the identity and its grants with a user delegation
key, which it asks for with `generateUserDelegationKey` and keeps for up to seven days. A user delegation SAS acts with
at most the identity's own rights, so give each identity a custom role scoped to the site's containers with only these
data actions:

| Identity | Data actions on the site's containers |
| --- | --- |
| The broker | `blobs/read`, `blobs/add/action`, `blobs/write`, and `generateUserDelegationKey/action` on the account |
| The copier | `blobs/read` on the containers it reads from, `blobs/add/action` and `blobs/write` on the copies' containers |
| The age reader, the catalog, the restore identity | `blobs/read` (versions included) |

None of them has `blobs/delete` on a repository, `immutableStorage/runAsSuperUser` or any action on the container or its immutability
policy. A locked policy cannot be shortened or removed by anyone, these identities included, and a container that holds
a locked version cannot be deleted. An account key, by contrast, controls the whole account: whoever holds it can
create containers, change their settings and delete everything the lock does not yet hold. Use `credential:
accountKey` only where the hosting cannot issue identities.

The `gcs` driver reaches its bucket through the XML API with an HMAC key of a service account, one per identity, each
granted a custom role on the site's bucket alone (an IAM condition or a bucket-level binding), never on the project:

| Identity | Permissions on the site's bucket |
| --- | --- |
| The broker | `storage.objects.create`, `storage.objects.get`, `storage.objects.list` |
| The copier | `storage.objects.get` and `storage.objects.list` where a copy reads from, `storage.objects.create` and `storage.objects.list` on the copies' buckets |
| The age reader, the catalog, the restore identity | `storage.objects.get`, `storage.objects.list` |

None of them has `storage.objects.delete` on a repository, `storage.objects.setRetention`, `storage.objects.overrideUnlockedRetention`
or any `storage.buckets.*` permission. A `COMPLIANCE` retention can be extended but neither shortened nor removed by
anyone. Create the bucket with object retention enabled (only its creation can) and Object Versioning on; a locked
bucket retention policy of the store's days besides is a floor that holds even an object written without a lock.

## Storage permissions

A hosting gives each of the platform's identities its own key and grants it only these actions on its buckets (S3
action names; "Store backends" maps them to Azure's). No key may delete a backup or change its retention: no `DeleteObject`, `DeleteObjectVersion`,
`PutObjectRetention` or `PutBucketPolicy` on a repository, whose locks keep every object. Every identity that reads a
repository reads stored versions too, since the objects repository's parts are read by their version ID.

| Identity | Buckets | Actions |
| --- | --- | --- |
| The broker (the cluster's writer) | the in-region repositories, the objects repository included | `PutObject`, `GetObject`, `GetObjectVersion`, `ListBucket` |
| The copier | the repositories a copy reads from (earlier copies' sites) | `GetObject`, `GetObjectVersion`, `ListBucket` |
| The copier | every copy's bucket at its site | `PutObject`, `ListBucket` |
| The age reader | every repository it measures, in each region | `GetObject`, `GetObjectVersion`, `ListBucket` |
| The catalog (`yoink api`'s RecoveryPoints) | every repository, in each region | `GetObject`, `GetObjectVersion`, `ListBucket` |
| The restore identity (`--offline restore`) | every repository, in each region | `GetObject`, `GetObjectVersion`, `ListBucket` |
| The archive API (`yoink api`'s StepLogs) | the cluster's log bucket only, on any driver (Azure `blobs/read`, `blobs/write`, `blobs/delete`; Google Cloud Storage `storage.objects.create`, `get`, `list`, `delete`) | `PutObject`, `GetObject`, `ListBucket`, `DeleteObject` |

The broker's presigned requests act with the broker's key, so a seal's upload and a fetch's read of an object part
need the broker's actions above: a fetch without `GetObjectVersion` on the objects repository fails its materialize
step with `object storage answered 403`. A capture step's own binding (a procedure's source) is the data set's and
is granted by its store, not by the platform.

## The broker and the workers

In a cluster the platform's steps hold no provider key (`internal/broker`, `internal/worker`). The coordinator's seal
Job runs `yoink worker seal` in the data's namespace as the ServiceAccount `yoink-seal`, its fetch Job `yoink
worker fetch` as `yoink-fetch`, each with a projected token of the audience `backup-broker`. The broker, the one holder
of the cluster's writer key, checks the token with the API server (TokenReview): the namespace comes from the token, and
only those two accounts count. It keeps a token's review, a seal's verdict on its run and a fetch's on its point for 30
seconds (a refusal not at all), so a seal or a restore test that asks for many grants does not ask the API server for
each. It answers:

| Request | Answer |
| --- | --- |
| `POST /v1/begin` | for a seal of a `Backup` that finished its capture: the run's ID, the recipients (the escrow key and the namespace's), the part size and the namespace's chunker and object keys |
| `POST /v1/upload` | for a seal: one presigned PUT of a part or the manifest under the data set's place in the in-region repository (an object part of the point's object sets in the objects repository), signing `x-amz-checksum-sha256` and `If-None-Match: *`, never `Content-MD5`; only for a run of the last day |
| `POST /v1/uploads` | for a seal: the same grants for up to 64 objects of the run in one request, which the seal asks for its chunks and its object sets' parts and records a batch at a time |
| `POST /v1/stored` | for a seal of its current run: for up to 64 derived object IDs, each one's record in the objects repository, or whether its first part exists without one, and the namespace's key, which opens the records |
| `POST /v1/written` | for a seal of its current run: whether an object it uploaded exists with the given size and SHA-256 (the backend's stored checksum, or the object read back), and its version: a create-only upload that answered 412 after an attempt whose answer was lost, which then counts as written |
| `POST /v1/read` | for a seal its data set's newest point, whose chunks and object sets it may reuse; for a fetch the point an open `Restore` names: the manifest, a presigned GET per part and the namespace's key |
| `POST /v1/objects` | for a fetch: a presigned GET per part of the chunks and objects the point its open `Restore` names references, in the objects repository (`--object-bucket`), by version, and the namespace's key |

The broker signs nothing for the second region. The seal encrypts each part of the point before it leaves the namespace,
uploads it and writes the manifest last. An upload that object storage answers 408, 429 or 5xx, or whose connection is
lost, is sent again after a growing pause (six attempts); a 412 to such a retry counts as written only if
`POST /v1/written` finds the object with the body's size and SHA-256. No tool's output is printed or recorded, since it may quote data.
`yoink install <path>` copies the program into a volume, so a step's tool image runs it.

### Restore from another cluster's backups

A cluster that succeeds another in a switchover restores the other cluster's points into its own stores through a
`ClusterBackupImport`: a person creates it, with their own identity, for at most a day. It names the other cluster's
repositories, two Secrets of the platform's namespace (a reader credential for those repositories, issued for this
import, and the decryption keys of the mapped namespaces only) and each pair of the other cluster's data set and this
cluster's data set it serves:

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupImport
metadata: {name: <switchover ID>}
spec:
  sourceCluster: <other cluster>
  repositories:
    - {site: <site>, bucket: <region>/<bucket>, objectBucket: <region>/<bucket>, endpoint: https://<s3 endpoint>}
  credentialsRef: {name: <secret with access_key and secret_key>}
  keysRef: {name: <secret: one key per other cluster's namespace, its age identity>}
  dataSets:
    - {from: <namespace>/<data set>, to: <namespace>/<data set>}
  expires: <time, at most a day after the import is created>
```

A `Restore` in mode `into` names the import instead of a target, and restores the other cluster's point into its
DataSet's own store, which must exist, be empty and be of a kind the procedure restores into (`spec.into`):

```yaml
spec:
  mode: into
  dataSetRef: {name: <data set>}
  reason: <why>
  import: {name: <switchover ID>, dataSet: <other cluster's namespace>/<data set>, point: sha256:<hex>}
```

The webhook admits it only from a person who may update the store and may `use` the import (the verb `use` on its
`clusterbackupimports` object), for a pair the import lists, while it has not expired; it stamps the DataSet's own store
as the target. No final point is taken. The coordinator reads the point's catalog through the import, checks that it is
the listed data set's of the other cluster, and runs its frozen into steps for this cluster's data set (the catalog's
DataSet becomes the Restore's, its declarations move to the Restore's namespace). The broker serves the Restore's fetch
Job from the import's repositories, the first that holds the point, exactly as it serves its own points: presigned
reads signed with the import's reader credential, never its writer key, and the namespace's key from the import. It
keeps no verdict on an import, so it refuses a read at once after the import expired, for a pair it does not list and
once the import is gone. `--import-namespace` names the namespace of the imports' Secrets (the chart passes its own);
the broker's Role there reads Secrets. The coordinator sets each import's condition `Ready` (`Serving`, or `False`
with `Expired` or `Invalid`); the switchover that made an import deletes it and its Secrets.

## The copier and the age reader

The broker names its in-region repositories' backend by `--driver` (default `s3`), `--endpoint <base URL>` and
`--region` (the capture site, whose directory of `--key-dir` holds its key, and for `s3` the region it signs for), with
`--path-style` for an `s3` store addressed by path and `--account-key` for an `azureBlob` store with an account key;
the copier and the age reader take each store's driver, endpoint, region and addressing from its `BackupStore`. The
archive API reads a site's repositories by `--driver <site>=<driver>` and `--account-key <site>` at the endpoint of the
site's region, and its log bucket, which may lie on any driver, at `--log-site` (default: `--region`).

The copier and the age reader follow the administrator's placement (`internal/placement`), which they read
from the API server on every pass, so a changed plan needs no restart: each `BackupTier` names a `BackupPlan`, whose
copies each name a `BackupSite` and a store class, which the site maps to a `BackupStore`, a bucket with its lock. A
plan's one copy that reads from `capture` lies at the cluster's capture site, where the worker writes it; every other
copy reads from earlier copies of the plan. A plan the runtime cannot follow (a missing site or store, no objects store
at a copy's site, a retention longer than a store's lock) fails only the tiers that name it. The chart renders the
cluster's part in `platform.json` (`internal/config`): the `cluster`, the `captureSite`, the `defaultTier` (for a point
whose tier is gone), the `objectsClass` (the store class of the objects that points reference) and the copier's `copyBudgetSeconds`; a
key it does not know fails the load. Their ServiceAccounts need `get` and `list` on `backuptiers`, `backupplans`, `backupsites`,
`backupstores` and `retentionstrategies`. `yoink copier --check-placement <manifests>` reads the placement from a
file of the cluster's rendered manifests instead, prints the work it plans per site and writes nothing; it fails when a
plan cannot be followed.

`yoink copier` (`internal/copier`, a CronJob) writes every copy of a point that its tier's plan names beyond the
capture copy, unchanged, with its own key of the copy's site, its checksum and `If-None-Match: *`. It routes a point by
the tier its manifest names (without case; a tier that is gone takes the cluster's default tier and counts as
unplanned), and reads it from the first of the copy's sources that holds it complete. It sends no lock headers: the
copy's bucket locks it with its default COMPLIANCE retention from the copier's write, and the reader checks that lock as
at the capture site. A point is copied only once its manifest is at a source: its parts first, then, for shared bucket
objects, every part of each object it references into the copy's site's objects store, then its manifest: the manifest
gives the encrypted part count for each opaque object ID. It checks and changes no lock: a copy's lock starts with the
copier's write, so it never ends before its source's, and a run references only copies within the reuse window, which the
objects store's 60 days outlast by the run's retention. An older manifest that names only IDs can use counts from
another source manifest of the same DataSet that reuses those IDs. Without a recorded count the replica stays pending:
a listing alone cannot distinguish a complete object from one that lost its final part. Published historical points remain
readable through their encrypted indexes. It never deletes or replaces an object: a write that finds its key taken
(412, such as by a pass that ended at its deadline) checks the object in the bucket's listing, counts it as written when
it has the same size and MD5 (its ETag) and fails naming both checksums when it holds other bytes. A copy that fails holds back only the
copies that read from it alone. The records at the capture site go to every record copy of the plans. A copy added to a
plan gets every point its sources still hold; a copy removed is no longer written, and what it holds expires under its
locks. Each pass logs, per plan copy and site, how many points it copied, found present, left waiting, failed and
deferred, and how many seconds it took.

A pass streams `--copy-workers` stored objects at once into their copies (chart `copier.copyWorkers`, default 32): a
copy holds no object whole but sends it as it reads it, under the SHA-256 its source stored it with, or one it reads the object once more for when the source
keeps none, which the second store verifies. A single stream between regions moves a few MB/s, so many at once fill the
link. The pass starts work only for `--budget` (chart `copier.passSeconds`, below the Job's hour). Each part
of the pass (each plan copy and the records) gets an equal share of the time left
when it starts, so a backlog in one does not keep the others from their copies; while time is left, the pass goes
round the parts that deferred work again, each with a share of what is left, so the time a part did not need goes to
the backlogs. What a part does not start counts as deferred, not failed, and the next pass takes it.

The copier only copies points. A bucket of another writer, such as a log archive or a search engine's snapshot
repository, is backed up like every store: as a DataSet whose procedure captures it, with restore tests of its own.
`--offline restore` still restores the points the copier of earlier versions made of such buckets: an archive bucket's
(kind `archive-bucket`) as its tar, each entry one version with its source version ID in the PAX record
`YOINK.source-version`, counted against its manifest (`--verify-only` counts without writing), and a snapshot
repository's (kind `snapshot-repository`) as its files, like a bucket point.

`yoink reader` (`internal/reader`) serves, from the stored backups, `yoink_newest_timestamp_seconds` and
`yoink_interval_seconds` per data set and location (the site), and checks the lock of every new object of every
store of the plans with a HEAD: COMPLIANCE mode, retained until its write plus its store's days within `--tolerance`, and no legal
hold. `yoink_object_lock_wrong{dataset, location, kind}` counts the objects whose lock is `shorter`, `longer`, of
another `mode`, or under a `legal_hold`; no series names an object key.

It serves each data set's newest finished restore test (`type="drill"`: a scheduled one or a person's drill), restore a
person asked for (`type="restore"`: a separate copy or an `into`) and replacement check (`type="replacement"`, a
drill of an older point with the procedure that replaces its frozen one, which never counts as the data set's
restore test) from the [restore's record](#restore-records), as the coordinator
keeps it in the DataSet's `status.restores`, with the `tier` the record names: whether it passed
(`yoink_restore_passed`, 1 or 0), when it ended (`yoink_restore_timestamp_seconds`), how long it took from its
request to its end (`yoink_restore_seconds`) and how old the restored data was at the request, from the point's time
(`yoink_restore_data_age_seconds`: the data a restore at that moment loses). The series carry `dataset`, `type` and
`tier` and no `location`: the journal is the cluster's. The coordinator writes the record before the Restore reports
its end, so the series follow at the reader's next poll; a restore whose record knows no duration or data age, as one
that failed before it found its point, has no series of that. `yoink_restore_test_interval_seconds{dataset, tier}` is how
often a data set's restore test is due: the cadence of the tier rule the scheduler runs for it, from the DataSet's
`status.nextRestoreTest` (of rules due at the same time, the more frequent one's); a data set no rule tests has
none. The chart's rules alert on a restore test that failed or stopped arriving
([operations](operations.md#watch-runs)). The records earlier versions wrote into the records'
repository serve no series: nothing writes them any more, so the newest one would stand for the newest restore test
for good. The reader still checks their locks.

On each poll the reader checks the current listing for each candidate
manifest's payload keys and ciphertext lengths, and for every counted shared-object part. It reports the newest
point with all those parts present at that site. The latest published candidate has its own location status of
`Visible`, `MissingParts` or `Unverified` (`yoink_latest_point_visible` is 1, 0 or -1). A missing current
part can still exist as a retained version. An older bucket manifest can use counts from another currently listed manifest of the same DataSet at that site.
An unknown count leaves the candidate unverified. A malformed or inaccessible manifest leaves older runs eligible for inspection. During a store outage the reader
rechecks the last confirmed candidate against the current listing and its cached manifest before reporting it.
A complete listing establishes presence. A restore test decrypts the point and checks the recovered data. Both find the
stores through the placement. For each data set the reader also serves the sites the plan of its tier keeps copies at
(`yoink_copy_planned{dataset, location}`), how much later than its capture a point may reach each
(`yoink_copy_delay_budget_seconds`: the copier writes after capture there times `copyBudgetSeconds` of
platform.json), and how many failure domains hold a complete copy of its newest point (`yoink_point_domains`) against
how many the plan requires (`yoink_required_domains`): an alert compares them without naming a site.

### Observed data sets

The reader also observes the External data sets that name a source (`spec.source`), which it finds by listing the
DataSets (ClusterRole `yoink-reader`). Use one where something else writes on a schedule and you want its age
judged like a backup's, such as a log archive's ingest. An observed data set has no procedure, so nothing of it is
tested or restored, and it is no copy of any plan.

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: DataSet
metadata:
  name: <name>
  namespace: <namespace>
spec:
  points: External
  source:
    objectPrefix:
      siteRef: <site>                   # the BackupSite whose reader key lists the bucket; the series' location
      backend:                          # as a BackupStore's backend, with the bucket's own name
        driver: s3
        endpoint: https://s3.<region>.example.com
        region: <region>
        bucket: <bucket>
      prefix: "events/%Y/%m/%d/"        # %Y, %m, %d and %H are the current time's parts in UTC, %% a percent sign
      expectedEvery: 30m                # the interval the age is judged against
```

On every poll the reader lists the prefix of the current time and takes the newest object's write time. Where that
prefix holds no object, it lists the one of the period before (the hour, day, month or year before, by the finest
part the prefix names), so the age does not turn unknown at a period's start. It serves
`yoink_newest_timestamp_seconds` and `yoink_interval_seconds` (`expectedEvery`) with the labels `dataset`
(`<namespace>/<name>`) and `location` (the site), and none of the plans' series. A data set without any object has an
interval and no age.

The reader lists with its own key of `siteRef` (`--key-dir`), never with a Secret of the data set's namespace, so
the bucket's owner must admit that key for listing the prefix; the reader reads no object. A listing that fails keeps
the age the last one found.

The reader writes nothing. The coordinator records what it found in the DataSet's `status.external`: where the points
lie (`resource.location`), when the newest was made (`newest`), when the prefix was last listed with success
(`lastListed`) and why the newest listing failed (`listError`).

From the same listings the reader measures what each repository holds of each data set, by `dataset`, `location` (the
site) and `repository` (the `BackupStore`'s name); no series names a point:

| Metric | Meaning |
| --- | --- |
| `yoink_stored_bytes` | Every object of the data set in the repository, as stored (compressed and encrypted): its points' parts and manifests, the objects they reference, its records. Objects of runs that never sealed count too, since they stay locked |
| `yoink_logical_bytes` | What the data set's newest complete point in the repository captured, before compression and encryption; only for a repository that holds points |
| `yoink_projected_stored_bytes` | The stored bytes expected once as much expires as is written |
| `yoink_stored_bytes_measured_timestamp_seconds` | When the repository was last listed (by `location` and `repository`). A repository that cannot be listed keeps its last sizes and this time |

The projection rests on the repositories' own rule: every object stays for its repository's lock and is disposed of
after it. A data set whose oldest object in a repository is as old as the lock holds what it will keep holding, so its
projection is its stored size. A younger one keeps growing until its oldest objects expire: the projection adds its
recent growth (what was written in the last 7 days, without the data set's first day, which is its first full copy)
for the days left.

An objects repository also stores unchanged data again: a point references a stored chunk or object only while it was
written within the reuse window (30 days), so everything the newest point references is stored once more per window
and, at the steady state, lies there as many times as the lock holds windows (twice with 60 days). A data set younger
than the window holds it once, so its projection adds the rounds still to come. After a round the last 7 days may hold
the round itself, which is no growth: the rate is then what the data set wrote in its whole life after its first day,
less the rounds it has stored.

!!! note
    The projection is an estimate. It takes what the newest point references for what each round stores, counts a
    round once the reuse window has passed, and does not foresee a change of the data's own size or of its tier.

The findings the reader serves
at `/v1/findings` carry the same sizes per data set, site and repository.

Every identity's `--key-dir` (and `yoink api`'s `--catalog-key-dir`) holds one directory per site, named after the site,
each with the files `access_key` and `secret_key`: a directory per site of the plans (`<key-dir>/site-a/`,
`<key-dir>/site-b/`; the broker's writer only its `--site`'s, the capture site; the archive API's catalog one per site of
its `--points`, whose region `--site <site>=<region>` names), while `--log-key-dir` holds the log bucket's key in the
directory of its `--log-site`. The hosting composes each site's key as its object storage needs it,
and the program uses it as it is, read at every use, so a rotated key needs no restart. A Kubernetes Secret mounted with
`items` (`path: site-a/access_key`) gives that layout.

With your kubeconfig, `yoink backup|test <namespace>/<data set> --cluster <cluster>` starts a backup or a restore
test now, as a `Backup` or a drill `Restore` made with your sign-in.

Use `yoink status --cluster <cluster>` for a JSON inventory of registered DataSets and retained Restore requests. It reads with the permission to list those two resources. A procedure-bound DataSet shows its subject, inputs, procedure and current enrollment state. A registered procedure still needs a verified backup and restore test before it can report recovery coverage.

Operators with a namespace Role can enter that namespace on the web status page, request `/api/v1/status?namespace=payments`, pass `{"namespace":"payments"}` to the MCP tool `backup_status`, or run `yoink status --cluster <cluster> --namespace payments`. These requests list only DataSets and Restores in that namespace with the caller's identity.


### Held namespaces

A namespace labelled `yoink-backup.org/hold` (any value) is held: the scheduler starts no Backup and no restore
test of its DataSets and records why in `status.refusedBackup` or `status.refusedRestoreTest` (class `NamespaceHeld`),
with the namespace's annotation of the same key as the message. Set it wherever something else holds the namespace's
writers, such as a restore whose data step has not restored their stores yet, so that no run's Pods meet that hold and
fail. Scheduled runs start again with the next slot once the label is gone; a person's Backup or Restore is not held.
The namespaces of a switchover's restore hold (the chart's `switchover.holdNamespaces`, listed in the ConfigMap
`yoink-restore-hold` of the platform's namespace) are held the same way without a label, until the release takes them
off the list.

### The subject's readiness

Only the first backup of a data set waits, and only for its own subject and the objects its DataSet names in
`spec.readinessRefs`:

1. A scheduled Backup of a data set whose subject has never been Ready does not start. Its `status.reason` is
   `SubjectNotReady` while its phase is still unset, its `status.message` names the subject and why it is not Ready,
   and an Event `BackupWaitsForSubject` on the Backup and the DataSet says the same. Each pass reads the subject again,
   and the Backup starts at the pass after the subject turns Ready.
2. When the slot passes first (its start plus the tier's `captureEvery`), the Backup ends with phase `SubjectNotReady`,
   reason `SubjectNotReady` and a Warning Event `BackupSubjectNotReady`. Nothing ran and nothing failed. The next
   slot's Backup waits again under the same rule.
3. The first pass that sees the subject Ready records it on the DataSet as `status.subjectReadySince` (the Ready
   condition's `lastTransitionTime`), which stays. From then on no scheduled Backup waits: one of a subject that is not
   Ready runs and fails as any backup does, since that is when a backup matters. A data set that already has a point
   counts as one whose subject has been Ready.

A change test's capture (a DataSet labelled `change-test`) is a first backup as much as a first slot is: while the
subject has never been Ready it is not made, the coordinator logs why, and `yoink_procedure_tested` serves the change
test with `result="subjectNotReady"`; it is made at the pass after the subject turns Ready. A person's Backup never
waits, and a waiting first backup holds up no other run of its data set.

The subject is Ready as generic Kubernetes tools read it: its `Ready` condition is `True`, its controller has observed
its current generation (`status.observedGeneration` and the condition's own), and it is not being deleted. A subject
that does not exist is not Ready. Kubernetes' own workloads report no `Ready` condition and are Ready once they rolled
out: a Deployment when every replica is updated and available and no old one is left, a StatefulSet when every replica
is updated and ready, a DaemonSet when every scheduled Pod is updated and ready, a Job when it completed. Any other kind
that reports no `Ready` condition counts as Ready.

A subject can turn Ready before its data can be captured: a database before the application that writes it, a token
before the service it opens, a store before a seed fills it. Name those objects in the DataSet's `spec.readinessRefs`
(up to 8 of its namespace, each with `apiVersion`, `kind` and `name`); the first backup waits until the subject and
every one of them are Ready, by the same rules, and `status.subjectReadySince` records the latest of their times. The
coordinator reads a readiness ref of a kind besides the subjects' only where the chart grants it
(`coordinator.readinessReads`, API group and plural resource each, `get` alone).

!!! note
    A data set whose first slots pass without its subject turning Ready has no point, so an alert on the age of its
    newest point (`yoink_newest_timestamp_seconds`) has no series to fire on, as for any data set without a backup.
    The coordinator serves `yoink_backup_subject_not_ready{namespace, data_set, state}`: 1 with `state="Waiting"` while
    a first slot waits, and 1 with `state="Ended"` while the newest finished scheduled Backup ended `SubjectNotReady`,
    until the subject has been Ready. The chart's rules (`metrics.prometheusRules`) alert on the latter
    (`YoinkBackupSubjectNotReady`). A waiting or ended Backup seals no point, so it never changes the age series.

## Storage quotas

A storage quota limits stored bytes: what the platform's own repositories hold of a scope, all copies at all sites,
compressed and encrypted, as the age reader measures them (`yoink_stored_bytes`). It counts every object of the
scope's data sets, also those of a data set whose DataSet is deleted, since they stay locked. It never counts points
the platform did not make: an `External` data set's points show their size, where its lister reports one in
`status.external` (`storedBytes`, `resource.location`), as a place of class `External` and count toward no quota.

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupQuota                 # cluster-scoped: platform admins only
metadata:
  name: per-namespace
spec:
  scope: Namespace                # Cluster: every data set together. Namespace: each namespace on its own
  namespaces: [<namespace>]       # scope Namespace only; unset: every namespace
  storedBytes: 200Gi              # the limit
  enforcement: Warn               # Warn (default): report only. Refuse: also refuse new captures and enrollments
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: DataSet
metadata: {namespace: <namespace>, name: <data set>}
spec:
  quota: {storedBytes: 50Gi}      # the data set's own quota, set by its app operators
```

| Level | Declared in | Counts |
| --- | --- | --- |
| Cluster | `BackupQuota` with `scope: Cluster` | Every data set of the cluster |
| Namespace | `BackupQuota` with `scope: Namespace` | The data sets of one namespace; each namespace of `namespaces` has the whole limit for itself |
| DataSet | `DataSet.spec.quota` | The one data set |

Quotas are a kind of their own because no existing kind fits: a tier or an enrollment policy applies per data set or
per store kind, not to a cluster or a namespace as a whole, and a limit on a namespace's own object could be raised by
the namespace's operators. The data set's own quota is a field of the DataSet, which its app operators already set
(`spec.compression`).

**Which quota binds.** All quotas that apply to a data set apply at once: every cluster quota, every namespace quota
that names its namespace or none, and its own. Of each level the one with the least room left (limit less use) shows
in the DataSet's `status.storage.quotas`, and the one with the least room of all carries `binding: true`. Room
decides, not the limit's size: a namespace's 100 GiB of which 95 are used binds before a data set's own 20 GiB of
which 5 are used. No quota at a level is no limit there, and no quota at all leaves `quotas` empty: unlimited.

**States and enforcement.** A scope is `Ok`, `Warning` from 80 % of its limit and `Exceeded` from 100 %. Nothing is
ever deleted. With `enforcement: Warn` backups go on in every state. With `enforcement: Refuse` an exceeded quota
refuses, in its scope:

- scheduled captures: the scheduler creates no Backup for the slot and records `status.refusedBackup` (class
  `StorageQuotaExceeded`) and an Event `BackupRefused` on the DataSet, whose `status.storage.captureRefused` names the
  quota;
- a person's Backup: it fails before it starts, with the same class and message;
- for a cluster's or namespace's quota, the enrollment of new data sets: the subject's state is
  `StorageQuotaExceeded` in `yoink preview-enrollment` and `yoink_enrollment_subject`, and no DataSet is made.
  Registered data sets stay registered.

Restores and restore tests are never refused. A quota refuses only on a measurement at most three hours old: when the
reader cannot list a repository, or the coordinator cannot read the reader, backups go on and `YoinkSizesStale` or
`YoinkQuotasNotEvaluated` fires.

**Who evaluates.** The coordinator's leader reads the reader's findings (`--reader <address>`, the chart's
`backup-reader` Service) once a minute, before it schedules, and writes each DataSet's `status.storage` (stored,
logical and projected bytes, the bytes per site and repository, the quotas, `captureRefused`) and each BackupQuota's
`status` (per scope: used and projected bytes, data sets, state, `refusing`). It writes a status only when it changed.
Without `--reader` (the chart's `reader.enabled: false`) no size is recorded and no quota evaluated. Its
ServiceAccount needs `list` on `backupquotas` and `patch` on `backupquotas/status`, the enrollment's `list` on
`backupquotas`.

The coordinator serves, with the same labels on each family (`level`: `cluster`, `namespace` or `dataset`; `quota`:
the BackupQuota's name, empty for a data set's own; `namespace`: empty for the cluster; `dataset`:
`<namespace>/<name>`, only for a data set's own quota):

| Metric | Meaning |
| --- | --- |
| `yoink_quota_limit_bytes` | The quota's limit |
| `yoink_quota_used_bytes` | The stored bytes of the quota's scope |
| `yoink_quota_projected_bytes` | The stored bytes the scope is expected to hold once as much expires as is written (the sum of its data sets' `yoink_projected_stored_bytes`) |
| `yoink_quota_refusing` | 1 while the quota refuses new captures: `Refuse` and exceeded |
| `yoink_quota_evaluated_timestamp_seconds` | When the quotas were last evaluated (no labels) |
| `yoink_quota_pending` | 1 while the coordinator waits for the age reader's first poll before it evaluates the quotas (the reader answers 503 with the header `Yoink-Findings-State: not-polled` until then); 0 once it has (no labels) |

The chart's rules (`metrics.prometheusRules`):

| Alert | Fires when |
| --- | --- |
| `YoinkQuotaNearlyFull` | A scope uses 80 % of its limit or more, for 15 minutes |
| `YoinkQuotaExceeded` | A scope is at or over its limit, for 15 minutes |
| `YoinkQuotaRefusesBackups` | A quota refuses new captures (critical) |
| `YoinkQuotaProjectedBreach` | A scope below its limit is projected over it, and at the growth of the last two days reaches it within `metrics.quotaBreachDays` (14) days |
| `YoinkQuotasNotEvaluated` | No evaluation for an hour |
| `YoinkSizesStale`, `YoinkSizesUnknown` | A repository's sizes were last measured over three hours ago, or none is measured |

## Web status and API

Run one fleet console using `yoink web --fleet /etc/yoink/clusters.json`. The JSON array contains one object per cluster with a unique `name`, its HTTPS Kubernetes `server` origin, base64-encoded PEM CA bundle in `caData`. The inventory is public connection data supplied by the platform. Each request uses the signed-in operator's credential against the selected APIs. The root page combines activity, DataSets and restore history. Cluster and namespace filters apply to both HTML and `GET /api/v1/status`. An inaccessible cluster is identified independently of the results from its peers. The chart writes the inventory from `web.fleet.clusters` (`web.fleet.enabled`), fills in each entry's `kubeContext` from `web.fleet.kubeContextFormat` and its `logExplore` from `web.fleet.logExplore` where the entry sets none, and runs the console in a namespace of its own with `web.namespace`.

On the overview, **Needs attention** shows the newest outstanding failure for each restore check. A successful retry clears the previous failure. A running or stopped retry leaves it visible. A failed scheduled test appears once on its data set's card. Historical replacement checks stay separate by recovery point, and individual recovery requests keep their own results. The Runs page retains earlier attempts.

Open **Runs** (`/runs`) to see every backup, restore test and restore in the scope: the Backups of procedure-bound data sets, every Restore. The list says for each run what it is, its data set, its outcome (with the platform's own words when it failed, and the running step), when it started, why (the schedule's slot, a tier's restore-test rule, or the person admission recorded) and how long it took. It filters by kind (`backup`, `test`, `restore`), outcome, starter (`by=schedule|person`), data set and day range (`from`, `to`), and sorts newest first, oldest first or problems first (`sort=oldest|problems`); every filter is in the URL, and a value the page does not know is shown as such. A run's page (`/clusters/<cluster>/namespaces/<namespace>/runs/<name>`, `#step-<n>` opens one step) has one layout for both engines: the outcome (running with its step, failed with the step and the platform's message, or what the run left), why it started (who asked and their reason, or the tier rule and its slot) and when the next slot after now is, what it backs up or restores and where it is defined, its steps grouped by phase with each step's Job (command, identity, image, limits), its attempts (Pod, start, duration, exit code) and its newest attempt's log, which grows while the step runs and, once its Pods are gone, is the log the platform kept (a StepLog of the archive API, shown to who may read Pod logs in the namespace), then the same from a terminal and the run's object. A failed run and each failed step say in plain words what happened and what to do, from the failure class the platform records and its shared catalog, besides the platform's own message; a failure without a class says so. The page lists the Events on its run, and a data set's details the Events on the data set, newest first and verbatim, but only to a person who may `list` `events` in that namespace (`SelfSubjectAccessReview`); anyone else reads one sentence saying that the steps or the data set's status carry the same facts. Where the platform records a fact nowhere (the frozen definition, a step's log after its Pod is gone), the page says so in one sentence. The Restores list of earlier versions and its record links (`/restores`, `#restore-<namespace>/<name>`) and the run details (`/runs/detail?…`) lead to the Runs and the run's page. The target API authorizes each read of a run, its Jobs, Pods and logs with the person's own token, and a Job's environment is never shown. Every page has the same frame: a sidebar with the main menu (Overview, Data sets, Runs, Recovery points, Switchovers; below 860 px a drawer behind the menu button) and a scope bar that stays at the top with the cluster, the namespace and the person menu. A list carries its scope in its query (`/datasets?cluster=<cluster>&namespace=<namespace>`); a list of one cluster is that cluster's page with its actions, and the namespace select waits for a cluster. Links to a cluster's own lists from earlier versions (`/clusters/<cluster>/datasets`) open the same list. A choice of cluster or namespace made with the pointer applies at once, one made with the keyboard on Enter or when focus leaves the select; a new scope opens the page's section's list in it. Only an object's page has breadcrumbs (section, cluster, namespace, object), and the menu marks its section. The person menu names the signed-in person and their groups as the cluster sees them (`SelfSubjectReview`), says what they may do in the page's cluster and namespace (`SelfSubjectAccessReview`), and holds the appearance (the system's, light or dark), which stays in this browser. The Overview shows health tiles (failed, overdue against the data set's interval, copy issues), the live activity with a tile that counts the runs running now and opens them in Runs, and only the data sets and restores that need attention (failed, overdue, a copy issue; a run that runs is activity, no problem), or one line saying that none does; a selected tile filters that list. Where a data set has no result or copy yet, its cell says so. The stores without a backup tier are listed only where the console reads a store inventory, and say why when there is none to show. Each data set has a page of its own (`/clusters/<cluster>/namespaces/<namespace>/datasets/<name>`, `?tab=points`, `?tab=runs` or `?tab=events` for its other tabs), named like the data set in its title, heading and last breadcrumb, with the Data sets entry of the menu marked. It opens with the data set's state and why, linking the run that decided it and the one in progress. Its Summary shows the last backup and restore test with why each started, when the next ones are due and why then (as the coordinator records them on the DataSet with the tier rule that decided, in slots counted from midnight UTC, and counted from the tier's cadence and rules where it records none), the slot that waits for an unfinished run or passed without a backup because of one, naming that run, the newest recovery point, the copies per site and the tasks it supports; Recovery points lists its points; Runs lists its runs; Conditions and events shows its conditions and Events verbatim, the Events only to a person who may list them in its namespace. A tab the link names that the page does not have is reported, and the summary is shown. Its header offers **Back up now**, **Test a restore** and **Restore a separate copy**, each a form with its own URL (`?do=backup`, `?do=test`, `?do=beside`, the last two with `&point=<id>` for a chosen sealed point, of its Backups or of the repositories), and a running run's page offers **Stop** (`?do=stop`). A form says what will happen, whether you may do it (the cluster's `SelfSubjectAccessReview` with your sign-in) and, when not, the missing right and the group that holds it, so you can ask to join it or send the link to someone in it; it takes your reason, which the run shows and which it marks required exactly where the platform requires one (a separate copy), shows the same from the command line, kubectl and MCP, and opens the run once sent. A restore's form asks the cluster for every right the restore admission asks of its requester, not only for creating Restores: updating the data set's store for any restore, and creating a store of its kind in its namespace for a separate copy; it stays locked and names the rights you lack when one is missing (`web.rightHolders` may name their groups as `update <resource>.<group>` and `create <resource>.<group>`). Stopping a restore asks for the store's update as well. A restore's form names both restores with what each does and touches, so you can change from one to the other, and lists the data set's sealed points to choose from, each with when it was sealed, its size and how its last restore test in the cluster ended. A procedure-bound data set's backup is a `Backup` with `trigger: request` created with your identity, and Stop sets the run's `spec.stop`; the run's page then says who stopped it and why. Which group holds which right comes from the platform's map, a JSON object from `<verb> <resource>.<group>` to a group name, read at start from `--right-holders` (default `/etc/yoink-rights/holders.json`, which the chart mounts from `web.rightHolders`); without the file the forms say that the console is not told who holds a right. **Data sets** is a view of its own (`/datasets`, of one cluster with `?cluster=<cluster>`) and keeps the scope when you switch views. Its table has a row per data set: its state, tier, last backup (a running one with its step), next backup, last restore test and newest point; it lists problems first and sorts by column. State chips (`?status=fail|late|copy|ok|off|running`), a tier and a kind select (`?tier=`, `?kind=`) and the search (`?q=`) filter it at once. A row's name opens the data set's page, where its details and actions are; a link to `datasets#dataset-<namespace>/<name>` from earlier versions opens that page, and live updates keep focus and a row the filters no longer match, dimmed. Every filter is part of the page's URL, so a copied link shows its receiver the same scope, rows, order and choices; a namespace without readable records or an unknown filter value is reported in the scope bar instead of being replaced. A procedure-bound DataSet shows its newest Backup (phase, age, the sealed point and a link to the Backup's run page) and its newest scheduled restore test, and is overdue against its tier's cadence (`BackupTier` `captureEvery`); one without results shows "No results yet", never OK. Reading these needs `get`, `list` and `watch` on `backups` and `get` on `backuptiers` in addition to `datasets` and `restores`; without them the console shows the Backups as not readable. Operators with namespace-only access can open a known namespace from the access prompt.


A data set whose points someone else makes ([external points](#external-points)) shows as **Observed**, never as
Protected, however fresh its points are. Its state takes a color only when a person should act: `Listing failed`,
`Schedule off`, `No point`, `Overdue` (the newest point is older than one and a half of the maker's interval) and
`Points removed early` (for one hour after the listing detects an increase). The total remains on the data set after that hour. Its page has an **External points** card instead of backups and restore tests: who lists the
points, how many there are, the newest and the oldest, the maker's schedule, where they lie and what left early, with
the note that they are not locked and no backup of the platform's. The console offers no backup, restore test or
restore of such a data set.

The console shows sizes and storage quotas from the DataSets' `status.storage`, so it needs no further right. A data set's Summary has a **Storage** card: what the repositories hold of it, what its newest point captured, its projected size, the bytes per site and repository (points the platform did not make apart, as External), and every quota that applies as a bar with its scope's use, the one that binds marked. A bar has a color only when a person should act: none while its scope is within its limit, amber when it is nearly full or projected over its limit, red once it is exceeded. A data set whose backups a quota refuses is in state **Backups refused**, with the platform's sentence that names the quota, and counts as failed in the lists and tiles. **Data sets** has a **Stored** column, which sorts largest first and names the binding quota's use where it needs a person, and above the table a **Storage** summary per cluster: the sum of the listed data sets, their bytes per site and repository, the cluster's quotas and, of the namespaces' and the data sets' own, those of the list's namespace and those that need a person. It opens by itself when one does. The Overview lists only the quotas that need a person. Sizes last measured over three hours ago are marked as not current.

A fleet entry can set `logExplore` to `{"origin":"https://grafana.example.org","dataSource":"loki"}`. The Runs page then links to archived worker outcomes in that cluster and namespace. Each run links to its pod logs over its execution window. Grafana applies the operator’s sign-in and its own log retention. The console sends no credentials to Grafana.

Each DataSet links to the cluster that owns it under `/clusters/<name>/`. The cluster path also scopes watches, recovery points, exports and action forms. With actions enabled, a submission goes only to that cluster's API and must pass its usual authorization and admission checks. A deployment can attach a distinct signed point catalog per cluster through the entry's `catalog` setting. The fleet root accepts no job submissions. Use a separate recovery environment and the offline CLI when the central console is unavailable.

`yoink web --cluster <name>` serves the local cluster's backup status at `/` and the same view as JSON at
`GET /api/v1/status`. The data set list shows each procedure-bound DataSet's tier, its newest backup and restore test,
and its next ones. Restore history lists retained Restore requests with their steps and times; a data set's page lists its newest finished restores from the [records](#restore-records) its status keeps after their Restores are deleted. All times on the page are UTC.

The Yoink! Ribbon Lift mark shows a cobalt magpie lifting a gold cassette by its tape on warm ivory (`#FFF5DF`).
The activity board shows running backups, restore tests and restores with their reported phase, step and elapsed time.
Select a run to inspect its record. From a DataSet, open its latest retained Restore, or follow a Restore back to its source DataSet. Links track resource identity and report when a linked record has left the view.
Filter the data sets and restore history by name or namespace. Recent changes to
phases and steps are announced beneath the board, including terminal outcomes.
Every page follows the platform through one server-sent event stream (`GET /events`) scoped like the page, which watches the DataSets, Restores, Backups and the Jobs of their steps in that scope with the person's token from the versions the page was read at. A change makes the page read itself again and patch what differs in place, keeping scroll position, focus, open rows, form input and a list's order while the pointer or focus is in it; a row the filter no longer matches stays dimmed until the filter changes. Without the stream for 5 s the scope bar says "Live updates interrupted · retrying" and relative times stop counting; on reconnect the page reads itself again. Leaving a page closes its stream first, so nothing on the way out shows an interruption. A resource the person may not watch is not followed.

Each request needs the person's Kubernetes-audience bearer token in the Authorization header. Kubernetes authenticates
the token and authorizes both lists. The server connects directly over TLS to the local Kubernetes Service IP and port,
using the public CA bundle mounted at `--kube-ca` (default `/etc/yoink/kubernetes/ca.crt`).
Mount the cluster's `kube-root-ca.crt` ConfigMap there and disable ServiceAccount token automounting.
Open **Recovery points** (`/points`, `?dataset=<name>` with a namespace for one data set's) to see what you can restore from. The console reads the points with your sign-in from the archive API's `recoverypoints` (`yoink api`), which lists what the repositories hold, so a point stays listed after its Backup is gone and after its data set is deleted. The list groups the points by data set, newest first, with what each point captured and what the repositories hold for it in all its copies (**Captured**, **Stored**), its copies per site with their stored size and their state (complete, parts missing, not checked; missing where the plan of the point's tier names a site without a copy, unplanned where a copy lies at a site no plan names) and the date their lock ends, and the run that made it; the points of data sets that no longer exist follow under their own heading. A data set's page lists its own points on its **Recovery points** tab (`?tab=points`). A point's page (`/clusters/<cluster>/namespaces/<namespace>/datasets/<name>/points/<run>`) shows what it holds (the store, what it captured and stores, its ID and digest, and its files with size and SHA-256), where its copies lie, what each site holds for the copy (**Stored**, every chunk it needs in full) and for it alone (**Only this point**, what no other point of the data set there shares) and until when they are locked, and how it was made (the run, the program version and the engine). A person who may download the point (`get` on `recoverypoints/download` in its namespace, `SelfSubjectAccessReview`) downloads each file and all of them as one tar (`.../points/<run>/download`, `?path=<file>` for one), which the console streams from the archive API in ranges with their sign-in, holding nothing, and checks against the file's SHA-256; anyone else reads in one sentence which right they lack and, where `web.rightHolders` names it (`get recoverypoints/download.archive.yoink-backup.org`), the group that holds it. The MCP tools `list_point_files` and `read_point_file` do the same for an agent: the files with whether the caller may download them, and a range of one file of at most 1 MiB, as text or a base64 blob. A cluster's console serves its MCP server at `POST /mcp`; a fleet serves each cluster's at `POST /clusters/<cluster>/mcp`, with the tools that read only (`backup_status` and a point's files), since the tools that start or stop runs stay with a cluster's own console. It offers **Test a restore** and **Restore a separate copy**, the data set's forms with the point chosen, only when a registered DataSet of that name protects the store the point was taken of; otherwise it says why: no DataSet (recreate the store, and its DataSet comes back), another store, a DataSet that is not registered, or a point that records no store or no ID. Without the right to list `recoverypoints`, or while the archive API does not answer, the views say so.

Open **Switchovers** (`/switchovers`, `?cluster=<cluster>` for one cluster's) to see the record each [switchover](switchover.md) run wrote into its target cluster, newest first: its run ID, outcome (with each failed step and its error), mode, source and target, who ran it, when it started and how long it took. Switchovers are cluster-scoped, so the namespace does not narrow the list. A switchover's page (`/clusters/<cluster>/switchovers/<run ID>`, `#step-<phase>.<step>` for one step) shows the outcome with each failed step's error in full, the plan and its digest, source, target, who ran it, start and end, the points it took, and every phase with every step: its type, action, state, attempts, error, plain outputs and each confirmation with who gave it and when. The console reads the `switchovers` with your sign-in; without the right to `list` them (or `get` one) in a cluster, or in a cluster that does not serve the kind, the page says so instead of showing an empty list.

The browser route needs an internal ingress that signs the person in and supplies their token. A procedure restore form carries the UID and generation of the displayed DataSet. On submission, the console asks Kubernetes to dry-run the Restore as the operator and compares the admitted registration to the form. It sends that complete admission binding with the real create. A stale tab can reopen the current DataSet, and a duplicate request name links to the existing request.

The JSON field `inventoryScope` is `registeredDataSets`. A missing tier means the enrollment has yet to report it.
Stores without a DataSet have no entry. Scheduled test history covers the latest test
reported on each DataSet. Earlier drill records live in the repositories. The server reads only DataSets and Restores
and displays neither Kubernetes Events nor the contents of stored records.

## Verify retained recovery assets

Use the offline verifier to check the publisher and content of a retained boot or runtime asset against an independently provisioned key. [Recovery asset approvals](recovery-asset-approval.md)

## Acquire a declared runtime before capture

For an in-cluster acquisition Job, supply a frozen `BackupRuntime` or `ClusterBackupRuntime` and the independently approved digest of that JSON file. Run the platform binary in the pinned registry-tool image with `crane` on PATH, read-only registry credentials scoped to the approved repositories, and private writable staging storage. Mount each retained OCI medium read-only.

```sh
yoink materialize-runtime --runtime /plan/runtime.json --digest sha256:<declaration-digest> \
    --bundle /media/primary --bundle /media/remote --stage-in /work
```

The job tries `spec.image.sources` in declaration order. For a registry entry it pulls the exact platform manifest with crane and independently verifies the manifest, config and every layer while building the output layout. At the retained bundle entry it tries the mounted media in their supplied order. An incomplete source is discarded. The command prints the first verified layout path to stdout and reports each attempted source on stderr. The caller owns the output directory and retains its blobs with the recovery point. `--source-timeout` bounds each acquisition and verification attempt. Use a TLS registry DNS name for addresses that crane would otherwise contact over plain HTTP. The job stages bytes only. Restore execution uses its separate grant and one-use attempt. The offline reader continues to verify layouts directly with the platform binary.

## Verify a recovered procedure image

Before importing a recovered Linux procedure image, the notebook binary can check its local
OCI content against a platform-specific manifest digest obtained from trusted recovery material:

```shell
yoink --offline verify-runtime --layout ./recovered-image --digest sha256:<manifest-digest> --platform linux/amd64
```

Use the resolved single-platform image digest. The reader preserves the original OCI or Docker Distribution schema 2
manifest and its media type. Docker schema 2 images must supply ordinary gzip layers in the recovery bundle.
The command checks the image configuration, platform and size and SHA-256 of every stored layer
without fetching missing data. It reads the bytes in their stored compression format. The runtime
importer must also validate the uncompressed filesystem when it imports the image. This check
assumes the expected digest is already authenticated and does not execute the image.

To prepare bytes for import, give the notebook the recovered layouts in preference order and a private scratch directory on the recovery machine.

```shell
yoink --offline stage-runtime --layout ./primary-media/image --layout ./offsite-media/image \
  --digest sha256:<manifest-digest> --platform linux/amd64 --stage-in ./private-scratch
```

The command prints the new OCI layout path after it has copied and checked the pinned manifest, configuration and every layer. It reports rejected sources on standard error and stops at the first complete copy. The layout contains only the pinned image and is independent of subsequent changes to the source media. Import from the returned path and remove it after the drill. Use access-controlled scratch throughout the import.

For a guest that imports OCI archives, add `--format oci-archive` to the same command. The returned directory contains a private `image.tar`. The binary writes each distinct blob directly into the archive as it verifies the bytes, so scratch space only needs to hold the archive. A failed source leaves no archive. Import the archive by its pinned manifest digest. Guest boot media, native replay commands and target isolation are supplied separately.

## Recovery bundles

A restore without the platform needs the program, and replaying a point needs the runtime images its procedures froze.
In a disaster the cluster, its registry and its forge may be gone with them. A recovery bundle keeps both beside the
backups: one OCI image layout that holds every runtime image the cluster's `BackupRuntime` and `ClusterBackupRuntime`
objects declare, each by its pinned platform-specific manifest digest, and the `yoink` binary that made it as a plain
blob. `bundle.json` lists them:

```json
{"version": 1, "cluster": "staging", "created": "2026-11-30T12:00:00Z",
 "binary": {"platform": "linux/amd64", "digest": "sha256:<hex>", "size": 61234567},
 "images": [{"digest": "sha256:<hex>", "mediaType": "application/vnd.oci.image.manifest.v1+json", "size": 1234,
             "platform": "linux/amd64", "ref": "registry.example/library/postgres"}]}
```

`index.json` lists the same images with their platform and the annotation `org.opencontainers.image.ref.name`, so
`--offline verify-runtime`, `--offline stage-runtime` and any OCI tool read the bundle as an ordinary layout.

### Publish the bundle

The coordinator keeps the bundle. Declare the stores in the chart's `recoveryBundle` values: one bucket per failure
domain (`stores`, `<region>/<bucket>`, with their `endpoints`), a Secret of the bundle Job's namespace (`namespace`,
default the journal) whose
`AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` may put, get and list in every store (`credentialsSecret`), and the image
the bundle Job runs in (`toolImage`, by digest, with `crane` on PATH as for `materialize-runtime`). Use buckets with
versioning and a default S3 Object Lock retention in compliance mode at least as long as the longest retention of the
points, and no lifecycle rule that expires current versions.

```yaml
recoveryBundle:
  enabled: true
  toolImage: <registry>/crane@sha256:<digest>
  stores: [region-a/<bundle bucket>, region-b/<bundle bucket>]
  endpoints: [region-a=https://s3.region-a.example.com, region-b=https://s3.region-b.example.com]
  credentialsSecret: <secret in the journal namespace>
  extraImages: [<mirror>/yoink:main-<commit>@sha256:<digest>]   # further sources of the platform's image
```

The coordinator's leader starts the bundle Job in the journal namespace whenever a runtime's image or `replaces`, the
platform's image, this configuration or the set of images that succeeded points froze changes, a day after the last
success (`every`) and an hour after a failure (`retryAfter`). The Job installs the program into the tool image and runs
`yoink bundle` with the cluster's runtimes, the platform's image (and `extraImages`), and every image a succeeded
Backup froze (`Backup.status.runtimeImages`) as `--require`. It needs no ServiceAccount token. The coordinator records
each run in the ConfigMap `yoink-recovery-bundle` of the journal (`state.json`: the bundle's directory and SHA-256, its
images, what was missing, and per data set the frozen images the stores lack), sets the condition `RecoveryBundle` of
each such DataSet, and serves the metrics below. A finished bundle Job goes with its Pod an hour after it ended
(`ttlSecondsAfterFinished`); the ConfigMap keeps its record. The condition is `False` (`ImagesMissing`) for confirmed missing images, which the DataSet’s console page names.
If the report lists only some missing images, a DataSet with no named match is `Unknown` (`IncompleteBundleReport`)
until a complete report establishes coverage.

| Metric | Meaning |
| --- | --- |
| `yoink_recovery_bundle_success_timestamp_seconds` | When a bundle run last succeeded |
| `yoink_recovery_bundle_images_missing` | Declared runtime images the last run could not pull |
| `yoink_recovery_bundle_point_images_missing{dataset}` | Confirmed missing images for the data set (`<namespace>/<name>`). A partial report yields a lower bound for known misses and omits the series when coverage is unknown |

With `metrics.prometheusRules` the chart adds the alerts `YoinkRecoveryBundlePointImagesMissing`,
`YoinkRecoveryBundleImagesMissing` and `YoinkRecoveryBundleStale` (no success for two days).

`yoink bundle` runs on its own too, for a hosting without the chart:

```shell
yoink bundle --cluster staging --bucket region-a/<bundle bucket> --bucket region-b/<bundle bucket> \
  --s3-endpoint region-a=https://s3.region-a.example.com --s3-endpoint region-b=https://s3.region-b.example.com \
  --stage-in /work [--runtimes runtimes.json] [--require <digest>=<platform>]... [--summary summary.json]
```

Every blob lies once under `blobs/sha256/<hex>`, shared by all bundles and clusters; each bundle's `bundle.json`,
`index.json` and `oci-layout` lie under `bundles/<cluster>/<yyyymmddThhmmssZ>/`. An image goes up config and layers first
and its manifest last, every blob before the bundle's files. A run checks the manifest, config and each layer in every store.
It pulls an image if a store lacks any of its blobs or a blob's lock ends within
`--relock-within` (default a year). It writes each missing or expiring blob using the store’s current retention policy.
It writes a new bundle directory only when the binary or the images changed, or when the newest bundle's own lock ends
within that window; otherwise it keeps the newest one. An image no declared source supplies is left out and named, as
is a required image no store holds; the run then fails after publishing the rest. It prints the bundle's `bundle.json`
key and its SHA-256.

Add `--image <repository>[:tag]@sha256:<digest>` for every further image to keep, such as the image of the platform
itself: its manifest is the digest the deployment pins, so a person who has only `sha256sum` and `tar` checks the
binary against that pin (the manifest's SHA-256, then each layer's against the manifest) and extracts it. Repeat the
same digest with another repository for a fallback source; `--image-platform` names their platform (default the
running binary's Linux architecture).

### Get and verify the bundle without the platform

The binary is the first thing a person needs and the only one they check without it. Download it from a bundle store
with any S3 client and the restore key, and compare its SHA-256 with an independent record of the binary's digest, for
example the checksums of the build that the deployment pins:

```shell
aws s3 cp s3://<bundle bucket>/bundles/<cluster>/ . --recursive --exclude '*' --include '*/bundle.json'   # pick the newest
digest=$(jq -r .binary.digest bundle.json)
aws s3 cp "s3://<bundle bucket>/blobs/sha256/${digest#sha256:}" yoink
echo "${digest#sha256:}  yoink" | sha256sum -c && chmod +x yoink
```

Then fetch the whole bundle and verify every image with that binary:

```shell
yoink --offline fetch-bundle --cluster <cluster> --to ./bundle --digest sha256:<recorded bundle.json digest> \
  --bucket region-b/<bundle bucket> --s3-endpoint region-b=https://s3.region-b.example.com
yoink --offline verify-bundle --bundle ./bundle --digest sha256:<recorded bundle.json digest>
```

`fetch-bundle` tries each store in turn until one supplies a bundle that verifies; `--bundle bundles/<cluster>/<time>/`
fetches an earlier one. Without `--digest` both commands verify the bundle's own consistency and print its digest to
compare by hand. A bundle in a newer format is checked as far as the program knows it, with a warning.

## Generic S3 recovery stores

For disaster recovery, escrow a signed site inventory and keep the inventory signing public key in an independent recovery kit. Both status and restore accept the same inventory.

```shell
yoink --offline status --inventory sites.dsse.json --inventory-key recovery-root.pem
yoink --offline restore shop/orders --inventory sites.dsse.json --inventory-key recovery-root.pem --cluster staging --run 20261126t120000z --to /recovery/orders
```

The DSSE v1 envelope has payload type `application/vnd.yoink.recovery-inventory.v1+json` and an Ed25519 signature. Its payload supplies version 1, an RFC 3339 `issuedAt` and a nonempty `sites` array. Each entry has a unique `id`, a `state` of `active` or `retired`, and a `store` object in the profile format below. Retain former locations while they can hold recovery points. The reader authenticates and validates the complete inventory before loading credentials or contacting any site. It searches both states and reports the signed issuance time and payload SHA-256. Record this digest with the independently maintained recovery instructions when approving a site inventory. Pass it as `--inventory-digest sha256:<hex>` during recovery to reject an older signed inventory that omits a site. The digest covers the decoded DSSE payload bytes and stays valid when the same payload is re-signed. Freshness depends on keeping the independent record current. The store reader credentials and decryption identities travel separately. Signing an inventory authorizes site discovery only.

Pass a trusted local store profile with `--store /path/to/remote.json` to either `--offline status` or `--offline restore`. Supply each site that may hold the point. The file selects an HTTPS origin, a SigV4 signing region, a bucket, an addressing style (`path` or `virtualHosted`) and the reader's credential profile.

```json
{"version":1,"endpoint":"https://s3.example","region":"west-1","bucket":"recovery-data","addressing":"path","credentialProfile":"REMOTE"}
```

Provide the named profile's `YOINK_STORE_REMOTE_ACCESS_KEY` and `YOINK_STORE_REMOTE_SECRET_KEY` through the recovery operator's environment. This profile accepts a two-part S3 access key. Each site can use independent credentials. Distribute endpoint profiles through a trusted recovery channel since they determine where the program sends signed requests. For a private CA, provision it in the notebook trust store. With an unavailable site, restore requires an explicit cluster and reports partial coverage. Existing provider bucket arguments may be used alongside store profiles.

### Recover an attested repository point

An operator with an independently held point attestation can recover an exact historical repository manifest and its encrypted parts, even when the current object versions disappeared. Supply the requested DataSet, the point attestation, its independently trusted public key, the recovery locations and an encrypted output directory.

```console
yoink --offline restore shop/orders --point point.dsse.json --point-key capture-authority.pem --inventory sites.dsse.json --inventory-key placement-authority.pem --to /recovery
```

When recovering a named Restore, add `--point-id` with the SHA-256 ID of its signed point or coordinated set. The reader authenticates the supplied envelope and compares the digest of its payload before opening the recovery stores. It can assemble that exact point from any available site in the trusted inventory. The same option applies to `--offline restore-set`.

The DSSE purpose is `application/vnd.yoink.repository-point.v1+json`. Its payload contains `version: 1`, the repository DataSet identity (`cluster`, `namespace`, `name`), the exact repository `run`, `manifestSize` in bytes and `manifestSHA256` as standard padded base64. The recovery authority must attest the verified manifest at capture or import. Distribute its verification key independently of the repositories. The restore checks the signature and requested identity before obtaining credentials, searches every configured site's retained versions for the signed manifest, and checks the encrypted parts by length and checksum. Different sites can supply different parts. An explicit `--run` or `--cluster` must agree with the attestation. The point proves the content identity of this repository backup. Cross-DataSet consistency, eligibility for a particular retention tier, and authorization to cut over a live target require separate evidence.

A retained Kubernetes Restore can supply the point directly to either offline command. Choose **Download recovery request** on its console record or export it with kubectl while the API is available. The download checks your Kubernetes read permission on that exact Restore and includes its source binding. Keep the export with the recovery material.

```sh
kubectl -n shop get restore orders-drill -o json > restore.json
yoink --offline restore --restore-request restore.json \
    --history history.json --receipt history.dsse --history-key history-authority.pem \
    --point point.dsse --point-key point-authority.pem \
    --inventory sites.dsse --inventory-key inventory-authority.pem --to /recovery
```

The reader checks the history receipt for the original cluster, namespace, DataSet name and UID. The signed history must contain the requested digest and the point authority must attest the corresponding bytes. An explicit source on the command line must agree. For a coordinated set, use the same request and history options with `restore-set` and its expected members, set ID, consistency receipt and trust keys. The export supplies recovery intent only. Store access and decryption still use the operator's independent credentials. The two offline commands write recovered files to the chosen directory. Application startup and live cutover have their own authorization and execution paths.

To test one repository's copy, add `--data-site <inventory site ID>` to a restore with a signed point or signed set and a signed recovery inventory. Use the immutable point selected by the drill. The reader opens only the named site's credential profile. All manifests, encrypted payloads and referenced bucket parts must be readable there. A missing dependency fails the check even when a peer could supply it. Ordinary recovery searches all inventory sites.

### Preview a tier's retention windows

Export the cluster-scoped BackupTier, its BackupPlan and its RetentionStrategy together as a Kubernetes JSON List.
The preview resolves the tier's two references and maps each selected copy to its site and store class.

```sh
yoink --offline plan-retention shop/orders --cluster staging --dataset-uid "$dataset_uid" \
  --tier daily --catalog policies.json --journal seals.json --cutoff 2026-11-30T23:59:59Z
```

The journal is for one DataSet. Each row carries the immutable point or set digest, its seal time, all member
consistency cuts and the earliest applicable disposal ceiling when one exists. Supply the complete seal journal
through the cutoff, including points that subsequently disappeared from storage.

```json
{
  "version": 1,
  "dataSet": {"cluster": "staging", "namespace": "shop", "name": "orders"},
  "dataSetUID": "original-uid",
  "points": [{
    "id": "sha256:0000000000000000000000000000000000000000000000000000000000000001",
    "sourceCuts": ["2026-11-01T00:00:00Z"],
    "sealedAt": "2026-11-01T06:00:00Z",
    "disposeBy": "2026-12-01T00:00:00Z"
  }]
}
```

The calendar/v1 engine picks the earliest seal in each UTC day, ISO week, month or year, with the digest breaking ties.
Recovery duration starts at the earliest member cut. Overlapping windows on one named copy use the longest duration.
Hours and days are elapsed UTC time. A year advances the UTC calendar year, so February 29 rolls to March 1 in a
non-leap year. A conflict with the ceiling or a window that elapsed before sealing is reported in the JSON and exits 1.
The output identifies both input files by SHA-256. This is an offline policy calculation with operator-supplied inputs.
An issuer must authenticate journal completeness and policy provenance, and a placement controller must verify each
store's locks, replication lag and disposal bounds before writing.

### Plan a scheduled restore test

For a scheduled restore test, select from the signed expected placement history at the scheduled cutoff. The planner runs without credentials or network access. A history issuer must derive this file from sealed points and their effective placement policies, including placements that have gone missing. Reconstructing it from the surviving objects would hide those losses.

```sh
yoink --offline plan-drill shop/orders --cluster lab --dataset-uid "$dataset_uid" \
  --cutoff "$scheduled_cutoff" --history history.json --receipt history.dsse \
  --history-key history-authority.pem --select latest --select oldest
```

The receipt's DSSE payload type is `application/vnd.yoink.drill-history.v1+json`. Its version-1 JSON payload binds `dataSet` (cluster, namespace, name), `dataSetUID`, `cutoff`, `windowStart`, `maxCaptureGap`, `restoreBudget`, the exact `historySize` in bytes and `historySHA256` (`sha256:<lowercase hex>`). Times use RFC 3339 and durations use Go duration syntax. The separate history is a JSON array of at most 32 MiB. Each row has the following shape.

```json
{"id":"sha256:<signed point or coordinated-set payload digest>","sourceTime":"2026-05-01T12:00:00Z",
 "copies":[{"site":"replica","class":"online","from":"2026-05-01T14:00:00Z","until":"2026-05-31T12:00:00Z"}]}
```

For each point and site the issuer supplies the effective window at this cutoff. It accounts for every dependency needed to recover there, including tools. `online` and `cold` are the allowed classes. The planner selects the oldest or latest expected online source time across sites, breaking ties by immutable payload digest. It emits a target for each selected point and applicable site. Identical selections share one target per site. Missing sites remain in the plan. Cold-only placements do not trigger a recall.

The JSON includes gaps between expected online source times and the latest safe start for each selected site. A gap or missed start produces the plan and a nonzero exit. A scheduler must retain the original cutoff, output, inputs and failures, and separately record actual site access, native replay, application checks and cleanup. To read a selected target, pass its `pointID` as `--selection-digest` and its `site` as `--data-site` to the existing signed-point `restore` or signed coordinated `restore-set` command. The reader checks the pin before requesting store credentials. The command plans work and provides no proof of a successful restore.

This checks the selected site's point data. An application drill also needs the approved execution kit, native restore, application verification and disposal evidence. Kit media supplied with `--kit-media` are separate from the data-site selection. The caller selects an eligible online site from the tier policy.

### Audit retained object versions

An independent reader can check the versions listed for a point at one site. Give it reads of exact version metadata, version legal hold and the version listing for the required keys.

```sh
yoink --offline audit-versions --point-digest "$point" \
  --inventory sites.dsse --inventory-key sites.pub --data-site site-b \
  --receipt audit.dsse --audit-key verifier-policy.pub --objects versions.json
```

The DSSE payload type is `application/vnd.yoink.version-lock-audit.v1+json`. Version 1 names the `pointDigest`, `site`, absolute `bucketURL`, signing `region`, `recoverThrough` and optional `disposeBy`. It authenticates `objectsSize` and `objectsSHA256` of a detached array of exact `key` and `versionID` pairs. Use separate batches where version deadlines differ. The issuer must account for every data-bearing version, including dependencies shared with other points. The audit needs an explicit OFF legal hold and a COMPLIANCE lock through the recovery deadline. It checks a missing HEAD against the complete version listing. A denial, a conflicting observation or unavailable metadata leaves the version unverified. [S3 version listing](https://docs.aws.amazon.com/AmazonS3/latest/API/API_ListObjectVersions.html) · [S3 version legal holds](https://docs.aws.amazon.com/AmazonS3/latest/API/API_GetObjectLegalHold.html)

Each JSON line identifies the point, site, both input digests, object index and observation times from the reader’s clock. An unavailable check identifies the failed lookup and its HTTP status when known. Missing data during its recovery window, a short lock, a lock extending beyond disposal, a legal hold or presence at the disposal deadline produces a finding and nonzero exit. Absence first observed after the disposal deadline also produces a finding because the deletion time is unknown. Retain dated results from each required site independently. A passing observation applies to its listed versions and observation time. It cannot establish catalog completeness, future provider sweep latency or physical erasure.

### Temporary access to archived versions

Use the generic S3 `archive-recall` command for an explicitly selected archive site. It reads a signed list of the exact object versions needed by a point or coordinated set. Ordinary restores and scheduled online drills do not request recall. Leave an archive site unassigned until its region and a locked-version recall have been qualified.

```sh
yoink --offline archive-recall --inventory sites.dsse --inventory-key sites.pem \
  --data-site archive --point-digest "$selected_point_digest" --objects versions.json \
  --receipt recall.dsse --recall-key recall-authority.pem
```

The default operation checks state. Add `--request-days 2` to request temporary retrieval of versions reported as archived, with credentials authorized for S3 RestoreObject. Re-run the read-only operation to check progress. A provider acknowledgement or an already-in-progress conflict results in `pending`. A later version-specific HEAD must report that the data are available. Partial failure leaves any accepted recalls observable on retry. The reader never requests permanent restoration. Verify the exact recovered contents using the normal signed-point restore.

The DSSE payload type `application/vnd.yoink.archive-recall.v1+json` authorizes a version-1 batch. Its fields are `pointDigest` (SHA-256 of the signed point or set payload), `site` (inventory ID), `bucketURL` (the resolved HTTPS bucket URL with the configured addressing style), `region` (signing region), `maxDays` (positive temporary-access limit), `requestBefore` (RFC 3339 request deadline), `objectsSize` and `objectsSHA256`. The detached JSON file contains an array of objects with `key` and `versionID`, up to 32 MiB per batch. Supply every required batch for the point. Both inventories must refer to the same store. The batch issuer must include retained dependencies such as shared payloads and tool layers. JSON lines identify the batch digest and zero-based index for each result. Any pending, archived, missing, denied, unreachable or unverified version yields a nonzero exit. These records describe temporary availability. The restore reader verifies content after recall. Lock evidence comes from the site lock audit. [S3 RestoreObject protocol](https://docs.aws.amazon.com/AmazonS3/latest/API/API_RestoreObject.html)



### Recover coordinated repository points together

```console
yoink --offline restore-set --set paired.dsse.json --set-id release-cut-7 \
  --set-key consistency-authority.pem --evidence coordinator-receipt.json \
  --member example/shop/orders --member example/shop/files \
  --inventory sites.dsse.json --inventory-key placement-authority.pem --to /recovery
```

Use an independently trusted consistency authority and the member list required by the recovery procedure. A set uses DSSE purpose `application/vnd.yoink.repository-point-set.v1+json`. The signed JSON holds `version: 1`, `id`, `evidenceSHA256` (the literal coordinator receipt's SHA-256 prefixed with `sha256:`) and `members`, an array of repository-point payloads in recovery order. The authority vouches for a compatible application cut. The program matches the receipt bytes, exact set ID and complete requested membership before reading stores. Supply a separate `--identity` file for each required escrow scope, or allow the interactive prompt for a shared identity.

The command verifies and retrieves every member on private scratch beneath the named encrypted output parent. On success it prints the new `ready` directory, with a member list and numbered directories in signed order. A failed restore removes the scratch it created. An interrupted process can leave a private `partial` directory, which is ineligible for use. Publishing a set of files is distinct from applying an application's restore procedure and verifying its target.

## Restore without the platform

With nothing but a provider key that may read the bucket (the restore identity's one-day key) and the escrowed key, which
goes in through a pipe from the hosting's escrow and is never shown:
`<print the escrowed key of the zone> | yoink --offline restore … --identity /dev/stdin`.

```shell
export AWS_ACCESS_KEY_ID=… AWS_SECRET_ACCESS_KEY=…   # or leave them out and type them when asked, without echo
stores="--s3-endpoint region-a=https://s3.region-a.example.com --s3-endpoint region-b=https://s3.region-b.example.com"
yoink --offline status $stores --bucket region-a/<bucket> --bucket region-b/<bucket>
yoink --offline restore <namespace>/<data set> $stores --bucket region-b/<bucket> --to <dir on an encrypted disk> [--at <time>]
```

Every `--bucket <region>/<bucket>` is read at its region's `--s3-endpoint <region>=<base URL>`, by the bucket's own host
name (`<bucket>.<host>`), or by path (`<base URL>/<bucket>`) with `--s3-path-style`; the program knows no object storage
of its own.

To verify a stored copy without writing decrypted files, replace `--to <directory>` with `--verify-only`. The reader checks the encrypted parts, decrypts them in memory, and checks the full plaintext size and SHA-256. For the `bucket-index` payload format it also reads and verifies every referenced object, whatever application produced the index. To qualify one site independently, select only its bucket or supply its `--data-site` with a signed point and inventory. A multi-site verification can draw parts from different sites. An application restore test additionally runs the procedure's restore and verification steps on an isolated target.

For recovery from multiple sites, repeat `--bucket` and specify `--cluster`. The reader selects the newest
visible run across the listed sites. Use `--run <run ID>` to pin a specific point for a retry or a drill.
When one listing fails, the reader reports the gap and requires an explicit cluster to avoid an ambiguous selection.
It compares readable copies of the selected manifest before restoring and rejects conflicting manifests. If the
selected payload fails verification at one site, it tries another copy of that same run. A different run cannot
satisfy the request. Check the reported region and bucket for the copy actually restored.

`restore --since <time>` writes every point from that time on (up to `--at`), oldest first, each as `restore` writes one;
when the data set's points are deltas (a procedure's `chain`), it first checks from the manifests that each starts where
the one before it ends, the first where the newest point before the range ends, and writes nothing on a gap or an
overlap. A range needs every requested repository listed.

`status` lists every data set's newest backup per bucket. The key is used as it is; buckets that need different keys are
named with a `--store` profile each. `restore` takes the newest complete backup at or before
`--at`, checks every part against the manifest before it decrypts it, asks for the escrowed key (or reads it from
`--identity <file>`), refuses a backup that is not encrypted to that key, and writes the plaintext (a procedure point's
tar, `.tar`) and a copy of the manifest into the directory, readable only by you; it never overwrites a file. It refuses
the earlier engine's payload formats (`pg_dump-custom`, `tar-tofu-state`, `artifact-keeper-tar`), which are retired with
it. A bucket point (an object set's, or a snapshot repository's of earlier versions) writes its index
(`.index.json`) and its objects into `<run>.objects/`, each file checked against its size and SHA-256; its objects come from
the objects repository of the copy's region, named with `--object-bucket <region>/<bucket>` beside that region's
`--bucket`, or as `objectBucket` of a store profile (also a signed inventory site's), on its endpoint and with its
credentials. Files use their keys as paths. If keys collide as paths or a path component exceeds 255 bytes, all files are
numbered starting at `00000001` in index order and the index gives the original keys. A part
is found by its key, since the second region's copy has version IDs of its own, as the one version of that key that is
no delete marker. A key that would lead out of that directory writes nothing at all.

## Replay a point on a notebook

`--offline restore` writes a procedure point's files; `--offline replay` runs the point's frozen restore and verify
steps on them, on the notebook, as a restore test runs them in the cluster. Each step runs in its own container of its
runtime's upstream image, by digest, through the program's `procedure-step`, with the step's plan, the point's files at
`/point`, a work directory at `/work` shared by every step, the runtime's files, its binding's files under
`/bindings/<name>/` and its environment, as the cluster's step user (65532) on a read-only root file system without
capabilities. Steps that share a Pod in the cluster share their `/tmp`. It needs podman (preferred) or docker; nothing
else of the platform.
The containers run the program itself (or `--worker`), so it must be a static Linux build: a release binary,
`scripts/build_release.py`, or `CGO_ENABLED=0 go build ./cmd/yoink`. A cgo build fails its first step with `exec container process
... /tools/yoink: No such file or directory`.

```shell
yoink --offline restore <namespace>/<data set> $stores --bucket region-a/<bucket> --to <dir on an encrypted disk>
yoink --offline replay <dir>/<cluster>-<namespace>-<data set>-<run>.tar --in <private dir on an encrypted disk> \
  --catalog <declarations> [--bundle <recovery bundle layout>]...
```

The replay reads the `.manifest.json` the restore wrote beside the point and checks the point's catalog and every file
against it and the point's evidence before any step runs. It works in a new directory of `--in`, which keeps
`report.json` and each step's standard error (`logs/<phase>-<n>.log`) and loses the point's plaintext and the target when
it ends, unless `--keep` keeps both running for you to inspect or use. `report.json` records, as a Restore's status
does, the procedure that ran (and the generation it replaced), the target, each step with its state, exit code, digest,
image, runtime replacement and outputs, and the outcome. The exit code is 0 when every step succeeded, 1 otherwise.

**The target.** When the point's target profile runs recovery services, the replay starts each one from the runtime the
point froze (or the current runtime that declares it replaced), with its own entrypoint, its environment and generated
credentials, its data on a private directory and its writable paths empty, on an engine network created with
`--internal`, which has no way out, like the cluster's target isolation; the restore and verify steps join that network,
and the service's outputs fill the profile's bindings. A RecoveryService's further containers run in the server's
network namespace with the same data and file directories, its certificates are generated for the service's host on
that network (`target-<service>`), `localhost` and `127.0.0.1`, and its credential files are rendered from the
generated credentials, as a Restore's target Pod has them. A service that mounts a ConfigMap or Secret needs its files:
`--config-map <name>=<dir>` or `--secret <name>=<dir>`, a directory with one file per key. To restore into an existing
endpoint instead, name every binding of the profile: `--bind <binding>=<file>` for a connection binding, a file of the
binding's keys as `KEY=value` lines, or `KEY=@<file>` for a value of several lines such as a certificate (the keys its
binding format maps to variables, never the variables themselves), or a directory with one file per key, the forms
`switchover run --bind` takes; a Kubernetes API binding (`kubernetes-api`) may be a kubeconfig with an exec plugin, which
the steps receive as a token valid now and renewed while they run ([API bindings](switchover.md#api-bindings)),
and `--value <binding>=<value>` for a scalar one; `--network <name>` names the engine network that reaches it. The
replay then starts no service.

**One action.** `--action <name>` runs that alone instead of the restore and its verify: `restore` or `verify`, or a
named extra action of the procedure (`spec.actions.extra.<name>`, at most 16 of up to 16 steps each, each step like a
verify step). An extra action does what its procedure declares with the point at `/point`, such as a dry run of a
restore or a change to a live system it binds; the platform never runs one on its own. Its steps bind the target
profile's bindings like the restore's: when none of them binds one, the replay starts no target and the steps run
without a network; otherwise the target comes from the services or the bindings you name, as for a restore. A point
whose frozen procedure lacks the action runs it only from a current declaration that declares the frozen generation
replaced (`--catalog`). `--set <parameter>=<JSON list of strings>` replaces a declared parameter's value for this run,
such as `--set 'scope=["--namespace","shop"]'`; a parameter the procedure does not declare is refused, and `report.json`
records the action and each value set.

**Prepare steps** run before the target, on the engine's default network (or `--network`), with the binding the person
names with `--bind`, and hand their secret outputs to the target encrypted to an identity that exists only in the
replay's memory.

**Current declarations.** A point freezes its procedure, runtimes, target profile and recovery services, but not the
binding formats, which name the variables a binding's keys become. `--catalog` names the declarations as they are now:
JSON or YAML documents, objects or Lists, as `kubectl get clusterbindingformats,clusterbackupprocedures,clusterbackupruntimes -o json`
lists them or as the chart renders them (`helm template`); objects of other API groups are left out. They also apply
what a restore test applies: a procedure that declares the point's frozen generation replaced (`spec.replaces`) runs in
its place, and a runtime that declares the frozen image replaced runs its image. A rendered declaration has no live
identity: it counts as created now, so `allEarlier` replaces every older frozen generation, and a declaration of the
frozen spec replaces nothing.

**Images** come first from the retained recovery bundle: each `--bundle <OCI layout>` in order, copied and verified
against the pinned manifest digest as `--offline stage-runtime --format oci-archive` does, then loaded into the engine;
then from each registry the runtime declares, by digest, which the engine checks. The steps run the notebook's own
`yoink` on Linux; elsewhere the Linux binary of the first `--bundle` that carries one, checked against the SHA-256 and
size its `bundle.json` records (`--worker <file>` names another Linux build); it is mounted read-only at
`/tools/yoink`.

A `materialize` step reads the files beside the point in `<point>.objectsets/<artifact>/`. Their sizes and SHA-256
digests must match the point's index and the index must cover the capture's inventory. A `work/<name>` destination
puts the files under their keys in the shared work directory. A `target.<binding>` destination writes the restore-test sample (or the keys selected by `keysFrom`) and
its metadata into the bucket of the replay-created recovery service and reads them back. The bucket writer runs on
the service's private network. The step writes the inventory of selected objects to its declared `writtenInventory`.

## Switch a cluster over

`yoink --offline switchover` moves a cluster's state and data to another cluster, in `fresh` or `adopt` mode, from a
`SwitchoverPlan` and its `SwitchoverAction`s: see [Cluster switchover](./switchover.md). Its API bindings (format
`kubernetes-api`) are directories of the keys `server`, `token` and `ca.crt`, or of the one key `kubeconfig` whose user
is an exec credential plugin, whose short-lived tokens the run renews for its whole length: see
[API bindings](./switchover.md#api-bindings).

## Public interface

The command names, their arguments and exit codes and the formats of the backups' manifests that the program reads are the
interface; an incompatible change needs a major version. Exit codes: 0 done (a warning included), 1 a
step failed, 2 usage error. The repository's layout and manifest (format 1), the annotations the program sets and the record's
schema (`yoink.restore/v1`) belong to the interface too, and so does the platform's API (`backup.yoink-backup.org`).
Below 1.0 a minor version may drop a part of it once nothing needs it any more.

## Yoink! enrollment qualification

Before rollout, an operator can preview registration decisions using their Kubernetes identity.

```sh
yoink preview-enrollment --cluster staging --context staging --policy postgres-policy.yaml
```

The optional YAML or JSON proposal replaces a live policy of the same name for this evaluation. All other active policies still participate. The report identifies the subject, policy, tier and registration decision. It lists unserved subject kinds and distinguishes a prospective registration from a name already occupied by another DataSet. When `bindingAPIServed` is false, the preview can still inspect existing v1alpha1 registrations. Running the preview changes no resources and starts no jobs. Coverage still needs independent backup and restore evidence.

The in-cluster `enrollment --cluster <installation-name>` command reads every admin-owned v1alpha2 BackupEnrollmentPolicy and discovers matching Kubernetes instances through the metadata API. It registers eligible subjects as v1alpha2 DataSets. Supply `--once` for one reconciliation. The default interval is one minute. Install the procedure, enrollment and procedure-bound DataSet schemas first. Use a service account with list access to policies and DataSets, get access to the selected procedures and namespaces, list access to the selected subject resources, create access to DataSets in the target namespaces and update access to their status. Kubernetes authorizes list requests to subject kinds even for metadata-only reads. Restrict those permissions to the selected kinds and namespaces.

An instance annotation wins over a namespace annotation and the cluster default. A policy's `instanceTierAnnotation` and `namespaceTierAnnotation` each name an annotation key (`key`) whose value chooses the subject's tier by a BackupTier's exact name, in the same order: the subject's own annotation, then its namespace's, then `tierAssignment`'s `byCluster` and `otherwise`. A value that names no BackupTier leaves the DataSet `InvalidAnnotation`, and a changed annotation changes the DataSet's tier at the next pass. The administrators define the BackupTiers; an operator only chooses one. With a tier annotation the service account also needs list access to `backuptiers`. An opt-out retains the DataSet, source UID and prior points. Conflicting policies, occupied names, missing inputs, replacement of a previously registered UID, and a procedure that does not accept the subject prevent automatic registration or appear as an enrollment finding. Where a policy requires an explicit DataSet, the operator supplies the subject, local inputs and procedure. A procedure-bound DataSet can have a different name from its subject.

`status.enrollment` records the decision, policy, tier and source UID where applicable. The registration controller starts no jobs. An executor must independently check current policy, resource identity, procedure and binding grants before acting.

The coordinator's leader serves the coverage: each pass it reads the same decisions as `preview-enrollment` and serves
`yoink_enrollment_subject{dataset, subject_kind, subject_name, policy, tier, state}` (1 per subject a policy selects;
`dataset` is `<namespace>/<name>`) and `yoink_enrollment_coverage_timestamp_seconds`. Only a `Registered` subject has a
DataSet the coordinator runs; `Disabled` is an opt-out, and `ObservedOnly` an opt-out whose store has an External
DataSet, so someone else's points of it are observed. The chart's alert `YoinkSubjectUnprotected`
(`metrics.prometheusRules`) fires when a subject stays in any other state for an hour, such as `WouldRegister` while no
enrollment runner registers it, or `NameConflict`; `YoinkEnrollmentCoverageStale` fires when the coverage is an hour old.

## External points

External points are recovery points someone else makes, such as the snapshots a provider takes of a managed database
on its own schedule. Yoink! lists them, so that a schedule that stops, a snapshot that goes missing and the points'
age are seen like a backup's. They are never a backup of record (see the
[security model](security-model.md#external-points)).

A procedure of External points declares how to list them. Its steps run the provider's own tool in the provider's own
image, and `externalPoints` says where each of a point's fields stands in the tool's JSON, so no script lies between:

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupProcedure
metadata:
  name: <provider>-database-snapshots
spec:
  points: External                      # no capture: the points are someone else's
  subjectTypes:
    - {apiVersion: stores.example.com/v1, kind: Database}
  runtimeRef: {kind: ClusterBackupRuntime, name: <provider-cli>}   # the provider's own image, by digest
  actions:
    list:                               # each step's standard output becomes a file of /work
      - exec: [<cli>, snapshot, list, "project=$(source.project)", --output, json]
        stdout: {file: /work/snapshots.json}
      - exec: [<cli>, instance, list, "project=$(source.project)", --output, json]
        stdout: {file: /work/instances.json}
  externalPoints:
    points:
      from: snapshots.json              # a list of items, or name the list's place with items
      id: id
      resource: instance_id             # which store a point belongs to
      createdAt: created_at             # RFC 3339
      expiresAt: expires_at
      ready: {path: status, equals: ready}
      sizeBytes: size
      location: region                  # the series' location
    schedule:                           # read, never set
      from: instances.json
      resource: id
      everyHours: backup_schedule.frequency
      retentionDays: backup_schedule.retention
      disabled: backup_schedule.disabled
```

An `ExternalPointPolicy` says which stores to observe with it:

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ExternalPointPolicy
metadata:
  name: database-snapshots
spec:
  procedureRef: {kind: ClusterBackupProcedure, name: <provider>-database-snapshots}
  pollEvery: 15m
  credentials:
    secretRef: {name: <lister-key>}     # in the namespace for external points; its keys are the steps' environment
    restoreSecretRef: {name: <restore-key>}   # optional: the restore and release steps' credential, short-lived
    restoreMaxAge: 2h                   # how old it may grow before the policy says it looks long-lived
  source:
    project: <project>                  # $(source.project) in the list steps
  subjects:
    - apiVersion: stores.example.com/v1
      kind: Database
      resourceIDFrom: status.instanceId # where the store names its resource at the provider
      resourceIDPattern: '^[a-z0-9-]+/(.+)$'   # optional: the one group is the resource, as the points name it
      notOwnerWhen: {path: spec.observeOnly, equals: "true"}   # a store that only reads another's database
  dataSetName: {suffix: -snapshots}
  tierAnnotation: yoink-backup.org/tier   # optional: the store's annotation that names its tier; a subject may name its own
  resources:                            # optional: stores no Kubernetes object stands for
    - resourceID: <id>                  # as a listed point's resource names it
      dataSet: {namespace: <namespace>, name: <data-set>}   # the External DataSet, by this name
      tier: <tier>                      # optional: as a store's tierAnnotation would name it
```

A policy names `subjects`, `resources` or both. A resource is a store that no Kubernetes object stands for, such as
a database another tool manages, whose ID that tool reports. Enrollment keeps one External DataSet per resource
under the name it gives, with the label and annotations a subject's DataSet carries and the annotation
`yoink-backup.org/external-point-resource: "true"`, and deletes it when the policy no longer names the resource. It
reads no store kind for them. No two resources of a policy name one DataSet. A resource whose DataSet a subject's
store has gets none: the subject's DataSet keeps its one owner, and the policy's condition `ResourceConflict` names
the resource until the two differ. A point of a resource's DataSet restores like a store's, with the right to update
the DataSet in place of the store's, and since there is no store to bind, a verify step reads the copy with a
[run secret](#restore-verify-and-release-a-copy) rather than `bind: store`.

| Part | What it does |
| --- | --- |
| Enrollment | Reads each store the policy selects and registers one External DataSet per resource, `<store><suffix>` in the store's namespace, as the store's child. The DataSet carries the label `yoink-backup.org/external-point-policy` and the annotation `yoink-backup.org/external-resource`, which follows the store. With `resourceIDPattern`, an RE2 with exactly one capture group, the group's match within the value at `resourceIDFrom` is the resource, for a store that names it with more than the points do (such as `<region>/<id>`); a value it does not match names no resource yet, and a pattern that does not compile or has other than one group fails the policy. A store that names no resource yet gets its DataSet once it does; a store marked by `notOwnerWhen` gets none; of two stores that own one resource, the first by name has the DataSet. Enrollment never deletes a DataSet |
| Coordinator | Runs one Job per policy and poll in the namespace for external points (`--external-points-namespace`, the chart's `externalPoints.namespace`): each list step in its runtime's image by digest, started by the platform's program, with the policy's credential as its environment. The last container holds no credential, maps the files to points and prints the listing, which the coordinator reads from its log. A Job stays for an hour after it ended, with its steps' logs |
| Status | Each DataSet's `status.external`: `resource` (`id`, `location`), `points`, `newest`, `oldest`, `storedBytes`, `schedule` (`every`, `retention`, `disabled`), `removedEarly`, `lastListed` and `listError`. Only points that are ready count. The policy's status holds `lastListed`, `points`, `unattributedPoints` and `listError`. The whole listing is one ConfigMap per policy in the journal, rewritten only when its points change |
| Age reader | Serves `yoink_newest_timestamp_seconds` and `yoink_interval_seconds` (the provider's schedule) for each listed DataSet with `dataset` `<namespace>/<name>` and `location` the points' location, so the alert that judges every data set's age judges these too |

A listing that fails is never an empty listing: the DataSets keep what the last one showed, `listError` says why, and
`yoink_external_list_up{source}` (the policy) turns 0. `yoink_external_list_timestamp_seconds{source}` is when the
last listing succeeded, `yoink_external_points_unattributed{source}` counts its points that name no resource, and `yoink_external_points_removed_early_total{dataset}` counts the points that left a
listing before the time their maker said they expire.
`yoink_external_schedule_disabled{dataset, location}` is 1 while the points' maker reports its schedule as switched
off, and `yoink_external_dataset_info{dataset, location, source}` joins a data set to the policy that lists it. The
chart's rules alert on each ([operations](operations.md)).

A listed point whose resource path is missing or empty, such as a snapshot its maker keeps of a store it deleted,
belongs to no store: the listing skips it and counts it in the policy's `status.unattributedPoints`, and the
coordinator logs the count once per listing. A point that names a resource still fails the listing when it lacks
its ID or its creation time.

!!! note
    A list step reads only `$(source.<name>)` and the credential's variables. It sees no store, no data and no
    Secret of a data namespace, and its runtime's `files` are not mounted.

### Restore, verify and release a copy

A procedure of External points may also declare how to restore a point: as a copy at the points' maker, which the
`verify` steps read and the `release` steps remove again. Declare these three and `inspect`, the step that reads the
copy at its maker right before every step that acts on it, to make a policy's points restorable; without them the
points are observed only. Two optional declarations keep a copy from staying on a public endpoint:
a `close` action, and where the list action shows copies (`externalPoints.copies`).

```yaml
spec:
  points: External
  actions:
    restore:                            # makes the copy, under the name the platform gives it
      - exec: [<cli>, snapshot, restore, "$(point.id)", "name=$(copy.name)", "size=$(point.outputs.size)", --wait, --output, json]
        stdout: {file: /work/copy.json}
      - exec: [<cli>, instance, get, "$(copy.id)", --output, json]
        stdout: {file: /work/ready.json}                  # the copy as it is now
      - exec: [<cli>, endpoint, delete, "$(copy.outputs.publicEndpoint)"]   # read from ready.json as it stands
      - exec: [<cli>, endpoint, create, "$(copy.id)", "private-network=$(source.network)"]
      - exec: [<cli>, instance, get, "$(copy.id)", --output, json]
        stdout: {file: /work/ready.json}                  # read again: the steps after this one see the new state
    verify:                             # reads the copy with the store's own tool and credential
      - runtimeRef: {kind: ClusterBackupRuntime, name: <store-image>}
        bind: store
        env: {HOST: "$(copy.outputs.host)", PORT: "$(copy.outputs.port)"}
        exec: [<dump-tool>, --file, /dev/null]
    release:                            # removes the copy; safe to run again
      - exec: [<cli>, instance, delete, "$(copy.id)", "region=$(point.location)", --wait]
    inspect:                            # one step: reads the object the copy's ID names, right before each step that acts on it
      - exec: [<cli>, instance, get, "$(copy.id)", --output, json]
        stdout: {file: /work/inspected.json}
    close:                              # optional: closes the public access of a copy that is kept
      - exec: [<cli>, endpoint, delete-public, "$(copy.id)"]
      - exec: [<cli>, instance, get, "$(copy.id)", --output, json]
        stdout: {file: /work/ready.json}                  # the copy's state again, which must show it private
  externalPoints:
    points:
      outputs: {size: node_type}        # further values of a point, $(point.outputs.<name>)
    copy:
      from: copy.json                   # the file the step that makes the copy writes
      id: id                            # $(copy.id) in the steps after it
      name: name                        # must report $(copy.name) back
      state:
        from: ready.json                # what a later step read of the finished copy
        outputs: {host: endpoints.0.ip, port: endpoints.0.port, publicEndpoint: endpoints.0.id}
        public: {items: endpoints, path: private_network, absent: true}   # an endpoint without a private network is public
      inspect:                          # where the inspect step's file names the object it read
        from: inspected.json
        id: id                          # must be the copy's ID
        name: name                      # must be $(copy.name)
    copies:                             # optional: where the list action's output shows copies
      from: instances.json              # a file a list step writes
      id: id
      name: name                        # only names that start with yoink-copy- are read
      public: {items: endpoints, path: private_network, absent: true}
    verifyBinding: {grantRef: <store-reader>, configRef: <store-env>}
    runSecrets: [<name>]                # optional: fresh random values per Restore, $(run.<name>)
```

| Action | Runs with | Reads |
| --- | --- | --- |
| `restore` | The policy's restore credential (`credentials.restoreSecretRef`) | `$(point.id)`, `$(point.location)`, `$(point.outputs.<name>)`, `$(resource.id)`, `$(copy.name)`, `$(source.<name>)`; after the step that writes the copy's file, `$(copy.id)`; and after a step that writes the file of `copy.state`, `$(copy.outputs.<name>)` as that file stands right before the step; `$(run.<name>)` |
| `verify` | No credential of the points' maker; a step with `bind: store` gets the store's own, through `verifyBinding` | `$(copy.id)`, `$(copy.name)`, `$(copy.outputs.<name>)`, `$(source.<name>)`, `$(run.<name>)` |
| `release` | The policy's restore credential | `$(copy.id)`, `$(copy.name)`, `$(copy.outputs.<name>)`, `$(point.location)`, `$(source.<name>)` |
| `close` | The policy's restore credential | What a release step reads, and `$(run.<name>)` |
| `inspect` | The policy's restore credential | `$(copy.id)`, `$(copy.name)`, `$(point.location)`, `$(source.<name>)` |

The steps are commands of the tool's own image like list steps: `exec`, `env`, `resources`, `runtimeRef`,
`writablePaths` and, for restore, verify, close and inspect, `stdout.file`. A step whose runtime declares `files` has
them read-only at the runtime's `files.mountPath`, from a ConfigMap of the Job's name that the Job owns, as a step
of Sealed points does; the deployment check refuses a step that runs a file under that path the runtime does not
hold. A path in `externalPoints` may name an item of a list by
its position (`endpoints.0.ip`). A step's file is never replaced, except the file of `copy.state` by a later restore
step, so that the steps after it read the copy as it is then. `copy.from` and `copy.state.from` may name the same
file; it is then written once, and a copy read again needs a state file of its own.

The release deletes at the points' maker with a credential that could delete a live store, so the copy's ID reaches
it one way only:

- **The platform names the copy.** `$(copy.name)` starts with `yoink-copy-` and ends with the Restore's UID. The
  step that makes the copy must report that name back at `copy.name`; an output under any other name, or without an
  ID, is no copy and fails the restore.
- **A release names only that copy.** Its steps get `$(copy.id)` from the same run's restore report and nothing else
  that names an object: `$(point.id)` and `$(resource.id)` are not theirs, and a step that still names a value it was
  not given never starts its tool. The step's own program refuses to start without the copy's ID and prefixed name.
  A close step is held to the same.
- **Every call on the copy is inspected first.** Right before each release and close step, and each restore step
  that names `$(copy.id)` or `$(copy.outputs.<name>)`, the platform runs the inspect step (container `inspect-<n>`
  before step `<n>`). It reads the object the copy's ID names at the points' maker into the file of
  `copy.inspect`. The next step's own program starts its tool only when that file shows the copy's ID at
  `inspect.id` and this run's `$(copy.name)` at `inspect.name`, and each inspect serves one step. Otherwise the step
  fails without calling its tool: a restore step as a failed restore step, whose copy is still reported and
  released, a release or close step as a failed attempt. So even an ID that resolves to another object never reaches
  a call that changes it.
- **A step names only what its file holds.** A restore step that names `$(copy.outputs.<name>)` before a step wrote
  that output into the file of `copy.state` fails without calling its tool.
- **A failed restore still reports.** A restore step that fails keeps the later ones from running, and the Job's last
  container reports the copy made so far, so it is released.

`externalPoints.runSecrets` names values that exist only for one Restore. Before its restore steps, the coordinator
mints one fresh random value per name (32 characters of letters, digits and -_.~, with at least one of each) into a Secret of the namespace for external points,
`yoink-run-<the Restore's UID, 12 hex digits>`, labelled `yoink-backup.org/component: external-run-secrets` and
`yoink-backup.org/run: <uid>`. A restore, verify or close step that names `$(run.<name>)` in its environment gets
the value as a variable of its container from that Secret (`valueFrom.secretKeyRef`), and the step's own program
fills it into the tool's environment: the plan in the Job holds only the placeholder, the Pod's spec only the
Secret's key, and the tool does not inherit the variable. A step never names one in an argument, which the system's
process list and a crash's dump show: the coordinator refuses such a procedure before any Job, naming the step and
the secret, and the step's program never starts a tool with one. List, inspect and release steps never get one. The program replaces every value with `[redacted]` in the tool's output and standard error and
in its own messages, so the values stand in no Restore status, record, journal entry, event, step message or kept
log. The Secret is deleted when the Restore ends, after its release or close, and a leftover one of a Restore that
ended or was deleted goes on the coordinator's next pass.

Use a run secret where the copy needs a credential the live store must not hand out: a restore step sets a one-off
password on the copy's admin user, and the verify step connects to the copy with it, so verifying needs no
credential of the live store.

!!! note
    A tool that writes a value in another form, such as encoded or split, is not redacted. A tool that takes a
    password only as an argument cannot be given a run secret: call its API with a client that reads it from the
    environment instead.

A copy may also be **restricted**: reachable from outside, but only from named addresses. The policy names them
(`copyAccess.allowedAddresses`, CIDRs of at most a /24 of IPv4 or a /56 of IPv6, never every address), and the
procedure says where the copy's access list stands (`copy.state.restricted: {from, items, address}`: a file of its
own or the state's, the list in it, its top level when `items` is unset, and each rule's address or CIDR). After each
step the copy is private when `state.public` does not hold, restricted when it holds and every rule lies within the
allowed addresses, and public otherwise, also for an access list that is missing, empty or unreadable. A restricted
copy passes to verify and does not count as exposed; a copy that is kept (`beside`) must still be private, so a
restricted one is closed or released, and the Restore says so. The restore and close steps read the allowed
addresses as `$(copy.allowedAddresses)`: an argument that is exactly that becomes one argument per address, as a
tool that takes a list of positional arguments needs; anywhere else, such as in `env`, they are joined by commas.

Further values of the copy may come from files of their own (`copy.state.fileOutputs: {<name>: {from, path}}`), such
as its certificate, read like `outputs`. A restore or verify step that needs one as a file names it in `files`, a path
under `/tmp` or `/work` and its content, such as `{/tmp/ca.pem: "$(copy.outputs.ca)"}`; its program writes the file
before the tool starts. A file holds values of the copy alone, never `$(run.<name>)` or `$(each.…)`, and a restore
step that names the copy in a file runs right after an inspect, like one that names it in its arguments.

```yaml
spec:
  copyAccess:                           # in the ExternalPointPolicy
    allowedAddresses: [192.0.2.0/24]
---
  externalPoints:                       # in the procedure
    copy:
      state:
        from: ready.json
        public: {items: endpoints, path: private_network, absent: true}
        restricted: {from: acl.json, address: ip}           # a restore step: <cli> acl set $(copy.allowedAddresses) ...
        fileOutputs: {ca: {from: cert.json, path: content}}
  actions:
    verify:
      - files: {/tmp/ca.pem: "$(copy.outputs.ca)"}
        exec: [<dump-tool>, "sslrootcert=/tmp/ca.pem"]
```

A restore or close step may run once per item of a list that an earlier step of the same action wrote, for a tool
without a shell that takes one item per call: `forEach: {from, items, as, where}` names the file, the list in it (its
top level when `items` is unset), the name the step reads an item by and, optionally, which items count
(`where: {path, equals}`, `{path, notEquals}` or `{path, prefix}`), with `whereAll`, a list of further conditions of
that form, each of which an item must meet as well. A boolean or number reads as its JSON text (`equals: "false"`). The step's arguments and environment read the item's fields as
`$(each.<as>.<path>)`. An empty list runs the tool not at all, the first call that fails ends the step, an item that
lacks a field the step names fails it before any call, and all calls share the step's own time. Such a step writes
no file, and only such a step names `$(each.…)`.

```yaml
    restore:
      - exec: [<cli>, database, list, "instance-id=$(copy.id)", --output, json]
        stdout: {file: /work/dbs.json}
      - forEach: {from: dbs.json, as: db, where: {path: name, notEquals: <system-database>}}
        exec: [<cli>, privilege, set, "instance-id=$(copy.id)", "database-name=$(each.db.name)", user-name=<verifier>, permission=readonly]
```

The copy counts as reachable publicly until a restore step's output shows that `state.public` does not hold. A
condition (`{items, path, equals}`) holds when any item has a value at `path`, equal to `equals` when set; with
`absent: true` it holds when an item has none there. Write the public condition as what a private endpoint has, with
`absent: true`, rather than what a public one has: a tool that leaves out an empty field of a public endpoint, or one
that shows an endpoint in a shape the procedure does not know, then counts the copy as public instead of private.

!!! warning
    A provider CLI may omit an empty object from its JSON, such as a public endpoint's `load_balancer: {}`. A public
    condition on that field then never holds and every copy counts as private. Name the private endpoint's field with
    `absent: true` instead.

It is exposed while a step's state shows it admitting addresses beyond the policy's allowed ones (any address, without
`copyAccess.allowedAddresses`): from the end of the step whose state first shows it so to the end of the step whose
state shows it restricted or private, or to its close or release. The Restore's `exposedSeconds` sums these stretches,
the measure `yoink_external_copy_exposed_seconds` follows while one is open. A procedure whose maker's copies are never public, or that accepts a
public copy, sets `externalPoints.allowPublicVerify: true`; without it the verify steps do not start for a copy that
is not shown private.

A copy is never kept while it is reachable publicly. When a restore that keeps its copy (`beside`) ends, however it
ends, and its copy is not shown private, the coordinator runs the `close` steps once. One of them writes the file of
`copy.state` again; the copy stays only if that file then shows that `state.public` does not hold. Without a close
action, after close steps that fail and for a copy still shown public, the copy is released like a restore test's,
and the Restore fails (`TargetNotIsolated`) unless it had failed already.

`externalPoints.copies` says where a file of the list action shows the copies restores made: `from`, `items`, `id`
and `name` as for the points, and `public`, the condition that holds while a copy is reachable publicly (without it
every listed copy counts as public). The platform reads only items whose name starts with `yoink-copy-`. It uses
them to find a copy whose restore steps ended without reporting it, such as a restore Job that was ended after its
time, and to watch every copy that is not dealt with independently of what its steps report.

While a copy of one of the policy's DataSets is not dealt with, from the start of its restore steps until it is gone,
the policy's listing runs every 30 seconds instead of at `pollEvery`, with the list credential. Where the procedure says
where the listing holds each copy's access list (`copies.restricted: {from, items, address}`: a file that maps each
copy's ID to its access list, `items` and `address` within that list as for `copy.state.restricted`), a listed copy
that is public and whose list does not lie within `copyAccess.allowedAddresses` is exposed; without `restricted`,
every public listed copy is. The ledger records since when the listing shows a copy exposed (`observedExposedSince`)
and for how long it did in stretches that ended (`observedExposedSeconds`), and
`yoink_external_copy_exposed_seconds` counts from the older of that and the steps' own observation, and `yoink_external_copy_exposed_since_timestamp_seconds` is that start as a Unix time, which the chart's `YoinkExternalCopyExposed` ages itself (`time() - …> 60`), so it fires between the coordinator's passes. Once the listing
has shown a copy exposed for longer than `copyAccess.releaseExposedAfter` (default `1m`), the coordinator ends the
restore: it deletes its running restore, verify or close Job, fails the Restore (`TargetNotIsolated`), takes the
copy's ID from the listing where no report named it yet, and starts the release at once, also for a `beside`. It
records every list Job that ended before it judges, so a listing that ended since the last pass and shows the copy
restricted, private or gone ends the stretch first; a list Job that ended without a listing leaves it open. The
Restore's `exposedSeconds` then adds the listing's stretch from its start, or from `copy.exposedUntil` (when the
steps' newest stretch ended) where that is later, so the time both saw counts once.

Between listings the coordinator can read one copy itself, where the procedure declares an `access` action and
`externalPoints.copies.access: {from, id, name, public, restricted}`. Its steps read the copy by `$(copy.id)` with
the policy's list credential in the platform's namespace for external points, and may name `$(copy.name)` and the
policy's `$(source.<name>)`, never a run secret or the point. A reading counts only when the object in `from` has the
copy's ID and name; a reading that fails, or shows another object, is unknown and counts as exposed. A known reading
that shows the copy restricted or private ends the stretch at the end of its Job, an exposed or unknown one opens a
stretch if none is open, and the limit stays `releaseExposedAfter`. The coordinator reads the copy every 10 seconds,
one reading at a time, while its stretch is open or its newest reading was unknown, and records every ended reading
before it judges, as it does the listings. A restore step with `restricts: true`, the step whose output first shows
the copy restricted (it writes the file `copy.state.restricted` reads, such as the read of the access list right after
the step that sets it), is followed by a `hold-<n>` container that names the copy and holds the restore
for 30 seconds; the coordinator reads the copy at once while its maker shows it stable, and the restore goes on after
the hold whatever that reading shows. The steps count the copy exposed until a step's file shows it restricted, so a
hold before that step would count as exposure. Admission refuses `restricts` without an `access` action, `restricts`
on a step that does not write the file `copy.state.restricted` reads, and an `access` action without `copies.access`.

A list step may run once per item of a list an earlier list step wrote, such as once per listed copy for a tool that
shows one access list per call: `forEach: {from, items, as, where, key}` as for a restore step, with `where.prefix`
to pick the items whose field starts with a value. Its file maps each item's value at `key` to what the tool printed
for it, and is `{}` for no item.

```yaml
  actions:
    list:
      - exec: [<cli>, instance, list, --output, json]
        stdout: {file: /work/instances.json}
      - forEach: {from: instances.json, as: copy, key: id, where: {path: name, prefix: yoink-copy-}}
        exec: [<cli>, acl, list, "instance-id=$(each.copy.id)", --output, json]
        stdout: {file: /work/acls.json}
  externalPoints:
    copies:
      from: instances.json
      id: id
      name: name
      public: {items: endpoints, path: private_network, absent: true}
      restricted: {from: acls.json, address: ip}
```

!!! warning
    A release step may run again after it succeeded. Write its command so that it does not fail for a copy that is
    already gone, or wrap the tool's own "ignore missing" option.

!!! warning
    Without `externalPoints.copies` the platform cannot find a copy that its restore steps did not report. The data
    set then warns until a person looks for the copy's name at the points' maker, removes the copy there and
    confirms it (see [copies that are not dealt with](#copies-that-are-not-dealt-with)). Declare it whenever the
    maker's listing can show copies.

A `Restore` of an External DataSet names the point by its maker's ID and runs as a drill or beside the store:

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: Restore
metadata: {namespace: <namespace>, generateName: <store>-snapshots-}
spec:
  dataSetRef: {name: <store>-snapshots}
  mode: drill                           # or beside; never into
  recoveryPointRef: {id: <point id>}    # as the listing names it
  reason: "Check the snapshot from before the upgrade"
```

Admission asks what it asks of every Restore, the right to update the store, and refuses a data set whose policy
names no restore credential or whose procedure declares no restore action: its points are observed only. The
coordinator then runs one Job per action in the namespace for external points:

1. **List again.** The list action, with the list credential. The point must stand in this listing as a ready point
   of the DataSet's own resource; a stale listing is never restored from.
2. **Restore.** The restore steps, with the restore credential. The Restore fails before this Job when that Secret is
   missing or has not changed for longer than `restoreMaxAge`, so nothing is made with a credential that looks
   long-lived.
3. **Gate.** A copy that is neither shown reachable only privately nor restricted fails the Restore before verify,
   unless the procedure sets `allowPublicVerify`.
4. **Verify.** The verify steps, without any credential of the points' maker. For a step with `bind: store` the
   coordinator copies exactly the keys the grant gives of the store's Secret into the namespace for external points,
   as a Secret the verify Job owns, and the format names the variables.
5. **Find.** Only when the restore steps ended without reporting a copy (the Job was ended, its Pod is gone, or its
   steps failed before they named one) and the procedure declares `externalPoints.copies`: the list action again,
   every 10 minutes, until the listing holds a copy under this Restore's name. That copy passes the release's guard
   and is then closed or released like a reported one. A listing started an hour after the restore steps ended that
   holds no such copy shows that none was made.
6. **Close or release.** For a drill the release always, also after a failure or a stop: one Job per attempt, a new
   one every minute while the copy is not shown reachable only privately and every 10 minutes otherwise, until one
   succeeds. Every attempt inspects the copy first, so one whose inspect cannot show this run's copy fails without
   calling the tool. Where the procedure declares `externalPoints.copies`, a failed attempt is followed by a listing
   (Job `x-gone-<attempt>`): when it holds no copy of the copy's name, the copy counts as gone at its maker, such as
   one a person deleted there, and is released. A beside keeps its copy for the person, and the outcome names it, unless
   the copy is not shown reachable only privately: then the close steps run, and a copy they do not show private is
   released.

#### Copies that are not dealt with

From the start of its restore steps a copy counts as reachable publicly, until a step shows it private, it is
released, or it is known that none was made. The DataSet's `status.external.openCopies` lists every copy that is
reachable publicly, not released where a release was due, or left by a Restore that was deleted before it ended.
The list comes from a ledger of copies in the journal, so deleting a Restore never removes a copy from it. A copy leaves it when:

- a release removed it or a close showed it private;
- a search found that it was never made;
- a person confirms that it is gone, by naming it in the DataSet's annotation
  `yoink-backup.org/external-copies-gone` (the copies' names, separated by commas or spaces). The coordinator
  records the confirmation in the journal, after which the annotation may go. A copy whose Restore still runs
  cannot be confirmed.

Use the annotation for a copy the platform cannot release itself: one its restore steps did not report where the
procedure declares no `externalPoints.copies`, or one of a Restore that was deleted while it ran. Look for the name
`yoink-copy-<the Restore's UID, 12 hex digits>` at the points' maker first, and remove the copy there.

| Where | What it records |
| --- | --- |
| The Restore's `status.external` | The restore's record: `point` (`id`, `created`, `location`), `copyName`, `copy` (`id`, `name`, `outputs`, `public`, `restricted`, `created`, `privateSince`, `shownPublic`, `exposedSeconds`), `exposedSeconds` (how long the copy was exposed, all stretches summed), `isolation: provider`, `credentialAgeSeconds`, `publicSince` (since when the copy counts as reachable publicly), `closed`, `exposedRelease` (when the coordinator ended the restore for an exposure its listing saw), `findAttempts`, `findTried`, `released`, `releaseAttempts`, `releaseTried` and `unreleased` (why a copy may still exist) |
| The journal and the DataSet's `status.restores` | The [restore's record](#restore-records), which outlives the Restore, with the whole `status.external`; the DataSet's status shows `copy`, `exposedSeconds`, `released` and `unreleased` of it, which the console lists on the data set's page under **Restores of these points** |
| The Restore's steps | `list`, `restore`, `verify`, `find`, `close` and `release`, each with its state and message; the Jobs stay for an hour with their steps' logs |
| The journal's ledger of copies and the DataSet's `status.external.openCopies` | The copies that are not dealt with (`copyName`, `id`, `restore`, `uid`, `finished`, `publicSince`, `exposedSince`, `restricted`, `unreleased`, and the listing's `observed`, `observedID`, `observedExposedSince`, `observedExposedSeconds`), from the start of the restore steps and also of Restores that are deleted: one ConfigMap per data set (`yoink-external-copies-<digest of namespace/name>`, annotated `yoink-backup.org/data-set`, key `copies.json.gz`), which also keeps `confirmedGone` for a copy a person confirmed gone. The console lists them on the data set's page under **Copies that are not dealt with** |
| The DataSet's condition `ExternalCopyUnreleased` | True while a copy may still exist that should be gone: a release was due and did not succeed, the copy was not reported, or its Restore was deleted before it ended. It names the Restores; `yoink_external_copies_unreleased{dataset}` counts them |
| The DataSet's condition `ExternalCopyPublic` | True while a copy is not shown reachable only privately, with the Restores' names and since when; `yoink_external_copies_public{dataset}` counts them and `yoink_external_copy_public_seconds{dataset}` is how long the oldest has counted as public. `yoink_external_copy_exposed_seconds{dataset}` is how long the oldest has been exposed by its steps' own state: from the end of the step whose `copy.state` file first showed `state.public` holding without the access list's restriction, while no later one showed it private or restricted, and 0 while no state showed it public, such as while the copy is provisioned without an endpoint, and once it is released. Alert on it for a short exposure limit |
| The policy's condition `RestoreCredentialFresh` | False while the restore credential is missing or older than `restoreMaxAge`; `yoink_external_restore_credential_age_seconds{source}` is its age |

A tier schedules the restore tests of its stores' external points:

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupTier
metadata: {name: <tier>}
spec:
  externalPoints:
    restoreTests:
      - {every: 7d, select: [latest]}   # a drill of the newest listed point, once per slot
```

The scheduler creates one drill per rule and slot for each External DataSet whose store a Sealed DataSet registers
with that tier, of the DataSet's `status.external.newestPoint`, and records the next one in the DataSet's
`status.nextRestoreTest`. A store that no Sealed DataSet registers, such as one whose own data the platform does not
back up, may name its tier itself: the policy's `tierAnnotation` (or a subject's own, which stands before it) names
the store's annotation, such as `yoink-backup.org/tier`. Enrollment copies its value onto the External DataSet as
the annotation `yoink-backup.org/external-tier` and follows it when it changes, and the scheduler tests the points on
that tier's rules. The tier of a Sealed registration always wins over the annotation. A store without a tier, such as
one opted out on purpose, gets no restore tests: its external points stay observed only. A tier the annotation names
that no BackupTier declares tests nothing either: the DataSet's condition `TierKnown` turns False with reason
`UnknownTier`, `yoink_external_tier_unknown{namespace, data_set}` is 1 and the chart's `YoinkExternalTierUnknown`
warns. The tier's own `restoreTests` never apply to external points. For a copy that
stays, request a Restore with `mode: beside` and a reason.

The record says `isolation: provider`, since the platform's isolation check cannot run inside a copy its maker
hosts, and the outcome says that an external point has no capture to compare the copy with: verify shows that the
copy reads, not that it equals something sealed. The record lies in the journal like every restore's, which the
coordinator writes with its own role, so it needs no grant from the broker.

!!! warning
    A copy whose ID the platform does not know is never released by guesswork. When a restore Job ends without its
    report (its node was lost, say), or reports something that is not this run's copy, the Restore fails, its
    `status.external.unreleased` names the copy a person must look for at the points' maker
    (`yoink-copy-<restore>`), and the DataSet's condition stays True until that Restore is deleted.

!!! note
    The credential's age counts from the Secret's last change (its creation, or the newest write its metadata
    records). The coordinator reads the Secret's metadata for it and never uses its keys.

## Coordinate procedure runs

`yoink coordinator --cluster <name> --journal <namespace> --image <repository@sha256:…> --isolation-probe
<name>=<host>:<port>` runs in each cluster and executes procedure-bound DataSets without a person or a harness.
Replicas elect one leader through a Lease in the journal namespace, the platform's protected namespace for frozen
catalogs, approvals and step tickets. Each replica serves `/metrics` and `/healthz` on `--listen` (default `:9090`); the
leader sets `yoink_coordinator_pass_timestamp_seconds` whenever a pass listed every run and moved each one once, so
a rollout's health check can require a recent pass.

- **Scheduling.** For every Registered DataSet the coordinator creates one `Backup` per slot of its tier's `captureEvery`
  (slots are counted in UTC from midnight: a day's slot starts at midnight and a week's on a Monday), named `<dataset>-<yyyymmddthhmmz>`. While a DataSet's previous run is
  unfinished, its next slot gets no Backup: the gap stays visible instead of runs piling up. An operator who may create
  Backups in a namespace can request a capture the same way.
- **The first slot.** A new store may still be provisioning when its data set's first slot comes, and a capture then
  fails although nothing is wrong. So a scheduled Backup of a data set whose subject has never been Ready waits for it,
  see [the subject's readiness](#the-subjects-readiness).
- **Freezing.** The first move of a run freezes the registered declarations (`freeze-capture`) into an immutable Secret
  in the journal and records its digest in `status.catalog`. Every later move reads those bytes back by that digest.
- **Bindings.** A step's `bind` names a procedure capture binding. Its `grantRef` names a `ClusterBackupGrant`, which says
  per subject kind which Secret of the DataSet's namespace holds the credential and which keys the step receives; its
  `configRef` names a `ClusterBindingFormat`, which maps those keys to environment variables. The coordinator copies
  exactly the granted keys into an immutable Secret owned by the step's Job. The step sees them as files under
  `/bindings/<bind>/` and as the format's variables. Neither the procedure nor the app operator names a Secret. A
  grant may also give `files` (groups of items of named Secrets and ConfigMaps of the namespace, which the coordinator
  copies into a Secret and a ConfigMap of the Job, mounted read-only per group), a `serviceAccountToken` (a projected
  token of the step's own account for one audience, mounted in the step containers alone; the dispatcher and the claim
  admit no other token there, and the coordinator refuses the API server's audiences, which it reads from its own token)
  an `apiServerToken` (for a subject that is a ServiceAccount of the DataSet's namespace whose annotation
  `yoink-backup.org/api-server-token` names the grant, and that the chart lists in `coordinator.apiServerTokenAccounts`:
  a token of that account for the API server, which the coordinator requests per step with the TokenRequest API,
  expiring with the Job's deadline and at most after the grant's `expirationSeconds`, 600 to 3600, by default 3600,
  and bound to the Job's own Secret `<job>-api-token`; the step receives it with the cluster's CA certificate as the
  keys `token` and `ca.crt` of its binding, the one way a step signs in to the cluster, see the
  [security model](security-model.md#admission-and-authorization)) and a `volumeSnapshot` (a frozen copy of a claim of
  the subject: a VolumeSnapshot of the named class restored into a claim of the Job, mounted read-only). The format places them (`filePaths`, `tokenPath`, `volumePath`; by default
  `/bindings/<bind>.files/<group>`, `/bindings/<bind>.token`, `/bindings/<bind>.volume`), never in the step runner's
  own directories. What a step was granted goes when the step ends. A volume restored from a snapshot can only be
  attached where its source is, so a run that binds a `volumeSnapshot` requires its source volume's node affinity for
  every step Pod, from the first: the run volume is provisioned where that Pod lands, beside the frozen copy.
  A granted Secret, ConfigMap or key that does not exist yet, as while a new store is not ready and its provisioner
  has not written its credential, is waited for: the steps stay prepared, the Backup's `message` names what is
  missing, and each pass looks again. What has not appeared within the step deadline from when the steps became due
  fails the run as `InputMissing`, not as `InvalidDeclaration`.
- **Steps.** Each capture step is prepared from the frozen catalog (`prepare-step`), stored as an immutable ConfigMap,
  built as a suspended Job and released through the dispatcher with an approval kept in the journal. The Job runs in
  the DataSet's namespace with the service account `yoink-step`, which may only read its own Pod and claim the one
  ticket that names it. Its Job and Pod carry the label `yoink-backup.org/data-set` with the DataSet's name, so
  the namespace's network policies can give one DataSet's steps what they reach and no other's. The step's result (its digest, stdout length and SHA-256, and scalar outputs) comes back as the
  container's termination message; the next step's request pins it. A run volume (`--storage-class`, `--run-volume`)
  holds `/point` and `/work` across the steps.
- **Step Pods.** Consecutive steps of a phase (capture, prepare, restore, verify, into) that share their security
  context (the same binding, account and network) run in one Job: after the claim and the install, each step runs in
  an init container of its own, named after it (`capture-1`), in its own image, at its own size, with its own
  writable directories, plan and attempt directory, and the platform's `done` container ends the Pod. Kubernetes runs
  them in order and stops at the first that fails; the steps after it are recorded as not run. One ticket and one
  approval cover the Job's steps in order. A step that binds nothing joins the steps around it whatever they bind,
  and mounts none of the binding's credentials; only the steps that bind receive them, and the dispatcher refuses any
  credential in another step's container. A credential is never mounted at, below or above a directory the Pod's steps share (`/work`,
  `/point`, `/tmp`, the program), so it stays in its step's container. A step starts a new Pod at another binding, account or network, at a
  materialize, and when it reads what a step of its group produces (a capture step's stdin from an earlier step's
  stdout, or an earlier step's output): its document is frozen before the group starts. The seal, the fetch and the
  target always run in Pods of their own. Each step's status, attempts, exit code, result and kept log come from its
  own container. A new Job of a run that mounts its run volume prefers the node of the run's newest Pod that
  mounted it, where the volume is still attached. The coordinator watches its runs' Jobs and Pods, the policies' list Jobs, the
  Backups and the Restores, and makes its next pass as soon as one changes; its interval (`--every`) only catches what a watch misses.
- **Seal.** Once every capture step succeeded (`Captured`), a seal Job runs the platform's program alone in the
  DataSet's namespace as `yoink-seal`, the only account the broker lets write procedure points, and only for a Backup
  that finished its capture. It checks every reported file against its step's length and SHA-256, then writes one
  encrypted `yoink-point-tar` payload of `catalog.json` (the frozen declarations), `evidence.json` and `point/`, and its
  manifest of kind `procedure`, through the broker's presigned grants. A mismatch leaves no manifest. The run volume is
  deleted once the point is sealed; `--offline restore` writes the point as a `.tar`.
- **Object sets.** A `versionedObjectSet` artifact (`inventory: /point/<path>`, `source: <input>`) keeps an object
  store's bytes off the run volume: a capture step writes an inventory of the exact versions the point needs, JSON
  `{"objects": [{"key", "versionId", "size", "sha256"}]}` (`sha256` hex and optional; every key once, an exact version;
  `null` for an object written while the bucket's versioning was off, whose copy the seal reuses only while its
  `Last-Modified` is unchanged, since a later write replaces it in place). The chart ships that document as JSON Schema
  (`files/schemas/object-set-inventory.schema.json`, held to what the seal reads by a test), so a procedure's own tests
  can check the inventory its capture writes before a capture runs; any other field fails the seal. The seal Job reads them from the source bucket with a job-owned copy of the credential of the one
  capture binding that reads that input (files `endpoint`, `region`, `bucket`, `access-key-id`, `secret-access-key`),
  stores each version in the objects repository like a bucket data set's object, or references the copy of the
  previous point while it is within the reuse window, and fails on a size or SHA-256 that differs from the inventory.
  A stored object's ID derives from the namespace's object key (HKDF-SHA-256 from the restore master, like the chunker's
  key), the data set, the version and its 28-day epoch (`repository.DerivedObjectID`), so the names tell nothing
  without the key. After an object's last part the seal writes its record `objects/<id>/record.age` (its index entry,
  encrypted to the point's recipients); a later attempt that derives the same ID asks the broker what is stored
  (`POST /v1/stored`) and references a copy whose record matches the inventory's size and SHA-256 and is within the
  reuse window, so a seal that stopped, failed or met a rollout is not stored again; parts without a record are no
  complete copy, and the attempt stores the version anew under the next derived ID. The parts' and the records' grants
  go a batch of up to 64 at a time (`POST /v1/uploads`), shared by the object workers.
  It moves four objects at once (`worker.DefaultObjectWorkers`), or as many as the object set artifact's `workers`
  (1 to 64; the most any of the point's sets names), each one part at a time: the workers bound what they hold in
  memory. A materialize moves sixteen objects at once (`MaterializeObjectWorkers`, where a 136 GB set reached the
  link's limit at 150 MB/s), or as many as its step's `workers` (1 to 64), but no more than the point's objects and about one per
  64 MiB of their bytes (the manifest's checks `objects` and `objectBytes`; `ObjectWorkersFor`), so a small set's Job
  asks for little. Each Job's resources follow its workers and what they were measured to use: a materialize's
  (`MaterializeResourcesFor`) requests 65m CPU and 38 MiB per worker and 300m and 512 MiB besides, a seal's
  (`SealResourcesFor`), whose workers mostly wait on the stores, 10m CPU and 96 MiB per worker and 100m and 512 MiB
  besides; their limits leave room above that and for every worker's part. The seal keeps each version's
  metadata from its source (its content headers and its `x-amz-meta-*` user metadata) in the index, and a restore
  writes it with the object.
  Each set's index follows `catalog.json` in the point as `objectsets/<artifact>.json`, the manifest's check
  `objectset/<artifact>` holds its SHA-256 and its `references` list the stored objects. The broker lets the seal account
  read its data set's newest point for that reuse and nothing else. A fetch hands the indexes over beside the catalog;
  `--offline restore` writes each set's objects under their keys into `<run>.objectsets/<artifact>/`.
- **Point outputs.** A capture step's string `outputs` (`{type: string, file: /work/<name>}`) are its later capture
  steps' `$(point.outputs.<name>)`, and the seal records them in the point's manifest as the checks `output/<name>`,
  so every restore, verify and into step of the point reads them too, such as the ID of the native run a tool's own
  restore needs. The manifest is not encrypted: an output is a short word (up to 128 letters, digits and `:._+-`),
  never data, and the seal refuses any other. A point sealed before points recorded outputs has none.
- **Chains.** A procedure whose points are deltas, such as the objects an append-only store added since the last
  point, declares `chain: {from, to}`, two outputs of its capture steps. A capture step reads where the data set's
  newest point ends as `$(chain.previousTo)` (empty before the first point), which the coordinator reads from the
  manifests through the broker (`POST /v1/chain`, its own identity only). The seal records both bounds in the
  manifest's checks `chain/from` and `chain/to` (short words of letters, digits and `:._+-`, never data), and the
  Backup fails (`VerifyMismatch`) unless the point starts where the newest point ends; the coordinator decides that
  once, before the seal begins. Every Restore of such a point, in every mode, fails the same way before it fetches
  anything unless the point before it in the repository ends where it starts, so a gap or an overlap in the chain is
  never silent. The first point, with none before it, starts where its capture says (the day its history begins, say),
  as does the oldest point a retention keeps. An `into` of such a data set fails, since it
  moves one point. To restore the whole of such a data set, write
  every point from a date on with `--offline restore --since <time>`, oldest first.
- **One run at a time.** One Backup of a DataSet runs at a time: a Backup that would start while another of the same
  DataSet has started and not finished, or while an older one has not started either, waits without starting anything
  and says in `status.message` which run it waits for; it starts at the coordinator's next pass after that run ended. A
  delta procedure's points (`chain`) must follow each other, and two captures of one store at once only cost twice.
- **Status.** `Backup.status` records the phase (`Running`, `Captured`, `Succeeded`, `Failed`), the catalog digest,
  every step with its Job, digest, state, output evidence and failure message, and the sealed point's repository run.
  A restarted coordinator continues from these records.

- **Replacement checks.** A replacement (`spec.replaces` of a procedure or a runtime) is checked structurally when a
  point restores (its artifacts, its target profile), and the coordinator also proves that it restores the points it
  takes over. Each succeeded Backup records what its catalog froze (`status.procedure`: kind, namespace, name, UID,
  generation and spec SHA-256; `status.runtimes`: each frozen runtime's kind, namespace, name and image digest;
  `status.runtimeImages`). Whenever a procedure or runtime declares replacements, new or changed (its generation), the
  coordinator lists per data set the retained points (succeeded Backups) whose frozen generation or image the
  declaration replaces, as a restore would decide it: a runtime takes over only the points frozen with itself (its kind,
  namespace and name), never those of another runtime that shares the image. It starts a drill `Restore` of the
  oldest and of the newest of each replaced generation or image (`spec.replacementCheck`: the declaration's kind,
  namespace, name and generation, what it replaces and which point; the restore reviewer admits it from the
  coordinator only, never beside a tier rule). One check runs at a time in the cluster. A data set whose tier runs no
  restore tests (`restoreTests` empty) is skipped, as its tier decides. The declaration's status records each check
  (`status.replacementChecks`: `replaced`, `dataSet`, `point`, `which`, `restore`, `result` Pending, Running,
  Succeeded, Failed or Skipped, `message`; a check of a point the declaration no longer takes over is dropped at the next
  pass) and the condition `ReplacementsVerified`: True once every check passed (or
  none was needed), False naming the failed ones, Unknown while some still run. The leader serves
  `yoink_replacement_checks_failed{kind, namespace, name}`, and the chart's alert `YoinkReplacementCheckFailed`
  (`metrics.prometheusRules`) fires while one is above zero. A point the check restored stays as it was: the drill
  restores into the isolated target as every restore test does.

- **Change tests.** A procedure's content digest (`internal/contentdigest`, definition `yoink-content-digest-v1`) is
  one SHA-256 over what decides how its steps run: its spec (with `points` defaulted), the spec of every runtime a
  `runtimeRef` anywhere in it names (their files and image digest and platform, not the image's `sources`, which only
  say where a cluster pulls from) and the digest of the platform image the steps' program comes from. A deployment may
  carry the value as the annotation `yoink-backup.org/content-digest` on its procedures; `yoink check-deployment`
  refuses one that differs from what the build computes from the render. On every DataSet of External points labelled
  `yoink-backup.org/change-test: "true"` (the enrollment copies the label from the store onto the External DataSets it
  derives), the coordinator starts a drill `Restore` of the newest point whenever the digest of the DataSet's procedure
  changes, under its own identity like the tiers' restore tests (`spec.changeTest`: the digest and the platform image
  the steps run with, which the restore reviewer admits from the coordinator only, in mode drill and beside no other
  record). A Sealed point restores with the procedure it was captured with, which a change does not reach, so a
  registered DataSet of Sealed points with the label is first captured with the current procedure: a `Backup` (trigger
  `change-test`, the same `spec.changeTest`, labelled `yoink-backup.org/scheduled: change-test`), which waits while
  another Backup of the DataSet runs, and while its namespace is held or a storage quota refuses captures, as the
  scheduler's Backups do (served as the result `held` or `refused` of stage `capture` until it starts), and once it succeeded, a drill of exactly the point it sealed, under the
  Backup's name. A registered DataSet also labelled `yoink-backup.org/change-test-recover: "true"`, whose procedure declares `recover`, says its store is a disposable fixture: its change test recovers the captured point over that store instead of drilling it (a `Restore` in mode `recover` with `finalPoint: Skip`, the same `spec.changeTest` and the reason that names the change test, which the reviewer admits from the coordinator only for a DataSet with the label), so the drill runs first and then the recover steps, and a change of the recover steps is proven too. Such a recover holds and checks no stopped workload, since the fixture's app may run. The capture counts for the history like any other Backup, but is kept while its drill has not
  finished. The platform image is `--change-test-platform-image`, else `--image`, so a cluster can test the build
  another cluster will run. The drill's and capture's name carries the digest, so content that did not change starts
  nothing; only the DataSets whose procedure's digest changed are drilled, and a runtime or platform image that several
  procedures share changes all of theirs. A newer digest stops the captures and drills of an older one that still run,
  through the normal stop (reason `superseded by digest <digest>`), which releases their copies. A capture or drill
  that failed with a transient class (`Evicted`, `ImageUnavailable`, `SourceUnreachable`) runs once more as
  `<name>-retry` (a retried capture's drill takes the retry's name), once per change test. So does a capture that
  failed while its subject or a readiness ref was not Ready, whatever its class: a failed Backup records which one and
  why in `status.notReadyAtFailure`, by the rules of [the subject's readiness](#the-subjects-readiness), and the retry
  waits until all of them are Ready again (served as the result `subjectNotReady`), for at most the tier's
  `captureEvery` after the failure; then the change test stays failed and the coordinator logs that it is not retried; each step is bounded by the
  list deadline. Every Restore of External points records `status.procedureDigest` and `status.stepImage` before its
  first step. The leader serves `yoink_procedure_tested{namespace, data_set, procedure, digest, restore, stage, result}`
  (1; `stage` `capture` for a capture, whose `restore` is the Backup's name, or `drill`; result `running`, `succeeded`,
  `failed`, `superseded` or `stopped`) and `yoink_procedure_test_started_timestamp_seconds` and
  `yoink_procedure_test_finished_timestamp_seconds` with the same labels but the result. A change test passed when its
  drill succeeded; a failed capture fails it as a failed drill does.
- **Restores and restore tests.** For every tier rule `restoreTests: [{every, select: [latest]}]` the scheduler creates
  one drill `Restore` per slot for the DataSet's newest sealed point, labelled `yoink-backup.org/scheduled:
  restore-test`; restore admission accepts drills from the coordinator's identity (`restore-admission --scheduler`).
  A person's drill runs the same way. A point's steps run the runtimes its catalog froze, unless the runtime of the same
  kind, name and namespace now declares a frozen image replaced (`spec.replaces`: `digest`, `reason`, for an image with a
  defect found later): then they run that runtime's image, and each step records it in `status.steps[].runtime`; the
  point's recovery services run the replacing image too.
  The coordinator reads the point's frozen catalog from the broker (`/v1/catalog`,
  its own identity only), and a fetch Job as `yoink-fetch` restores the point onto a Restore-owned run volume: the
  broker grants the point only while an unfinished Restore of the DataSet names it, and the fetch checks the manifest,
  the catalog and every captured file against the steps' evidence. The target needs nothing of the point, so it starts
  while the fetch runs, and the first restore step waits for both. A procedure's optional `prepare` steps run beside the
  fetch too, before the target, as `yoink-prepare` and without the run volume, so they never see the point: each may read the store's
  live credential through a `prepareBindings` grant, as a capture binding reads its source, and its `secret` outputs
  (files of `/work`, or for at most one of them the step's standard output, as the program prints it, for a tool
  that writes no file; at most 1 KiB each) leave its container only encrypted with age to the run's own recipient, whose
  identity the coordinator keeps in the journal. The coordinator opens them and keeps them in an immutable Secret of
  the Restore per prepare step, labelled as the target's, which goes with the target, as do the run's identity and the
  credential's copy. A `RecoveryService` mounts the secrets it names with `files[].prepared` (a projected volume of
  those Secrets, read-only). The coordinator then starts the target profile's
  private services (`ClusterRecoveryService`: a runtime, generated credentials, a request-scoped volume, readiness and
  outputs) as `yoink-target`, and runs the procedure's restore and verify steps through the dispatcher, bound to the
  services' outputs by the profile's bindings and their `ClusterBindingFormat`. Their string outputs (`outputs`, files
  of `/work`) are recorded in `status.checked`; when the procedure names one of them as `restoredCount` and it is "0",
  the Restore succeeds with the reason `RestoredNothing` ("restored nothing: restore-1 reported 0 objects") instead of
  `Verified`, and its record's class is `RestoredNothing`. Before a service starts, the first init
  container of its Pod, `yoink isolation-check` from the platform's image, proves from inside the target that it
  can change no other system: a DNS query over UDP and TCP to the cluster's DNS servers (the coordinator's nameservers
  and the target's own `resolv.conf`), and a connection to the API server (the coordinator's and the one the kubelet
  names) and to every endpoint of the coordinator's configuration on the addresses the coordinator resolved, each
  within 2 s, must reach nothing, and no ServiceAccount token may be mounted. The endpoints are the coordinator's
  `--isolation-probe <name>=<host>:<port>` flags (repeatable, at least one; for example
  `--isolation-probe object-storage=s3.region.example:443`): what else a target must not reach, such as the
  infrastructure's API and object storage. Each is reported as the check `<name>`, a lowercase DNS label other than
  the built-in `dns-udp`, `dns-tcp`, `api-server` and `service-account-token`. Its termination message is a JSON
  report of the checks' names, addresses and results. A check that reached anything, found a token, could not tell or left no readable report fails the Restore
  as `TargetNotIsolated` before any restore step runs; `status.isolation` records either outcome (`checkedAt`,
  `result` `Isolated` or `NotIsolated`, `message`, and each service's `checks`), and the target step's message says
  it. A `RecoveryTargetProfile` may instead name a `RecoveryService` of the DataSet's namespace (`kind:
  RecoveryService`), which may also run a `BackupRuntime` of the namespace, pass its image's entrypoint `args` and
  mount `files`: directories of read-only files, each the named keys of one ConfigMap or Secret of the namespace, which
  the kubelet mounts and the coordinator never reads, or files rendered from the service's generated credentials
  (`files[].credentials.items`: a file name and its template, which may reference `$(credentials.<name>)`, a
  certificate's `$(credentials.<name>.crt)` and `$(credentials.<name>.key)`, and `$(service.host)`; the coordinator
  renders them into the immutable Secret `<service>-files` of the Restore). Such a service may also declare
  `certificates` (at most 4 names: per Restore, an ECDSA P-256 key and a self-signed certificate of the service's host,
  its short names and the loopback address, valid 7 days and its own trust anchor, kept beside the credentials as
  `<name>.crt` and `<name>.key` and referenced wherever credentials are), and further `containers` of its Pod (at most
  4, each `name`, `runtimeRef`, literal `args`, `env` that may name one credential per variable, `writablePaths` and
  `resources`): each runs its runtime's image, which the catalog freezes like the server's, shares the Pod's network
  (so a helper such as the server's own store listens on the loopback address alone and no other Pod reaches it), the
  data volume and the file directories, with the same restrictions as the server; the Pod is ready when the server is.
  A reference to a credential or certificate the service does not declare fails the Restore as `InvalidDeclaration`. The catalog freezes the services and their runtimes with the
  capture. A profile without services starts no target: its restore and verify steps work on the run volume alone.
  A restore step `materialize: {artifact, destination,
  preserveObjectKeys: true}` runs no procedure command: a platform Job as `yoink-fetch` reads the object index the fetch
  wrote, checks it against the point's manifest and against the capture's inventory in the point (every inventoried
  version there, nothing else), and puts every object of the set back under its key with its metadata, fetched by
  version from the objects repository, checked against the index's size and SHA-256 and decrypted, into `work/<name>`
  (the run volume's `/work/<name>/<key>`, which later steps read; a key that is no relative path fails the step) or
  into the bucket of a target binding `target.<binding>` whose output Secret holds `endpoint`, `region`, `bucket`,
  `access-key-id` and `secret-access-key`, which it creates first on a fresh target (one it owns already counts as
  made), checking each object's size and metadata there. It writes over no existing key. A drill writes only a sample
  of the set into a target bucket: the smallest object of each form the set holds (keys that start with `@`, keys with
  `%`, spaces, plus signs or bytes beyond ASCII, nested and flat keys, an object of several parts, objects with
  metadata beyond their type, an empty object, versions written with and without the source's versioning), then
  objects in the order of their keys' SHA-256 within `sample: {maxObjects, maxBytes}` (64 objects and 512 MiB by
  default), the same for every drill of a point. It reads each sampled object back whole and compares its bytes and
  metadata; every other object it reads from the repository, checks and discards, so the drill checks the whole set
  while its target holds the sample alone and needs room for it only. A directory of the run volume holds the whole set
  in every mode. An into's steps (`actions.into`) may materialize a set too, into `into.<binding>`: the bucket of an
  into binding of the target, whose grant gives a Secret's `endpoint`, `region`, `bucket`, `access-key-id` and
  `secret-access-key` and nothing else; the Job gets a copy of them it owns, writes the final point's whole set
  straight into that bucket, which must exist and hold no object (an existing store is never written over), creates
  no bucket, and checks each object's size and metadata there; its later steps verify the store against its
  `writtenInventory`. `writtenInventory: /work/<file>` receives the inventory of what the step wrote, in the capture's
  format, which the verify steps compare the destination against. `keysFrom: /work/<file>` names a file an earlier
  restore step wrote, `{"keys": [...]}`: the step writes exactly those keys into its destination, in every mode and
  instead of the whole set or a sample (which it excludes), and still checks every object; a key the set lacks or one
  listed twice fails it as `InvalidDeclaration`, naming no key. So a step that reads the capture's inventory can pick
  the part of a large set a later step needs, such as one data set of an engine's repository. `verifyWithin: <hours>h`
  (for example `720h`) lets the drills of a large set share the reading: a drill reads back every stored copy written
  since the previous drill could see it (the tier's shortest restore-test interval and a day's margin before the
  drill), and of the older copies the slice of its slot (the SHA-256 of the copy's ID modulo the slots, as many slots
  as that interval fits into `verifyWithin`, the slot counted from the drill's creation), so that drills on schedule
  read every copy at least once within `verifyWithin`; what it writes it always reads and checks, and a copy whose
  index records no store time is always read. Without a restore-test rule in the tier, and in a restore, it reads
  every object. `Restore.status.objectSets` records per step the objects and bytes it checked, those it wrote,
  whether it wrote a sample or the chosen keys, how many copies it skipped as read within `verifyWithin`, its time
  and its rate, and the step's message says the same. The target, its credentials and the
  run volume are removed before the Restore records `Succeeded` or `Failed`. A Restore is bound to its data set's
  identity, not to one registration: the cluster, the namespace and the store the DataSet protects (its subject's
  `apiVersion`, `kind` and `name`). A point an earlier registration took, before the store and its DataSet were
  deleted and recreated, restores into the recreated store, and the Restore records that registration's DataSet UID
  in `status.pointDataSetUID`; a point of another store is refused (`InvalidDeclaration`, naming both). Selecting the oldest retained point, and modes other than `drill`, follow.
- <a id="restore-records"></a>**Restore records.** Every Restore leaves a record that outlives it, whatever its
  mode (a restore test, a separate copy, an `into`, also as a switchover's data step) and whoever made its point.
  When a Restore ends, the coordinator writes the record into the journal and only then reports the end in the
  Restore's status: one ConfigMap per data set (`yoink-restores-<digest of namespace/name>`, labelled
  `yoink-backup.org/component: restore-records`, annotated `yoink-backup.org/data-set`, key `restores.json.gz`) with
  the newest 500 records, oldest first. A record holds the Restore's `restore` name and `uid`, `namespace`,
  `dataSet` and `mode`; who asked (`requestedBy`, or the tier rule in `schedule`) and the `reason`; the `tier` its
  times are held to (the rule's, else the data set's); `started` (the request) and `finished`, `seconds` between
  them, and `dataAgeSeconds`, from the point's time to the request, which is what a restore at that moment loses;
  how it ended (`phase`, and `class` and `message` of its outcome); the `point` and the `backup` run it lies in; the
  `target` store a separate copy made or an `into` wrote; and for an external point the whole `status.external`.
  The DataSet's `status.restores` shows the newest 10 in short (`restore`, `mode`, `requestedBy`, `reason`, `tier`,
  `finished`, `phase`, `point`, `seconds`, `dataAgeSeconds`, `copy`) and, when they are older than those, the newest
  restore test and the newest restore a person asked for; the console lists them on the data set's page under
  **Finished restores**. No restore writes a record object into a repository. When the coordinator starts, it
  writes the record of every finished Restore that has none, as one that ended under an earlier version, with the
  time its outcome was recorded as its end and in the order the restores ended.
- **Runtime files.** A runtime may add `files` to its image for every step that runs it (`mountPath`, `items`: each
  file's name and content, at most 64), mounted read-only and executable from the step's plan ConfigMap; the step runs
  only when they match its frozen document byte for byte. The mount path is absolute, outside the step runner's
  directories and apart from the step's `writablePaths`. A step's command is found on its image's own PATH. A runtime
  that replaces a frozen image (`spec.replaces`) brings its files to that image's points; naming its own image there,
  it replaces its earlier declarations of that image (other files or path), so a fixed script reaches points frozen
  with the same image, while a point frozen with exactly its declaration runs as frozen. A step that ran a
  replacement records the image that ran and the frozen one, why, and the digests of both declarations
  (`status.steps[].runtime`: `digest`, `replaces`, `reason`, `spec`, `replacesSpec`). A recovery service runs its
  runtime's image alone and refuses a runtime with files. A procedure that needs more than one image runs each step in
  the one it needs (`runtimeRef` per step) and hands the next step files in `/work`.
- **Runtime user.** Every container of a step runs as the step user 65532 in its group, which owns the run volume,
  unless its runtime names another non-root user (`user`): an upstream image that keeps its program to its own user,
  such as one whose installation directory is that user's alone. Then the step's container and its seeds run as that
  user, still in the step group, and the dispatcher admits the step only so. A step's runner writes its files group
  readable (0640), and the platform's materialized files are too, so steps of different users read each other's.
- **Runtime capabilities.** Every container the platform starts drops every capability, escalates no privilege and has
  a read-only root file system. An upstream program that carries a capability as a file capability cannot execute
  there, such as kube-apiserver's `cap_net_bind_service`, so its runtime names it (`capabilities: [NET_BIND_SERVICE]`,
  the one capability a restricted Pod may add): its steps, their seeds and its recovery service containers add it back,
  and the dispatcher admits a step only so. The procedures' tests and the offline replay run their containers with the
  same security context (`internal/containertest`, `coordinator.ContainerSecurity`), so an image that cannot run under it
  fails there first.
- **Step output to `/work`.** A step's `stdout` names one artifact (capture only), `discard: true`, or a `file` of
  `/work` (every phase but `prepare`), which the later steps of its run read: the file appears whole only after the
  command succeeded, and never replaces an existing one.
- **Procedure replacements.** A procedure may declare earlier generations of itself replaced (`spec.replaces`: `uid`
  and `generation`, `uid` alone for every generation before the declaring one, `digest`, the SHA-256 of a frozen
  spec as JSON with sorted keys, for an object since deleted, or `allEarlier: true` for every older generation of its
  kind, namespace and name: of the same object, or of one deleted before it was created, which a point whose run
  started before its creation shows; and a `reason`). A point frozen with a replaced
  generation restores, verifies and moves into a store with the declaring procedure's actions, artifacts and runtimes
  (those the point did not freeze come from the cluster); its DataSet, target profile, recovery services and frozen
  runtimes stay as frozen. The replacement applies only when every artifact the declaring procedure names is one the
  point's procedure froze, of the same type and path, and both name the same target profile; otherwise the Restore
  fails as `InvalidDeclaration` and says which. `status.procedure` and each step's `procedure` record the generation
  that ran, the frozen one it replaced (`uid`, `generation`, `digest`) and the reason.
- **Writable directories.** A step's root file system is read-only; besides `/work` and `/tmp`, a procedure action
  may declare `writablePaths`, each an empty directory of the step's own container (never one of the step runner's).
  One that must hold what the step's image ships there, such as the configuration directory a tool renders into beside
  its own files, is also listed in `seedFromImage`: before the step starts, a container of the step's own image copies
  that directory (files with their modes, directories and symbolic links) into the empty directory, which the step
  then mounts in its place. What the step's user may not read is left out, since the step could not read it in place
  either. Nothing crosses images, and a seeded directory is always one of the step's
  `writablePaths`.
- **Sizes.** A procedure action and a recovery service may declare `resources`: `limits` of `cpu` and `memory`,
  both required, and optional `requests`, none above its limit (an omitted request is its limit). The step's runtime
  container and the target service then run at exactly that size, which the dispatcher holds a step's Job to; without
  a declaration they keep the coordinator's defaults (1 CPU and 2 GiB, 100m and 256 MiB requested). The seal, fetch,
  claim and install containers keep fixed sizes of their own. The catalog freezes the procedure and the target's
  recovery services with the capture, so a Restore of a point runs at the sizes it was captured with; a point whose
  catalog predates the frozen recovery services starts them as currently declared. Every container is bounded in CPU
  and memory, as a namespace whose quota bounds `limits.cpu` and `limits.memory` requires.
- **Why a step failed.** A failed step, Backup and procedure Restore name a class of the platform's failure catalog
  (`internal/failure`) in `reason`, which the console, the command line and the MCP server explain in the same plain
  words. The platform finds most classes itself: what Kubernetes saw of the step's Pod (`OutOfMemory`, `Evicted`,
  `ImageUnavailable`, a Job's deadline as `Timeout`), a full ResourceQuota (`QuotaExceeded`), data that is not what its
  record says (`VerifyMismatch`), a declaration that does not resolve (`InvalidDeclaration`), a granted Secret,
  ConfigMap or key that did not appear within the step deadline (`InputMissing`), a restore test's target
  that did not prove its isolation (`TargetNotIsolated`), the tool's failure
  (`ToolFailed`) or its own (`PlatformError`). What only the tool's words tell apart, a procedure action declares:
  `failures: [{class: AuthenticationFailed, pattern: "password authentication failed"}]`, where the class is one the
  catalog lets a procedure declare (`AuthenticationFailed`, `PermissionDenied`, `SourceUnreachable`,
  `VersionMismatch`, `StorageFull`, `DataInvalid`) and the pattern an RE2 expression a line of the tool's standard
  error matches. The step runner reads the tool's standard error for them, line by line, and keeps no line; the first
  match classes a failed exit, which is `ToolFailed` without one. A procedure that declares another class or a pattern
  that does not compile registers nothing (`InvalidProcedure`), so no class reaches the console that it cannot explain.
- **What a step logged.** A procedure step's tool writes its standard error to the step container's own; its standard
  output carries the backup's data and goes only where the procedure says. The cluster's log shipper drops the
  container `step` of the step Pods and every container of a Restore's target service, so neither reaches the cluster's log store.
  Once an attempt ended, or when its run ends, and before the coordinator removes its Pod, it keeps the log
  of the attempt's tool or service container as a `StepLog` of the [archive API](#the-archive-api) in the run's
  namespace, `<run uid>.<step>.<pod>`, labelled with the run, the step and the attempt: at most 1 MiB, its beginning
  and end with the cut marked, with how much it kept and how much the container wrote. The log can quote the data, so
  the console and the MCP server read it with the person's own identity (`statusview.ReadStepLogs` lists a run's,
  `statusview.ReadStepLog` reads one), and the API server shows it only to a person who may read the namespace's Pod
  logs. Keeping a log never holds up a run: what cannot be kept is logged and skipped. The coordinator deletes a run's
  StepLogs when it prunes the run; its role needs `get` on `pods/log` and `create` and `deletecollection` on
  `steplogs`, and it never reads a StepLog.
- **Permissions.** `internal/permissions/declared/<role>.yaml` declares every Kubernetes API request each component
  makes, one file per role a deployment gives it, as RBAC rules: `cluster` for its ClusterRole, `namespace` for its Role
  of the same name in its one namespace (the coordinator's journal, for example) and `subjects`, the verbs on the
  deployment's subject and input kinds. The tests hand the code they test recorded clients that name the roles whose
  code it is (`internal/permissions/recorded`; code several components run names each of them), and every package
  fails on a request its roles' declarations do not grant. `yoink permissions` prints all roles with the build's
  version, and the image holds that document at `/permissions.yaml`,
  so a deployment's pin step can read the declaration of exactly the version it pins and check its roles against it.
- **Deployment check.** `yoink check-deployment --image <ref> [<file>]` checks a deployment's rendered manifests
  against the build before the deployment runs it. Every container of the image must run one of the in-cluster commands
  (each subcommand of `worker` apart), with flags its flag set takes and values they parse: the set is
  the one the command parses when asked for help (`internal/flagset`), so it is exactly the build's. Each command line
  then runs through the command's own checks of its arguments, as far as the command goes before it reaches the
  cluster, its keys or its files (`internal/validate`, `serve.Validated`): a flag the build requires and the render
  omits fails here, as does a deployed command that does not validate its line. Every file a
  command reads at start (`serve.DeploymentFiles`, such as the copier's and the reader's `platform.json`) must come from
  a ConfigMap or Secret of the render through the container's mounts and pass the check the command runs on it, which
  also gets the whole render, for a check that reads what else the deployment declares. The render's ExternalPointPolicies
  and their ClusterBackupProcedures then run through the coordinator's own checks of every step of every action, with
  the values the action gives it (the policy's source, a point's and the copy's declared outputs), as the coordinator
  runs them when it builds each Job: a step it would refuse fails the render, named by policy, action and step. The
  CRDs the render carries are compared with the build's own (`deploy/charts/yoink/files/crds` at its commit, which the
  binary embeds) in every version the build serves: each field of the build's schema, in spec and status, must be in
  the render's with the same type, the values the build's take and no field the build's do not require, or the API
  server prunes or refuses what the build's components write and read; a newer CRD that takes more fits. A missing
  field, type, value, CRD or version fails the render, named by CRD, version and path. A render that carries none of
  the build's CRDs (`crds.install: false`) is not compared. It prints a line per container that fits and fails with every one that does not, so a deployment that runs it with the
  binary of exactly the image it pins learns of a chart that does not fit before it deploys.

## The archive API

The in-cluster command `yoink api` (`internal/archive/archiveserver`) serves the backup platform's archive API, an
aggregated Kubernetes API in the group `archive.yoink-backup.org/v1alpha1`. It keeps what the platform holds outside
the cluster's state and lets people read it through the API server, so `kubectl`, the web console and the MCP server read
with the person's own identity and the cluster's access rules. It serves two kinds: `StepLog`, what one
attempt of a run's step, or one service of a Restore's target, wrote to its error output, and `RecoveryPoint`, one
backup run's point in the cluster's repositories.

- **Who may do what.** The API server authenticates every caller and passes them on through its front proxy; `yoink api`
  checks the proxy's client certificate and asks the API server with a SubjectAccessReview whether the caller may do what
  they ask. The coordinator creates StepLogs; a person reads them where they may read the namespace's Pod logs, which the
  platform's roles grant together. A StepLog never changes: there is no update and no watch.
- **Where it lies.** Each StepLog is two objects in the cluster's log bucket, under
  `logs/<namespace>/<run uid>/<step>/<pod>`: the object without its log in clear (`.json`: names and counts) and the log
  itself encrypted with age (`.<StepLog UID>.age`). The UID ties the ciphertext to the writer that published the metadata.
  Earlier archives use `.age` and remain readable and removable. After a rollback to an older archive server,
  reading text from newly written logs requires upgrading the server again. Only `yoink api` holds the decryption identity. It derives it
  with HKDF-SHA-256 from a seed of at least 32 random characters, which the hosting generates, so no key is made by hand. Its name is
  `<run uid>.<step>.<pod>`, which places it there, and it carries the labels `yoink-backup.org/run`, `step` and
  `attempt`. A list leaves the logs out; a get returns one with its log, at most 1 MiB, its beginning and its end.
- **How long.** As long as its run: the coordinator deletes a run's StepLogs (by the label `run`) when it prunes the
  run, and the log bucket's lifecycle expires whatever is left after the run archive's two years, so a log never
  outlives the time its run stays browsable. A namespace that goes takes its StepLogs with it: the namespace controller
  deletes them through the API (deletecollection).
- **Recovery points.** A `RecoveryPoint` (`<data set>.<run>`, labelled with the data set's `yoink-backup.org/data-set`
  and the manifest's `kind`) is read from the repositories, never stored: `yoink api` lists `<cluster>/<namespace>/` in
  the in-region and the remote repository (and each region's objects repository, for the points that reference stored
  objects) and reads each point's manifest, its clear catalog and its file list, never a part. It carries the point's ID (its manifest's SHA-256, what a Restore names), run, times, kind, tier, size and digest,
  what it captured (`logicalBytes`) and what the repositories hold for it (`storedBytes`, the sum of its copies),
  the registration its catalog was frozen for, the Backup that made it, a copy per repository that holds it with the age
  reader's state (`Visible`, `MissingParts`, `Unverified`), the manifest's lock and the copy's `size` (`ownBytes`: its
  own objects; `referencedBytes`: every object it references, in full; `storedBytes`: both; `uniqueBytes`: its own
  objects and the referenced ones no other point of the data set at that site references, absent while a manifest of
  the data set there cannot be read; no `size` where the site's objects repository is not listed for a point that
  references objects), and whether a DataSet of its name
  exists now, which `yoink api` asks with its own ServiceAccount (`get` on `datasets`); a get adds the point's files. It
  is read-only: get and list, no watch. A namespace's listing is kept 60 s in each replica; a get reads its point fresh.
  The repositories are read with an identity of their own, `backup-catalog-<cluster>`, which may only list and read
  them: the log bucket's key never reads a repository, and that identity never the log bucket.
- **Downloads.** The subresource `recoverypoints/download` streams a chunked point's files:
  `GET .../namespaces/<namespace>/recoverypoints/<data set>.<run>/download?path=/point/<path>&offset=<n>&length=<n>`
  reads a range of one file as the file list names it, without `path` a range of the tar of all its files
  (`point/<path>`, as a restore expands them). Its own right, `get` on `recoverypoints/download`, allows it, which no
  built-in role aggregates and `get` on `recoverypoints` does not include: the chart's ClusterRole
  `yoink-point-downloader` grants it, bound by the hosting where a person or agent may download. `yoink api` holds no
  key: it hands the broker (`--broker <URL>`, with its projected token of audience `backup-broker` in
  `--broker-token-file`) the person as the API server authenticated them, and the broker, the only holder of the
  restore master, asks the cluster again with a SubjectAccessReview, decrypts only the chunks of the range and records
  the download. One request reads at most 64 MiB, so a large file is read in ranges that each end within the API
  server's request timeout; the answer's headers `Yoink-Size` and `Yoink-Digest` give the whole length and the file's
  SHA-256. Every download is a structured log line of the broker (`download`: user, cluster, namespace, data set,
  point, file, offset, bytes, time), the counters `yoink_broker_downloads_total` (by data set and outcome: `served`,
  `failed`, `refused`) and `yoink_broker_download_bytes_total`, and an Event `PointDownloaded` (`PointDownloadFailed`
  for one that failed before or during streaming) on the DataSet that names the person, the file, the point and the bytes.
- **Run it.** `yoink api --bucket <bucket> --region <region> --identity-seed <seed file> --cluster <cluster>
  --points site-a=<bucket> --points site-b=<bucket> --objects site-a=<bucket> --objects site-b=<bucket>
  --site site-a=region-a --site site-b=region-b --s3-endpoint region-a=<base URL> --s3-endpoint region-b=<base URL>
  --log-key-dir <dir> --catalog-key-dir <dir> --tls-cert-file <cert> --tls-private-key-file <key>`, every region's object
  storage named by `--s3-endpoint` (`--s3-path-style` for one that addresses buckets by path), with the log bucket's key
  in `--log-key-dir`, a directory of its `--log-site` (default: `--region`) with the key files of that site's driver
  (`--driver <site>=<driver>`; the bucket lies in `--region`), and the catalog
  identity's in `--catalog-key-dir`, one such directory per site, named after it; both are read at every use, so a
  rotated key needs no restart, and no key comes from the environment; the delegation flags are
  the Kubernetes API server library's (`--authentication-kubeconfig`, `--requestheader-*`, …), which default to the
  in-cluster configuration. `tests/test_lab_yoink_api.py` runs it in a kind cluster (`YOINK_KIND_LAB=1`).

## Procedure restore admission

The in-cluster `restore-admission --cluster <installation> --cert <serving-cert> --key <serving-key>` command serves `POST /validate-restore` on HTTPS port 8443. It checks a proposed v1alpha2 `Restore` for an isolated drill or separate copy. The request names a local DataSet and a recovery-point ID. Kubernetes first checks the caller’s permission to create the request. The webhook resolves the DataSet’s current subject and asks Kubernetes whether the same user, UID, groups and extra claims may update that exact resource. It checks enrollment again so an instance opt-out, source replacement or conflicting registration takes effect before the next reconciliation. It stamps `spec.authorization` with the data set's identity (`cluster` and `store`: the `apiVersion`, `kind` and `name` of the store the DataSet protects) and, as a record, the registration it found (`dataSetUID`, `dataSetGeneration`, `subjectUID`). The webhook resolves no point: the coordinator restores only a point of that identity, whichever registration took it, and the dispatcher releases its steps only while the current DataSet is of it. A Restore needs its DataSet and its store to exist: without them the webhook refuses with "the store <kind>/<name> does not exist in <namespace>; recreate it to restore this point" (or names the missing DataSet), so a client offers the restore once both exist again.

A restore `beside` puts a copy next to the live data, where the namespace's apps may reach it. That is safe only for a kind whose data is inert without its app (a PostgreSQL database, a bucket, a state file), so a procedure declares how: `spec.beside.store`, the new store the coordinator creates, and the into steps (`actions.into`, through `intoBindings` with `from: target`) that write into it, the same steps a Restore in mode `into` runs. A procedure that declares no `beside` refuses it. A kind whose restore runs the restored service itself (a secrets store, an identity provider, a source code host) restores only as a drill, into a target proven unreachable, or by a switch of the store's owner. The new store is an object of the subject's own API version and kind in the subject's namespace, named `<subject>-restore-<the first 8 characters of the Restore's UID>` (the subject's name shortened so the name stays within 63 characters), labelled `backup.yoink-backup.org/restore: <Restore UID>` and annotated with the Restore's name, without an owner. Its spec holds the subject's fields that `spec.beside.store.copy` names, as dot-separated paths below `spec` (at most 32), such as the instance that places a database next to the live one; a field the subject does not set stays unset, and nothing else is copied. For example:

```yaml
spec:
  beside:
    store:
      copy: [spec.instanceRef, spec.size]
  intoBindings:
    targetOwner: {from: target, grantRef: <grant on the store kind>, configRef: <binding format>}
  actions:
    into:
      - bind: targetOwner
        exec: [<restore tool>, ...]
```

The coordinator fetches the point first, then creates the store and records it in the Restore's `status.target` (`apiVersion`, `kind`, `name`, `uid`) as soon as it exists, in the step `store`. That step waits until the store connects: until the grant of every into binding the into steps bind resolves on the new store to Secrets and ConfigMaps that hold the granted keys, which the store's provisioner writes once the store is ready. A store that does not connect within the step deadline fails the Restore as `Timeout`. Then the into steps write the point into the new store through grants on it and report what they checked (`status.checked`), and the Restore succeeds as `Restored`, naming the store. The coordinator never deletes the new store, not when the Restore fails, is stopped or is deleted: it stays until a person removes it, and a failed Restore's message says so. A store of that name the Restore did not create (no label of its UID) fails it as `InvalidDeclaration` and is left untouched. The coordinator creates the store with its own account, so its ClusterRole grants `create` on the store kinds (`enrollment.clusterSubjectReads`) besides `get` and `list`; the webhook therefore admits a new Restore in mode `beside` only from a requester who may `create` the data set's kind in its namespace, besides updating its store. It refuses one whose DataSet's procedure declares no beside with "<procedure kind> <name> does not declare beside: beside restores only kinds whose data is inert without its app; restore this kind as a drill or a switch", and the coordinator fails one it meets anyway as `InvalidDeclaration`, by the point's frozen procedure. A procedure whose `beside` declares no store, copies a field outside `spec`, or comes without into steps registers nothing (`InvalidProcedure`), and the CRD refuses it.

A restore in mode `recover` overwrites the data set's own store (its subject) with a chosen point: the recovery of a store whose data was lost or damaged. A procedure declares how in `spec.recover`: a `description` of what a recover overwrites and loses, in plain words, where `$(point.time)` becomes the time of the point's run; the workloads of the namespace that must run no Pod while it writes (`stopped`, Deployments and StatefulSets by name); and the recover steps (`actions.recover`, commands only), which bind the live subject through `recoverBindings` (`from: subjectRef`) and check what they wrote. For example:

```yaml
spec:
  recover:
    description: rolls the store back to $(point.time); everything written since then is lost
    stopped: [{kind: Deployment, name: <the app's writer>}]
  recoverBindings:
    owner: {from: subjectRef, grantRef: <grant on the store kind>, configRef: <binding format>}
  actions:
    recover:
      - bind: owner
        stdin: {artifact: <artifact>}
        exec: [<restore tool>, ...]
```

The webhook admits a new recover only from a person who may update the store, with a reason, naming its point and neither a target nor an import, of a DataSet whose procedure declares `recover`; it refuses one whose procedure does not with "<procedure kind> <name> does not declare recover: its points restore only as a drill, beside or into another store", and External points never recover. `spec.finalPoint` (`Take`, the default, or `Skip`) is a recover's alone. The coordinator records the description with the point's time in `status.overwrites` before anything runs; takes a final point of the subject with a Backup of its own unless the Restore skips it (`status.finalBackup`, `status.finalPoint`); restores the chosen point into its private target and verifies it there, as a drill does (the step `drill`), and removes that target; fails the Restore as `SubjectNotReady` while a stopped workload asks for or runs a Pod, checked again before each recover step, which runs in a Job of its own; then runs the recover steps through grants on the subject as admission found it, records their string outputs in `status.checked`, and succeeds as `Recovered`, naming the final point. A point whose frozen procedure declares no recover, or whose procedure declares a chain, fails as `InvalidDeclaration`. The platform never stops an app: `yoink restore --mode recover` stops the stopped workloads with the person's identity and keeps them in the Restore's annotation `yoink-backup.org/stopped-workloads` (kind, name, replicas), starts them again once the recover passed, and leaves them stopped when it failed. While a recover runs, the chart's policy `yoink-recover-hold` (`files/policies/recover-hold.yaml`, with its binding always installed) refuses scaling a stopped workload above 0, through its scale subresource too, changing its Pod template, and creating a deleted one again above 0 (as a self-healing deployment tool would), naming the Restore: the coordinator writes its parameter object, a ConfigMap of the journal namespace labelled `yoink-backup.org/recover-hold` with the recover's namespace, its stopped workloads and the Restore, when the recover starts, and removes it before the Restore says it ended. While a recover runs, every other Backup of its DataSet waits for it, naming the Restore, since a capture would read a store half restored; the recover's own final Backup does not. The coordinator's ClusterRole reads Deployments and StatefulSets (`get`) for the check.

The webhook identity needs reads of DataSets, procedures, enrollment policies, namespace and subject metadata, and permission to create SubjectAccessReviews. Restrict reachability to the API server and configure its validating webhook with a trusted service certificate and fail-closed admission. Admission records permission to request recovery. Execution must separately verify the selected point, grants and frozen procedure, recheck authorization, and provision an isolated target. Cutover requires its own confirmation.

## Run a frozen procedure step

The protected launcher runs `yoink procedure-step --digest sha256:…` inside the selected Linux tool image for each native capture, restore or verification action. The existing `install` command can supply the static worker to the image through a read-only volume. The platform and native images must both match approved digests. This command is available for isolated qualification.

Mount `/run/yoink/plan/step.json` read-only. The launch document contains version 1, runID, phase, one-based stepIndex, a positive timeout, and the complete v1alpha2 dataSet and procedure objects with their Kubernetes UIDs and generations. The runtime object names its kind, name and selected image digest. The binding matches the action's bind name. Supply resolved non-secret scalars, explicitly bound environment variable names in inheritEnv, and fileEvidence keyed by stdin artifact with its bytes and SHA-256 digest. Pass the SHA-256 of the exact document independently on the command line. Never put credential values in the document. The worker selects argv and declared streams from the frozen procedure. Scalar expansion preserves argument boundaries. A whole list parameter expands to multiple arguments. An argument's `$(env.NAME)` stays in the document; the worker replaces it with that variable of the step's own environment (its `env` or its binding's) when it starts the program, for a tool that takes a value only as an argument, and runs nothing when the environment lacks the name.

For new launchers, issue version 2 and include the complete v1alpha2 `runtimeResource` and `targetProfile` snapshots from the catalog. Their UIDs and generations are part of the launcher digest. The procedure's runtime kind selects either the DataSet namespace or the cluster catalog. A plain `targetProfileRef` resolves in the scope of the procedure. The worker checks that the image digest matches the frozen runtime, the profile requires private request-scoped encrypted storage, and recovery bindings and target scalar names are declared in that profile. A capture also freezes the target profile for eventual recovery. The launcher must authenticate these resources and verify that the actual Pod or guest implements the selected target. Version 1 remains readable for earlier qualification snapshots.

Before launching, authorize the caller, registered subject, procedure, runtime and source or isolated target grants. Provide only their scoped credential mounts or environment variables. Run in an isolated process namespace as an unprivileged user, with a read-only image, no API token, bounded scratch and a hard container deadline. Mount the run's `/work` and `/point` at the same paths across its steps. Prepare parent directories for declared artifacts. Fence the target and mount verified inputs read-only during restore and verification. On capture, seal and independently verify the entire point after every required step succeeds. Direct file arguments and native tools that write multiple files rely on that point-level verification.

Give each step attempt a private durable writable directory at `/run/yoink/attempt`. The worker creates `started` exclusively before launching the command. A successful step publishes `result.json` with its launch digest, captured scalar outputs and the SHA-256 and length of any stdout artifact. Native stdout and stderr never go into the worker log. A started attempt without a committed result needs reconciliation before another attempt, particularly after a command that changed its target. Treat this local result as a worker report. Keep authoritative run state and point signatures outside the tool container.

For Kubernetes, the trusted launcher creates a suspended Job in the DataSet's namespace, so the captured data stays in that namespace until it is encrypted. It creates a single coordination.k8s.io/v1 Lease in its journal namespace before releasing the Job. The Lease starts without a holder or acquisition time. Its platform-prefixed annotations bind `account` (full service account username), `job-uid`, `step-digest` and `expires-at` (RFC 3339). The controller supplies the same digest to both containers. It must enforce that the Pod template, pinned images, plan mount, namespace, and service account are controlled by the platform. Restrict Pod creation, exec, ephemeral containers and token issuance there.

Run `procedure-claim --journal <namespace> --ticket <lease> --digest <sha256>` as a trusted init container with a short-lived Pod-bound Kubernetes API token. Set `restartPolicy: Never` and `automountServiceAccountToken: false`. Mount the token and API CA only in this init container. Give the dedicated service account self-identity review, read access to Pods in the execution namespace, and get/update on that single named Lease. The init container authenticates its Pod UID and Job owner and records its claim through a resource-version-checked update. Even a retry from the same Pod fails once claimed. Keep this evidence through reconciliation, including after a lost API response or a worker crash. A separate operator decision is required to authorize a new attempt with an uncertain earlier outcome. A protected coordinator can issue the ticket and release the suspended Job through the dispatch command.

A set authority can bind a boot and runtime kit by adding `kitSHA256` to the signed set. It is the `sha256:` digest of the exact DSSE payload bytes signed by the independent execution authority with purpose `application/vnd.yoink.recovery-kit.v1+json`. For such a set, also pass `--kit kit.dsse --kit-key execution-authority.pem --kit-platform linux/amd64 --kit-media /first --kit-media /second` to `restore-set`. The set and kit must have disjoint Ed25519 trust keys, including during key rotation. Both kit and member data must verify before the command publishes its output. For guest import, add `--kit-archives` to the same restore command. Each pinned runtime arrives at `ready/kit/images/<manifest-hex>/image.tar` alongside the recovered members. The reader verifies bytes directly into each archive and publishes the set after all its members and kit assets pass.

Kit version 1 names a Linux platform (`linux/amd64` or `linux/arm64`), a `files` array and a `runtimes` array of OCI manifest digests. Each file has a unique lower-case basename, a role, a positive byte size and its full `sha256` digest. Supply one file each for `launcher`, `kernel`, `guest-rootfs` and `guest-executor`. Include every external `launcher-library` needed by the selected launcher. A kit can also declare one `host-isolator` executable such as Bubblewrap and its own `host-isolator-library` files. These files are staged under `kit/isolation`, separately from the VMM and its libraries in `kit/boot`, so the two can use different builds of the same loader or library. The set pins the entire kit and the reader verifies each file before publishing the recovered data. A Linux host still needs the appropriate kernel facilities and device access. Each medium is an OCI image layout with the named files also stored under `blobs/sha256/<hex>`. For each file and complete image, the reader tries media in order until one verifies. The resulting private directory holds the exact signed inventory, boot files and complete OCI layouts. The command stages data and tools for a separate launcher. Live capture issuance, executable procedure authorization, isolated guest boot and application verification are separate operations.


### Dispatch an approved Kubernetes step

After authorizing the source binding and fencing the target, the coordinator creates a suspended native Job in the DataSet's namespace. It retains the admitted Job returned by Kubernetes, including its UID and defaulted spec. Its first init container invokes `procedure-claim --journal JOURNAL --ticket TICKET --digest STEP_DIGEST`. Its sole application container invokes `procedure-step --digest STEP_DIGEST` with the frozen runtime image. Supply each invocation as an explicit absolute command with arguments, pin every image by digest, set a positive Job deadline, disable automatic token mounts and mount the claim token only in the first init container.

When a capture consumes a Kubernetes Secret, the coordinator creates a fresh immutable Opaque Secret in the Job's namespace. Reserve its name until the Job and every Pod have terminated. Its sole owner reference is the admitted Job. Set the platform annotations `step-digest`, `grant-ref`, `grant-config-ref` and `grant-source-uid` from the approved step, the frozen capture binding and the live subject or named input. The Secret contains exactly the keys used by this action. Mount only explicit, required items read-only in the native container or select individual keys in its environment. The source grant remains outside init containers.

Put `captureSecret: {"name":"<per-attempt name>","uid":"<Secret UID>","resourceVersion":"<exact version>"}` in the protected approval. Before ticket issuance the dispatcher reads that named Secret and checks its version, immutability, ownership, declared source and selected keys. Scope its Kubernetes permission to `get` with the exact Secret resourceName in the execution namespace. Keep tenant accounts and competing credential writers outside that namespace. Kubernetes resolves Secret mounts by name when the Pod starts. The provisioner must retain the approved object and avoid recycling issued names. Target credentials and non-Secret mounts are separately authorized by the coordinator.

The private approval JSON contains `version: 1`, the installation `cluster`, the approved source `subjectUID`, the admitted `job`, the `journal` namespace, the `ticket` name, `expiresAt` in RFC 3339, `stepDigest` and `step`. The last field contains standard base64 of the exact version 2 frozen step bytes. The coordinator pins the complete approval bytes independently of the read-only mount.

```console
yoink procedure-dispatch --cluster staging --approval /approved/attempt.json --digest sha256:<approval-digest>
```

For capture, include a `captureInputs` map keyed by every name in the DataSet's `spec.inputs`. Each entry records the Kubernetes `uid` and opaque `resourceVersion` used to approve its binding. The dispatcher reads current metadata for exactly those named objects. Grant the dispatcher `get` on each approved object by resource name in its scope. A missing, deleting, replaced or updated input keeps the Job suspended. Revalidate the binding and issue a fresh approval after a change. A DataSet with no additional inputs uses an empty map or omits it. Restore and verification use the retained point and isolated target, so their approvals omit live capture inputs.

The dispatcher checks the frozen procedure, target and runtime declarations, current DataSet registration and subject UID (for a restore or verify step, that the current DataSet is of the point's data set identity), and live Job identity and spec. It issues the Lease, then records the approval digest on the Job and unsuspends it with a resource-version check. Retrying the same approval after a lost response reconciles the original Job and ticket. A consumed or unrelated ticket cannot release a suspended Job.

For a request-bound restore or verification Job, add `--follow` to report progress on the operator's original Restore. Grant the dispatcher `update` on the `restores/status` subresource for that request name. The dispatcher retries temporary API outages and polls the named Job every two seconds and reports its start, completion or failure, including timestamps supplied by Kubernetes. The web console receives these changes through its existing watch. Restarting the same approved dispatch resumes observation of the original Job. Individual Job successes leave the recovery in progress until the coordinator validates the application result and records the outcome. A failed Job marks the request failed.

Give the dispatcher enrollment lookup access, get and update on the approved Job, and get and create on tickets in the protected journal namespace. The worker receives only its claim identity in the init container. The coordinator must authorize the actor, credentials, artifact mounts and target before issuing the approval. Automated fleet scheduling and target provisioning still need integration.

For an operator-requested restore or verification, the coordinator includes the exported `restoreRequest` in the pinned approval and the selected `recoveryPointID` in the frozen version 2 launch. Run the request dispatcher with `--history`, `--receipt` and at least one independently configured `--history-key`. These arguments require a request-bound approval. Yoink! verifies point membership in the signed history for the original DataSet UID. Before issuing the step ticket it checks the current registration and reads the original unfinished Restore by namespace and name with the dispatcher's scoped get permission. Its UID, mode, requested point, subject and admitted requester must match. A missing, replaced, deleting or finished Restore stops a new dispatch.

The protected coordinator must prepare verified point bytes and bind the correct read-only mounts and isolated target to that same launch. The stored Restore selects the point and records the original authorization. Scheduled drills and captures use the coordinator's separate scheduling authority.

### Freeze the declarations for a registered capture

A protected coordinator can run the following command with its scoped Kubernetes service account before preparing capture Jobs.

```console
yoink freeze-capture --cluster staging --namespace shop --dataset orders --to /private/catalog.json
```

The command rechecks enrollment and writes one private file containing the DataSet, procedure, isolated target profile, default runtime and all runtime overrides used by capture, restore and verify. Each declaration includes its spec, name, scope, UID and generation. The snapshot also identifies the live subject and pins each named input by UID and resource version. The command prints the SHA-256 of the completed file. An existing output path is preserved on retry.

Give the coordinator the enrollment lookup permissions and named read access to the selected catalog resources and input metadata. Keep the output on protected request-scoped storage. Use these declarations when building the native steps and sealing their dependency inventory. Before approving execution, resolve the target profile’s service image and configuration references and stage the pinned runtime bytes. Credential issuance and independent recovery-point signing take place separately.

Use the digest printed by `freeze-capture` to prepare a native step. For a restore or restore test, obtain the catalog and its trusted digest from the selected recovery point. Run the planner on the runtime's declared Linux architecture.

```console
yoink prepare-step --catalog /private/catalog.json --digest "$CATALOG_DIGEST" --request /private/request.json --to /private/step.json
```

For example, a coordinator preparing the first capture action could supply this request.

```json
{"phase":"capture","stepIndex":1,"runID":"orders-nightly","timeout":"5m","inheritEnv":["PGDATABASE","PGHOST","PGUSER"]}
```

Step numbers start at one within each of `capture`, `restore` and `verify`. The catalog supplies the command, binding, target profile and runtime, including any per-step runtime override. The coordinator supplies the authorized environment variable names for a bound step, scalar values for declared expressions, and verified `fileEvidence` keyed by artifact name for a step that consumes stdin. For a request-bound restore or verification it also supplies the signed history's `recoveryPointID`. Keep credentials out of the request and launch document. Supply them to the native container through its authorized binding.

The command validates the launch and prints its SHA-256 after publishing a new private file. The dispatcher uses those bytes and digest in its separate approval.
