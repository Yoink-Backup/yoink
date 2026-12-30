# Storage permissions

## Overview

A hosting gives each of the platform's identities a key of its own and grants that key only the actions below on the
identity's buckets. This page lists those actions per identity, for whoever writes the hosting's bucket policies or
reviews them. The actions carry S3's names; [store backends](store-backends.md#keys-of-each-driver) lists Azure's and
Google Cloud Storage's equivalents.

![The broker and the copier write the repositories, three identities only read them, and the archive API alone reaches the log bucket](../figures/reference-storage-permissions.svg)

!!! warning
    No key may delete a backup or change its retention: no `DeleteObject`, `DeleteObjectVersion`,
    `PutObjectRetention` or `PutBucketPolicy` on a repository, whose locks keep every object.

## Actions per identity

| Identity | Buckets | Actions |
| --- | --- | --- |
| The broker (the cluster's writer) | the in-region repositories, the objects repository included | `PutObject`, `GetObject`, `GetObjectVersion`, `ListBucket` |
| The broker's test reader, for restore tests that [name a site](procedure-runs.md#which-copy-a-restore-test-reads) | that site's points repository | `GetObject`, `ListBucket` |
| The broker's test reader | that site's objects repository | `GetObject` |
| The copier | the repositories a copy reads from (earlier copies' sites) | `GetObject`, `GetObjectVersion`, `ListBucket` |
| The copier | every copy's bucket at its site | `PutObject`, `ListBucket` |
| The copier | every preservation class's bucket at its site, and no other bucket for these | `PutObject`, `GetObject`, `GetObjectVersion`, `GetObjectRetention`, `ListBucket` |
| The reader | every preservation class's bucket at its site | `ListBucket`, `GetObject`, `GetObjectRetention` |
| The restore identity, for a preserved point | the preservation buckets | `GetObject`, `GetObjectVersion`, `ListBucket` |
| The reader | every repository it measures, in each region | `GetObject`, `GetObjectVersion`, `ListBucket` |
| The catalog (`yoink api`'s RecoveryPoints) | every repository, in each region | `GetObject`, `GetObjectVersion`, `ListBucket` |
| The restore identity (`--offline restore`) | every repository, in each region | `GetObject`, `GetObjectVersion`, `ListBucket` |
| The archive API (`yoink api`'s StepLogs) | the cluster's log bucket only, on any driver (Azure `blobs/read`, `blobs/write`, `blobs/delete`; Google Cloud Storage `storage.objects.create`, `get`, `list`, `delete`) | `PutObject`, `GetObject`, `ListBucket`, `DeleteObject` |

## What the table implies

- **Preservation buckets are their own.** The copier reads back the lock of every object of a preserved copy, and reads
  an earlier preservation as a source, so it needs `GetObject` and `GetObjectRetention` (S3 answers the lock headers
  only with it) on these buckets. The placement refuses a preservation class in a bucket that holds copies, records or
  objects, so no right on a repository grows. The reader lists each preserved copy and reads
  the locks of its objects. No identity gets a delete, retention or policy right.
- **Readers read versions.** Every identity that reads a repository needs `GetObjectVersion` too, since the objects
  repository's parts are read by their version ID. The test reader alone does not: a point names the versions of the
  capture site, so a copy is read by key and each part is checked against its length and SHA-256.
- **Grants use the broker's keys.** A seal's upload and a fetch's read go through the broker's presigned requests,
  so both need the broker's actions above. A fetch without `GetObjectVersion` on the objects repository fails with
  `object storage answered 403`.
- **A procedure's source is not the platform's.** A capture step's own binding is the data set's and is granted by the
  data set's store, not by the platform.
