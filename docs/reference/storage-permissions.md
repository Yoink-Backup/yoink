# Storage permissions

## Overview

A hosting gives each of the platform's identities its own key and grants it only these actions on its buckets (S3
action names; [store backends](store-backends.md) maps them to Azure's). No key may delete a backup or change its retention: no `DeleteObject`, `DeleteObjectVersion`,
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
