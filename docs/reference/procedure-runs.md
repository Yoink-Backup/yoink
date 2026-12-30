# Procedure runs

## Overview

The coordinator runs in each cluster and runs the procedures of procedure-bound DataSets without a person or a
harness: it schedules Backups and restore tests, runs every step and records what happened. This page describes in
full what the coordinator does with a `Backup` and a `Restore`, for whoever writes procedures, operates the platform
or reviews it. The [concepts](../concepts.md) page introduces the parts.

```text
yoink coordinator --cluster <name> --journal <namespace> --image <repository@sha256:…> --isolation-probe <name>=<host>:<port>
```

![A Backup freezes, captures and seals a point; a restore test fetches the point, starts a target, restores, verifies and writes a record](../figures/runs-life.svg)

| Fact | Detail |
| --- | --- |
| Leader | Replicas elect one leader through a Lease in the journal namespace, the platform's protected namespace for frozen catalogs, approvals and step tickets |
| Endpoints | Each replica serves `/metrics` and `/healthz` on `--listen` (default `:9090`) |
| Health | The leader sets `yoink_coordinator_pass_timestamp_seconds` whenever a pass listed every run and moved each one once, so a rollout's health check can require a recent pass |
| Passes | The coordinator watches its runs' Jobs and Pods, the policies' list Jobs, the Backups and the Restores, and makes its next pass as soon as one changes. A pass at the interval (`--every`) only catches what a watch misses |
| Restart | A restarted coordinator continues from the records in the runs' status |

## A Backup

1. **Schedule.** The coordinator schedules a `Backup` per slot of the tier's `captureEvery`.
2. **Wait.** The Backup waits while another run of its DataSet is unfinished.
3. **Freeze.** The Backup's first move freezes the registered declarations into a catalog.
4. **Capture.** Each capture step runs in a Job in the DataSet's namespace. Once every one succeeded, the Backup is
   `Captured`.
5. **Seal.** A seal Job encrypts and writes the point. The Backup is then `Succeeded`.

`Backup.status` records the phase, the catalog digest, every step with its Job, digest, state, output evidence and
failure message, and the sealed point's repository run.

