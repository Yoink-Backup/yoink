<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# Backup

## Overview

One run that captures a data set's point. The scheduler starts a run for each tier slot and can retry once after a capture input update. An operator can start a run with yoink backup or the console. The coordinator freezes the procedure's declarations, runs the capture steps as Jobs in the data's namespace and seals the point; the status shows the steps and the sealed point.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `Backup`
- Plural: `backups`
- Scope: one namespace

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

The request: the data set, what started the run, who asked for it and why, and a person's stop once one is asked for.

| Field | Type | Description |
| --- | --- | --- |
| `spec.changeTest` | object | A change test's (trigger change-test): the content digest of the procedure (contentdigest) whose change the capture and the restore test of its point prove, and the platform image every step of the capture runs with, which only the coordinator records when that digest changes. A Sealed point restores with the procedure frozen at its capture, so a change of it is tested by a fresh capture. |
| `spec.changeTest.digest` | string | The procedure's content digest the coordinator computed when it started the test. Required. |
| `spec.changeTest.stepImage` | string | The platform image, a repository pinned by its sha256 digest, whose program the run's steps run with: the coordinator's change-test image (its flag --change-test-platform-image), else its own. Required. |
| `spec.dataSetRef` | object | The DataSet of this namespace whose registered procedure the run captures. Required. |
| `spec.dataSetRef.name` | string | The DataSet's name. Required. |
| `spec.reason` | string | Why the person asked for this backup, in their words. |
| `spec.requestedBy` | string | A request's: the Kubernetes username of the person who asked for it, as the API server authenticated them; admission stamps it (yoink-run-requester) and refuses another (yoink-run-requests). |
| `spec.schedule` | object | A scheduled Backup's: the tier's slot it captures, the tier and its cadence as the tier names it, which the coordinator's scheduler records. |
| `spec.schedule.every` | string | The tier's cadence as it names it, such as 6h. Required. |
| `spec.schedule.slot` | string (date-time) | The slot's start. Required. |
| `spec.schedule.tier` | string | The tier. Required. |
| `spec.stop` | object | A person's request to stop the run, added once while it runs: the coordinator ends the running step, removes what the run made and records the run as Stopped by them. requestedBy is the person as the API server authenticated them; admission stamps it and refuses another. |
| `spec.stop.reason` | string | Why the person stopped the run, in their words. |
| `spec.stop.requestedBy` | string | The person who stopped it. |
| `spec.trigger` | string | What started the run: the coordinator's scheduler for a tier's slot (schedule) or for a change test (change-test), or a person's request (request). Required. One of `schedule`, `request`, `change-test`. |

## status

What the coordinator records of the run: its phase, the procedure and runtimes it froze, every step's attempts and the sealed point.

