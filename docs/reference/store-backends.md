# Store backends

## Overview

Every repository is one bucket (or container) of a write-once object storage. Its `BackupStore` names the driver that
reaches it in `spec.backend.driver`: `s3`, `azureBlob` or `gcs`. This page lists what the platform asks of a backend,
which S3-compatible backends qualify, and which key and roles each driver takes, for whoever chooses or provisions
the object storage of a hosting.

Every part of the platform uses only the drivers' common interface (`internal/store`): the broker, the copier, the
reader, the restore tests, the archive API's catalog, the recovery bundle and `yoink --offline`. So the copies of one
plan may lie on backends of different kinds, and the copier copies between any two drivers, streaming, with its
bounded object workers.

## What the platform asks of a backend

The platform asks five things of a backend, the first five rows below. Each driver declares them as its capabilities,
together with the three properties in the last rows:

| Capability | Why | `s3` | `azureBlob` | `gcs` |
| --- | --- | --- | --- | --- |
| A compliance lock from each write | No key in a cluster can delete or shorten a backup | Object Lock, the bucket's default retention in mode `COMPLIANCE` | Version-level immutability, the container's locked default policy (`locked` is compliance) | Object Retention Lock in mode `COMPLIANCE`, which every write (and every grant) sets for the store's days |
| Grants: one operation on one object for someone without a key | The seal and fetch Jobs never hold a key | Presigned requests (SigV4), at most 7 days | User delegation SAS (service SAS with an account key), at most 7 days | V4 signed URLs (HMAC), at most 7 days |
| A create that fails when the object exists, in a grant too | Nothing is ever replaced | `If-None-Match: *`, signed into the grant | The grant's only permission is create (`c`), which cannot overwrite; `If-None-Match: *` besides | `x-goog-if-generation-match: 0`, signed into the grant |
| A checksum the backend verifies on upload | A part arrives as sealed | `x-amz-checksum-sha256` | `Content-MD5` (Azure verifies no SHA-256) | `x-goog-hash: md5=` (no SHA-256 either) |
| Versions | A restore reads an object part by its version | Bucket versioning, which Object Lock requires | Blob versioning, which version-level immutability requires | Generations, with Object Versioning on |
| Largest object of one write | Parts are at most 32 MiB | 5 GiB | 5000 MiB | 5 TiB |
| The copier's streamed copy | An object moves without being held | Streamed under the source's SHA-256, which the store verifies | Block by block, each under its MD5, committed once the whole matches the SHA-256 | A resumable upload in chunks of 8 MiB, its last chunk sent once the whole matches the SHA-256, with the whole's MD5 |
| A write over a locked object | The recovery bundle relocks a blob before its lock ends | A new version, locked anew | A new version under the container's policy | Refused until the object's retention ends: the bundle keeps the blob and writes it again once its lock has ended |

The API server refuses a BackupStore that breaks one of these rules:

| Field | Rule |
| --- | --- |
| `immutability.mechanism` | Must be its driver's: `s3ObjectLock`, `azureVersionImmutability` or `gcsObjectRetention` |
| `region`, `addressing` | Only the `s3` driver takes them |
| `credential: accountKey` | Only `azureBlob` takes it |

A driver that lacked one of the five would fail every tier whose plan names its stores.

!!! note
    A driver's status becomes **Verified** with a passing run of its proofs against the service itself, locks and
    refused deletes included ([real-service CI](../real-service-ci.md)). Until the project's accounts for that run
    exist, `azureBlob` stands on the Azurite emulator, which proves the requests, the grants' signatures and the
    conditional creates but enforces no retention lock and keeps no versions, and `gcs` on a stand-in written from
    Google's documentation (`internal/gcs/gcstest`), which proves the driver against that reading of it, not against
    the service. The reader checks the lock of every object on the real backend, so a lock that does not hold shows in
    `yoink_object_lock_wrong`.

## A tier across three backends

One tier's copies may lie on three kinds of backends: here the capture copy on S3 at the cluster's site, and copies
of it on Azure Blob and Google Cloud Storage, each in a failure domain of its own. Each site holds the store classes the
platform needs at a copy's site: the points, the objects that points reference and the restore tests' records. Each
site's objects and records stores look like its points store, with their own buckets.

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

