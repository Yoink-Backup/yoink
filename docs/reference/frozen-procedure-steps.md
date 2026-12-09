# Frozen procedure steps

## Overview

Every capture, restore and verify action runs as a frozen step: one launch document whose SHA-256 is passed on
independently at each hand-over. This page describes the contract between the commands that freeze, prepare, release,
claim and run one step, for whoever builds or reviews a launcher. In a cluster the coordinator runs the commands
([procedure runs](procedure-runs.md)); they are also available for isolated qualification.

| Order | Command | Run by | What it does |
| --- | --- | --- | --- |
| 1 | `freeze-capture` | The coordinator | Writes the registered declarations as one catalog and prints its SHA-256 |
| 2 | `prepare-step` | The coordinator | Builds one step's launch document from the catalog and a request, and prints its SHA-256 |
| 3 | `procedure-dispatch` | The dispatcher | Checks the approval, issues the step's ticket and unsuspends its Job |
| 4 | `procedure-claim` | The Job's first init container | Claims the ticket for its own Pod, once |
| 5 | `procedure-step` | The tool container | Runs the frozen command in the selected Linux tool image |

## The frozen catalog

A protected coordinator runs this command with its scoped Kubernetes service account before it prepares capture Jobs:

```text
yoink freeze-capture --cluster staging --namespace shop --dataset orders --to /private/catalog.json
```

The command rechecks enrollment, writes one private file and prints the SHA-256 of the completed file. An existing
output path is preserved on retry. The file holds:

- the DataSet, the procedure, the isolated target profile, the default runtime and all runtime overrides used by
  capture, restore and verify, each with its spec, name, scope, UID and generation;
- the live subject's identity;
- each named input, pinned by UID and resource version.

What the command needs and what its output serves:

- The coordinator needs the enrollment lookup permissions and named read access to the selected catalog resources and
  input metadata.
- The output belongs on protected request-scoped storage.
- The native steps and their sealed dependency inventory are built from these declarations.
- Before execution is approved, the target profile's service image and configuration references must be resolved and
  the pinned runtime bytes staged.
- Credential issuance and independent recovery-point signing take place separately.

### A step prepared from the catalog

`prepare-step` takes the digest `freeze-capture` printed. For a restore or restore test, the catalog and its trusted
digest come from the selected recovery point. `prepare-step` runs on the runtime's declared Linux architecture.

```text
yoink prepare-step --catalog /private/catalog.json --digest "$CATALOG_DIGEST" --request /private/request.json --to /private/step.json
```

A coordinator that prepares the first capture action could supply this request:

```json
{"phase":"capture","stepIndex":1,"runID":"orders-nightly","timeout":"5m","inheritEnv":["PGDATABASE","PGHOST","PGUSER"]}
```

| Comes from | What |
| --- | --- |
| The catalog | The command, the binding, the target profile and the runtime, including any per-step runtime override |
| The request | The authorized environment variable names of a bound step (`inheritEnv`), scalar values for declared expressions, verified `fileEvidence` keyed by artifact name for a step that consumes stdin, and for a request-bound restore or verification the signed history's `recoveryPointID` |

Step numbers start at one within each of `capture`, `restore` and `verify`. The command validates the launch
document, publishes it as a new private file and then prints the document's SHA-256. The dispatcher uses those bytes
and that digest in its separate approval.

!!! warning
    The request and the launch document hold no credentials. The native container receives them through its
    authorized binding.

## The launch document

The launch document is mounted read-only at `/run/yoink/plan/step.json`, and the SHA-256 of the exact document is
passed independently on the command line (`yoink procedure-step --digest sha256:…`). The platform image and the
native image must both match approved digests. The existing `install` command can supply the static worker to the
image through a read-only volume.

