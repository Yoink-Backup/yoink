<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# Backup

## Overview

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `Backup`
- Plural: `backups`
- Scope: one namespace

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

| Field | Type | Description |
| --- | --- | --- |
| `spec.changeTest` | object | A change test's (trigger change-test): the content digest of the procedure (contentdigest) whose change the capture and the drill of its point prove, and the platform image every step of the capture runs with, which only the coordinator records when that digest changes. A Sealed point restores with the procedure frozen at its capture, so a change of it is tested by a fresh capture. |
| `spec.changeTest.digest` | string | The procedure's content digest the coordinator computed when it started the test. Required. |
| `spec.changeTest.stepImage` | string | The platform image, a repository pinned by its sha256 digest, whose program the run's steps run with: the coordinator's change-test image (its flag --change-test-platform-image), else its own. Required. |
| `spec.dataSetRef` | object | The DataSet of this namespace whose registered procedure the run captures. Required. |
| `spec.dataSetRef.name` | string | Required. |
| `spec.reason` | string | Why the person asked for this backup, in their words. |
| `spec.requestedBy` | string | A request's: the Kubernetes username of the person who asked for it, as the API server authenticated them; admission stamps it (yoink-run-requester) and refuses another (yoink-run-requests). |
| `spec.schedule` | object | A scheduled Backup's: the tier's slot it captures, the tier and its cadence as the tier names it, which the coordinator's scheduler records. |
| `spec.schedule.every` | string | Required. |
| `spec.schedule.slot` | string (date-time) | Required. |
| `spec.schedule.tier` | string | Required. |
| `spec.stop` | object | A person's request to stop the run, added once while it runs: the coordinator ends the running step, removes what the run made and records the run as Stopped by them. requestedBy is the person as the API server authenticated them; admission stamps it and refuses another. |
| `spec.stop.reason` | string |  |
| `spec.stop.requestedBy` | string |  |
| `spec.trigger` | string | What started the run: the coordinator's scheduler for a tier's slot (schedule) or for a change test (change-test), or a person's request (request). Required. One of `schedule`, `request`, `change-test`. |

## status

| Field | Type | Description |
| --- | --- | --- |
| `status.catalog` | string |  |
| `status.finishedAt` | string (date-time) |  |
| `status.message` | string |  |
| `status.notReadyAtFailure` | string | Of a failed run: which of its DataSet's subject and readiness refs was not Ready when it failed, and why. A change test retries a capture that failed while one was not, once all are Ready again. |
| `status.phase` | string | Captured once every capture step succeeded; Succeeded once the point is sealed; Stopped once a person's stop ended it; SubjectNotReady once the first slot of a data set whose subject has never been Ready passed while it waited for the subject (reason SubjectNotReady with no phase while it waits). One of `Running`, `Captured`, `Succeeded`, `Failed`, `Stopped`, `SubjectNotReady`. |
| `status.point` | object | The sealed point: its ID (its manifest's SHA-256, which a Restore's recoveryPointRef names), the repository run that holds it and its plaintext size. |
| `status.point.bytes` | integer | Required. |
| `status.point.id` | string |  |
| `status.point.run` | string | Required. |
| `status.procedure` | object | The procedure the run's frozen catalog names, which a later generation may replace (spec.replaces). |
| `status.procedure.digest` | string | Required. |
| `status.procedure.generation` | integer (int64) | Required. |
| `status.procedure.kind` | string | Required. One of `BackupProcedure`, `ClusterBackupProcedure`. |
| `status.procedure.name` | string | Required. |
| `status.procedure.namespace` | string |  |
| `status.procedure.uid` | string | Required. |
| `status.procedureDigest` | string | The content digest (contentdigest) of the procedure, its runtimes and the platform image the run's steps ran with, as the run's frozen catalog holds them, recorded when its steps start. |
| `status.reason` | string |  |
| `status.runtimeImages` | list of object | The images of the runtimes the run's frozen catalog names: what its point needs to replay, which the cluster's recovery bundle must hold. |
| `status.runtimeImages[].digest` | string | Required. |
| `status.runtimeImages[].platform` | string | Required. |
| `status.runtimes` | list of object | The runtimes the run's frozen catalog names, each with its image, which a later runtime of the same kind, namespace and name may replace (spec.replaces). |
| `status.runtimes[].digest` | string | Required. |
| `status.runtimes[].kind` | string | Required. One of `BackupRuntime`, `ClusterBackupRuntime`. |
| `status.runtimes[].name` | string | Required. |
| `status.runtimes[].namespace` | string |  |
| `status.startedAt` | string (date-time) |  |
| `status.stepImage` | string | The platform image the run's steps ran with. |
| `status.steps` | list of object |  |
| `status.steps[].attempt` | integer | Required. |
| `status.steps[].attempts` | list of object | The Pods that ran the step: where and when, and the container that ended it with its exit code, signal and reason (OOMKilled), the reason it waits (ImagePullBackOff) or the Pod's own (Evicted, the Job's DeadlineExceeded). |
| `status.steps[].attempts[].container` | string |  |
| `status.steps[].attempts[].exitCode` | integer (int32) |  |
| `status.steps[].attempts[].finishedAt` | string (date-time) |  |
| `status.steps[].attempts[].message` | string |  |
| `status.steps[].attempts[].node` | string |  |
| `status.steps[].attempts[].pod` | string | Required. |
| `status.steps[].attempts[].reason` | string |  |
| `status.steps[].attempts[].signal` | integer (int32) |  |
| `status.steps[].attempts[].startedAt` | string (date-time) |  |
| `status.steps[].digest` | string |  |
| `status.steps[].finishedAt` | string (date-time) |  |
| `status.steps[].index` | integer | Required. |
| `status.steps[].job` | string | Required. |
| `status.steps[].message` | string |  |
| `status.steps[].outputs` | map of string |  |
| `status.steps[].phase` | string | Required. One of `capture`, `seal`, `restore`, `verify`. |
| `status.steps[].reason` | string |  |
| `status.steps[].startedAt` | string (date-time) |  |
| `status.steps[].state` | string | Required. One of `Prepared`, `Released`, `Succeeded`, `Failed`, `Stopped`. |
| `status.steps[].stdout` | object |  |
| `status.steps[].stdout.bytes` | integer | Required. |
| `status.steps[].stdout.digest` | string | Required. |
| `status.steps[].stdout.path` | string | Required. |
