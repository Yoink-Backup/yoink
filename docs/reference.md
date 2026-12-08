# Reference

## Overview

This is the reference of the program's [commands](reference/commands.md), components and formats, one page per part. For what
the parts are and how they fit, read [Concepts](concepts.md) first; for day-to-day tasks, [Operations](operations.md).
The [resources](resources.md) pages list every field of every kind, and the
[chart's values](../deploy/charts/yoink/values.yaml) every key of the chart.

| Page | Sections |
| --- | --- |
| [Commands](reference/commands.md) | Against a cluster, Offline, In a cluster, The program itself |
| [The backups' repository](reference/repository.md) | Chunks and compression |
| [Store backends](reference/store-backends.md) | A tier across three backends, S3-compatible backends, Keys of each driver |
| [Storage permissions](reference/storage-permissions.md) |  |
| [The broker and the workers](reference/broker-and-workers.md) | Restore from another cluster's backups |
| [The copier and the age reader](reference/copier-and-age-reader.md) | Observed data sets, Stores and keys, Start runs and read the inventory, Held namespaces, The subject's readiness |
| [Storage quotas](reference/storage-quotas.md) |  |
| [Web status and API](reference/web-status-and-api.md) |  |
| [Recovery assets and bundles](reference/recovery-assets.md) | Verify retained recovery assets, Acquire a declared runtime before capture, Verify a recovered procedure image, Recovery bundles |
| [Generic S3 recovery stores](reference/s3-recovery-stores.md) | Recover an attested repository point, Preview a tier's retention windows, Plan a scheduled restore test, Audit retained object versions, Temporary access to archived versions, Recover coordinated repository points together |
| [Restore without the platform](reference/restore-without-the-platform.md) | Get the program and the recovery bundle, Name the stores, Replay the restored point |
| [Replay a point on a notebook](reference/replay.md) |  |
| [Enrollment qualification](reference/enrollment-qualification.md) |  |
| [External points](reference/external-points.md) | Restore, verify and release a copy |
| [Coordinate procedure runs](reference/procedure-runs.md) |  |
| [The archive API](reference/archive-api.md) |  |
| [Procedure restore admission](reference/procedure-restore-admission.md) | Flags and endpoints |
| [Run a frozen procedure step](reference/frozen-procedure-steps.md) | Dispatch an approved Kubernetes step, Freeze the declarations for a registered capture |

## Switch a cluster over

`yoink --offline switchover` moves a cluster's state and data to another cluster, in `fresh` or `adopt` mode, from a
`SwitchoverPlan` and its `SwitchoverAction`s: see [Cluster switchover](./switchover.md). Its API bindings (format
`kubernetes-api`) are directories of the keys `server`, `token` and `ca.crt`, or of the one key `kubeconfig` whose user
is an exec credential plugin, whose short-lived tokens the run renews for its whole length: see
[API bindings](./switchover.md#api-bindings).

## Public interface

The command names, their arguments and exit codes and the formats of the backups' manifests that the program reads are the
interface; an incompatible change needs a major version. Exit codes: 0 done (a warning included), 1 a
step failed, 2 usage error. The repository's layout and manifest (format 1), the annotations the program sets and the
[restore records](reference/procedure-runs.md#restore-records) (`restores.json.gz`) belong to the interface too, and so does the platform's API (`backup.yoink-backup.org`).
Below 1.0 a minor version may drop a part of it once nothing needs it any more.