| Phase | Meaning |
| --- | --- |
| `Running` | The run is under way |
| `Captured` | Every capture step succeeded |
| `Succeeded` | The point is sealed |
| `Failed` | The run failed; `reason` names [why](#why-a-step-failed) |
| `Stopped` | A stop ended it |
| `SubjectNotReady` | The first slot of a data set whose subject has never been Ready passed while the Backup waited for the subject |

### Scheduling

The coordinator schedules captures and restore tests by default. With `--periodic-runs=false` it clears the
schedule fields on DataSets, records `status.onDemand` there and starts no tier-based runs, including restore tests of
external points.
Existing runs continue. Enrollment, external point discovery, manual runs, change tests, replacement checks and
history pruning continue. The flag does not change a provider's snapshot schedule or the reader's age metrics.

- **Slots.** For every Registered DataSet the coordinator schedules a `Backup` per slot, named
  `<dataset>-<yyyymmddthhmmz>`. Slots are counted in UTC from midnight: a day's slot starts at midnight and a week's
  on a Monday.
- **Input update.** If the original scheduled capture fails with `CaptureInputUpdated`, the scheduler can
  start one fresh Backup at least one minute later in the same slot. The name ends in `-retry`. The DataSet,
  tier and cadence must still match, no later capture may have succeeded, and the same holds and quotas apply.
  The coordinator collects a new catalog and checks each new approval. The failed Backup keeps its own history.
- **On request.** An operator who may create Backups in a namespace can request a capture by creating a `Backup`.
- **No piling up.** While a DataSet's previous run is unfinished, its next slot gets no Backup: the gap stays visible
  instead of runs piling up.
- **One run at a time.** A Backup that would start while another of the same DataSet has started and not finished, or
  while an older one has not started either, waits without starting anything and says in `status.message` which run
  it waits for. It starts at the coordinator's next pass after that run ended. A delta procedure's points
  ([chains](#chains)) must follow each other, and two simultaneous captures of one store only double the cost.
- **The first slot.** A new store may still be provisioning when its data set's first slot comes. A scheduled Backup
  of a data set whose subject has never been Ready waits for the subject; see
  [the subject's readiness](copier-and-age-reader.md#the-subjects-readiness).

### Freezing

The first move of a run freezes the registered declarations, as the command `freeze-capture` does, into an immutable Secret in the
journal and records the catalog's digest in `status.catalog`. Every later move reads those bytes back by that digest.
The catalog holds the procedure, the target profile, the recovery services and their runtimes, frozen with the
capture.

### Steps

Each capture step goes through the same moves ([frozen procedure steps](frozen-procedure-steps.md) describes the
commands' contract):

1. It is prepared from the frozen catalog, as the command `prepare-step` does, and stored as an immutable ConfigMap.
2. It is built as a suspended Job and released through the dispatcher, with an approval kept in the journal.
3. The Job runs in the DataSet's namespace with the service account `yoink-step`, which may only read its own Pod and
   claim the one ticket that names it.
4. The step's result (its digest, stdout length and SHA-256, and scalar outputs) comes back as the container's
   termination message. The next step's request pins it.

When a Backup or a Restore ends with a step's Job never released, the coordinator removes that Job, and with it the
step's copies, in a later pass. A released Job stays.

The Job and its Pod carry the label `yoink-backup.org/data-set` with the DataSet's name, so a network policy of the
namespace can select one DataSet's steps and no other's. A run volume (`--storage-class`, `--run-volume`) keeps
`/work` and the files the steps write into `/point` themselves from step to step. An artifact is never stored on the
run volume: it streams ([streams](#streams)).

### Step Pods

Consecutive steps of a phase (capture, prepare, restore, verify, into) that share their security context (the same
binding, account and network) run in one Job:

- After the claim and the install, each step runs in an init container of its own, named after it (`capture-1`), in
  its own image, at its own size, with its own writable directories, plan and attempt directory. The platform's
  `done` container ends the Pod.
- Kubernetes runs the init containers in order and stops at the first that fails; the steps after it are recorded as
  not run.
- One ticket and one approval cover the Job's steps in order.
- Each step's status, attempts, exit code, result and kept log come from its own container.

| What | Runs |
| --- | --- |
| A step that binds nothing | With the steps around it, whatever they bind. It mounts none of the binding's credentials |
| A step with another binding, account or network than the step before | In a new Pod |
| A step that reads what a step of its group produces (an earlier capture step's output) | In a new Pod: its document is frozen before the group starts |
| The seal, the fetch, the capture's stream server, the target | Always in Pods of their own |

Only the steps that bind receive the binding's credentials, and the dispatcher refuses any credential in another
step's container. A credential is never mounted at, below or above a directory the Pod's steps share (`/work`,
`/point`, `/tmp`, the program), so it stays in its step's container.

A run's new Job that mounts the run volume prefers the node of the run's newest Pod that mounted it, where the volume
is still attached.

### Seal

Once every capture step succeeded, a seal Job runs the platform's program alone in the DataSet's namespace as
`yoink-seal`, the only account the broker lets write procedure points, and only for a Backup that is capturing or
finished its capture.

1. It continues the run the capture's stream server began. Of each artifact it takes the stream's record whose bytes
   are exactly what its step reported, length and SHA-256, and it chunks every file the steps wrote into `/point`
   themselves, checked against its step's report where a step made one. For a reported file that is neither, or
   for a mismatch, the seal writes no manifest.
2. It writes one encrypted `yoink-point-tar` payload of `catalog.json` (the frozen declarations), the chunk index `chunks.json`
   and `evidence.json`, and its manifest of kind `procedure`, through the broker's presigned grants.
3. The run volume is deleted once the point is sealed.

`--offline restore` writes the point as a `.tar`.

### Streams

An artifact, a capture step's standard output, is never stored on a volume: it streams to the capture's stream server
while the step writes it, and out of the repository while a restore, verify or into step reads it on the step's
standard input. So a run's volume
needs room for `/work` and the small files steps write into `/point` themselves, whatever the size of the data set.

| Fact | Detail |
| --- | --- |
| Capture | Before the first capture step of a procedure whose capture writes an artifact, the coordinator starts the capture's stream server: a Job of `yoink-seal` (`worker stream`) that begins the run with the broker, cuts each stream into chunks as the seal does, stores each chunk the run, the data set's newest point and its checkpoint (see [Directory artifacts](#directory-artifacts)) lack, and keeps a record of the file's chunks (about 300 bytes per MiB) in the run volume's `stream-records`, which no step mounts. The coordinator removes the server once the capture ended, before the seal |
| Restore | The fetch Job's init container `fetch` checks the point against its file list and writes the files the capture steps wrote into `/point` themselves. Its container `serve` (`worker serve`) then gives each step the artifact it reads: the chunks read a few ahead from the repository, each checked against the point's index before it reaches the step, and the whole file against its SHA-256 before its last bytes do. The server is removed when the Restore ends |
| Pipes | A step and its run's server exchange each stream through a named pipe in the run volume's `streams` (`/run/yoink/streams`), with a request and a result file. A named pipe joins processes of one node only, so every Pod of the run that mounts the run volume requires the server Pod's node (a Pod affinity on `kubernetes.io/hostname`), and the run volume's StorageClass must be one whose file system holds named pipes, as a block volume with a Linux file system does |
| Placement | The scheduler places the server first, and a step Pod that then finds no room on the server's node could wait there without end: its Pod affinity keeps it off every other node and keeps the cluster autoscaler from adding one for it. A step Pod that stays unschedulable for the coordinator's placement deadline (`coordinator.placementDeadline`, 15 minutes by default, measured from when the server was placed) moves the server: the coordinator records the server's node in the run's `status.avoidedNodes`, removes the server and starts it again on any other node its volumes allow, a node the autoscaler adds among them, and the step Pod follows it there. A server moves at most three times and never once a step ran beside it. A step Pod that still finds no room, and a server that finds no node itself within the deadline, fail the run as `Unschedulable` with the scheduler's words |
| Memory | Each pipe, the stream's and the one between the step's runner and its program, holds a pipe buffer of 1 MiB, or the kernel's default where it allows no more, and the runner copies in pieces of that size; the chunker a largest chunk twice (16 MiB) and each of the stream server's object workers a batch of at most 8 MiB and its sealed copy. A slow repository holds the step's program back instead of filling memory; a restore stream reads chunks ahead across a directory's files: for each of its two streams, chunks of a tenth of the heap limit the worker sets from its memory limit (nine tenths of it), at least 32 chunks and 64 MiB (the window of a 512Mi worker) and at most 256 chunks and 512 MiB, so a store of high latency still streams hundreds of MB/s. Within that bound it keeps as many reads in flight as raise the rate they end at, probing a larger and a smaller window in turn, and starts a read whenever another ends; its read summary shows the window (`window`). It asks the broker for its chunks' read grants in the order it reads them, 500 at a time, and for the next 500 once fewer than 250 are left, so it holds at most about 750 grants. Beside that, the server holds its point's chunk index, about a kilobyte for each chunk, including those of the checkpoint it resumes from. The coordinator's `--transfer-memory` (`coordinator.transferMemory`, 512Mi by default) bounds the seal, stream and fetch workers, and `YoinkTransferMemoryHigh` fires while one uses more than 80 % of it |
| CPU | A restore stream's server spends about 10 ms of CPU on each MB it serves: its reads' TLS, each chunk's decryption, decompression and SHA-256 check, and the stream's SHA-256. The seal, stream and fetch workers request 100m of CPU by default (`--transfer-cpu-request`, `coordinator.transferCPURequest`) and have no CPU limit, so a server uses the CPU its node has free; a large restore's server uses about a core, which a request of 1 reserves. The coordinator's `--transfer-cpu` (`coordinator.transferCPU`, empty by default) gives them a CPU limit, which a namespace whose ResourceQuota bounds `limits.cpu` requires; that limit bounds a restore's rate, at about 100 MB/s for each CPU. While the server waits at its CPU limit, a write it started on the steps' pipe finishes only once it runs again, so the read summary counts that time as time waited on the pipes |
| Read summary | While a restore's stream server reads chunks, its container `serve` logs the line `a restore's chunk reads` once a minute: the reads and their rate, the stored bytes read and the bytes written to the steps in MB/s, the reads in flight at the end of the minute and at most, the median and 90th percentile in milliseconds of each read's wait for its grant, the store's time to its first byte, the rest of its body, its decryption and its decompression, the protocols of the reads, how many reads took a new or a reused connection and how many connections they dialed, and the seconds the server waited on the steps' pipes. A minute without reads logs nothing. The line holds no URL, object name or data |
| A step fails | Its stream ends. The server's record of it is never part of a point: the step reports no result, the run fails, and the seal takes only a record whose bytes a step reported |
| The server fails | A chunk the repository does not take ends the stream: the step's program is killed at once and the step fails with the server's reason. A capture's stream server that ended fails the Backup, and a fetch whose server ended fails the Restore |
| A restore stream breaks | When a stream breaks, ends early, or holds more or other bytes than the point's record, the step's program is killed before it reads the end of its input, and the step fails (`VerifyMismatch`) |
| A step reads part | A step that ends before it read all of its artifact fails as `ToolFailed`, unless its `stdin` declares `partial: true`, as `pg_restore --list` needs |
| A Restore writes a store people use | An `into`, a `recover` and a `beside` (which writes a new store beside the live one, for people to use) never start writing from a point that is found broken: their fetch reads every chunk of every artifact once and checks it against the point's index and each file against its SHA-256, keeping none of it (`worker fetch --verify-artifacts`), and only then serves the steps. A broken chunk fails the Restore as `VerifyMismatch` before its first step, and its target stays untouched. Such a Restore reads its artifacts from the repository once more than a restore test does |

!!! note
    A restore test's steps start before their artifact was read whole: every byte they read was checked against the
    point's index, and a point found broken in the middle of a stream fails the test after its steps may have written
    part of the point into the test's throwaway target, which the clean-up removes.

### Directory artifacts

An artifact declared `directory: true` is a directory of files below its path instead of one file. Its streams carry
it as a tar (`internal/dirtar`), and the seal stores each of its files by itself.

| Fact | Detail |
| --- | --- |
| Capture | The step writes a tar on its standard output. Each regular member becomes the file `<path>/<member name>`, in any order; a name is a relative path of segments of letters, digits, `.`, `_` and `-` that start with none of `.`. A directory member is ignored. Any other member, another name or a name twice fails the step |
| Carrying | Before the program starts, its runner asks the stream server which files of the data set's newest point or its checkpoint (Resuming) below the directory the new point may reference without their bytes: those whose every stored chunk the run may reuse (the same rule as for any chunk, `repository.StoredObject.Reusable`). It writes that listing, `{"files": [{"path", "size", "digest"}]}`, to a file of `/work` that the environment variable `YOINK_CARRYABLE` names. The program carries a listed file by writing a member of size 0 under its path whose PAX records `YOINK.carry.digest` and `YOINK.carry.size` repeat the listed SHA-256 and size. The new point's index then names the chunks the newest point or the checkpoint holds the file in, so it holds every file of the directory, as if the program had written them all. Carrying a file the listing does not name, or with another size or SHA-256, fails the step |
| Resuming | While the capture's stream server stores a directory artifact, it writes a checkpoint into its run's directory of the repository: a segment `checkpoint/<nnnnn>.age` of the files whose every chunk it stored, encrypted like the point, when a file ends 5 minutes or 10,000 of the directory's files after the last segment, and once more when the stream ends or fails. A run whose capture ends before its seal, such as at the step's deadline, so keeps the files it stored. The stream server and the seal of the data set's next Backup read the checkpoint of the newest run that has no manifest and is newer than the newest point, through the broker, which grants it to the data set's seal account alone. Its files join the carrying listing under the same rule as the newest point's; of a file both hold in chunks the run may reference, the listing names the checkpoint's version. The first segment of a resumed run's checkpoint repeats the files of the checkpoint it resumed from. A checkpoint that cannot be read is passed over with a warning, and the capture reads its files again. A run with a checkpoint and no manifest is no point: no listing, age, copy, restore or replay counts it |
| Read-back | A restore, verify or into step that reads the artifact on its standard input reads a tar of every file in path order: a regular member per file, named by its path below the directory, mode `0644`, modification time zero, without PAX records |
| Listing | Before the program of a step that reads the artifact starts, its runner asks the fetch's stream server for the artifact's listing, `{"files": [{"path", "size", "digest"}]}` as the point's index records the files, checks the listing's read-back length and listing digest against the point's record of the artifact, and writes the listing it checked, read-only, to a file of `/work` that the environment variable `YOINK_STDIN_LISTING` names. A listing that differs from the record fails the step before its program starts (`VerifyMismatch`). A replay serves no listing, so its steps run without the variable |
| Evidence | The point records the directory with the length of its read-back and its listing digest: the SHA-256 of every file's path, size and SHA-256 in path order. The step's runner computes both from the tar its program wrote and fails the step unless the stream server stored the same; a reading step's runner checks the read-back's listing against the point's record. The point's index lists the directory under `directories` |
| Offline | An offline restore writes the directory's files into the point's tar like any file of the point, and a replay serves a step the read-back assembled from them |

A program that reads a directory artifact may compare its own record of each file's SHA-256, such as an index the
capture wrote beside the files, with the file's digest in `YOINK_STDIN_LISTING` instead of hashing the file's bytes
again. Every byte it reads is still checked twice before it sees the end of its input:

1. The fetch's stream server checks each chunk it reads against the point's index and each whole file against its
   SHA-256 in the index before the file's last bytes reach the step's pipe.
2. The step's runner, beside the program in the step's container, hashes every file of the read-back as it hands it on
   and checks the read-back's length and listing digest against the point's record; a stream that differs kills the
   program before it reads the end of its input, and the step fails (`VerifyMismatch`).

The listing the program compares with is the one the runner checked against the same record before the program
started, so a file whose bytes match their listing entry also matches the program's own record wherever the listing
and that record agree. The program reads the listing as a file of `/work`; nothing in the step writes it after the
runner, and a program that changed it would defeat only its own comparison, not the runner's checks.

A directory artifact suits data of many files of which most stay the same from one point to the next, such as a
bucket's objects or a snapshot repository: an unchanged file costs a later point neither a read nor an upload, while
an artifact of one file is read whole by every capture.

### Buckets

The platform has no special case for object stores: a bucket's objects are files of the point like any other. A
capture step reads the bucket through its binding and writes what the point keeps, such as one archive of the bucket's
exact object versions (the object-set recipe, `procedures/object-sets`), and the procedure's restore, verify and into
steps write it back through their bindings. The seal cuts that file into chunks by its content like every file
(`repository/chunker.go`) and reuses the chunks of the data set's newest point within the reuse window. So a point of
a bucket whose objects mostly stay the same stores little more than what changed, as long as the step writes an
unchanged object as the same bytes.

## What a step is given

### Bindings

A step's `bind` names a procedure capture binding: its `grantRef` a `ClusterBackupGrant` and its `configRef` a
`ClusterBindingFormat` ([concepts](../concepts.md#how-a-backup-is-made)). Neither the procedure nor the app operator
names a Secret.

| The grant gives | The step receives | Where (the format's field, and its default) |
| --- | --- | --- |
| Keys of a Secret | Exactly the granted keys, which the coordinator copies into an immutable Secret owned by the step's Job | Files under `/bindings/<bind>/` and the format's variables |
| `files` | Groups of items of named Secrets and ConfigMaps of the namespace, which the coordinator copies into a Secret and a ConfigMap of the Job, mounted read-only per group | `filePaths`; `/bindings/<bind>.files/<group>` |
| `serviceAccountToken` | A projected token of the step's own account for one audience, mounted in the step containers alone. The dispatcher and the claim admit no other token there, and the coordinator refuses the API server's audiences, which it reads from its own token | `tokenPath`; `/bindings/<bind>.token` |
| `apiServerToken` | A token for the API server with the cluster's CA certificate, as the keys `token` and `ca.crt` of its binding: the one way a step signs in to the cluster | With the binding's keys |
| `volumeSnapshot` | A frozen copy of a claim of the subject: a VolumeSnapshot of the named class restored into a claim of the Job, mounted read-only | `volumePath`; `/bindings/<bind>.volume` |

None of these is ever placed in the step runner's own directories. What a step was granted is removed when the step
ends.

**`apiServerToken`.** The subject is a ServiceAccount of the DataSet's namespace whose annotation
`yoink-backup.org/api-server-token` names the grant, and that the chart lists in
`coordinator.apiServerTokenAccounts`. The coordinator requests the token per step with the TokenRequest API. The token
expires with the Job's deadline and at most after the grant's `expirationSeconds` (600 to 3600, by default 3600),
and is bound to the Job's own Secret `<job>-api-token`. The
[security model](../security-model.md#admission-and-authorization) says why this exception exists.

**`volumeSnapshot`.** A volume restored from a snapshot can only be attached where its source is. Every Pod of a run
that mounts its run volume runs on the node of its stream server ([streams](#streams)), so before a run starts its
server, the coordinator reads where each of its volumes can be attached: the run volume (its bound volume's node
affinity, else its StorageClass's allowed topologies) and every claim a capture, recover or into step of the run gets
a frozen copy of (its bound volume's node affinity). The server and the steps require the nodes all of them allow,
and the run volume, with a StorageClass that waits for its first consumer, is provisioned where the server is
scheduled. A run whose volumes no node can attach together, such as two zonal claims in different zones or a claim
outside the zones of the run volume's StorageClass, fails at once as `InvalidDeclaration` and names the volumes,
before it starts any Pod.

**An input that does not exist yet.** The coordinator waits for a granted Secret, ConfigMap or key that does not exist
yet, as while a new store is not ready and its provisioner has not written its credential: the steps stay prepared, the
Backup's `message` names what is missing, and each pass looks again. What has not appeared within the step deadline
from when the steps became due fails the run as `InputMissing`, not as `InvalidDeclaration`.

**A run's own bound.** Every wait of a capture has its deadline, and a Backup that is still `Running` past their sum
fails as `Timeout` whatever kept it, so the next Backup of its data set starts: twice the step deadline per capture
step (its run and its inputs' wait), and the placement deadline once more than the stream server may move. The seal
that follows has its own deadline.

### Outputs and files

| Declaration | What it does |
| --- | --- |
| A step's `stdout` | Names one artifact (capture only), which streams to the capture's stream server ([streams](#streams)), `discard: true`, or a `file` of `/work` (every phase but `prepare`), which the later steps of its run read. The file appears whole only after the command succeeded, and never replaces an existing one |
| A step's `stdin` | Names one artifact a restore, verify, into or extra step reads, from the fetch's stream; `partial: true` lets it end before the artifact's end |
| A capture step's string `outputs` (`{type: string, file: /work/<name>}`) | The later capture steps read them as `$(point.outputs.<name>)`. The seal records them in the point's manifest as the checks `output/<name>`, so every restore, verify and into step of the point reads them too, such as the ID of the native run a tool's own restore needs |
| An action's `writablePaths` | Each an empty directory of the step's own container, never one of the step runner's. A step's root file system is read-only; `/work` and `/tmp` are always writable |
| An action's `seedFromImage` | For a writable path that must hold what the step's image ships there, such as the configuration directory a tool renders into beside its own files. Before the step starts, a container of the step's own image copies that directory (files with their modes, directories and symbolic links) into the empty directory, which the step then mounts in its place. What the step's user may not read is left out, since the step could not read it in place either. Nothing crosses images, and a seeded directory is always one of the step's `writablePaths` |

!!! warning
    The manifest is not encrypted. An output is a short word (up to 128 letters, digits and `:._+-`), never data, and
    the seal refuses any other. A point sealed before points recorded outputs has none.

### Sizes

A procedure action and a recovery service may declare `resources`: `requests` of `cpu` and `memory` and a `limits`
of `memory`, all required, and an optional `limits` of `cpu`, no request above its limit. A CPU limit throttles the
container even when its node has CPU to spare, so declare one only where the namespace's quota bounds `limits.cpu`.

| Container | Size |
| --- | --- |
| A step's runtime container and a target service with `resources` | Exactly that size, which the dispatcher holds a step's Job to |
| The same without a declaration | The coordinator's defaults: 100m and 256 MiB requested, 2 GiB of memory at most, no CPU limit |
| The seal and fetch containers | The transfer workers' size: 100m (`--transfer-cpu-request`) and 128 MiB requested, 512 MiB of memory at most (`--transfer-memory`), no CPU limit unless `--transfer-cpu` names one |
| The claim and install containers | Fixed sizes of their own |
| The capture's stream server and the fetch's `serve` | The seal's and the fetch's size, beside the steps they serve: a namespace's quota must hold them and a step at once |

Every container requests CPU and memory and is bounded in memory, as a namespace whose quota bounds `limits.memory`
requires. No container the coordinator sizes itself limits its CPU: in a namespace whose quota bounds `limits.cpu`,
the steps' and services' declared `resources`, `--transfer-cpu` and a LimitRange with a default CPU limit for the
claim, install and isolation check containers give every container one. A Restore of a point runs at the sizes it was captured with, since the catalog froze them; a point whose
catalog predates the frozen recovery services starts them as currently declared.

### Runtimes

| A runtime declares | Effect |
| --- | --- |
| `files` (`mountPath`, `items`: each file's name and content, at most 64) | Added to its image for every step that runs it: mounted read-only and executable from the step's plan ConfigMap. The step runs only when they match its frozen document byte for byte. The mount path is absolute, outside the step runner's directories and apart from the step's `writablePaths` |
| `user` | Every container of a step runs as the step user 65532 in its group, which owns the run volume, unless its runtime names another non-root user, as for an upstream image that keeps its program to its own user, such as one whose installation directory is that user's alone. Then the step's container and its seeds run as that user, still in the step group, and the dispatcher admits the step only so |
| `capabilities: [NET_BIND_SERVICE]` | Every container the platform starts drops every capability, escalates no privilege and has a read-only root file system. An upstream program that carries a capability as a file capability cannot execute there, such as kube-apiserver's `cap_net_bind_service`, so its runtime names it (the one capability a restricted Pod may add): its steps, their seeds and its recovery service containers add it back, and the dispatcher admits a step only so |
| `replaces` | See [replacements](#replacements) |

- A step's command is found on its image's own PATH.
- A step's runner writes its files group readable (0640), and the files the fetch restores are too, so steps of
  different users read each other's.
- A recovery service runs its runtime's image alone, and a runtime with files is refused for it.
- A procedure that needs more than one image runs each step in the one it needs (`runtimeRef` per step) and hands
  the next step files in `/work`.
- The procedures' tests and the offline replay run their containers with the same security context
  (`internal/containertest`, `coordinator.ContainerSecurity`), so an image that cannot run under it fails there
  first.

## Chains

A procedure whose points are deltas, such as the objects an append-only store added since the last point, declares
`chain: {from, to}`, two outputs of its capture steps.

| When | What happens |
| --- | --- |
| Capture | A capture step reads where the data set's newest point ends as `$(chain.previousTo)` (empty before the first point). The coordinator reads it from the manifests through the broker (`POST /v1/chain`, its own identity only) |
| Seal | The seal records both bounds in the manifest's checks `chain/from` and `chain/to` (short words of letters, digits and `:._+-`, never data). The Backup fails (`VerifyMismatch`) unless the point starts where the newest point ends; the coordinator decides that once, before the seal begins |
| Restore, in every mode | Fails the same way before it fetches anything, unless the point before its point in the repository ends where its point starts. So a gap or an overlap in the chain is never silent |
| The first point, and the oldest point a retention keeps | Starts where its capture says (the day its history begins, say) |
| `into` | Fails, since it moves one point |

`--offline restore --since <time>` writes every point of such a data set from a date on, oldest first, which restores
the whole of it.

## A Restore

For every tier rule `restoreTests: [{every, select: [...], siteRef}]` the coordinator creates one `Restore` in mode
`drill` per slot and selection, labelled `yoink-backup.org/scheduled: restore-test`. Restore admission accepts these
from the coordinator's identity (`restore-admission --scheduler`). A person's restore test runs the same way. The modes
`beside` and `recover` are described with [restore admission](procedure-restore-admission.md).

### Which point a restore test restores

| `select` | The point |
| --- | --- |
| `latest` | The DataSet's newest sealed point |
| `oldest` | The oldest point the repository surely keeps for another 24 hours |
| `random` | One of the points the repository surely keeps for another 24 hours, those sealed before the slot started first |

The coordinator chooses the point when it creates the slot's Restore, and the Restore's `spec.recoveryPointRef` holds
it, so no restart and no later pass changes it. `spec.schedule` says why: the tier, the rule, the slot and the
selection. The broker picks among the points (`POST /v1/pick`, from the listing and manifests of the capture site's
repository); a random pick is the same for the same data set and slot. A point of a format no restore reads any more
(an artifact of type `versionedObjectSet`) is never picked.

A point's objects stay locked for a number of days from its run, after which the storage may remove them. The chart
passes that number to the broker (`--backup-lock-days`): the capture site's points store's lock, and no more than its
objects store's lock less 30 days. A broker without it picks no point.

Where a tier's rules select more than `latest` or name a site:

- A data set's scheduled restore tests run one after the other, the longest waiting slot first. A test that waits
  past its slot is not created: the next slot's is. Change tests, replacement checks and a person's restores do not
  wait.
- A test can stay unfinished without end, as while its target cannot be removed. The `latest` test of the rules that
  name no site therefore waits for a quarter of its slot at most, and then runs beside it.
- Selections that come to the same point at the same site become one Restore. `spec.schedule.covers` names the others
  and their slots, and the result counts for each.

A selection that cannot be tested is in the DataSet's `status.unavailableRestoreTests` with its `select`, `site`, `rule`,
`reason` (`NoEligiblePoint`, `PickFailed`, `UnsupportedSelection`) and `message`. The other selections' tests go on.
A point whose manifest or catalog cannot be read is `PickFailed` and named by its run: no other point is picked in its
place. A pick that found no point or failed is tried again after 5 minutes.

### Which copy a restore test reads

A restore test reads the capture site's copy of its point, unless its rule names another `BackupSite` with `siteRef`.
Name one to prove that the copies there restore, not only that they arrived:

```yaml
restoreTests:
  - {every: 7d, select: [latest], copies: onlineOnly}
  - {every: 7d, select: [latest], copies: onlineOnly, siteRef: <site>}
```

- **The point** is selected as for any other rule, without a look at the site. A point whose copy is missing there is
  therefore tested, and not another one that the site holds.
- **The site** is part of the Restore's `spec.schedule`, which only the scheduler writes and nothing changes
  afterwards. A person's restore test cannot name one.
- **No other copy** stands in. A test whose copy is not there yet waits for the copier until `--copy-wait` after its
  request (the chart passes `copier.copyBudgetSeconds`, times the writes a copy may need), and so does one whose site
  does not answer. After that the test fails with the class `CopyUnavailable`. Without a key for the site it fails
  at once.
- **The result** counts for the copy alone: its record, its [series](copier-and-age-reader.md#restores-and-restore-tests)
  and its alerts name the site.

The broker needs the site's repositories and a read-only key
([copies at other sites](broker-and-workers.md#copies-at-other-sites)). In the chart, `broker.testSites` and
`keys.testReader` give it both, and a tier's `siteRestoreTests` makes the rule. Rendering fails for a rule that could
never pass, such as one whose plan keeps no copy at the site.

### What a restore test does

1. **Catalog.** The coordinator reads the point's frozen catalog from the broker (`/v1/catalog`, its own identity
   only).
2. **Fetch.** A fetch Job as `yoink-fetch` checks the manifest, the catalog and every captured file's record against
   the steps' evidence, writes the files the capture steps wrote into `/point` themselves onto a Restore-owned run
   volume, and then serves the point's artifacts to the steps that read them ([streams](#streams)). The broker grants
   the point only while an unfinished Restore of the DataSet names it.
3. **Prepare.** A procedure's optional [`prepare` steps](#prepare-steps) run while the fetch runs, before the target
   starts.
4. **Target.** The target needs nothing of the point, so it starts while the fetch runs. The coordinator starts the
   target profile's private services (`ClusterRecoveryService`: a runtime, generated credentials, a request-scoped
   volume, readiness and outputs) as `yoink-target`, each after its [isolation check](#the-isolation-check). A
   profile without services starts no target: its restore and verify steps work on the run volume alone.
5. **Restore and verify.** The first restore step waits for the fetch and the target. The steps run through the
   dispatcher, bound to the services' outputs by the profile's bindings and their `ClusterBindingFormat`. Their
   string outputs (`outputs`, files of `/work`) are recorded in `status.checked`.
6. **Clean up.** The target, its credentials and the run volume are removed before the Restore records `Succeeded`
   or `Failed`.
7. **Record.** The coordinator writes the [restore record](#restore-records) and only then reports the end in the
   Restore's status.

| Outcome | When |
| --- | --- |
| `Succeeded`, reason `Verified` | The steps passed |
| `Succeeded`, reason `RestoredNothing` ("restored nothing: restore-1 reported 0 objects") | The procedure names one of the outputs as `restoredCount` and it is "0". The record's class is `RestoredNothing` |
| `Failed`, reason `TargetNotIsolated` | The isolation check did not pass; no restore step ran |
| `Failed`, reason `InvalidDeclaration` | Among others: a point of another store (the message names both), or a reference to a credential or certificate the service does not declare |
| `Failed`, reason `VerifyMismatch` | Among others: a [chain](#chains) with a gap or an overlap |

**The data set's identity.** A Restore is bound to its data set's identity, not to one registration: the cluster, the
namespace and the store the DataSet protects (its subject's `apiVersion`, `kind` and `name`). A point an earlier
registration took, before the store and its DataSet were deleted and recreated, restores into the recreated store,
and the Restore records that registration's DataSet UID in `status.pointDataSetUID`.

### Prepare steps

Prepare steps run as `yoink-prepare` and without the run volume, so they cannot read the point.

- Each may read the store's live credential through a `prepareBindings` grant, as a capture binding reads its source.
- A prepare step's `secret` outputs are files of `/work`, or for at most one of them the step's standard output, as
  the program prints it, for a tool that writes no file; at most 1 KiB each.
- The outputs leave the step's container only encrypted with age to the run's own recipient, whose identity the
  coordinator keeps in the journal.
- The coordinator opens them and keeps them in an immutable Secret of the Restore per prepare step, labelled as the
  target's. That Secret is removed with the target, as are the run's identity and the credential's copy.
- A `RecoveryService` mounts the secrets it names with `files[].prepared` (a projected volume of those Secrets,
  read-only).

### The isolation check

Before a service starts, the first init container of its Pod, `yoink isolation-check` from the platform's image,
proves from inside the target that the target can change no other system. The
[security model](../security-model.md#restore-targets) describes the layers this check proves. Every connection
attempt must reach nothing within 2 s:

| Check | Probes |
| --- | --- |
| `dns-udp`, `dns-tcp` | A DNS query to the cluster's DNS servers: the coordinator's nameservers and the target's own `resolv.conf` |
| `api-server` | A connection to the API server: the coordinator's and the one the kubelet names |
| `<name>` | A connection to every endpoint of the coordinator's `--isolation-probe <name>=<host>:<port>` flags, on the addresses the coordinator resolved. The flags name what else a target must not reach, such as the infrastructure's API and object storage. The flag is repeatable, and at least one is needed, for example `--isolation-probe object-storage=s3.region.example:443`. The name is a lowercase DNS label other than the built-in ones |
| `service-account-token` | No ServiceAccount token may be mounted |

The container's termination message is a JSON report of the checks' names, addresses and results. A check that
reached anything, found a token, could not tell or left no readable report fails the Restore as `TargetNotIsolated`
before any restore step runs. `status.isolation` records either outcome (`checkedAt`, `result` `Isolated` or
`NotIsolated`, `message`, and each service's `checks`), and the target step's message states the outcome.

### Recovery services of a namespace

A `RecoveryTargetProfile` may name a `RecoveryService` of the DataSet's namespace (`kind: RecoveryService`) instead
of a `ClusterRecoveryService`. Such a service may also:

| Declare | What it gets |
| --- | --- |
| A `BackupRuntime` of the namespace, and `args` | Its image, with the image's entrypoint arguments |
| `files` from a ConfigMap or Secret | Directories of read-only files, each the named keys of one ConfigMap or Secret of the namespace, which the kubelet mounts and the coordinator never reads |
| `files[].credentials.items` | Files rendered from the service's generated credentials: a file name and its template, which may reference `$(credentials.<name>)`, a certificate's `$(credentials.<name>.crt)` and `$(credentials.<name>.key)`, and `$(service.host)`. The coordinator renders them into the immutable Secret `<service>-files` of the Restore |
| `certificates` (at most 4 names) | Per Restore, an ECDSA P-256 key and a self-signed certificate of the service's host, its short names and the loopback address, valid 7 days and its own trust anchor. They are kept beside the credentials as `<name>.crt` and `<name>.key` and referenced wherever credentials are |
| `containers` (at most 4, each `name`, `runtimeRef`, literal `args`, `env` that may name one credential per variable, `writablePaths` and `resources`) | Further containers of its Pod. Each runs its runtime's image, which the catalog freezes like the server's. It shares the Pod's network (so a helper such as the server's own store listens on the loopback address alone and no other Pod reaches it), the data volume and the file directories, with the same restrictions as the server. The Pod is ready when the server is |

### Records of finished restores

<a id="restore-records"></a>Every Restore leaves a record that outlives it, whatever its mode (a restore test, a
`beside`, an `into`) and whoever made its point. When a Restore ends, the
coordinator writes the record into the journal and only then reports the end in the Restore's status.

| Property | Value |
| --- | --- |
| Object | One ConfigMap per data set: `yoink-restores-<digest of namespace/name>` |
| Label, annotation | `yoink-backup.org/component: restore-records`, `yoink-backup.org/data-set` |
| Key | `restores.json.gz` |
| Holds | The newest 500 records, oldest first |

| Fields of a record | Say |
| --- | --- |
| `restore`, `uid`, `namespace`, `dataSet`, `mode` | Which Restore |
| `requestedBy` or `schedule`, `reason` | Who asked, or the tier rule with its selection and site, and why |
| `check` | `replacement` for a replacement check, `olderPoint` for a person's restore test of a point that was not the newest one at the request ([reader](copier-and-age-reader.md#restores-and-restore-tests)) |
| `tier` | The tier its times are held to: the rule's, else the data set's |
| `started`, `finished`, `seconds` | The request, the end and the seconds between them |
| `dataAgeSeconds` | From the point's time to the request, which is what a restore at that moment loses |
| `phase`, `class`, `message` | How it ended, and the class and message of its outcome |
| `point`, `backup` | The point and the run it lies in |
| `target` | The store a `beside` made or an `into` wrote |
| The whole `status.external` | For an external point ([external points](external-points.md)) |

The DataSet's `status.restores` shows the newest 10 in short (`restore`, `mode`, `requestedBy`, `reason`, `tier`,
`finished`, `phase`, `class`, `point`, `seconds`, `dataAgeSeconds`, `copy`, `selects` for a scheduled restore test of
more than the newest point and `site` for one whose rule names it) and, when they are older than those, the newest
restore test of each selection and site and the newest restore a person asked for. The console lists them on the data
set's page under **Finished restores**.

No restore writes a record object into a repository. When the coordinator starts, it writes the record of every
finished Restore that has none, such as one that ended under an earlier version, with the time its outcome was recorded
as its end and in the order the restores ended.

## Replacements

A procedure or a runtime that changes may declare what it replaces (`spec.replaces`), so that older points restore
with it.

### A runtime's image

A point's steps run the runtimes its catalog froze, unless the runtime of the same kind, name and namespace now
declares a frozen image replaced (`spec.replaces`: `digest`, `reason`, for an image with a defect found later). Then:

- The steps run that runtime's image, and the point's recovery services run the replacing image too.
- The runtime brings its `files` to that image's points. Naming its own image there, it replaces its earlier
  declarations of that image (other files or path), so a fixed script reaches points frozen with the same image,
  while a point frozen with exactly its declaration runs as frozen.
- Each step records the image that ran and the frozen one, why, and the digests of both declarations
  (`status.steps[].runtime`: `digest`, `replaces`, `reason`, `spec`, `replacesSpec`).

### A procedure's generations

A procedure may declare earlier generations of itself replaced, each with a `reason`:

| `spec.replaces` entry | Replaces |
| --- | --- |
| `uid` and `generation` | That generation |
| `uid` alone | Every generation before the declaring one |
| `digest` | The SHA-256 of a frozen spec as JSON with sorted keys, for an object since deleted |
| `allEarlier: true` | Every older generation of its kind, namespace and name: of the same object, or of one deleted before it was created, which a point whose run started before its creation shows |

A point frozen with a replaced generation restores, verifies and moves into a store with the declaring procedure's
actions, artifacts and runtimes (those the point did not freeze come from the cluster). Its DataSet, target profile,
recovery services and frozen runtimes stay as frozen.

!!! warning
    The replacement applies only when every artifact the declaring procedure names is one the point's procedure
    froze, of the same type and path, and both name the same target profile. Otherwise the Restore fails as
    `InvalidDeclaration` and says which.

`status.procedure` and each step's `procedure` record the generation that ran, the frozen one it replaced (`uid`,
`generation`, `digest`) and the reason.

### Replacement checks

A replacement is checked structurally when a point restores (its artifacts, its target profile), and the coordinator
also tests that the replacement restores the points it takes over:

1. Each succeeded Backup records what its catalog froze: `status.procedure` (kind, namespace, name, UID, generation
   and spec SHA-256), `status.runtimes` (each frozen runtime's kind, namespace, name and image digest) and
   `status.runtimeImages`.
2. Whenever a procedure or runtime declares replacements, new or changed (its generation), the coordinator lists per
   data set the points whose frozen generation or image the declaration replaces, as a restore would decide it. A
   runtime takes over only the points frozen with itself (its kind, namespace and name), never those of another runtime
   that shares the image. The coordinator excludes points whose frozen procedure declares a `versionedObjectSet`
   artifact. Yoink! can no longer restore that archive format. The coordinator also drops earlier checks of these points
   once their Restores have ended.
3. It starts a restore test of the oldest and of the newest point of each replaced generation or image. The Restore's
   `spec.replacementCheck` holds the declaration's kind, namespace, name and generation, what it replaces and which
   point; restore admission admits it from the coordinator only, never beside a tier rule.
4. One check runs at a time in the cluster. A data set whose tier runs no restore tests (`restoreTests` empty) is
   skipped, as its tier decides.

The two points come from different places:

| Point | Where the coordinator finds it |
| --- | --- |
| Oldest | The oldest point of the generation or image that the capture site's repository surely keeps for another 24 hours, whether or not the cluster still holds its Backup. The broker names it (`POST /v1/oldest`, from the listing, catalogs and manifests of the repository) |
| Newest | The newest retained point, that of a succeeded Backup |

While the broker cannot be read, or cannot read a point of a data set whose tier runs restore tests, no check of the
declaration starts: its condition is Unknown with the reason `PickFailed`, and the coordinator asks again after 5
minutes. A broker of an earlier version, which has no `POST /v1/oldest`, counts as one that cannot be read. Where the
broker names no oldest point, because it has no `--backup-lock-days` or the repository surely keeps none, the check
restores the oldest point of the Backups, and the condition's message says so.

A point the check restored stays as it was: the check restores into an isolated target as every restore test does.

| Where | What it shows |
| --- | --- |
| The declaration's `status.replacementChecks` | Each check: `replaced`, `dataSet`, `point`, `which`, `restore`, `result` (`Pending`, `Running`, `Succeeded`, `Failed` or `Skipped`), `message`. A check of a point the declaration no longer takes over is dropped at the next pass, and every check of a declaration that no longer declares a replacement. A check of an oldest point whose Backup is gone stays once it succeeded; a failed one stays while the point is still the oldest stored one, and a pending one moves to the point that is the oldest stored one |
| The declaration's condition `ReplacementsVerified` | True once every check passed (or none was needed), False naming the failed ones, Unknown while some still run or while the stored points cannot be read; removed with the checks of a declaration that no longer declares a replacement |
| `yoink_replacement_checks_failed{kind, namespace, name}` | Served by the leader. The chart's alert `YoinkReplacementCheckFailed` (`metrics.prometheusRules`) fires while one is above zero |

## Change tests

Whenever a procedure's content digest changes, the coordinator tests the labelled DataSets that use it.

**The content digest** (`internal/contentdigest`, definition `yoink-content-digest-v1`) is one SHA-256 over what
decides how a procedure's steps run:

- its spec (with `points` defaulted);
- the spec of every runtime a `runtimeRef` anywhere in it names: their files, image digest and platform, not the
  image's `sources`, which only say where a cluster pulls from;
- the digest of the platform image the steps' program comes from. By default that is `--change-test-platform-image`, else
  `--image`, so a cluster can test the build another cluster will run.

A deployment may carry the value as the annotation `yoink-backup.org/content-digest` on its procedures; `yoink
check-deployment` checks it against the configured image in the render. It cannot verify a mounted candidate.

**Candidate workers.** Set both coordinator flags to test another build in one namespace:

- `--change-test-candidate-namespace=fixtures` selects the namespace of the labelled DataSets.
- `--change-test-platform-digest-file=/candidate/digest` names a file containing `sha256:` and 64 lowercase hexadecimal
  digits, optionally followed by one newline. Mount the directory read-only. A ConfigMap mounted with `subPath`
  does not receive updates.

Only trusted release operators should be able to write the file or its source. They can select executable code
with the workers' access. The coordinator reads the file once per pass and keeps the configured repository,
dropping any tag. The candidate determines both the content digest and the step image recorded on new change tests.
A missing or invalid file prevents new change tests in the selected namespace for that pass and logs an error.
Other namespaces and ordinary runs keep their configured images. Verify the candidate with the successful restore
test's content digest. To return to the original build, write its digest to the file.

| DataSet labelled `yoink-backup.org/change-test: "true"` | What the coordinator starts when the digest changes |
| --- | --- |
| External points (the enrollment copies the label from the store onto the External DataSets it derives) | A restore test of the newest point |
| Sealed points, registered | A `Backup` with the current procedure first, since a Sealed point restores with the procedure it was captured with, which a change does not reach. Once it succeeded, a restore test of exactly the point it sealed, under the Backup's name |
| Sealed points, also labelled `yoink-backup.org/change-test-recover: "true"`, whose procedure declares `recover` | The Backup, then a `Restore` in mode `recover` with `finalPoint: Skip` over the store instead of a restore test. The label says the store is a disposable fixture |

What the runs of a change test have in common:

- **Identity.** The coordinator creates them under its own identity, like the tiers' restore tests. They carry
  `spec.changeTest`: the digest and the platform image the steps run with. Restore admission admits such a Restore
  from the coordinator only, in mode `drill` and beside no other record, and a recover only for a DataSet with the
  label.
- **Names.** The restore test's and the capture's names carry the digest, so content that did not change starts
  nothing. Only the DataSets whose procedure's digest changed are tested, and a runtime or platform image that several
  procedures share changes the digests of all of them.
- **The capture.** The Backup has the trigger `change-test` and the label `yoink-backup.org/scheduled: change-test`.
  It waits while another Backup of the DataSet runs, and while its namespace is held or a storage quota refuses
  captures, as scheduled Backups do (served as the result `held` or `refused` of stage `capture` until it
  starts). It counts for the history like any other Backup, but is kept while its restore test has not finished.
- **The recover.** It carries the reason that names the change test. The restore test runs first and then the recover
  steps, so a change of the recover steps is proven too. It holds and checks no stopped workload, since the
  fixture's app may run.
- **A newer digest** stops the captures and restore tests of an older one that still run, through the normal stop
  (reason `superseded by digest <digest>`), which releases their copies.
- **Deadline.** Each step is bounded by the list deadline.
- **Record.** Every Restore of External points records `status.procedureDigest` and `status.stepImage` before its
  first step.

A change test passed when its restore test succeeded; a failed capture fails it as a failed restore test does.

| A capture or restore test failed | Retry |
| --- | --- |
| With a transient class (`Evicted`, `ImageUnavailable`, `SourceUnreachable`, `SourceBusy`, `Unschedulable`) | Once more as `<name>-retry`, once per change test. A retried capture's restore test takes the retry's name |
| A capture, while its subject or a readiness ref was not Ready, whatever its class | Also once. The failed Backup records which one and why in `status.notReadyAtFailure`, by the rules of [the subject's readiness](copier-and-age-reader.md#the-subjects-readiness). The retry waits until all of them are Ready again (served as the result `subjectNotReady`), for at most the tier's `captureEvery` after the failure; then the change test stays failed and the coordinator logs that it is not retried |

The leader serves:

| Measure | Labels |
| --- | --- |
| `yoink_procedure_tested` (1) | `namespace`, `data_set`, `procedure`, `digest`, `restore`, `stage`, `result`. `stage` is `capture` (its `restore` is the Backup's name) or `drill`; `result` is `running`, `succeeded`, `failed`, `superseded` or `stopped` |
| `yoink_procedure_test_started_timestamp_seconds`, `yoink_procedure_test_finished_timestamp_seconds` | The same labels without `result` |

## Why a step failed

A failed step, Backup and procedure Restore each name a class of the platform's failure catalog (`internal/failure`) in
`reason`, which the console, the command line and the MCP server explain in the same plain words.

| Class | The platform finds it from |
| --- | --- |
| `OutOfMemory`, `Evicted`, `ImageUnavailable`, `Timeout` | What Kubernetes saw of the step's Pod; `Timeout` is a Job's deadline |
| `QuotaExceeded` | A full ResourceQuota |
| `Unschedulable` | A run's stream server or a step Pod beside it that found no node with room within the placement deadline ([streams](#streams)) |
| `CopyUnavailable` | The copy at the site a restore test names, which was missing or could not be read ([which copy](#which-copy-a-restore-test-reads)) |
| `VerifyMismatch` | Data that is not what its record says |
| `InvalidDeclaration` | A declaration that does not resolve |
| `InputMissing` | A granted Secret, ConfigMap or key that did not appear within the step deadline |
| `TargetNotIsolated` | A restore test's target that did not prove its isolation |
| `ToolFailed` | The tool's failure |
| `CaptureInputUpdated` | A capture input kept its UID but changed resource version before release of a Job |
| `PlatformError` | The platform's own failure |

What only the tool's words tell apart, a step of a procedure's action declares:

```yaml
failures: [{class: AuthenticationFailed, pattern: "password authentication failed"}]
```

- The class is one the catalog lets a procedure declare: `AuthenticationFailed`, `PermissionDenied`,
  `SourceUnreachable`, `SourceBusy`, `VersionMismatch`, `StorageFull`, `DataInvalid`. `SourceBusy` is a resource of
  the data store that is being created, changed or deleted, which a later try finds settled.
- The pattern is an RE2 expression that a line of the tool's standard error matches.
- The step runner reads the tool's standard error for them, line by line, and keeps no line. The first match classes
  a failed exit, which is `ToolFailed` without one.
- A procedure that declares another class or a pattern that does not compile registers nothing (`InvalidProcedure`),
  so no class reaches the console that it cannot explain.

## What a step logged

A procedure step's tool writes its standard error to the step container's own; its standard output carries the
backup's data and goes only where the procedure says. The cluster's log shipper drops the logs of the container
`step` of the step Pods and of every container of a Restore's target service, so neither reaches the cluster's log
store.

Once an attempt ended, or when its run ends, the coordinator keeps the log of the attempt's tool or service container
as a `StepLog` of the [archive API](archive-api.md), before it removes the attempt's Pod:

| Property | Value |
| --- | --- |
| Name | `<run uid>.<step>.<pod>`, in the run's namespace, labelled with the run, the step and the attempt |
| Size | At most 1 MiB: its beginning and end with the cut marked, with how much it kept and how much the container wrote |
| Readers | The log can quote the data. The console and the MCP server read it with the person's own identity (`statusview.ReadStepLogs` lists a run's, `statusview.ReadStepLog` reads one), and the API server shows it only to a person who may read the namespace's Pod logs |
| Deleted | When the coordinator prunes the run |

Keeping a log never holds up a run: what cannot be kept is logged and skipped. The coordinator's role needs `get` on
`pods/log` and `create` and `deletecollection` on `steplogs`, and it never reads a StepLog.

## Permissions

`internal/permissions/declared/<role>.yaml` declares every Kubernetes API request each component makes, one file per
role a deployment gives it, as RBAC rules:

| Key | Holds |
| --- | --- |
| `cluster` | The rules of its ClusterRole |
| `namespace` | The rules of its Role of the same name in its one namespace (the coordinator's journal, for example) |
| `subjects` | The verbs on the deployment's subject and input kinds |

The tests give the code under test recorded clients that name the roles the code runs as
(`internal/permissions/recorded`; code that several components run names each of their roles), and a package's tests
fail on a request that its roles' declarations do not grant.

`yoink permissions` prints all roles with the build's version, and the image holds that document at
`/permissions.yaml`. So a deployment's pin step can read the declaration of exactly the version it pins and check its
roles against it.

## Deployment check

```text
yoink check-deployment --image <ref> [<file>]
```

The command checks a deployment's rendered manifests against the build before the deployment runs that build. It
prints a line per container that fits and fails, naming every container that does not. So a deployment that runs the
command with the binary of exactly the image it pins learns of a chart that does not fit before it deploys.

| It checks | Against | Fails |
| --- | --- | --- |
| Every container of the image | It must run one of the in-cluster commands (each subcommand of `worker` apart), with flags its flag set takes and values they parse. The set is the one the command parses when asked for help (`internal/flagset`), so it is exactly the build's | A container that does not fit |
| Each command line | The command's own checks of its arguments, as far as the command goes before it reaches the cluster, its keys or its files (`internal/validate`, `serve.Validated`) | A flag the build requires and the render omits, and a deployed command that does not validate its line |
| Every file a command reads at start (`serve.DeploymentFiles`, such as the copier's and the reader's `platform.json`) | It must come from a ConfigMap or Secret of the render through the container's mounts and pass the check the command runs on it. That check also gets the whole render, for a check that reads what else the deployment declares | A missing or failing file |
| The render's ExternalPointPolicies and their ClusterBackupProcedures | The coordinator's own checks of every step of every action, with the values the action gives it (the policy's source, a point's and the copy's declared outputs), as the coordinator runs them when it builds each Job | A step it would refuse, named by policy, action and step |
| The CRDs the render carries | The build's own (`deploy/charts/yoink/files/crds` at its commit, which the binary embeds), in every version the build serves. Each field of the build's schema, in spec and status, must be in the render's with the same type, the values the build's take and no field the build's do not require; otherwise the API server prunes or refuses what the build's components write and read. A newer CRD that takes more fits | A missing field, type, value, CRD or version, named by CRD, version and path |

A render that carries none of the build's CRDs (`crds.install: false`) is not compared.
