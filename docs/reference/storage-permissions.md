# Storage permissions

## Overview

A hosting gives each of the platform's identities its own key and grants it only the actions below on its buckets.
The names are S3 actions; [store backends](store-backends.md#keys-of-each-driver) maps them to Azure's and Google
Cloud Storage's.

![The broker and the copier write the repositories, three identities only read them, and the archive API alone reaches the log bucket](../figures/reference-storage-permissions.svg)

!!! warning
    No key may delete a backup or change its retention: no `DeleteObject`, `DeleteObjectVersion`,
    `PutObjectRetention` or `PutBucketPolicy` on a repository, whose locks keep every object.

## Actions per identity

| Identity | Buckets | Actions |
| --- | --- | --- |
| The broker (the cluster's writer) | the in-region repositories, the objects repository included | `PutObject`, `GetObject`, `GetObjectVersion`, `ListBucket` |
| The copier | the repositories a copy reads from (earlier copies' sites) | `GetObject`, `GetObjectVersion`, `ListBucket` |
| The copier | every copy's bucket at its site | `PutObject`, `ListBucket` |
| The age reader | every repository it measures, in each region | `GetObject`, `GetObjectVersion`, `ListBucket` |
| The catalog (`yoink api`'s RecoveryPoints) | every repository, in each region | `GetObject`, `GetObjectVersion`, `ListBucket` |
| The restore identity (`--offline restore`) | every repository, in each region | `GetObject`, `GetObjectVersion`, `ListBucket` |
| The archive API (`yoink api`'s StepLogs) | the cluster's log bucket only, on any driver (Azure `blobs/read`, `blobs/write`, `blobs/delete`; Google Cloud Storage `storage.objects.create`, `get`, `list`, `delete`) | `PutObject`, `GetObject`, `ListBucket`, `DeleteObject` |

## What the table implies

- **Readers read versions.** Every identity that reads a repository needs `GetObjectVersion` too, since the objects
  repository's parts are read by their version ID.
- **Grants act with the broker's key.** A seal's upload and a fetch's read go through the broker's presigned requests,
  so they need the broker's actions above. A fetch without `GetObjectVersion` on the objects repository fails with
  `object storage answered 403`.
- **A procedure's source is not the platform's.** A capture step's own binding is the data set's and is granted by its
  store, not by the platform.
