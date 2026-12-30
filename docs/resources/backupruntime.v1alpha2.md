<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# BackupRuntime

## Overview

The image a procedure's steps run in, pinned by digest, with the files, user and capabilities it adds to them and the earlier images it replaces. A BackupProcedure of the same namespace names it; a ClusterBackupRuntime serves every namespace.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `BackupRuntime`
- Plural: `backupruntimes`
- Scope: one namespace

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

The runtime: its image pinned by digest, the files, user and capabilities it adds to the steps, and the earlier images it replaces.

| Field | Type | Description |
| --- | --- | --- |
| `spec.capabilities` | list of string | The capabilities the image's program needs added to its container, which otherwise drops every capability: an upstream program that carries a capability as a file capability (kube-apiserver's cap\_net\_bind\_service) cannot execute without it. Only NET\_BIND\_SERVICE, the one capability a restricted Pod may add. Every container of the runtime's steps and recovery services adds them. |
| `spec.files` | object | Files this runtime adds to its steps, declared inline (a procedure's scripts, say): the step's container mounts them read-only and executable in the directory mountPath, and the step runs only when they are mounted exactly as the step froze them. They hold at most 256 KiB together. |
| `spec.files.items` | map of string | Each file's name and content. Required. |
| `spec.files.mountPath` | string | The absolute directory of the step's container the copy is mounted at, read-only. Required. |
| `spec.image` | object | The runtime's image: its digest, platform and the sources it is pulled from. Required. |
| `spec.image.digest` | string | SHA-256 of the resolved platform-specific OCI manifest. Required. |
| `spec.image.platform` | string | Linux OS, architecture and optional variant of the pinned image. Required. |
| `spec.image.sources` | list of object | Ordered sources of identical image bytes. Offline recovery uses the retained bundle. Required. |
| `spec.image.sources[].recoveryBundle` | boolean | The image comes from the recovery bundle the coordinator keeps, not from a registry. One of `true`. |
| `spec.image.sources[].registry` | string | Registry host (and optional port) and repository path. The digest is set on the image. |
| `spec.replaces` | list of object | Earlier images of this runtime that are replaced, such as one whose tools had a defect found later: every step of a point frozen with one runs this runtime's image instead, and records it. Naming its own image, the runtime replaces its earlier declarations of that image (other files or path): a point frozen with one runs this declaration. |
| `spec.replaces[].digest` | string | The replaced image's digest. Required. |
| `spec.replaces[].reason` | string | Why it is replaced, for people. Required. |
| `spec.user` | integer (int64) | The user the image runs its program as, for an upstream image that keeps its program to its own user (its installation directory that user's alone): every container of the runtime's steps, their seeds included, runs as this user, in the step group that owns the run volume. Unset, they run as the platform's step user. |

## status

What the coordinator found of its replacements (spec.replaces).

| Field | Type | Description |
| --- | --- | --- |
| `status.conditions` | list of object | ReplacementsVerified: True once a restore test of the oldest stored and the newest retained point of each replaced generation or image of each data set passed, False naming the failed ones, Unknown while they run or while the stored points cannot be read. |
| `status.conditions[].lastTransitionTime` | string (date-time) | When the condition's status last changed. Required. |
| `status.conditions[].message` | string | What the condition says, in words for people. Required. |
| `status.conditions[].observedGeneration` | integer (int64) | The generation the status is of. |
| `status.conditions[].reason` | string | Why the condition has its status, in a form for programs to match. Required. |
| `status.conditions[].status` | string | Whether the condition holds: True, False or Unknown. Required. One of `True`, `False`, `Unknown`. |
| `status.conditions[].type` | string | What the condition is about, such as Ready. Required. |
| `status.observedGeneration` | integer (int64) | The replacement declaration the checks are of: the object's generation. |
| `status.replacementChecks` | list of object | One restore test per replaced generation or image, data set and point. |
| `status.replacementChecks[].dataSet` | string | The data set, &lt;namespace&gt;/&lt;name&gt;. Required. |
| `status.replacementChecks[].message` | string | Why it failed or was skipped. |
| `status.replacementChecks[].point` | string | The point, by its ID. Required. |
| `status.replacementChecks[].replaced` | string | What is replaced: "generation &lt;n&gt;" of a procedure (of its UID), or a runtime's image digest. Required. |
| `status.replacementChecks[].restore` | string | The Restore that tests it, in the data set's namespace. |
| `status.replacementChecks[].result` | string | How the restore test went; Skipped when the point could not be tested. Required. One of `Pending`, `Running`, `Succeeded`, `Failed`, `Skipped`. |
| `status.replacementChecks[].which` | string | oldest of the replaced generation's or image's stored points, or newest of its retained ones. Required. One of `oldest`, `newest`. |