| Field | Type | Description |
| --- | --- | --- |
| `status.avoidedNodes` | list of string | The nodes the run's stream server moved off because a step Pod found no room beside it there within the placement deadline; it may not run on them again. |
| `status.catalog` | string | The SHA-256 of the run's frozen catalog, which the coordinator keeps in its journal and reads back by it. |
| `status.finishedAt` | string (date-time) | When the run ended. |
| `status.message` | string | The platform's words on how the run ended or what it waits for. |
| `status.notReadyAtFailure` | string | Of a failed run: which of its DataSet's subject and readiness refs was not Ready when it failed, and why. A change test retries a capture that failed while one was not, once all are Ready again. |
| `status.phase` | string | Captured once every capture step succeeded; Succeeded once the point is sealed; Stopped once a person's stop ended it; SubjectNotReady once the first slot of a data set whose subject has never been Ready passed while it waited for the subject (reason SubjectNotReady with no phase while it waits). One of `Running`, `Captured`, `Succeeded`, `Failed`, `Stopped`, `SubjectNotReady`. |
| `status.point` | object | The sealed point: its ID (its manifest's SHA-256, which a Restore's recoveryPointRef names), the repository run that holds it and its plaintext size. |
| `status.point.bytes` | integer | The point's plaintext size. Required. |
| `status.point.id` | string | The point's ID, sha256:&lt;its manifest's SHA-256&gt;. |
| `status.point.run` | string | The repository run that holds the point. Required. |
| `status.procedure` | object | The procedure the run's frozen catalog names, which a later generation may replace (spec.replaces). |
| `status.procedure.digest` | string | The SHA-256 of its spec. Required. |
| `status.procedure.generation` | integer (int64) | The procedure's generation. Required. |
| `status.procedure.kind` | string | BackupProcedure or ClusterBackupProcedure. Required. One of `BackupProcedure`, `ClusterBackupProcedure`. |
| `status.procedure.name` | string | The procedure's name. Required. |
| `status.procedure.namespace` | string | A BackupProcedure's namespace. |
| `status.procedure.uid` | string | The procedure's UID. Required. |
| `status.procedureDigest` | string | The content digest (contentdigest) of the procedure, its runtimes and the platform image the run's steps ran with, as the run's frozen catalog holds them, recorded when its steps start. |
| `status.reason` | string | The failure class or the reason the run waits, such as SubjectNotReady. |
| `status.runtimeImages` | list of object | The images of the runtimes the run's frozen catalog names: what its point needs to replay, which the cluster's recovery bundle must hold. |
| `status.runtimeImages[].digest` | string | The image's manifest digest. Required. |
| `status.runtimeImages[].platform` | string | The image's platform, such as linux/amd64. Required. |
| `status.runtimes` | list of object | The runtimes the run's frozen catalog names, each with its image, which a later runtime of the same kind, namespace and name may replace (spec.replaces). |
| `status.runtimes[].digest` | string | Its image's digest. Required. |
| `status.runtimes[].kind` | string | BackupRuntime or ClusterBackupRuntime. Required. One of `BackupRuntime`, `ClusterBackupRuntime`. |
| `status.runtimes[].name` | string | The runtime's name. Required. |
| `status.runtimes[].namespace` | string | A BackupRuntime's namespace. |
| `status.startedAt` | string (date-time) | When the run's first step started. |
| `status.stepImage` | string | The platform image the run's steps ran with. |
| `status.steps` | list of object | Every attempt of every step, by phase, index and attempt. |
| `status.steps[].attempt` | integer | The attempt, from 1. Required. |
| `status.steps[].attempts` | list of object | The Pods that ran the step: where and when, and the container that ended it with its exit code, signal and reason (OOMKilled), the reason it waits (ImagePullBackOff, Unschedulable) or the Pod's own (Evicted, the Job's DeadlineExceeded). |
| `status.steps[].attempts[].container` | string | The container that ended the attempt. |
| `status.steps[].attempts[].exitCode` | integer (int32) | Its exit code. |
| `status.steps[].attempts[].finishedAt` | string (date-time) | When it ended. |
| `status.steps[].attempts[].message` | string | The container's or the Pod's message. |
| `status.steps[].attempts[].node` | string | The node the Pod ran on. |
| `status.steps[].attempts[].pod` | string | The Pod. Required. |
| `status.steps[].attempts[].reason` | string | The container's reason (OOMKilled), the reason it waits (ImagePullBackOff, Unschedulable) or the Pod's (Evicted, DeadlineExceeded). |
| `status.steps[].attempts[].signal` | integer (int32) | The signal that ended the container. |
| `status.steps[].attempts[].startedAt` | string (date-time) | When the Pod started. |
| `status.steps[].digest` | string | The step's digest: the SHA-256 of the request it ran, which the next step's request pins. |
| `status.steps[].finishedAt` | string (date-time) | When the attempt ended. |
| `status.steps[].index` | integer | The step's place in its phase, from 1. Required. |
| `status.steps[].job` | string | The Job that ran the step. Required. |
| `status.steps[].message` | string | The platform's words on how the step ended. |
| `status.steps[].outputs` | map of string | The step's string outputs. |
| `status.steps[].phase` | string | The phase the step belongs to. Required. One of `capture`, `seal`, `restore`, `verify`. |
| `status.steps[].reason` | string | The failure class of a failed step. |
| `status.steps[].startedAt` | string (date-time) | When the attempt started. |
| `status.steps[].state` | string | Prepared, Released to run, or how it ended. Required. One of `Prepared`, `Released`, `Succeeded`, `Failed`, `Stopped`. |
| `status.steps[].stdout` | object | The file the step wrote its standard output to: its path, length and SHA-256. |
| `status.steps[].stdout.bytes` | integer | Its length. Required. |
| `status.steps[].stdout.digest` | string | Its SHA-256. Required. |
| `status.steps[].stdout.directory` | boolean | Whether it is a directory artifact, whose length is its read-back's and whose SHA-256 its listing's. |
| `status.steps[].stdout.path` | string | Its path. Required. |
