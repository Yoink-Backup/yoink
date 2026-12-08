<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# Restore

## Overview

A request to restore a recovery point of a data set of this namespace, in one mode: drill, into a throwaway target that reaches nothing, which it verifies and removes; beside, into a new copy next to the live data; into, into another existing, empty store of the namespace after a final point of the data set, or with spec.import a point of another cluster's data set into this data set's own store; recover, over the data set's own store after a final point and a drill of the chosen point. The coordinator's scheduler creates the drills of the tier's restore tests; a person creates the others with their own token, so that the cluster's access rules decide and its audit log names them. Its status shows the restore's steps and its outcome.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `Restore`
- Plural: `restores`
- Scope: one namespace

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

| Field | Type | Description |
| --- | --- | --- |
| `spec.at` | string (date-time) | The newest backup that began at or before this time is restored; the newest when unset. |
| `spec.authorization` | object | Original source and requester recorded by admission. Required on new procedure requests. |
| `spec.authorization.cluster` | string | The cluster the request was made in. Required. |
| `spec.authorization.dataSetGeneration` | integer (int64) | The DataSet's generation when admission decided. Required. |
| `spec.authorization.dataSetUID` | string | The DataSet's UID. Required. |
| `spec.authorization.requestedBy` | string | The person who asked, as the API server authenticated them. Required. |
| `spec.authorization.requesterUID` | string | Their UID, where the API server names one. |
| `spec.authorization.store` | object | The store the Restore restores into, its data set's identity with the cluster and the namespace, and a point of an earlier registration of the same store restores into it again. |
| `spec.authorization.store.apiVersion` | string | The store's API version. Required. |
| `spec.authorization.store.kind` | string | The store's kind. Required. |
| `spec.authorization.store.name` | string | The store's name. Required. |
| `spec.authorization.subjectUID` | string | The UID of the store the DataSet protects. Required. |
| `spec.authorization.target` | object | An into's target: another existing, empty store of the namespace, of a kind the data set's procedure restores into (spec.into), which receives a final point the coordinator takes first. The person needs the right to update both stores; admission records the target it found here, and the coordinator writes into the object of targetUID only. |
| `spec.authorization.target.apiVersion` | string | The store's API version. Required. |
| `spec.authorization.target.kind` | string | The store's kind. Required. |
| `spec.authorization.target.name` | string | The store's name. Required. |
| `spec.authorization.targetUID` | string | An into's: the UID of its target store. |
| `spec.changeTest` | object | A change test's: the content digest of the procedure (contentdigest) whose change the restore test proves and the platform image its steps run with, which only the coordinator records when that digest changes. |
| `spec.changeTest.digest` | string | The procedure's content digest the coordinator computed when it started the test. Required. |
| `spec.changeTest.stepImage` | string | The platform image, a repository pinned by its sha256 digest, whose program the run's steps run with: the coordinator's change-test image (its flag --change-test-platform-image), else its own. Required. |
| `spec.dataSet` | string | The earlier engine's data set, kept on its retained Restores only. |
| `spec.dataSetRef` | object | The DataSet of this namespace whose point the Restore restores. Required. |
| `spec.dataSetRef.name` | string | The DataSet's name. Required. |
| `spec.finalPoint` | string | A recover's: Take (the default) takes a final point of the subject before it is overwritten, so the recover can be undone; Skip takes none, for a subject that holds nothing to keep, such as an empty volume after a rebuild. One of `Take`, `Skip`. |
| `spec.from` | string | The earlier engine's switch-back or release: the copy it left, kept on its retained Restores only. |
| `spec.import` | object | An into from another cluster's backups: the ClusterBackupImport that lists the other cluster's data set with this Restore's DataSet, that data set and its point, restored into this DataSet's own store, which must exist and be empty. The person needs the right to update the store and to use the import (verb use on its clusterbackupimports object); no final point is taken. |
| `spec.import.dataSet` | string | The other cluster's data set, &lt;namespace&gt;/&lt;name&gt;, as the import lists it. Required. |
| `spec.import.name` | string | The ClusterBackupImport's name. Required. |
| `spec.import.point` | string | The point, by its manifest's sha256:&lt;hex&gt;. Required. |
| `spec.kind` | string | The earlier engine's data set kind, kept on its retained Restores only. |
| `spec.mode` | string | drill restores into an isolated target and deletes it; beside restores into a new copy beside the live data; into, where offered, restores into another existing store on a person's request; recover, where offered, overwrites the data set's own subject with the chosen point on a person's request. Required. One of `drill`, `beside`, `into`, `recover`. |
| `spec.reason` | string | Why the person asked for this restore, in their words; a new restore beside, into or recover needs one. |
| `spec.recoveryPointRef` | object | The point to restore (drill, beside, recover, and into without an import). |
| `spec.recoveryPointRef.id` | string | The point's ID, sha256:&lt;its manifest's SHA-256&gt;. Required. |
| `spec.replacementCheck` | object | A replacement check's: the procedure or runtime whose replacement (spec.replaces) the restore test proves on a point it takes over, which only the coordinator records. |
| `spec.replacementCheck.generation` | integer (int64) | Its generation that replaces. Required. |
| `spec.replacementCheck.kind` | string | Required. One of `BackupProcedure`, `ClusterBackupProcedure`, `BackupRuntime`, `ClusterBackupRuntime`. |
| `spec.replacementCheck.name` | string | The declaration's name. Required. |
| `spec.replacementCheck.namespace` | string | A namespaced declaration's namespace. |
| `spec.replacementCheck.replaced` | string | What it replaces: generation &lt;n&gt; of a procedure, or a runtime's image digest. Required. |
| `spec.replacementCheck.which` | string | Whether the point is the oldest or the newest retained one of what is replaced. Required. One of `oldest`, `newest`. |
| `spec.requestedBy` | string | The earlier engine's store request's requester, kept on its retained Restores only. A procedure Restore records its requester in authorization. |
| `spec.schedule` | object | A scheduled restore test's: the tier rule that started it, which the coordinator's scheduler records and records the slot, the tier, the rule's number in its restoreTests (from 1), its cadence as the tier names it and the points it selects. |
| `spec.schedule.every` | string | The rule's cadence as the tier names it. Required. |
| `spec.schedule.rule` | integer | The rule's number in the tier's restoreTests, from 1. Required. |
| `spec.schedule.select` | string | Which point the rule selected: latest or oldest. Required. |
| `spec.schedule.slot` | string (date-time) | The slot's start. Required. |
| `spec.schedule.tier` | string | The tier. Required. |
| `spec.stop` | object | A person's request to stop the run, added once while it runs: the coordinator ends the running step, removes what the run made and records the run as Stopped by them. requestedBy is the person as the API server authenticated them; admission stamps it and refuses another. |
| `spec.stop.reason` | string | Why the person stopped the run, in their words. |
| `spec.stop.requestedBy` | string | The person who stopped it. |
| `spec.target` | object | An into's target: another existing, empty store of the namespace, of a kind the data set's procedure restores into (spec.into), which receives a final point the coordinator takes first. The person needs the right to update both stores; admission records the target it found here, and the coordinator writes into the object of targetUID only. |
| `spec.target.apiVersion` | string | The store's API version. Required. |
| `spec.target.kind` | string | The store's kind. Required. |
| `spec.target.name` | string | The store's name. Required. |

