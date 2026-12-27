<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# Preservation

## Overview

One recovery point kept longer than its retention: the copier writes a second, complete copy of the point into a preservation class of its plan (BackupPlan spec.preservation), whose store locks it from that write. A person creates it, with yoink preserve. It cannot be undone: the copy stays locked until status.until, and deleting the object deletes no data.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `Preservation`
- Plural: `preservations`
- Scope: one namespace

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

The request: the point, the class that keeps it, who asked for it and why.

| Field | Type | Description |
| --- | --- | --- |
| `spec.class` | string | The preservation class of the point's plan (BackupPlan spec.preservation) that keeps the copy. Required. |
| `spec.dataSetRef` | object | The DataSet of this namespace whose point is preserved. The DataSet need not exist any more. Required. |
| `spec.dataSetRef.name` | string | The DataSet's name. Required. |
| `spec.point` | string | The point's ID, the SHA-256 of its manifest (sha256:&lt;hex&gt;). Required. |
| `spec.reason` | string | Why the point is preserved, in the person's words. It is stored unencrypted beside the copy and cannot be removed before the lock ends: no personal data and no secrets. Required. |
| `spec.requestedBy` | string | The Kubernetes username of the person who asked, as the API server authenticated them; admission stamps it (yoink-preservation-requester) and refuses another (yoink-preservations). Stored unencrypted beside the copy. Required. |

## status

What the copier records of the copy: its phase, where it lies and until when it is locked.

| Field | Type | Description |
| --- | --- | --- |
| `status.bucket` | string | The bucket of the preservation store, as &lt;region&gt;/&lt;bucket&gt;. |
| `status.bytes` | integer (int64) | The bytes the copy holds. |
| `status.lockCheck` | object | Where the copier's check of the locks stands, so that a later pass resumes it. |
| `status.lockCheck.through` | string | The last key, in order, whose lock was read and holds. |
| `status.lockCheck.until` | string (date-time) | The earliest lock read so far. |
| `status.message` | string | Why the copy is not Preserved, in the copier's words. |
| `status.objects` | integer (int64) | How many objects the copy holds, and their bytes. Set only once Preserved. |
| `status.phase` | string | Copying while the copier writes or checks the copy; Preserved once every object of the point lies in the preservation store, locked in compliance mode for the class's days; NotPreserved when the copy was begun and cannot be completed or is locked too short, so that what was written stays locked and is no promise; Refused when nothing was written. One of `Copying`, `Preserved`, `NotPreserved`, `Refused`. |
| `status.run` | string | The repository run that holds the point. |
| `status.until` | string (date-time) | Until when every object of the copy is locked: the earliest lock the copier read. Set only once Preserved. |