| Field | Holds |
| --- | --- |
| `version` | 2 for new launchers. Version 1 remains readable for earlier qualification snapshots |
| `runID`, `phase`, `stepIndex`, `timeout` | The run, the phase, the one-based step and a positive timeout |
| `dataSet`, `procedure` | The complete v1alpha2 objects with their Kubernetes UIDs and generations |
| `runtime` | The runtime's kind, name and selected image digest |
| `binding` | The action's bind name |
| `scalars` | Resolved non-secret scalars |
| `inheritEnv` | The names of the explicitly bound environment variables |
| `fileEvidence` | Per stdin artifact, its bytes and SHA-256 digest |
| `runtimeResource`, `targetProfile` | Version 2: the complete v1alpha2 snapshots from the catalog. Their UIDs and generations are part of the launcher digest |
| `recoveryPointID` | The selected point of an operator-requested restore or verification |

How the worker reads the launch document:

- It selects argv and the declared streams from the frozen procedure.
- Scalar expansion preserves argument boundaries. A whole list parameter expands to multiple arguments.
- An argument's `$(env.NAME)` stays in the document, for a tool that takes a value only as an argument. When the
  worker starts the program, it replaces the expression with the variable `NAME` of the step's own environment (the
  step's `env` or its binding's). It runs nothing when the environment lacks the name.
- With version 2 the worker checks that the image digest matches the frozen runtime, that the profile requires private
  request-scoped encrypted storage, and that recovery bindings and target scalar names are declared in that profile.

The procedure's runtime kind selects either the DataSet namespace or the cluster catalog. A plain `targetProfileRef`
resolves in the scope of the procedure. A capture also freezes the target profile for eventual recovery. The launcher
must authenticate these resources and verify that the actual Pod or guest implements the selected target.

## What the launcher must provide

The launcher must:

1. Authorize the caller, the registered subject, the procedure, the runtime and the source or isolated target grants.
   Provide only their scoped credential mounts or environment variables.
2. Run in an isolated process namespace as an unprivileged user, with a read-only image, no API token, bounded scratch
   and a hard container deadline.
