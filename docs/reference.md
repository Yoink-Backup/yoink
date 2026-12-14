# Reference

## Overview

This page lists the reference pages of the program's [commands](reference/commands.md), components and formats, one
page per part. For what the parts are and how they fit, read [Concepts](concepts.md) first; for a task, read its
[how-to guide](operations.md). Beside the pages below, the [hosting contract](hosting-contract.md) lists what your
hosting must provide, the [resources](resources.md) pages list every field of every kind, the
[chart's values](../deploy/charts/yoink/values.yaml) file documents every key of the chart, the
[recipes](recipes.md) page lists the recipes the chart ships, and
[recovery asset approvals](recovery-asset-approval.md) gives that format.

| Page | Sections |
| --- | --- |
| [Commands](reference/commands.md) | Against a cluster, Offline, In a cluster, The program itself |
| [Alerts](reference/alerts.md) | What the chart renders, Replacements, Enrollment, Backups, External points, Restore tests, Storage, Storage quotas, Recovery bundle, Transfer workers, Metrics the alerts read, Metrics for alerts of your own |
| [The CRDs](reference/crds.md) | Where the CRDs come from, Chart values, What the coordinator checks at start, Versions |
| [The backups' repository](reference/repository.md) | The keys of a repository, Chunks and compression |
| [Store backends](reference/store-backends.md) | What the platform asks of a backend, A tier across three backends, S3-compatible backends, Keys of each driver |
| [Storage permissions](reference/storage-permissions.md) | Actions per identity, What the table implies |
| [Storage quotas](reference/storage-quotas.md) | What a quota counts, Which quota binds, States and enforcement, Who evaluates, Metrics, Alerts |
| [The broker and the workers](reference/broker-and-workers.md) | How the broker knows its caller, Requests, The seal's uploads, Imports of another cluster's backups |
| [The copier and the reader](reference/copier-and-age-reader.md) | The placement they read, The copier, The reader, Observed data sets, Stores and keys, The inventory, Held namespaces, The subject's readiness |
| [Procedure runs](reference/procedure-runs.md) | A Backup, What a step is given, Chains, A Restore, Replacements, Change tests, Why a step failed, What a step logged, Permissions, Deployment check |
| [Procedure restore admission](reference/procedure-restore-admission.md) | Flags and endpoints, Deployment, What the webhook checks, Restore beside the live data, Recover the data set's own store |
| [Frozen procedure steps](reference/frozen-procedure-steps.md) | The commands, The frozen catalog, The step request, The launch document, A step's run, The step Job, The approval, The ticket and its claim, The release, A boot and runtime kit bound to a signed set |
| [Enrollment qualification](reference/enrollment-qualification.md) | The preview, The enrollment, How a subject gets its tier, What prevents a registration, Coverage metrics and alerts |
| [External points](reference/external-points.md) | The list action, The policy, How a listing runs, Status and metrics, Restore, verify and release a copy |
| [The archive API](reference/archive-api.md) | Synopsis, Who may do what, StepLogs, Recovery points, Downloads |
| [Web status and API](reference/web-status-and-api.md) | Flags and chart values, Sign-in and the cluster's API, A fleet console, Pages, Live updates, Start and stop runs, The status JSON, Rights the console reads with |
| [Switchover plans and runs](reference/switchover-plans.md) | Commands, Phases, Step types, Step fields, Bindings, The `objects` settings, Problems the review reports, The journal, Confirmations, Reruns, The check that a target is gone, The restore hold |
| [Offline status and restore](reference/offline-restore.md) | Synopsis, Stores, Keys, What status does, What restore does, Limits |
| [Offline replay](reference/replay.md) | Synopsis, What a step runs in, What a replay does, The report, The target, One action, Current declarations, Images and the program |
| [Recovery assets and bundles](reference/recovery-assets.md) | Retained asset approvals, Runtime acquisition in the cluster, Recovered procedure images, Recovery bundles |
| [Generic S3 recovery stores](reference/s3-recovery-stores.md) | The signed site inventory, Store profiles, Point attestations, Set attestations, Retention previews, Restore test plans, Version audits, Archive recalls |

## Public interface

The public interface is the command names, their arguments and exit codes, and the formats of the backups' manifests
that the program reads; an incompatible change to it needs a major version. The exit codes are 0 (done, a warning
included), 1 (a step failed) and 2 (usage error). The repository's layout and manifest (format 1), the annotations the
program sets, the [restore records](reference/procedure-runs.md#restore-records) (`restores.json.gz`) and the
platform's API (`backup.yoink-backup.org`) belong to the interface too. Below 1.0 a minor version may drop a part of
the interface once nothing needs that part any more.