| Who | Does what |
| --- | --- |
| The broker | Writes the capture copy through grants of the S3 store. The capture site's driver is the broker's (`--driver`), so a plan whose capture copy lies on Azure or Google Cloud Storage works alike |
| The copier | Copies each point from the capture copy to the Azure container and the Google Cloud Storage bucket, and the Google Cloud Storage copy from the Azure copy when the capture copy is unreachable |
| A restore | Reads whichever copy it names |
| `yoink --offline` | Restores from a copy on any of the three through its driver, without the platform ([restore without the cluster](../how-to/restore-without-the-cluster.md)) |

`internal/e2e` tests the platform's path and the offline restore against VersityGW, Azurite and the Google Cloud
Storage stand-in.

## S3-compatible backends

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
    the checksum takes a corrupted part. An unverified backend needs those two requests and its lock
    tested against it before it holds copies. The chart warns (it does not refuse) when a BackupStore of the `s3`
    driver names an endpoint below a host of `storageCatalog.unverifiedBackends` (by default Backblaze B2's and
    Wasabi's). The list also takes the hosts of a hosting's own unverified installations, such as a Ceph RGW or a
    StorageGRID, which the endpoint's host does not reveal.

## Keys of each driver

Each identity's `--key-dir` holds one directory per site
([stores and keys](copier-and-age-reader.md#stores-and-keys)). The files depend on the site's driver:

| Driver | Files | What the key is |
| --- | --- | --- |
| `s3` | `access_key`, `secret_key` | An access key whose policy grants the actions of [storage permissions](storage-permissions.md) on the site's buckets |
| `azureBlob` (`credential: identity`, the default) | `tenant_id`, `client_id` and `client_secret` or `federated_token` | An Entra ID service principal or a workload identity (its projected token, read at each use), with a role scoped to the site's containers |
| `azureBlob` (`credential: accountKey`) | `access_key` (the account's name), `secret_key` (its key) | The storage account's key: the weaker option, see below |
| `gcs` | `access_key` (the HMAC key's ID), `secret_key` (its secret) | An HMAC key of a service account whose IAM role is granted on the site's bucket only |

Without a key directory, on a workstation or in the recovery bundle's Job, the same keys come from the environment
([restore without the cluster](../how-to/restore-without-the-cluster.md)):

| Key | Environment |
| --- | --- |
| A key of two parts, of any driver | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` |
| An Azure client identity | `AZURE_TENANT_ID`, `AZURE_CLIENT_ID` and `AZURE_CLIENT_SECRET`, or `AZURE_FEDERATED_TOKEN_FILE`, the file of a federated token |

### Azure Blob roles

The `azureBlob` driver signs its requests with a bearer token of the identity and its grants with a user delegation
key, which it asks for with `generateUserDelegationKey` and keeps for up to seven days. A user delegation SAS acts with
at most the identity's own rights, so each identity takes a custom role scoped to the site's containers with only
these data actions:

| Identity | Data actions on the site's containers |
| --- | --- |
| The broker | `blobs/read`, `blobs/add/action`, `blobs/write`, and `generateUserDelegationKey/action` on the account |
| The copier | `blobs/read` on the containers it reads from, `blobs/add/action` and `blobs/write` on the copies' containers |
| The reader, the catalog, the restore identity | `blobs/read` (versions included) |

- None of them has `blobs/delete` on a repository, `immutableStorage/runAsSuperUser` or any action on the container or
  its immutability policy.
- A locked policy cannot be shortened or removed by anyone, these identities included, and a container that holds a
  locked version cannot be deleted.

!!! warning
    An account key controls the whole account: whoever holds it can create containers, change their settings and
    delete everything the lock does not yet hold. `credential: accountKey` is meant only for a hosting that cannot
    issue identities.

### Google Cloud Storage roles

The `gcs` driver reaches its bucket through the XML API with an HMAC key of a service account, one per identity, each
granted a custom role on the site's bucket alone (an IAM condition or a bucket-level binding), never on the project:

| Identity | Permissions on the site's bucket |
| --- | --- |
| The broker | `storage.objects.create`, `storage.objects.get`, `storage.objects.list` |
| The copier | `storage.objects.get` and `storage.objects.list` where a copy reads from, `storage.objects.create` and `storage.objects.list` on the copies' buckets |
| The reader, the catalog, the restore identity | `storage.objects.get`, `storage.objects.list` |

- None of them has `storage.objects.delete` on a repository, `storage.objects.setRetention`,
  `storage.objects.overrideUnlockedRetention` or any `storage.buckets.*` permission.
- A `COMPLIANCE` retention can be extended but neither shortened nor removed by anyone.
- The bucket is created with object retention enabled (it can be enabled only at creation) and Object Versioning on.
  A locked bucket retention policy of the store's days besides is a floor that holds even an object written without
  a lock.