3. Mount the run's `/work` and `/point` at the same paths across its steps, and the run's stream directory at
   `/run/yoink/streams`, where the step asks the run's stream server for its artifact's stream
   ([streams](procedure-runs.md#streams)); a replay's launcher passes `--stdio-streams` and connects the container's
   standard input or output instead.
4. During restore and verification, fence the target. The step's standard input streams the step's artifact, which
   the worker checks against the artifact's `fileEvidence` while it feeds the artifact to the command.
5. On capture, seal and independently verify the entire point after every required step has succeeded. Direct file
   arguments and native tools that write multiple files rely on that point-level verification.

### The attempt directory

Each step attempt has a private durable writable directory at `/run/yoink/attempt`.

| File | Written | Holds |
| --- | --- | --- |
| `started` | Exclusively, before the worker launches the command | Nothing: it marks the attempt as started |
| `result.json` | When the step succeeded | Its launch digest, the captured scalar outputs and the SHA-256 and length of any stdout artifact |

Native stdout and stderr never go into the worker log. A started attempt without a committed result needs
reconciliation before another attempt, particularly after a command that changed its target. The local result is a
worker report: authoritative run state and point signatures stay outside the tool container.

## The dispatch of an approved Kubernetes step

The trusted launcher creates a suspended Job in the DataSet's namespace, so the captured data stays in that namespace
until it is encrypted. A protected coordinator issues the ticket and releases the Job through the dispatch command:

```text
yoink procedure-dispatch --cluster staging --approval /approved/attempt.json --digest sha256:<approval-digest>
```

### The Job

After it has authorized the source binding and fenced the target, the coordinator creates the suspended native Job and
retains the admitted Job Kubernetes returns, including its UID and defaulted spec.

| Part of the Job | Requirement |
| --- | --- |
| First init container | Invokes `procedure-claim --journal JOURNAL --ticket TICKET --digest STEP_DIGEST`; the only container that mounts the claim token and the API CA |
| Step container | Invokes `procedure-step --digest STEP_DIGEST` with the frozen runtime image. The coordinator's Jobs run each step of a group in an init container of its own, and `procedure-done` ends the Pod ([step Pods](procedure-runs.md#step-pods)) |
| Every invocation | An explicit absolute command with arguments |
| Every image | Pinned by digest |
| Pod | `restartPolicy: Never`, `automountServiceAccountToken: false`, a positive Job deadline |

The coordinator supplies the same digest to the claim and to the step. It must enforce that the Pod template, pinned
images, plan mount, namespace and service account are controlled by the platform. Pod creation, exec, ephemeral
containers and token issuance in that namespace must be restricted.

### The ticket and its claim

The ticket is a single `coordination.k8s.io/v1` Lease in the journal namespace, created before the Job is released. It
starts without a holder or acquisition time. Its platform-prefixed annotations bind:

| Annotation | Holds |
| --- | --- |
| `account` | The full service account username |
| `job-uid` | The admitted Job's UID |
| `step-digest` | The launch document's digest |
| `expires-at` | When the ticket expires, RFC 3339 |

`procedure-claim` runs with a short-lived Pod-bound Kubernetes API token. It authenticates its Pod UID and Job owner
and records its claim through a resource-version-checked update. The dedicated service account needs self-identity
review, read access to Pods in the execution namespace, and `get` and `update` on that single named Lease.

!!! warning
    A ticket is claimed once: even a retry from the same Pod fails once the ticket is claimed. The claimed ticket
    stays as evidence through reconciliation, including after a lost API response or a worker crash. A new attempt
    after an uncertain earlier outcome needs a separate operator decision.

### The approval

The private approval JSON holds:

| Field | Holds |
| --- | --- |
| `version` | 1 |
| `cluster` | The installation |
| `subjectUID` | The approved source |
| `job` | The admitted Job |
| `journal`, `ticket` | The journal namespace and the ticket's name |
| `expiresAt` | RFC 3339 |
| `stepDigest` | The digest the ticket and the claim name |
| `steps` | The Job's frozen steps in order: each with its `container`, its `stepDigest` and its `step` (the standard base64 of the exact version 2 frozen step bytes) |
| `grantSecret` | For a step that consumes a Secret: `{"name":"<per-attempt name>","uid":"<Secret UID>","resourceVersion":"<exact version>"}` |
| `captureInputs` | For a capture: a map keyed by every name in the DataSet's `spec.inputs`, each entry the Kubernetes `uid` and opaque `resourceVersion` used to approve its binding. Empty or omitted for a DataSet with no additional inputs |
| `restoreRequest` | For an operator-requested restore or verification: the exported request |

The coordinator pins the complete approval bytes independently of the read-only mount. Restore and verification use
the retained point and the isolated target, so their approvals omit live capture inputs.

### A capture's Secret

When a capture consumes a Kubernetes Secret, the coordinator creates a fresh immutable Opaque Secret in the Job's
namespace:

- Its sole owner reference is the admitted Job. Its name stays reserved until the Job and all the Job's Pods have
  terminated.
- Its platform annotations `step-digest`, `grant-ref`, `grant-config-ref` and `grant-source-uid` come from the
  approved step, the frozen capture binding and the live subject or named input.
- It contains exactly the keys this action uses. The native container mounts only explicit, required items
  read-only, or selects individual keys in its environment. The source grant remains outside init containers.

Before it issues the ticket, the dispatcher reads that named Secret and checks its version, immutability, ownership,
declared source and selected keys. The dispatcher's permission is scoped to `get` with the exact Secret resourceName
in the execution namespace, and tenant accounts and competing credential writers stay outside that namespace. Kubernetes
resolves Secret mounts by name when the Pod starts, so the coordinator must retain the approved object and avoid
recycling issued names. Target credentials and non-Secret mounts are separately authorized by the coordinator.

### What the dispatcher checks

1. The frozen procedure, target and runtime declarations.
2. The current DataSet registration and subject UID; for a restore or verify step, that the current DataSet has the
   point's data set identity.
3. For a capture, the current metadata of exactly the objects `captureInputs` names. A missing, deleting, replaced or
   updated input keeps the Job suspended, until the binding is revalidated and a fresh approval issued.
4. The live Job's identity and spec.

The dispatcher then issues the Lease, records the approval digest on the Job and unsuspends the Job with a
resource-version check. A retry of the same approval after a lost response reconciles the original Job and ticket. A
consumed or unrelated ticket cannot release a suspended Job.

### Request-bound restores

For an operator-requested restore or verification, the coordinator includes the exported `restoreRequest` in the
pinned approval and the selected `recoveryPointID` in the frozen version 2 launch.

| Flag | Effect |
| --- | --- |
| `--history`, `--receipt`, `--history-key` (at least one, independently configured) | Require a request-bound approval. The dispatcher verifies the point's membership in the signed history for the original DataSet UID |
| `--follow` | Reports progress on the operator's original Restore: the dispatcher polls the named Job every two seconds, retries temporary API outages and reports its start, completion or failure, with the timestamps Kubernetes supplies |

Before it issues the step ticket, the dispatcher checks the current registration and reads the original unfinished
Restore by namespace and name with its scoped `get` permission. The Restore's UID, mode, requested point, subject and
admitted requester must match. A missing, replaced, deleting or finished Restore stops a new dispatch.

With `--follow`:

- The web console receives the changes through its existing watch.
- Restarting the same approved dispatch resumes observation of the original Job.
- When the Job fails, the request is marked failed. When the Job succeeds, the recovery stays in progress until the
  coordinator has validated the application result and recorded the outcome.

The protected coordinator must prepare verified point bytes and bind the correct read-only mounts and the isolated
target to that same launch. The stored Restore selects the point and records the original authorization. Scheduled
restore tests and captures use the coordinator's separate scheduling authority.

### The dispatcher's permissions

| Permission | For |
| --- | --- |
| Enrollment lookup access | The registration check |
| `get` and `update` on the approved Job | Releasing it |
| `get` and `create` on tickets in the protected journal namespace | Issuing the Lease |
| `get` on the capture's Secret, by exact resourceName | The Secret check |
| `get` on each approved input object, by resource name in its scope | The `captureInputs` check |
| `get` on the original Restore | A request-bound dispatch |
| `update` on the `restores/status` subresource for that request name | `--follow` |

The worker receives only its claim identity, in the init container. The coordinator must authorize the actor,
credentials, artifact mounts and target before it issues the approval.

## A boot and runtime kit bound to a signed set

A set authority can bind a kit to a signed set by adding `kitSHA256`: the `sha256:` digest of the exact DSSE payload
bytes that the independent execution authority signed with purpose `application/vnd.yoink.recovery-kit.v1+json`. For
such a set, `restore-set` takes the kit as well:

```text
--kit kit.dsse --kit-key execution-authority.pem --kit-platform linux/amd64 --kit-media /first --kit-media /second
```

The set and the kit must have disjoint Ed25519 trust keys, including during key rotation. Both kit and member data
must verify before the command publishes its output. For guest import, `--kit-archives` on the same command makes each
pinned runtime arrive at `ready/kit/images/<manifest-hex>/image.tar` alongside the recovered members. The reader
verifies bytes directly into each archive and publishes the set after all its members and kit assets pass.

Kit version 1 names a Linux platform (`linux/amd64` or `linux/arm64`), a `runtimes` array of OCI manifest digests and
a `files` array. Each file has a unique lower-case basename, a role, a positive byte size and its full `sha256`
digest:

| Role | How many | Staged under |
| --- | --- | --- |
| `launcher`, `kernel`, `guest-rootfs`, `guest-executor` | One file each | `kit/boot` |
| `launcher-library` | Every external library the selected launcher needs | `kit/boot` |
| `host-isolator` | At most one executable, such as Bubblewrap | `kit/isolation` |
| `host-isolator-library` | The isolator's own libraries | `kit/isolation` |

The two directories are separate so that the isolator and the VMM can use different builds of the same loader or
library. Each medium is an OCI image layout with the named files also stored under `blobs/sha256/<hex>`. For each
file and each complete image, the reader tries the media in order until one verifies. The set pins the entire kit, and
the reader verifies each file before it publishes the recovered data. The resulting private directory holds the exact
signed inventory, the boot files and complete OCI layouts.

!!! note
    The command stages data and tools for a separate launcher. A Linux host still needs the appropriate kernel
    facilities and device access. Live capture issuance, executable procedure authorization, isolated guest boot and
    application verification are separate operations.
