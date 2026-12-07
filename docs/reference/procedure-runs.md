# Coordinate procedure runs

## Overview

`yoink coordinator --cluster <name> --journal <namespace> --image <repository@sha256:…> --isolation-probe
<name>=<host>:<port>` runs in each cluster and executes procedure-bound DataSets without a person or a harness.
Replicas elect one leader through a Lease in the journal namespace, the platform's protected namespace for frozen
catalogs, approvals and step tickets. Each replica serves `/metrics` and `/healthz` on `--listen` (default `:9090`); the
leader sets `yoink_coordinator_pass_timestamp_seconds` whenever a pass listed every run and moved each one once, so
a rollout's health check can require a recent pass.

- **Scheduling.** For every Registered DataSet the coordinator creates one `Backup` per slot of its tier's `captureEvery`
  (slots are counted in UTC from midnight: a day's slot starts at midnight and a week's on a Monday), named `<dataset>-<yyyymmddthhmmz>`. While a DataSet's previous run is
  unfinished, its next slot gets no Backup: the gap stays visible instead of runs piling up. An operator who may create
  Backups in a namespace can request a capture the same way.
- **The first slot.** A new store may still be provisioning when its data set's first slot comes, and a capture then
  fails although nothing is wrong. So a scheduled Backup of a data set whose subject has never been Ready waits for it,
  see [the subject's readiness](copier-and-age-reader.md#the-subjects-readiness).
- **Freezing.** The first move of a run freezes the registered declarations (`freeze-capture`) into an immutable Secret
  in the journal and records its digest in `status.catalog`. Every later move reads those bytes back by that digest.
- **Bindings.** A step's `bind` names a procedure capture binding. Its `grantRef` names a `ClusterBackupGrant`, which says
  per subject kind which Secret of the DataSet's namespace holds the credential and which keys the step receives; its
  `configRef` names a `ClusterBindingFormat`, which maps those keys to environment variables. The coordinator copies
  exactly the granted keys into an immutable Secret owned by the step's Job. The step sees them as files under
  `/bindings/<bind>/` and as the format's variables. Neither the procedure nor the app operator names a Secret. A
  grant may also give `files` (groups of items of named Secrets and ConfigMaps of the namespace, which the coordinator
  copies into a Secret and a ConfigMap of the Job, mounted read-only per group), a `serviceAccountToken` (a projected
  token of the step's own account for one audience, mounted in the step containers alone; the dispatcher and the claim
  admit no other token there, and the coordinator refuses the API server's audiences, which it reads from its own token)
  an `apiServerToken` (for a subject that is a ServiceAccount of the DataSet's namespace whose annotation
  `yoink-backup.org/api-server-token` names the grant, and that the chart lists in `coordinator.apiServerTokenAccounts`:
  a token of that account for the API server, which the coordinator requests per step with the TokenRequest API,
  expiring with the Job's deadline and at most after the grant's `expirationSeconds`, 600 to 3600, by default 3600,
  and bound to the Job's own Secret `<job>-api-token`; the step receives it with the cluster's CA certificate as the
  keys `token` and `ca.crt` of its binding, the one way a step signs in to the cluster, see the
  [security model](../security-model.md#admission-and-authorization)) and a `volumeSnapshot` (a frozen copy of a claim of
  the subject: a VolumeSnapshot of the named class restored into a claim of the Job, mounted read-only). The format places them (`filePaths`, `tokenPath`, `volumePath`; by default
  `/bindings/<bind>.files/<group>`, `/bindings/<bind>.token`, `/bindings/<bind>.volume`), never in the step runner's
  own directories. What a step was granted goes when the step ends. A volume restored from a snapshot can only be
  attached where its source is, so a run that binds a `volumeSnapshot` requires its source volume's node affinity for
  every step Pod, from the first: the run volume is provisioned where that Pod lands, beside the frozen copy.
  A granted Secret, ConfigMap or key that does not exist yet, as while a new store is not ready and its provisioner
  has not written its credential, is waited for: the steps stay prepared, the Backup's `message` names what is
  missing, and each pass looks again. What has not appeared within the step deadline from when the steps became due
  fails the run as `InputMissing`, not as `InvalidDeclaration`.
- **Steps.** Each capture step is prepared from the frozen catalog (`prepare-step`), stored as an immutable ConfigMap,
  built as a suspended Job and released through the dispatcher with an approval kept in the journal. The Job runs in
  the DataSet's namespace with the service account `yoink-step`, which may only read its own Pod and claim the one
  ticket that names it. Its Job and Pod carry the label `yoink-backup.org/data-set` with the DataSet's name, so
  the namespace's network policies can give one DataSet's steps what they reach and no other's. The step's result (its digest, stdout length and SHA-256, and scalar outputs) comes back as the
  container's termination message; the next step's request pins it. A run volume (`--storage-class`, `--run-volume`)
  holds `/point` and `/work` across the steps.
- **Step Pods.** Consecutive steps of a phase (capture, prepare, restore, verify, into) that share their security
  context (the same binding, account and network) run in one Job: after the claim and the install, each step runs in
  an init container of its own, named after it (`capture-1`), in its own image, at its own size, with its own
  writable directories, plan and attempt directory, and the platform's `done` container ends the Pod. Kubernetes runs
  them in order and stops at the first that fails; the steps after it are recorded as not run. One ticket and one
  approval cover the Job's steps in order. A step that binds nothing joins the steps around it whatever they bind,
  and mounts none of the binding's credentials; only the steps that bind receive them, and the dispatcher refuses any
  credential in another step's container. A credential is never mounted at, below or above a directory the Pod's steps share (`/work`,
  `/point`, `/tmp`, the program), so it stays in its step's container. A step starts a new Pod at another binding, account or network, at a
  materialize, and when it reads what a step of its group produces (a capture step's stdin from an earlier step's
  stdout, or an earlier step's output): its document is frozen before the group starts. The seal, the fetch and the
  target always run in Pods of their own. Each step's status, attempts, exit code, result and kept log come from its
  own container. A new Job of a run that mounts its run volume prefers the node of the run's newest Pod that
  mounted it, where the volume is still attached. The coordinator watches its runs' Jobs and Pods, the policies' list Jobs, the
  Backups and the Restores, and makes its next pass as soon as one changes; its interval (`--every`) only catches what a watch misses.
- **Seal.** Once every capture step succeeded (`Captured`), a seal Job runs the platform's program alone in the
  DataSet's namespace as `yoink-seal`, the only account the broker lets write procedure points, and only for a Backup
  that finished its capture. It checks every reported file against its step's length and SHA-256, then writes one
  encrypted `yoink-point-tar` payload of `catalog.json` (the frozen declarations), `evidence.json` and `point/`, and its
  manifest of kind `procedure`, through the broker's presigned grants. A mismatch leaves no manifest. The run volume is
  deleted once the point is sealed; `--offline restore` writes the point as a `.tar`.
- **Object sets.** A `versionedObjectSet` artifact (`inventory: /point/<path>`, `source: <input>`) keeps an object
  store's bytes off the run volume: a capture step writes an inventory of the exact versions the point needs, JSON
  `{"objects": [{"key", "versionId", "size", "sha256"}]}` (`sha256` hex and optional; every key once, an exact version;
  `null` for an object written while the bucket's versioning was off, whose copy the seal reuses only while its
  `Last-Modified` is unchanged, since a later write replaces it in place). The chart ships that document as JSON Schema
  (`files/schemas/object-set-inventory.schema.json`, held to what the seal reads by a test), so a procedure's own tests
  can check the inventory its capture writes before a capture runs; any other field fails the seal. The seal Job reads them from the source bucket with a job-owned copy of the credential of the one
  capture binding that reads that input (files `endpoint`, `region`, `bucket`, `access-key-id`, `secret-access-key`),
  stores each version in the objects repository like a bucket data set's object, or references the copy of the
  previous point while it is within the reuse window, and fails on a size or SHA-256 that differs from the inventory.
  A stored object's ID derives from the namespace's object key (HKDF-SHA-256 from the restore master, like the chunker's
  key), the data set, the version and its 28-day epoch (`repository.DerivedObjectID`), so the names tell nothing
  without the key. After an object's last part the seal writes its record `objects/<id>/record.age` (its index entry,
  encrypted to the point's recipients); a later attempt that derives the same ID asks the broker what is stored
  (`POST /v1/stored`) and references a copy whose record matches the inventory's size and SHA-256 and is within the
  reuse window, so a seal that stopped, failed or met a rollout is not stored again; parts without a record are no
  complete copy, and the attempt stores the version anew under the next derived ID. The parts' and the records' grants
  go a batch of up to 64 at a time (`POST /v1/uploads`), shared by the object workers.
  It moves four objects at once (`worker.DefaultObjectWorkers`), or as many as the object set artifact's `workers`
  (1 to 64; the most any of the point's sets names), each one part at a time: the workers bound what they hold in
  memory. A materialize moves sixteen objects at once (`MaterializeObjectWorkers`, where a 136 GB set reached the
  link's limit at 150 MB/s), or as many as its step's `workers` (1 to 64), but no more than the point's objects and about one per
  64 MiB of their bytes (the manifest's checks `objects` and `objectBytes`; `ObjectWorkersFor`), so a small set's Job
  asks for little. Each Job's resources follow its workers and what they were measured to use: a materialize's
  (`MaterializeResourcesFor`) requests 65m CPU and 38 MiB per worker and 300m and 512 MiB besides, a seal's
  (`SealResourcesFor`), whose workers mostly wait on the stores, 10m CPU and 96 MiB per worker and 100m and 512 MiB
  besides; their limits leave room above that and for every worker's part. The seal keeps each version's
  metadata from its source (its content headers and its `x-amz-meta-*` user metadata) in the index, and a restore
  writes it with the object.
  Each set's index follows `catalog.json` in the point as `objectsets/<artifact>.json`, the manifest's check
  `objectset/<artifact>` holds its SHA-256 and its `references` list the stored objects. The broker lets the seal account
  read its data set's newest point for that reuse and nothing else. A fetch hands the indexes over beside the catalog;
  `--offline restore` writes each set's objects under their keys into `<run>.objectsets/<artifact>/`.
- **Point outputs.** A capture step's string `outputs` (`{type: string, file: /work/<name>}`) are its later capture
  steps' `$(point.outputs.<name>)`, and the seal records them in the point's manifest as the checks `output/<name>`,
  so every restore, verify and into step of the point reads them too, such as the ID of the native run a tool's own
  restore needs. The manifest is not encrypted: an output is a short word (up to 128 letters, digits and `:._+-`),
  never data, and the seal refuses any other. A point sealed before points recorded outputs has none.
- **Chains.** A procedure whose points are deltas, such as the objects an append-only store added since the last
  point, declares `chain: {from, to}`, two outputs of its capture steps. A capture step reads where the data set's
  newest point ends as `$(chain.previousTo)` (empty before the first point), which the coordinator reads from the
  manifests through the broker (`POST /v1/chain`, its own identity only). The seal records both bounds in the
  manifest's checks `chain/from` and `chain/to` (short words of letters, digits and `:._+-`, never data), and the
  Backup fails (`VerifyMismatch`) unless the point starts where the newest point ends; the coordinator decides that
  once, before the seal begins. Every Restore of such a point, in every mode, fails the same way before it fetches
  anything unless the point before it in the repository ends where it starts, so a gap or an overlap in the chain is
  never silent. The first point, with none before it, starts where its capture says (the day its history begins, say),
  as does the oldest point a retention keeps. An `into` of such a data set fails, since it
  moves one point. To restore the whole of such a data set, write
  every point from a date on with `--offline restore --since <time>`, oldest first.
- **One run at a time.** One Backup of a DataSet runs at a time: a Backup that would start while another of the same
  DataSet has started and not finished, or while an older one has not started either, waits without starting anything
  and says in `status.message` which run it waits for; it starts at the coordinator's next pass after that run ended. A
  delta procedure's points (`chain`) must follow each other, and two captures of one store at once only cost twice.
- **Status.** `Backup.status` records the phase (`Running`, `Captured`, `Succeeded`, `Failed`), the catalog digest,
  every step with its Job, digest, state, output evidence and failure message, and the sealed point's repository run.
  A restarted coordinator continues from these records.

- **Replacement checks.** A replacement (`spec.replaces` of a procedure or a runtime) is checked structurally when a
  point restores (its artifacts, its target profile), and the coordinator also proves that it restores the points it
  takes over. Each succeeded Backup records what its catalog froze (`status.procedure`: kind, namespace, name, UID,
  generation and spec SHA-256; `status.runtimes`: each frozen runtime's kind, namespace, name and image digest;
  `status.runtimeImages`). Whenever a procedure or runtime declares replacements, new or changed (its generation), the
  coordinator lists per data set the retained points (succeeded Backups) whose frozen generation or image the
  declaration replaces, as a restore would decide it: a runtime takes over only the points frozen with itself (its kind,
  namespace and name), never those of another runtime that shares the image. It starts a drill `Restore` of the
  oldest and of the newest of each replaced generation or image (`spec.replacementCheck`: the declaration's kind,
  namespace, name and generation, what it replaces and which point; the restore reviewer admits it from the
  coordinator only, never beside a tier rule). One check runs at a time in the cluster. A data set whose tier runs no
  restore tests (`restoreTests` empty) is skipped, as its tier decides. The declaration's status records each check
  (`status.replacementChecks`: `replaced`, `dataSet`, `point`, `which`, `restore`, `result` Pending, Running,
  Succeeded, Failed or Skipped, `message`; a check of a point the declaration no longer takes over is dropped at the next
  pass) and the condition `ReplacementsVerified`: True once every check passed (or
  none was needed), False naming the failed ones, Unknown while some still run. The leader serves
  `yoink_replacement_checks_failed{kind, namespace, name}`, and the chart's alert `YoinkReplacementCheckFailed`
  (`metrics.prometheusRules`) fires while one is above zero. A point the check restored stays as it was: the drill
  restores into the isolated target as every restore test does.

- **Change tests.** A procedure's content digest (`internal/contentdigest`, definition `yoink-content-digest-v1`) is
  one SHA-256 over what decides how its steps run: its spec (with `points` defaulted), the spec of every runtime a
  `runtimeRef` anywhere in it names (their files and image digest and platform, not the image's `sources`, which only
  say where a cluster pulls from) and the digest of the platform image the steps' program comes from. A deployment may
  carry the value as the annotation `yoink-backup.org/content-digest` on its procedures; `yoink check-deployment`
  refuses one that differs from what the build computes from the render. On every DataSet of External points labelled
  `yoink-backup.org/change-test: "true"` (the enrollment copies the label from the store onto the External DataSets it
  derives), the coordinator starts a drill `Restore` of the newest point whenever the digest of the DataSet's procedure
  changes, under its own identity like the tiers' restore tests (`spec.changeTest`: the digest and the platform image
  the steps run with, which the restore reviewer admits from the coordinator only, in mode drill and beside no other
  record). A Sealed point restores with the procedure it was captured with, which a change does not reach, so a
  registered DataSet of Sealed points with the label is first captured with the current procedure: a `Backup` (trigger
  `change-test`, the same `spec.changeTest`, labelled `yoink-backup.org/scheduled: change-test`), which waits while
  another Backup of the DataSet runs, and while its namespace is held or a storage quota refuses captures, as the
  scheduler's Backups do (served as the result `held` or `refused` of stage `capture` until it starts), and once it succeeded, a drill of exactly the point it sealed, under the
  Backup's name. A registered DataSet also labelled `yoink-backup.org/change-test-recover: "true"`, whose procedure declares `recover`, says its store is a disposable fixture: its change test recovers the captured point over that store instead of drilling it (a `Restore` in mode `recover` with `finalPoint: Skip`, the same `spec.changeTest` and the reason that names the change test, which the reviewer admits from the coordinator only for a DataSet with the label), so the drill runs first and then the recover steps, and a change of the recover steps is proven too. Such a recover holds and checks no stopped workload, since the fixture's app may run. The capture counts for the history like any other Backup, but is kept while its drill has not
  finished. The platform image is `--change-test-platform-image`, else `--image`, so a cluster can test the build
  another cluster will run. The drill's and capture's name carries the digest, so content that did not change starts
  nothing; only the DataSets whose procedure's digest changed are drilled, and a runtime or platform image that several
  procedures share changes all of theirs. A newer digest stops the captures and drills of an older one that still run,
  through the normal stop (reason `superseded by digest <digest>`), which releases their copies. A capture or drill
  that failed with a transient class (`Evicted`, `ImageUnavailable`, `SourceUnreachable`) runs once more as
  `<name>-retry` (a retried capture's drill takes the retry's name), once per change test. So does a capture that
  failed while its subject or a readiness ref was not Ready, whatever its class: a failed Backup records which one and
  why in `status.notReadyAtFailure`, by the rules of [the subject's readiness](copier-and-age-reader.md#the-subjects-readiness), and the retry
  waits until all of them are Ready again (served as the result `subjectNotReady`), for at most the tier's
  `captureEvery` after the failure; then the change test stays failed and the coordinator logs that it is not retried; each step is bounded by the
  list deadline. Every Restore of External points records `status.procedureDigest` and `status.stepImage` before its
  first step. The leader serves `yoink_procedure_tested{namespace, data_set, procedure, digest, restore, stage, result}`
  (1; `stage` `capture` for a capture, whose `restore` is the Backup's name, or `drill`; result `running`, `succeeded`,
  `failed`, `superseded` or `stopped`) and `yoink_procedure_test_started_timestamp_seconds` and
  `yoink_procedure_test_finished_timestamp_seconds` with the same labels but the result. A change test passed when its
  drill succeeded; a failed capture fails it as a failed drill does.
- **Restores and restore tests.** For every tier rule `restoreTests: [{every, select: [latest]}]` the scheduler creates
  one drill `Restore` per slot for the DataSet's newest sealed point, labelled `yoink-backup.org/scheduled:
  restore-test`; restore admission accepts drills from the coordinator's identity (`restore-admission --scheduler`).
  A person's drill runs the same way. A point's steps run the runtimes its catalog froze, unless the runtime of the same
  kind, name and namespace now declares a frozen image replaced (`spec.replaces`: `digest`, `reason`, for an image with a
  defect found later): then they run that runtime's image, and each step records it in `status.steps[].runtime`; the
  point's recovery services run the replacing image too.
  The coordinator reads the point's frozen catalog from the broker (`/v1/catalog`,
  its own identity only), and a fetch Job as `yoink-fetch` restores the point onto a Restore-owned run volume: the
  broker grants the point only while an unfinished Restore of the DataSet names it, and the fetch checks the manifest,
  the catalog and every captured file against the steps' evidence. The target needs nothing of the point, so it starts
  while the fetch runs, and the first restore step waits for both. A procedure's optional `prepare` steps run beside the
  fetch too, before the target, as `yoink-prepare` and without the run volume, so they never see the point: each may read the store's
  live credential through a `prepareBindings` grant, as a capture binding reads its source, and its `secret` outputs
  (files of `/work`, or for at most one of them the step's standard output, as the program prints it, for a tool
  that writes no file; at most 1 KiB each) leave its container only encrypted with age to the run's own recipient, whose
  identity the coordinator keeps in the journal. The coordinator opens them and keeps them in an immutable Secret of
  the Restore per prepare step, labelled as the target's, which goes with the target, as do the run's identity and the
  credential's copy. A `RecoveryService` mounts the secrets it names with `files[].prepared` (a projected volume of
  those Secrets, read-only). The coordinator then starts the target profile's
  private services (`ClusterRecoveryService`: a runtime, generated credentials, a request-scoped volume, readiness and
  outputs) as `yoink-target`, and runs the procedure's restore and verify steps through the dispatcher, bound to the
  services' outputs by the profile's bindings and their `ClusterBindingFormat`. Their string outputs (`outputs`, files
  of `/work`) are recorded in `status.checked`; when the procedure names one of them as `restoredCount` and it is "0",
  the Restore succeeds with the reason `RestoredNothing` ("restored nothing: restore-1 reported 0 objects") instead of
  `Verified`, and its record's class is `RestoredNothing`. Before a service starts, the first init
  container of its Pod, `yoink isolation-check` from the platform's image, proves from inside the target that it
  can change no other system: a DNS query over UDP and TCP to the cluster's DNS servers (the coordinator's nameservers
  and the target's own `resolv.conf`), and a connection to the API server (the coordinator's and the one the kubelet
  names) and to every endpoint of the coordinator's configuration on the addresses the coordinator resolved, each
  within 2 s, must reach nothing, and no ServiceAccount token may be mounted. The endpoints are the coordinator's
  `--isolation-probe <name>=<host>:<port>` flags (repeatable, at least one; for example
  `--isolation-probe object-storage=s3.region.example:443`): what else a target must not reach, such as the
  infrastructure's API and object storage. Each is reported as the check `<name>`, a lowercase DNS label other than
  the built-in `dns-udp`, `dns-tcp`, `api-server` and `service-account-token`. Its termination message is a JSON
  report of the checks' names, addresses and results. A check that reached anything, found a token, could not tell or left no readable report fails the Restore
  as `TargetNotIsolated` before any restore step runs; `status.isolation` records either outcome (`checkedAt`,
  `result` `Isolated` or `NotIsolated`, `message`, and each service's `checks`), and the target step's message says
  it. A `RecoveryTargetProfile` may instead name a `RecoveryService` of the DataSet's namespace (`kind:
  RecoveryService`), which may also run a `BackupRuntime` of the namespace, pass its image's entrypoint `args` and
  mount `files`: directories of read-only files, each the named keys of one ConfigMap or Secret of the namespace, which
  the kubelet mounts and the coordinator never reads, or files rendered from the service's generated credentials
  (`files[].credentials.items`: a file name and its template, which may reference `$(credentials.<name>)`, a
  certificate's `$(credentials.<name>.crt)` and `$(credentials.<name>.key)`, and `$(service.host)`; the coordinator
  renders them into the immutable Secret `<service>-files` of the Restore). Such a service may also declare
  `certificates` (at most 4 names: per Restore, an ECDSA P-256 key and a self-signed certificate of the service's host,
  its short names and the loopback address, valid 7 days and its own trust anchor, kept beside the credentials as
  `<name>.crt` and `<name>.key` and referenced wherever credentials are), and further `containers` of its Pod (at most
  4, each `name`, `runtimeRef`, literal `args`, `env` that may name one credential per variable, `writablePaths` and
  `resources`): each runs its runtime's image, which the catalog freezes like the server's, shares the Pod's network
  (so a helper such as the server's own store listens on the loopback address alone and no other Pod reaches it), the
  data volume and the file directories, with the same restrictions as the server; the Pod is ready when the server is.
  A reference to a credential or certificate the service does not declare fails the Restore as `InvalidDeclaration`. The catalog freezes the services and their runtimes with the
  capture. A profile without services starts no target: its restore and verify steps work on the run volume alone.
  A restore step `materialize: {artifact, destination,
  preserveObjectKeys: true}` runs no procedure command: a platform Job as `yoink-fetch` reads the object index the fetch
  wrote, checks it against the point's manifest and against the capture's inventory in the point (every inventoried
  version there, nothing else), and puts every object of the set back under its key with its metadata, fetched by
  version from the objects repository, checked against the index's size and SHA-256 and decrypted, into `work/<name>`
  (the run volume's `/work/<name>/<key>`, which later steps read; a key that is no relative path fails the step) or
  into the bucket of a target binding `target.<binding>` whose output Secret holds `endpoint`, `region`, `bucket`,
  `access-key-id` and `secret-access-key`, which it creates first on a fresh target (one it owns already counts as
  made), checking each object's size and metadata there. It writes over no existing key. A drill writes only a sample
  of the set into a target bucket: the smallest object of each form the set holds (keys that start with `@`, keys with
  `%`, spaces, plus signs or bytes beyond ASCII, nested and flat keys, an object of several parts, objects with
  metadata beyond their type, an empty object, versions written with and without the source's versioning), then
  objects in the order of their keys' SHA-256 within `sample: {maxObjects, maxBytes}` (64 objects and 512 MiB by
  default), the same for every drill of a point. It reads each sampled object back whole and compares its bytes and
  metadata; every other object it reads from the repository, checks and discards, so the drill checks the whole set
  while its target holds the sample alone and needs room for it only. A directory of the run volume holds the whole set
  in every mode. An into's steps (`actions.into`) may materialize a set too, into `into.<binding>`: the bucket of an
  into binding of the target, whose grant gives a Secret's `endpoint`, `region`, `bucket`, `access-key-id` and
  `secret-access-key` and nothing else; the Job gets a copy of them it owns, writes the final point's whole set
  straight into that bucket, which must exist and hold no object (an existing store is never written over), creates
  no bucket, and checks each object's size and metadata there; its later steps verify the store against its
  `writtenInventory`. `writtenInventory: /work/<file>` receives the inventory of what the step wrote, in the capture's
  format, which the verify steps compare the destination against. `keysFrom: /work/<file>` names a file an earlier
  restore step wrote, `{"keys": [...]}`: the step writes exactly those keys into its destination, in every mode and
  instead of the whole set or a sample (which it excludes), and still checks every object; a key the set lacks or one
  listed twice fails it as `InvalidDeclaration`, naming no key. So a step that reads the capture's inventory can pick
  the part of a large set a later step needs, such as one data set of an engine's repository. `verifyWithin: <hours>h`
  (for example `720h`) lets the drills of a large set share the reading: a drill reads back every stored copy written
  since the previous drill could see it (the tier's shortest restore-test interval and a day's margin before the
  drill), and of the older copies the slice of its slot (the SHA-256 of the copy's ID modulo the slots, as many slots
  as that interval fits into `verifyWithin`, the slot counted from the drill's creation), so that drills on schedule
  read every copy at least once within `verifyWithin`; what it writes it always reads and checks, and a copy whose
  index records no store time is always read. Without a restore-test rule in the tier, and in a restore, it reads
  every object. `Restore.status.objectSets` records per step the objects and bytes it checked, those it wrote,
  whether it wrote a sample or the chosen keys, how many copies it skipped as read within `verifyWithin`, its time
  and its rate, and the step's message says the same. The target, its credentials and the
  run volume are removed before the Restore records `Succeeded` or `Failed`. A Restore is bound to its data set's
  identity, not to one registration: the cluster, the namespace and the store the DataSet protects (its subject's
  `apiVersion`, `kind` and `name`). A point an earlier registration took, before the store and its DataSet were
  deleted and recreated, restores into the recreated store, and the Restore records that registration's DataSet UID
  in `status.pointDataSetUID`; a point of another store is refused (`InvalidDeclaration`, naming both). Selecting the oldest retained point, and modes other than `drill`, follow.
- <a id="restore-records"></a>**Restore records.** Every Restore leaves a record that outlives it, whatever its
  mode (a restore test, a separate copy, an `into`, also as a switchover's data step) and whoever made its point.
  When a Restore ends, the coordinator writes the record into the journal and only then reports the end in the
  Restore's status: one ConfigMap per data set (`yoink-restores-<digest of namespace/name>`, labelled
  `yoink-backup.org/component: restore-records`, annotated `yoink-backup.org/data-set`, key `restores.json.gz`) with
  the newest 500 records, oldest first. A record holds the Restore's `restore` name and `uid`, `namespace`,
  `dataSet` and `mode`; who asked (`requestedBy`, or the tier rule in `schedule`) and the `reason`; the `tier` its
  times are held to (the rule's, else the data set's); `started` (the request) and `finished`, `seconds` between
  them, and `dataAgeSeconds`, from the point's time to the request, which is what a restore at that moment loses;
  how it ended (`phase`, and `class` and `message` of its outcome); the `point` and the `backup` run it lies in; the
  `target` store a separate copy made or an `into` wrote; and for an external point the whole `status.external`.
  The DataSet's `status.restores` shows the newest 10 in short (`restore`, `mode`, `requestedBy`, `reason`, `tier`,
  `finished`, `phase`, `point`, `seconds`, `dataAgeSeconds`, `copy`) and, when they are older than those, the newest
  restore test and the newest restore a person asked for; the console lists them on the data set's page under
  **Finished restores**. No restore writes a record object into a repository. When the coordinator starts, it
  writes the record of every finished Restore that has none, as one that ended under an earlier version, with the
  time its outcome was recorded as its end and in the order the restores ended.
- **Runtime files.** A runtime may add `files` to its image for every step that runs it (`mountPath`, `items`: each
  file's name and content, at most 64), mounted read-only and executable from the step's plan ConfigMap; the step runs
  only when they match its frozen document byte for byte. The mount path is absolute, outside the step runner's
  directories and apart from the step's `writablePaths`. A step's command is found on its image's own PATH. A runtime
  that replaces a frozen image (`spec.replaces`) brings its files to that image's points; naming its own image there,
  it replaces its earlier declarations of that image (other files or path), so a fixed script reaches points frozen
  with the same image, while a point frozen with exactly its declaration runs as frozen. A step that ran a
  replacement records the image that ran and the frozen one, why, and the digests of both declarations
  (`status.steps[].runtime`: `digest`, `replaces`, `reason`, `spec`, `replacesSpec`). A recovery service runs its
  runtime's image alone and refuses a runtime with files. A procedure that needs more than one image runs each step in
  the one it needs (`runtimeRef` per step) and hands the next step files in `/work`.
- **Runtime user.** Every container of a step runs as the step user 65532 in its group, which owns the run volume,
  unless its runtime names another non-root user (`user`): an upstream image that keeps its program to its own user,
  such as one whose installation directory is that user's alone. Then the step's container and its seeds run as that
  user, still in the step group, and the dispatcher admits the step only so. A step's runner writes its files group
  readable (0640), and the platform's materialized files are too, so steps of different users read each other's.
- **Runtime capabilities.** Every container the platform starts drops every capability, escalates no privilege and has
  a read-only root file system. An upstream program that carries a capability as a file capability cannot execute
  there, such as kube-apiserver's `cap_net_bind_service`, so its runtime names it (`capabilities: [NET_BIND_SERVICE]`,
  the one capability a restricted Pod may add): its steps, their seeds and its recovery service containers add it back,
  and the dispatcher admits a step only so. The procedures' tests and the offline replay run their containers with the
  same security context (`internal/containertest`, `coordinator.ContainerSecurity`), so an image that cannot run under it
  fails there first.
- **Step output to `/work`.** A step's `stdout` names one artifact (capture only), `discard: true`, or a `file` of
  `/work` (every phase but `prepare`), which the later steps of its run read: the file appears whole only after the
  command succeeded, and never replaces an existing one.
- **Procedure replacements.** A procedure may declare earlier generations of itself replaced (`spec.replaces`: `uid`
  and `generation`, `uid` alone for every generation before the declaring one, `digest`, the SHA-256 of a frozen
  spec as JSON with sorted keys, for an object since deleted, or `allEarlier: true` for every older generation of its
  kind, namespace and name: of the same object, or of one deleted before it was created, which a point whose run
  started before its creation shows; and a `reason`). A point frozen with a replaced
  generation restores, verifies and moves into a store with the declaring procedure's actions, artifacts and runtimes
  (those the point did not freeze come from the cluster); its DataSet, target profile, recovery services and frozen
  runtimes stay as frozen. The replacement applies only when every artifact the declaring procedure names is one the
  point's procedure froze, of the same type and path, and both name the same target profile; otherwise the Restore
  fails as `InvalidDeclaration` and says which. `status.procedure` and each step's `procedure` record the generation
  that ran, the frozen one it replaced (`uid`, `generation`, `digest`) and the reason.
- **Writable directories.** A step's root file system is read-only; besides `/work` and `/tmp`, a procedure action
  may declare `writablePaths`, each an empty directory of the step's own container (never one of the step runner's).
  One that must hold what the step's image ships there, such as the configuration directory a tool renders into beside
  its own files, is also listed in `seedFromImage`: before the step starts, a container of the step's own image copies
  that directory (files with their modes, directories and symbolic links) into the empty directory, which the step
  then mounts in its place. What the step's user may not read is left out, since the step could not read it in place
  either. Nothing crosses images, and a seeded directory is always one of the step's
  `writablePaths`.
- **Sizes.** A procedure action and a recovery service may declare `resources`: `limits` of `cpu` and `memory`,
  both required, and optional `requests`, none above its limit (an omitted request is its limit). The step's runtime
  container and the target service then run at exactly that size, which the dispatcher holds a step's Job to; without
  a declaration they keep the coordinator's defaults (1 CPU and 2 GiB, 100m and 256 MiB requested). The seal, fetch,
  claim and install containers keep fixed sizes of their own. The catalog freezes the procedure and the target's
  recovery services with the capture, so a Restore of a point runs at the sizes it was captured with; a point whose
  catalog predates the frozen recovery services starts them as currently declared. Every container is bounded in CPU
  and memory, as a namespace whose quota bounds `limits.cpu` and `limits.memory` requires.
- **Why a step failed.** A failed step, Backup and procedure Restore name a class of the platform's failure catalog
  (`internal/failure`) in `reason`, which the console, the command line and the MCP server explain in the same plain
  words. The platform finds most classes itself: what Kubernetes saw of the step's Pod (`OutOfMemory`, `Evicted`,
  `ImageUnavailable`, a Job's deadline as `Timeout`), a full ResourceQuota (`QuotaExceeded`), data that is not what its
  record says (`VerifyMismatch`), a declaration that does not resolve (`InvalidDeclaration`), a granted Secret,
  ConfigMap or key that did not appear within the step deadline (`InputMissing`), a restore test's target
  that did not prove its isolation (`TargetNotIsolated`), the tool's failure
  (`ToolFailed`) or its own (`PlatformError`). What only the tool's words tell apart, a procedure action declares:
  `failures: [{class: AuthenticationFailed, pattern: "password authentication failed"}]`, where the class is one the
  catalog lets a procedure declare (`AuthenticationFailed`, `PermissionDenied`, `SourceUnreachable`,
  `VersionMismatch`, `StorageFull`, `DataInvalid`) and the pattern an RE2 expression a line of the tool's standard
  error matches. The step runner reads the tool's standard error for them, line by line, and keeps no line; the first
  match classes a failed exit, which is `ToolFailed` without one. A procedure that declares another class or a pattern
  that does not compile registers nothing (`InvalidProcedure`), so no class reaches the console that it cannot explain.
- **What a step logged.** A procedure step's tool writes its standard error to the step container's own; its standard
  output carries the backup's data and goes only where the procedure says. The cluster's log shipper drops the
  container `step` of the step Pods and every container of a Restore's target service, so neither reaches the cluster's log store.
  Once an attempt ended, or when its run ends, and before the coordinator removes its Pod, it keeps the log
  of the attempt's tool or service container as a `StepLog` of the [archive API](archive-api.md) in the run's
  namespace, `<run uid>.<step>.<pod>`, labelled with the run, the step and the attempt: at most 1 MiB, its beginning
  and end with the cut marked, with how much it kept and how much the container wrote. The log can quote the data, so
  the console and the MCP server read it with the person's own identity (`statusview.ReadStepLogs` lists a run's,
  `statusview.ReadStepLog` reads one), and the API server shows it only to a person who may read the namespace's Pod
  logs. Keeping a log never holds up a run: what cannot be kept is logged and skipped. The coordinator deletes a run's
  StepLogs when it prunes the run; its role needs `get` on `pods/log` and `create` and `deletecollection` on
  `steplogs`, and it never reads a StepLog.
- **Permissions.** `internal/permissions/declared/<role>.yaml` declares every Kubernetes API request each component
  makes, one file per role a deployment gives it, as RBAC rules: `cluster` for its ClusterRole, `namespace` for its Role
  of the same name in its one namespace (the coordinator's journal, for example) and `subjects`, the verbs on the
  deployment's subject and input kinds. The tests hand the code they test recorded clients that name the roles whose
  code it is (`internal/permissions/recorded`; code several components run names each of them), and every package
  fails on a request its roles' declarations do not grant. `yoink permissions` prints all roles with the build's
  version, and the image holds that document at `/permissions.yaml`,
  so a deployment's pin step can read the declaration of exactly the version it pins and check its roles against it.
- **Deployment check.** `yoink check-deployment --image <ref> [<file>]` checks a deployment's rendered manifests
  against the build before the deployment runs it. Every container of the image must run one of the in-cluster commands
  (each subcommand of `worker` apart), with flags its flag set takes and values they parse: the set is
  the one the command parses when asked for help (`internal/flagset`), so it is exactly the build's. Each command line
  then runs through the command's own checks of its arguments, as far as the command goes before it reaches the
  cluster, its keys or its files (`internal/validate`, `serve.Validated`): a flag the build requires and the render
  omits fails here, as does a deployed command that does not validate its line. Every file a
  command reads at start (`serve.DeploymentFiles`, such as the copier's and the reader's `platform.json`) must come from
  a ConfigMap or Secret of the render through the container's mounts and pass the check the command runs on it, which
  also gets the whole render, for a check that reads what else the deployment declares. The render's ExternalPointPolicies
  and their ClusterBackupProcedures then run through the coordinator's own checks of every step of every action, with
  the values the action gives it (the policy's source, a point's and the copy's declared outputs), as the coordinator
  runs them when it builds each Job: a step it would refuse fails the render, named by policy, action and step. The
  CRDs the render carries are compared with the build's own (`deploy/charts/yoink/files/crds` at its commit, which the
  binary embeds) in every version the build serves: each field of the build's schema, in spec and status, must be in
  the render's with the same type, the values the build's take and no field the build's do not require, or the API
  server prunes or refuses what the build's components write and read; a newer CRD that takes more fits. A missing
  field, type, value, CRD or version fails the render, named by CRD, version and path. A render that carries none of
  the build's CRDs (`crds.install: false`) is not compared. It prints a line per container that fits and fails with every one that does not, so a deployment that runs it with the
  binary of exactly the image it pins learns of a chart that does not fit before it deploys.
