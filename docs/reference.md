# Reference

## Overview

This is the reference of the program's [commands](reference/commands.md), components and formats, one page per part. For what
the parts are and how they fit, read [Concepts](concepts.md) first; for day-to-day tasks, [Operations](operations.md).
The [resources](resources.md) pages list every field of every kind, and the
[chart's values](../deploy/charts/yoink/values.yaml) every key of the chart.

| Page | Sections |
| --- | --- |
| [Commands](reference/commands.md) | Against a cluster, Offline, In a cluster, The program itself |
| [The backups' repository](reference/repository.md) | The keys of a repository, Chunks and compression |
| [Store backends](reference/store-backends.md) | What the platform asks of a backend, A tier across three backends, S3-compatible backends, Keys of each driver |
| [Storage permissions](reference/storage-permissions.md) | Actions per identity, What the table implies |
| [The broker and the workers](reference/broker-and-workers.md) | How the broker knows its caller, Requests, The seal's uploads, Restore from another cluster's backups |
| [The copier and the age reader](reference/copier-and-age-reader.md) | The placement they follow, The copier, The age reader, Observed data sets, Stores and keys, Start runs and read the inventory, Held namespaces, The subject's readiness |
| [Storage quotas](reference/storage-quotas.md) | What a quota counts, Which quota binds, States and enforcement, Who evaluates, Metrics, Alerts |
| [Web status and API](reference/web-status-and-api.md) | Run the console, Pages, Live updates, Start and stop runs, The status JSON |
| [Recovery assets and bundles](reference/recovery-assets.md) | Verify retained recovery assets, Acquire a declared runtime before capture, Verify a recovered procedure image, Recovery bundles |
| [Generic S3 recovery stores](reference/s3-recovery-stores.md) | The signed site inventory, Store profiles, Recover an attested repository point, Recover coordinated repository points together, Preview a tier's retention windows, Plan a scheduled restore test, Audit retained object versions, Temporary access to archived versions |
| [Restore without the platform](reference/restore-without-the-platform.md) | Get the program and the recovery bundle, Name the stores, What status and restore do, Replay the restored point |
| [Replay a point on a workstation](reference/replay.md) | What a step runs in, What a replay does, The target, One action, Current declarations, Images and the program |
| [Enrollment qualification](reference/enrollment-qualification.md) | Preview the registration decisions, Run the enrollment, How a subject gets its tier, What prevents a registration, Coverage metrics and alerts |
| [External points](reference/external-points.md) | List the points, Choose the stores, How a listing runs, Status and metrics, Restore, verify and release a copy |
| [Coordinate procedure runs](reference/procedure-runs.md) | A Backup, What a step is given, Chains, A Restore, Replacements, Change tests, Why a step failed, What a step logged, Permissions, Deployment check |
| [The archive API](reference/archive-api.md) | Who may do what, StepLogs, Recovery points, Downloads, Run it |
| [Procedure restore admission](reference/procedure-restore-admission.md) | What the webhook checks, Restore beside the live data, Recover the data set's own store, Deploy the webhook, Flags and endpoints |
| [Run a frozen procedure step](reference/frozen-procedure-steps.md) | Freeze the declarations for a registered capture, The launch document, What the launcher must provide, Dispatch an approved Kubernetes step, Bind a boot and runtime kit to a signed set |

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