## status

| Field | Type | Description |
| --- | --- | --- |
| `status.backup` | string | the run of the backup it restores |
| `status.checked` | map of string | an into's: what its steps checked, the string outputs of its into steps by name |
| `status.conditions` | list of object | Succeeded: True once the restore is verified (reason Verified, or RestoredNothing when it restored nothing), False naming why it failed. |
| `status.conditions[].lastTransitionTime` | string (date-time) | Required. |
| `status.conditions[].message` | string | Required. |
| `status.conditions[].observedGeneration` | integer (int64) | The generation the status is of. |
| `status.conditions[].reason` | string | Required. |
| `status.conditions[].status` | string | Required. One of `True`, `False`, `Unknown`. |
| `status.conditions[].type` | string | Required. |
| `status.external` | object | What a restore of an external point did at the points' maker: the restore's record. |
| `status.external.closed` | string (date-time) | When the procedure's close action showed the copy reachable only privately. |
| `status.external.copy` | object | The copy as the restore steps reported it. |
| `status.external.copy.created` | string (date-time) | When the step that made the copy started. |
| `status.external.copy.exposedSeconds` | integer (int64) | How long the restore steps showed the copy so, in the stretches a later step of theirs ended. |
| `status.external.copy.exposedUntil` | string (date-time) | When the step ended whose state closed the newest of those stretches. An exposure the policy's listing saw in the same time counts once in the restore's exposedSeconds. |
| `status.external.copy.id` | string | The copy's ID at the points' maker. Required. |
| `status.external.copy.name` | string | The copy's name. Required. |
| `status.external.copy.outputs` | map of string | The steps' string outputs of the copy. |
| `status.external.copy.privateSince` | string (date-time) | When the step that showed the copy reachable only privately ended. |
| `status.external.copy.public` | boolean | True unless a restore step showed the copy reachable only privately. Required. |
| `status.external.copy.restricted` | boolean | True while the copy's access list admits only the policy's allowed addresses: reachable, but not exposed. |
| `status.external.copy.shownPublic` | string (date-time) | When the step ended whose state first showed the copy admitting addresses beyond the allowed ones, while no later one showed it private or restricted. |
| `status.external.copyName` | string | The name the coordinator gave the copy before any step ran. |
| `status.external.credentialAgeSeconds` | integer (int64) | How old the policy's restore credential was when the restore started. |
| `status.external.exposedRelease` | string (date-time) | When the coordinator ended the restore because the policy's listing showed the copy admitting addresses beyond the allowed ones for longer than copyAccess.releaseExposedAfter: the copy is released, whatever the mode. |
| `status.external.exposedSeconds` | integer (int64) | How long the steps showed the copy admitting addresses beyond the policy's allowed ones (any address, without an allowed list), all stretches summed: each from the end of the step whose state opened it to the end of the step whose state showed the copy restricted or private, or to its close or release. A restore the coordinator ended because the policy's listing showed the copy exposed too long adds the listing's stretch, from its start or from copy.exposedUntil where that is later, to the release: the time both saw counts once. |
| `status.external.exposedSince` | string (date-time) | Since when a step's state showed the copy reachable publicly, while no later one showed it private: what its maker reported, which a copy still being provisioned without an endpoint lacks. |
| `status.external.findAttempts` | integer | How many searches for a copy the restore did not report started, and when the newest did: the list action, where the procedure's externalPoints.copies says how it shows copies. |
| `status.external.findTried` | string (date-time) | When the newest search started. |
| `status.external.isolation` | string | Who isolates the copy: provider, the points' maker. The platform's own isolation check cannot run in it. |
| `status.external.point` | object | The point restored, as the listing made for this Restore held it. |
| `status.external.point.created` | string (date-time) | When the maker made the point. |
| `status.external.point.id` | string | The point's ID at its maker. Required. |
| `status.external.point.location` | string | Where the point lies, such as its region. |
| `status.external.publicSince` | string (date-time) | Since when a copy of this restore counts as reachable publicly: from the start of the restore steps until a step shows the copy reachable only privately, it is released, or it is known that none was made. |
| `status.external.releaseAttempts` | integer | How many release attempts started. |
| `status.external.releaseTried` | string (date-time) | When the newest release attempt started. |
| `status.external.released` | string (date-time) | When a release removed the copy. |
| `status.external.unreleased` | string | Why a copy may still exist at the points' maker. |
| `status.finalBackup` | string | an into's: the Backup it took of its data set before it restores |
| `status.finalPoint` | string | an into's: the point its final Backup sealed, which it restores; a recover's: the point that holds what the subject held before the recover overwrote it |
| `status.isolation` | object | The platform's check, from inside each target service before any restore step ran, that DNS, the API server, the provider's API and object storage were unreachable and no ServiceAccount token was mounted; a failed check fails the Restore as TargetNotIsolated. Names and addresses, never tool output. |
| `status.isolation.checkedAt` | string (date-time) | When the check ran. |
| `status.isolation.checks` | list of object | Each probe of each service. |
| `status.isolation.checks[].address` | string | The address probed. |
| `status.isolation.checks[].name` | string | The check: dns-udp, dns-tcp, api-server, an endpoint named in the isolation probes, or service-account-token. Required. |
| `status.isolation.checks[].result` | string | unreachable or absent passes; reached, present or error fails. Required. One of `unreachable`, `reached`, `error`, `absent`, `present`. |
| `status.isolation.checks[].service` | string | The target service the probe ran in. Required. |
| `status.isolation.message` | string | What reached what, when the target is not isolated. |
| `status.isolation.result` | string | Isolated, or NotIsolated. One of `Isolated`, `NotIsolated`. |
| `status.objectSets` | list of object | What each materialize step did with its object set: the objects and bytes it read from the repository and checked (every object of the set), those it wrote into its destination (all of them, or a restore test's sample) and how fast. Counts, never keys. |
| `status.objectSets[].artifact` | string | The point's object-set artifact. Required. |
| `status.objectSets[].bytesPerSecond` | integer (int64) | the verified bytes per second of the transfer |
| `status.objectSets[].chosen` | boolean | whether the step wrote the keys an earlier step chose (keysFrom), not the whole set |
| `status.objectSets[].destination` | string | work/&lt;name&gt; or target.&lt;binding&gt;, as the procedure names it |
| `status.objectSets[].milliseconds` | integer (int64) | how long the step's transfer took |
| `status.objectSets[].sampled` | boolean | whether the step wrote a restore test's sample, not the whole set |
| `status.objectSets[].skippedObjects` | integer (int64) | the stored copies a rotating restore test did not read back, since an earlier one read them within verifyWithin |
| `status.objectSets[].step` | string | the restore step, as in steps Required. |
| `status.objectSets[].verifiedBytes` | integer (int64) | Their bytes. |
| `status.objectSets[].verifiedObjects` | integer (int64) | the objects read from the repository and checked against the point's index: every object of the set, but those a rotating restore test skipped (skippedObjects) |
| `status.objectSets[].verifyWithin` | string | the step's verifyWithin, when it skipped copies |
| `status.objectSets[].writtenBytes` | integer (int64) | Their bytes. |
| `status.objectSets[].writtenObjects` | integer (int64) | the objects written into the destination and checked there: all of them, or a restore test's sample |
| `status.observedGeneration` | integer (int64) | The Restore's generation the status is of. |
| `status.overwrites` | string | a recover's: what it overwrites and loses, as its procedure says it (spec.recover.description), with the chosen point's time, recorded before it writes anything |
| `status.phase` | string | Running, then Succeeded, Failed or Stopped. |
| `status.pointDataSetUID` | string | the registration (DataSet UID) the restored point came from |
| `status.procedure` | object | the procedure generation the restore ran in place of its point's frozen one, which it declares replaced |
| `status.procedure.generation` | integer (int64) | the generation that ran |
| `status.procedure.reason` | string | Why it replaces the frozen one, as its replaces entry says. |
| `status.procedure.replaces` | object | the frozen generation it replaced |
| `status.procedure.replaces.digest` | string | The SHA-256 of its spec. |
| `status.procedure.replaces.generation` | integer (int64) | Its generation. |
| `status.procedure.replaces.uid` | string | Its UID. |
| `status.procedureDigest` | string | The content digest (contentdigest) of the procedure, its runtimes and the platform image the restore's steps ran with, recorded when its steps start. |
| `status.run` | string | the restore's run |
| `status.stepImage` | string | The platform image the restore's steps ran with. |
| `status.steps` | list of object | The restore's steps, by whoever does them; names and counts, never data, keys or tool output. |
| `status.steps[].attempts` | list of object | The Pods that ran the step: where and when, and the container that ended it with its exit code, signal and reason (OOMKilled), the reason it waits (ImagePullBackOff) or the Pod's own (Evicted, the Job's DeadlineExceeded). |
| `status.steps[].attempts[].container` | string | The container that ended the attempt. |
| `status.steps[].attempts[].exitCode` | integer (int32) | Its exit code. |
| `status.steps[].attempts[].finishedAt` | string (date-time) | When it ended. |
| `status.steps[].attempts[].message` | string | The container's or the Pod's message. |
| `status.steps[].attempts[].node` | string | The node the Pod ran on. |
| `status.steps[].attempts[].pod` | string | The Pod. Required. |
| `status.steps[].attempts[].reason` | string | The container's reason (OOMKilled), the reason it waits (ImagePullBackOff) or the Pod's (Evicted, DeadlineExceeded). |
| `status.steps[].attempts[].signal` | integer (int32) | The signal that ended the container. |
| `status.steps[].attempts[].startedAt` | string (date-time) | When the Pod started. |
| `status.steps[].finished` | string (date-time) | When the step ended. |
| `status.steps[].message` | string | The platform's words on how the step ended. |
| `status.steps[].name` | string | The step, such as restore-1 or verify-2. Required. |
| `status.steps[].procedure` | object | the procedure generation whose action the step ran in place of its point's frozen one, which it declares replaced |
| `status.steps[].procedure.generation` | integer (int64) | the generation that ran |
| `status.steps[].procedure.reason` | string | Why it replaces the frozen one, as its replaces entry says. |
| `status.steps[].procedure.replaces` | object | the frozen generation it replaced |
| `status.steps[].procedure.replaces.digest` | string | The SHA-256 of its spec. |
| `status.steps[].procedure.replaces.generation` | integer (int64) | Its generation. |
| `status.steps[].procedure.replaces.uid` | string | Its UID. |
| `status.steps[].reason` | string | The failure class of a failed step. |
| `status.steps[].runtime` | object | the image the step ran in place of its point's frozen one, which its runtime declares replaced |
| `status.steps[].runtime.digest` | string | The image's digest that ran. |
| `status.steps[].runtime.reason` | string | Why it replaces the frozen one. |
| `status.steps[].runtime.replaces` | string | The frozen image's digest it replaced. |
| `status.steps[].runtime.replacesSpec` | string | the digest of the frozen declaration it replaced, which differs from spec also when a runtime replaced its own earlier declaration of the same image |
| `status.steps[].runtime.spec` | string | the digest of the declaration that ran (its spec as JSON with sorted keys) |
| `status.steps[].started` | string (date-time) | When the step started. |
| `status.steps[].state` | string | Running, or how the step ended. Required. One of `Running`, `Succeeded`, `Failed`, `Stopped`. |
| `status.target` | object | A beside's: the new store it created next to the live data and restored into, recorded as soon as it exists, so a person finds it whether the restore succeeded or failed. The coordinator never deletes it. |
| `status.target.apiVersion` | string | The store's API version. Required. |
| `status.target.kind` | string | The store's kind. Required. |
| `status.target.name` | string | The store's name. Required. |
| `status.target.uid` | string | The store's UID. |
