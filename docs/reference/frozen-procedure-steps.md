# Frozen procedure steps

## Overview

A frozen step is one step of a procedure's `capture`, `prepare`, `restore`, `verify`, `into` or `recover` actions, or of
one of its extra actions, as a launch document: a JSON file built from a frozen catalog of declarations, whose SHA-256
the launcher gives the step apart from the file. This page lists the documents a frozen step passes through (the
catalog, the step request, the launch document, the result, the approval and the ticket), the commands that write and
check them, the Job that runs the steps and every refusal with its message. It is for whoever builds or reviews a
launcher of frozen steps.

[Procedure runs](procedure-runs.md) describes what the coordinator does with a Backup and a Restore,
[procedures](../procedures.md) explains why a procedure is data, and the
[security model](../security-model.md#admission-and-authorization) explains why a step needs a ticket.

The coordinator and the offline replay launch frozen steps:

| Launcher | The catalog comes from | Steps per launch | Approval, ticket and claim |
| --- | --- | --- | --- |
| The coordinator, for a Backup | The declarations it freezes at the run's first move | 1 to 32 steps in one Job, each in an init container of its own, in order | Yes |
| The coordinator, for a Restore (a restore test is a Restore in mode `drill`) | The point's `catalog.json`, which the coordinator reads from the broker | 1 to 32 steps in one Job, each in an init container of its own, in order | Yes |
| `yoink --offline replay`, on a workstation ([offline replay](replay.md)) | The `catalog.json` in the point's `.tar` | One step per container | No |

[Step Pods](procedure-runs.md#step-pods) lists which steps share a Job. No run of the coordinator launches an extra
action's steps; the offline replay launches them with `--action`. For a Restore and for a replay, a current procedure
that declares the point's frozen generation replaced takes the frozen procedure's place in the catalog before any step
is prepared ([replacements](procedure-runs.md#replacements)).

## The commands

The table lists the commands in the order in which one group of steps passes through them.

| Order | Command | Flags and arguments | Reads | Writes |
| --- | --- | --- | --- | --- |
| 1 | `freeze-capture` | `--cluster`, `--namespace`, `--dataset`, `--to` | The registered DataSet and its declarations, with the in-cluster configuration | The catalog as a new file at `--to`, and its `sha256:` digest on standard output |
| 2 | `prepare-step` | `--catalog`, `--digest`, `--request`, `--to` | The catalog (at most 64 MiB), its digest and the step request (at most 1 MiB) | The launch document as a new file at `--to`, and its `sha256:` digest on standard output |
| 3 | `procedure-dispatch` | `--cluster`, `--approval`, `--digest`; for a request-bound approval `--history`, `--receipt`, `--history-key` (repeatable) and optionally `--follow` | The approval (at most 2 MiB) and its digest, with the in-cluster configuration | The ticket, and the Job's annotation `yoink-backup.org/dispatch-approval` with `suspend: false` |
| 4 | `procedure-claim` | `--journal`, `--ticket`, `--digest` | The ticket and the claimant's own Pod | The ticket's holder and acquisition time |
| 5 | `install` | `<path>` | The program itself | A copy of the program at `<path>`, mode 0755 |
| 6 | `seed-path` | `<from> <to>` | The directory `<from>` of the step's image | Its copy in `<to>`, where the step's writable directory is mounted |
| 7 | `procedure-step` | `--digest`, optionally `--stdio-streams` | `/run/yoink/plan/step.json` | The attempt directory and the container's termination message |
| 8 | `procedure-done` | None | Nothing | Nothing: it ends the Pod |

- `freeze-capture` and `prepare-step` write their file under a temporary name in the directory of `--to` and then
  link it to `--to`. Neither command replaces an existing file: the link fails.
- The coordinator starts none of the commands 1 to 3 as a program. It calls the same functions in its own process
  (`FreezeCapture`, `procedure.Prepare`, `Approval.Release`), and the commands 4 to 8 run in the containers of its
  Jobs ([the step Job](#the-step-job)).
- The offline replay calls `procedure.Prepare` in its own process and starts `seed-path` and `procedure-step`, the
  second with `--stdio-streams`, each in a container that mounts the program at `/tools/yoink`. It uses none of the
  commands 3, 4, 5 and 8.

The commands refuse a missing or malformed argument with these messages:

| Command | Message |
| --- | --- |
| `freeze-capture` | `freeze-capture requires --cluster, --namespace, --dataset and --to` |
| `prepare-step` | `prepare-step requires --catalog, --digest, --request and --to` |
| `prepare-step`, for a file over its limit | `input "<path>" exceeds <limit> bytes` |
| `procedure-dispatch` | `procedure-dispatch requires --cluster, --approval and --digest` |
| `procedure-dispatch`, for a second or an empty `--history` or `--receipt` | `--<flag> requires one nonempty path` |
| `procedure-claim` | `procedure-claim requires --journal, --ticket and --digest` |
| `install` | `install <path>` |
| `procedure-step` | `procedure-step needs --digest` |
| `procedure-done` | `procedure-done takes no arguments` |

## The frozen catalog

The catalog is one JSON document of declarations. It holds no credential and no content of a ConfigMap or a Secret.

| Field | Type | Holds |
| --- | --- | --- |
| `version` | Integer | 1 |
| `cluster` | String | The installation's name |
| `subjectUID` | String | The UID of the store the DataSet protects, as the registration recorded it |
| `captureInputs` | Map of input name to `{uid, resourceVersion}` | For every name in the DataSet's `spec.inputs`, the UID and resource version of the input object when the catalog was frozen. Omitted for a DataSet without inputs |
| `dataSet` | Declaration | The DataSet |
| `procedure` | Declaration | The BackupProcedure or ClusterBackupProcedure the DataSet names |
| `targetProfile` | Declaration | The procedure's `targetProfileRef`: a RecoveryTargetProfile of the DataSet's namespace for a BackupProcedure, a ClusterRecoveryTargetProfile for a ClusterBackupProcedure |
| `runtimes` | List of declarations, sorted by kind and name | The procedure's `runtimeRef`, the `runtimeRef` of every step of every action and extra action, and the `runtimeRef` of every frozen recovery service and of each of its `containers` |
| `recoveryServices` | List of declarations, sorted by kind and name | The recovery services the target profile's `services` name. Omitted when the profile names none. A catalog frozen before recovery services were frozen has none either, and a restore from it reads the current declarations |

A declaration is the object reduced to `apiVersion`, `kind`, `metadata.name`, `metadata.namespace`, `metadata.uid`,
`metadata.generation` and `spec`. The runtime images (each runtime's `spec.image.digest`), the steps' commands
(`exec`), their environment, parameters, artifacts, resources and the runtimes' inline files are all part of these
specs, so the catalog freezes them. The catalog freezes no ClusterBackupGrant, no ClusterBindingFormat and no tier.

The catalog is stored in three places, and each reader checks its SHA-256 before use:

| Where | Written by | Checked against | Read by |
| --- | --- | --- | --- |
| The immutable Secret `yk-<Backup UID>-catalog` of the journal namespace, key `catalog.json`, labelled `yoink-backup.org/run` with the Backup's UID | The coordinator, at the Backup's first move | `Backup.status.catalog`, the `sha256:` digest the coordinator recorded | The coordinator, at every later move of the Backup. The coordinator deletes the Secret once the Backup ended |
| The object `catalog.json` beside the point's manifest, not encrypted | The seal, before it writes the manifest | The manifest's check `catalog`; the manifest's own SHA-256 is the point's ID | The broker (`/v1/catalog`) and through it the coordinator, for every Restore of the point; the archive API, for the point's registration |
| The entry `catalog.json` of the point's encrypted payload, and of the `.tar` that `--offline restore` writes | The seal | The manifest's check `catalog` | The fetch, and the offline replay |

`freeze-capture` and the coordinator refuse to freeze with these messages, beside the refusals of the registration
check itself ([enrollment qualification](enrollment-qualification.md)):

| Message | Refused when |
| --- | --- |
| `unexpected DataSet identity` | The object read is not the DataSet of the namespace and name asked for |
| `invalid procedure scope` | The DataSet's `procedureRef` names a namespace, or a kind other than BackupProcedure and ClusterBackupProcedure |
| `procedure inputs differ from the registered DataSet` | The DataSet's inputs are not those the procedure accepts for the subject's kind |
| `procedure has no <phase> steps` | The procedure's `capture`, `restore` or `verify` action has no step |
| `invalid runtime reference` | A `runtimeRef` names a namespace, or a kind other than BackupRuntime and ClusterBackupRuntime |
| `the target's service <name> names a <kind>, which a <profile kind> cannot start` | A ClusterRecoveryTargetProfile names a RecoveryService, or a profile names another kind |
| `the target's recovery service <name>: a <kind> runs a ClusterBackupRuntime, not a "<runtime kind>"` | A ClusterRecoveryService names a BackupRuntime. For a RecoveryService the message reads `a RecoveryService runs a ClusterBackupRuntime or a BackupRuntime of its namespace, not a "<runtime kind>"` |
| `invalid <kind> name` | A referenced name is no DNS subdomain |
| `catalog returned an unexpected resource identity` | The API server answered with another kind, namespace or name than the one read |
| `catalog declaration lacks a live identity or spec` | A declaration has no `spec`, no UID or no generation, is of another API group and version than the platform's, or is being deleted |
| `read capture input "<name>": <reason>` | An input object cannot be read; the reason is `input API is unavailable` for a kind the cluster does not serve and `missing or deleting capture input identity` for an object without UID or resource version, or one being deleted |
| `<kind> <name> changed during capture preparation` | The UID or the generation of the procedure, the target profile, a runtime or a recovery service changed while the catalog was collected |
| `capture input "<name>" differs from the approved object version` | An input's UID or resource version changed while the catalog was collected |

## The step request

The step request is the JSON document from which `prepare-step` takes what belongs to one run. A field the table does
not list is refused.

| Field | Type | Holds |
| --- | --- | --- |
| `phase` | String | `capture`, `prepare`, `restore`, `verify`, `into`, `recover`, or `extra.<name>` for the procedure's extra action `<name>` |
| `stepIndex` | Integer | The step's number in its phase, from 1 |
| `runID` | String | The run. The coordinator gives the UID of the Backup or the Restore |
| `timeout` | String | A positive Go duration such as `5m`. The coordinator gives its step deadline |
| `recoveryPointID` | String, optional | The point's ID (`sha256:` and 64 hexadecimal digits). The coordinator gives it for every step of a Restore; a capture step has none |
| `inheritEnv` | List of strings, optional | The names of the variables the step takes from its container's environment, which the binding's format defines. Only a step that binds may name any |
| `scalars` | Map of string to string, optional | Values for the expressions `$(<key>)` of the step's `exec` and `env` |
| `fileEvidence` | Map of artifact name to `{bytes, digest}`, optional | For the artifact a step reads on standard input: its length in bytes and its `sha256:` digest, from the point's file list |
| `secretRecipient` | String, optional | The age recipient of the run. A prepare step has one and no other step does |

A coordinator's request for the first capture step of a procedure whose binding format defines three variables:

```json
{"phase":"capture","stepIndex":1,"runID":"7d1e0c52-5d0b-4a55-9d0e-0b6f6f3c2a11","timeout":"1h0m0s","inheritEnv":["PGDATABASE","PGHOST","PGUSER"]}
```

`prepare-step` takes a scalar only when the table admits its key for the step's phase. It leaves out every other key
without a message, except a `target.` key of a binding the target profile lacks, which it refuses.

| Key | Admitted for | The coordinator gives |
| --- | --- | --- |
| `chain.previousTo` | A capture step | Where the newest point of a chained data set ends ([chains](procedure-runs.md#chains)) |
| `point.outputs.<name>` | A capture step, for an output of a capture step before it; a step of every other phase, for an output of any capture step | The string outputs of the capture steps |
| `restore.namespace`, `restore.name` | An into step | The namespace and name of the Restore the step runs for, which a Restore made anew after a failed attempt keeps |
| `restore.replace` | An into step | `true` when the Restore replaces what its store holds (`import.replace`, a switchover rerun's), else `false`: the step then empties the store first in its own way |
| `inputs.<input>.<field>` | Every phase, for an input the procedure declares | Nothing |
| `target.<binding>…` | A restore or verify step and a step of an extra action, for a binding the target profile declares | The scalar values of the target profile's bindings |

## The launch document

The launch document is the JSON document `prepare-step` builds from the catalog and the step request and
`procedure-step` runs. Its digest is `sha256:` followed by the hexadecimal SHA-256 of the document's exact bytes. The
document is at most 1 MiB, and a field the table does not list is refused.

| Field | Type | From | Holds |
| --- | --- | --- | --- |
| `version` | Integer | `prepare-step` | 2. `procedure-step` also reads version 1, which has neither `runtimeResource` nor `targetProfile`; an approval admits version 2 only |
| `phase`, `stepIndex`, `runID`, `timeout` | As in the request | The request | The request's values |
| `dataSet`, `procedure` | Declaration | The catalog | The catalog's DataSet and procedure |
| `targetProfile` | Declaration | The catalog | The catalog's target profile |
| `runtime` | `{kind, name, digest}` | The catalog | The runtime the step's `runtimeRef` names, or else the procedure's, and the image digest the step runs |
| `runtimeResource` | Declaration | The catalog, or the current declaration | The runtime as the catalog froze it, or the current runtime that replaces it |
| `replacedRuntime` | String, optional | The catalog | The frozen image digest, when `runtimeResource` is a current runtime that declares that digest replaced in `spec.replaces` ([replacements](procedure-runs.md#replacements)) |
| `binding` | String, optional | The catalog | The step's `bind` |
| `inheritEnv`, `scalars`, `fileEvidence`, `recoveryPointID`, `secretRecipient` | As in the request, optional | The request | The request's values |

`prepare-step` passes no replacement, so its document always names the frozen runtime. The coordinator and the offline
replay pass the current runtimes that declare a frozen image replaced.

From the document `procedure-step` derives what it runs:

| Derived | Rule |
| --- | --- |
| The command | The step's `exec` of the frozen procedure. An argument that is exactly `$(parameters.<name>[*])` becomes all values of that parameter, one argument each. Every other `$(<key>)` becomes the scalar of that key, within its argument. At most 256 arguments and 1 MiB after expansion |
| `$(env.NAME)` | Stays in the document. When `procedure-step` starts the program, it replaces the expression with the variable `NAME` of the step's environment. The program's name contains no such expression |
| The environment | `PATH` of the container, the step's `env` with its scalars expanded, and each variable `inheritEnv` names, taken from the container's environment |
| Standard input | The artifact the step's `stdin` names, with the length and digest of its `fileEvidence` |
| Standard output | The artifact (a capture step only) or the file of `/work` that the step's `stdout` names. A prepare step's secret output with `stdout: true` stays in memory. With `discard: true`, and for a step that declares neither, the output is discarded |
| The credential contract | For a version 2 capture, prepare, into or recover step that binds: the binding's `from`, `grantRef` and `configRef` |
| The container's bounds | The step's `resources`, `writablePaths` and `seedFromImage`, and the runtime's `files`, `user` and `capabilities` ([what a step is given](procedure-runs.md#what-a-step-is-given)) |

`prepare-step` refuses a catalog or a request with these messages:

| Message | Refused when |
| --- | --- |
| `frozen catalog digest mismatch` | `--digest` is not the SHA-256 of the catalog's bytes |
| `decode frozen catalog: <reason>` | The catalog is no JSON document of the catalog's fields alone; the reason is `trailing data after JSON document` for bytes after the document |
| `incomplete or unsupported capture catalog` | `version` is not 1, or `cluster`, `subjectUID`, `dataSet`, `procedure` or `targetProfile` is missing |
| `decode step request: <reason>` | The request is no JSON document of the request's fields alone |
| `phase or step is absent from frozen procedure` | The procedure has no step of that number in that phase |
| `expected a native command with a literal executable` | The step holds an unknown field, has no `exec`, or its program's name contains `$(` |
| `missing runtime declaration` | The catalog's `runtimes` hold a null entry |
| `ambiguous runtime declaration` | Two of the catalog's runtimes have the step's runtime kind and name |
| `declared runtime missing from capture catalog` | None has |
| `a runtime replacement must be the frozen runtime's own declaration` | A replacement is of another kind, namespace or name than the frozen runtime |
| `the runtime does not declare the frozen image replaced` | A replacement's `spec.replaces` lacks the frozen digest, or its own image digest is malformed |
| `the runtime replaces its own image only for another declaration of it` | A replacement names the frozen image as its own and differs from the frozen declaration in nothing but `replaces` |

`prepare-step` then checks the document it built as `procedure-step` and the dispatcher check it, so the three refuse
a document with the same messages:

| Message | Refused when |
| --- | --- |
| `frozen step digest or size mismatch` | The document exceeds 1 MiB, or the digest given is not its SHA-256 |
| `invalid frozen step document` | The document is no single JSON document of the launch document's fields alone |
| `invalid frozen resource` | `dataSet` or `procedure` is no JSON object |
| `procedure does not match the frozen DataSet registration` | `dataSet` is no DataSet, a declaration's API version is not `v1alpha2`, a name or the DataSet's namespace is missing, or the procedure is not the one the DataSet's `procedureRef` names |
| `invalid procedure scope` | A BackupProcedure is of another namespace than the DataSet, or a ClusterBackupProcedure has a namespace |
| `subject or inputs do not match procedure` | The procedure accepts no subject of the DataSet's subject's API version and kind, or declares another number of inputs than the DataSet names |
| `invalid registered input type` | An input the DataSet names is not of the API version and kind the procedure declares for it |
| `selected runtime differs from the procedure` | `runtime` names another kind or name than the step's runtime, or a kind other than BackupRuntime and ClusterBackupRuntime |
| `selected binding differs from the procedure` | `binding` is not the step's `bind`, `inheritEnv` names a variable for a step that binds nothing, or a capture, prepare, into or recover step binds a name its phase's bindings lack |
| `a prepare step, and only one, encrypts its secrets to the run's recipient` | A prepare step has no `secretRecipient`, or another step has one |
| `frozen catalog assets require launch version 2` | A version 1 document holds `runtimeResource` or `targetProfile` |
| `unsupported procedure launch version` | `version` is neither 1 nor 2 |
| `missing or mismatched frozen catalog resource` | `runtimeResource` or `targetProfile` is not a `v1alpha2` declaration of the expected kind, name and namespace, or lacks its UID or generation |
| `selected image does not match its frozen runtime declaration` | `runtime.digest` is not the `spec.image.digest` of `runtimeResource`, or the runtime's `spec.image.platform` is not `linux/<architecture>`, with or without a variant, of the architecture the checking program runs on |
| `expected a private recovery target with encrypted request-scoped storage` | The target profile's `isolation` is not `private`, its `storage.encryption` not `required` or its `storage.lifetime` not `request` |
| `requested binding is absent from the frozen target profile` | A restore or verify step, or a step of an extra action, binds a name the target profile's `bindings` lack |
| `target scalar is absent from the frozen target profile` | A scalar `target.<binding>…` names a binding the target profile's `bindings` lack |
| `the step's resources: <reason>` | The step's `resources` are invalid |
| `a step writes at most 8 directories of its own` | The step has more than 8 `writablePaths` |
| `writable path "<path>" is no distinct absolute directory` | A writable path is relative, not clean, `/` or listed twice |
| `writable path "<path>" is the step runner's` | A writable path is `/point`, `/work`, `/tmp`, `/tools`, `/yoink`, `/run/yoink` or `/bindings`, or lies below one of them |
| `seeded directory "<path>" is no distinct writable path of the step` | A `seedFromImage` entry is listed twice or is none of the step's `writablePaths` |
| `invalid frozen runtime additions` | `runtimeResource` does not decode |
| `a runtime's files hold 1 to 64 items` | The runtime's `files` hold no item or more than 64 |
| `file name "<name>" is no plain name` | A file's name is not 1 to 253 letters, digits, `.`, `_` and `-`, or starts with `.` |
| `a runtime's files hold at most 262144 bytes` | The files' contents exceed 256 KiB together |
| `mount path "<path>" is no absolute directory` | The files' `mountPath` is relative, not clean or `/` |
| `mount path "<path>" overlaps "<other>"` | The files' `mountPath` is, lies below or lies above one of the step runner's directories or of the step's `writablePaths` |
| `a runtime's user is a non-root user ID up to 2147483647` | The runtime's `user` is below 1 or above that number |
| `a runtime adds only the capability NET_BIND_SERVICE, once, not "<name>"` | The runtime's `capabilities` hold another capability, or `NET_BIND_SERVICE` twice |
| `an into step, and only one, binds its target` | An into step's binding is not `from: target`, or another step's binding is |
| `a binding must name a registered source, grant and configuration` | A binding lacks `grantRef` or `configRef`, or its `from` is neither `subjectRef`, `target` nor `inputs.<name>` of a registered input; a prepare step binds `subjectRef` only |
| `invalid capture outputs` | A capture step of the frozen procedure does not decode |
| `unknown procedure list parameter` | `$(parameters.<name>[*])` names a parameter the procedure does not declare |
| `invalid or unbound procedure scalar` | A `$(<key>)` is not closed, its key is of no admitted form, or the document holds no scalar of that key |
| `expanded command exceeds argument limit`, `expanded command exceeds byte limit`, `expanded environment exceeds byte limit`, `expanded value exceeds size limit` | The command exceeds 256 arguments, or the command and the environment exceed 1 MiB after expansion |
| `a prepare step has no streams: it never sees the point` | A prepare step declares `stdin` or `stdout` |
| `a capture step reads no artifact: the steps after the capture read them` | A capture step declares `stdin` |
| `stdin lacks declared file or pinned evidence` | The artifact `stdin` names has no path below `/point`, or `fileEvidence` holds no length for it |
| `expected a single stdout destination` | `stdout` names not exactly one of `artifact`, `file` and `discard: true` |
| `stdout names no file of /work` | `stdout.file` is no path below `/work` |
| `stdout refers to an invalid file` | The artifact `stdout` names has no path below `/point` |
| `only one secret output of a prepare step is its standard output, and it names no file` | An output with `stdout: true` is not of type `secret`, belongs to another phase than `prepare`, names a file, or is the step's second |
| `a <phase> step has no <type> output` | An output is neither a `string` output of a capture, restore, verify, into or recover step nor a `secret` output of a prepare step |
| `missing frozen DataSet, procedure or runtime identity` | `runID` is empty, `stepIndex` below 1, a UID or generation of the DataSet or the procedure missing, or `runtime.digest` malformed |
| `a recovery point ID must pin a restore or verification launch` | `recoveryPointID` is malformed, or a capture step or a version 1 document has one |
| `an into or recover step pins the point it restores` | An into or recover step has no `recoveryPointID` |
| `unknown procedure phase` | `phase` is none of the phases that [the step request](#the-step-request) lists |
| `a prepare step has no streams of the point and encrypts to the run's recipient`, `a prepare step's recipient is no age recipient` | A prepare step's `secretRecipient` is missing or no age X25519 recipient |
| `invalid secret output`, `invalid step output` | An output has an empty name or a file that is no path below `/work` |
| `invalid secret output from standard output` | The secret output with `stdout: true` has the name of a secret output with a file |
| `expected a positive timeout and a command argument vector` | `timeout` is no positive duration, or the command is empty |
| `a command path must be absolute and canonical` | The program's name contains `/` and is no clean absolute path |
| `invalid command argument` | An argument contains a NUL byte |
| `stdin requires a point file, length and SHA-256` | The `fileEvidence` of the artifact on standard input has a negative length or a malformed digest |
| `only capture can publish stdout to a declared point file` | The `stdout` of a step of another phase than `capture` names an artifact |
| `only a step that reads stdin reads it partly`, `stdout goes to one point file or one file of /work` | A compiled step reads no standard input and reads it partly, or writes its standard output to an artifact and to a file of `/work` |

## A step's run

`procedure-step` runs on Linux only. It reads and writes at fixed paths:

| Path | Holds | In a Job of the coordinator |
| --- | --- | --- |
| `/run/yoink/plan/step.json` | The launch document, a regular file | The key `<container>.json` of the group's immutable plan ConfigMap, mounted read-only |
| `/work` | The program's working directory, which the steps of a run share | The run volume's `work`; for prepare steps a memory-backed scratch volume of at most 16 MiB |
| `/point` | The files a capture step writes there itself, and those the fetch restored | The run volume's `point` |
| `/run/yoink/attempt` | The attempt directory | The run volume's `attempts/<attempt>` |
| `/run/yoink/streams` | Where the step asks the run's stream server for its artifact's stream ([streams](procedure-runs.md#streams)) | The run volume's `streams`; absent for prepare steps |
| The runtime's `files.mountPath` | The runtime's inline files | The keys `<container>.file.<name>` of the plan ConfigMap, mounted read-only with mode 0555 |
| `/dev/termination-log` | The step's report, when the file exists | The container's termination message |

With `--stdio-streams` the step's one artifact streams through the standard input or the standard output of
`procedure-step` itself instead of `/run/yoink/streams`.

`procedure-step` works in this order:

1. It checks the document against `--digest` and compiles it ([the launch document](#the-launch-document)).
2. It builds the environment and the arguments.
3. It compares each of the runtime's files at `files.mountPath` with the document, byte for byte.
4. It creates the file `started` in the attempt directory, exclusively, and writes the digest and a newline into it.
   An attempt directory that already holds `started` fails the step, so no second container repeats an attempt whose
   outcome is unknown.
5. It starts the program in `/work` with the step's deadline. The program's standard error goes to the container's
   standard error; its standard output never does. `procedure-step` logs the program's name, its number of arguments,
   its exit code and its duration, never an argument.
6. While the program reads an artifact, `procedure-step` counts and hashes the bytes against the artifact's
   `fileEvidence`. More bytes, fewer bytes, other bytes or a broken stream kill the program at once.
7. Once the program succeeded, it reads the step's outputs, publishes a `stdout` file of `/work` under its name and
   links `result.json` into the attempt directory.
8. It writes the report to `/dev/termination-log`.

| File | Format | Holds |
| --- | --- | --- |
| `started` | Text | The launch document's digest and a newline |
| `result.json` | JSON, written only when the step succeeded | `stepDigest`: the launch document's digest. `stdout`: `{path, bytes, digest}` of the artifact a capture step wrote. `outputs`: the string outputs by name, each one line of at most 8192 bytes of UTF-8. `secrets`: a prepare step's secret outputs by name, each 1 to 1024 bytes, encrypted to `secretRecipient` with age and encoded in base64 |
| The report | JSON of at most 4096 bytes | `result`: the bytes of `result.json`. For a failed step instead `error`, at most 2048 bytes of the failure's message, and `class`, the failure's class |

The coordinator fails a step whose `result.stepDigest` is not the digest it released, with
`step result does not belong to the frozen step`.

`procedure-step` classes a failure ([why a step failed](procedure-runs.md#why-a-step-failed)): `Timeout` for the
step's deadline, the class a message of the table names, and `PlatformError` for every other failure.

| Message | Class | Refused when |
| --- | --- | --- |
| `procedure steps require an isolated Linux tool runtime` | `PlatformError` | The program runs on another operating system |
| `expected a regular frozen step file under the size limit` | `PlatformError` | `step.json` is no regular file or exceeds 1 MiB |
| `invalid procedure environment` | `PlatformError` | A name of the step's `env` is no variable name or is `PATH`, or a value contains a NUL byte |
| `missing or duplicate bound environment variable` | `PlatformError` | A name of `inheritEnv` is no variable name, is also in the step's `env`, or is absent from the container's environment |
| `the program's name names a variable of the step's environment` | `PlatformError` | The program's name contains `$(env.` |
| `an argument names no variable of the step's environment` | `PlatformError` | An argument's `$(env.NAME)` is not closed or names a variable the step's environment lacks |
| `the runtime's files: <reason>`, `the runtime's file <name>: <reason>` | `PlatformError` | The mount path or a file cannot be read |
| `the runtime's file <name> differs from the frozen runtime's` | `PlatformError` | A mounted file's bytes are not the document's |
| `claim procedure attempt: <reason>` | `PlatformError` | `started` exists already or cannot be created |
| `the stream of <path>: <reason>` | The stream server's, else `PlatformError` | A stream cannot be opened, or breaks |
| `stdout's work file exists or cannot be inspected` | `PlatformError` | The file of `/work` that `stdout.file` names exists before the program starts |
| `native command exited with code <n>` | The class of the first of the step's `failures` whose pattern a line of the program's standard error matched, else `ToolFailed` | The program ended with a code other than 0 |
| `native command or stream failed` | `PlatformError` | The program did not start, or a pipe to it failed |
| `<path> holds more than the <n> bytes of its record`, `<path> does not match its record's SHA-256` | `VerifyMismatch` | The artifact the program reads is longer than `fileEvidence` records, or has another digest |
| `<path> ended after <n> of its <m> bytes` | `VerifyMismatch`; when the stream server reported a failure, that failure's message and class instead | The stream ended before the length `fileEvidence` records |
| `the native command read <n> of its input's <m> bytes` | `ToolFailed` | The program succeeded before it read all of its artifact, and its `stdin` does not declare `partial: true` |
| `the native command's input does not match its record` | `VerifyMismatch` | The program succeeded, and the bytes it read whole are not the record's |
| `the seal stopped taking the artifact after <n> bytes: <reason>` | The stream server's, else `PlatformError` | The stream of a capture step's artifact broke |
| `the seal took <n> bytes other than the <m> the native command wrote` | `VerifyMismatch` | The stream server's count or digest is not that of what the program wrote |
| `capture produced an empty artifact` | `ToolFailed` | The program wrote nothing to an artifact that does not declare `allowEmpty` |
| `invalid capture scalar file`, `could not read capture scalar`, `capture output must be one UTF-8 scalar` | `PlatformError` | A string output's file is no regular file, exceeds 8192 bytes, is empty, holds several lines or is no UTF-8 |
| `the secret output <name>: <reason>`, `the secret output <name> is no regular file of 1 to 1024 bytes`, `the secret output <name> is no standard output of 1 to 1024 bytes` | `ToolFailed` | A prepare step's secret output is missing, empty or over 1024 bytes |
| `publish stdout's work file: <reason>` | `PlatformError` | The `stdout` file of `/work` cannot be linked under its name |
| `step result is no JSON document`, `step result exceeds the termination message limit` | None: the container fails after a successful step | The report does not fit the termination message |

## The step Job

The coordinator builds one suspended Job per group of steps, in the run's namespace, and the dispatcher admits only a
Job of this shape. The Job, its plan ConfigMap, its ticket and (with the suffix `-approval`) its approval share one
name. The coordinator stores the plan before the Job. When it reconciles a group whose plan it stored already, it takes
each step's document from that plan instead of preparing it again, so a replacement procedure or runtime that changes
while the run goes on does not change a step it has prepared.

| Order | Container | Kind | Image | Command | Mounts |
| --- | --- | --- | --- | --- | --- |
| 1 | `claim` | Init container | The platform's | `/yoink procedure-claim --journal <journal> --ticket <ticket> --digest <group digest>` | The projected token of the Job's account (600 seconds), the cluster's CA and the namespace, read-only |
| 2 | `install` | Init container | The platform's | `/yoink install /tools/yoink` | `/tools` |
| 3 | `<step>-seed-<k>`, one per seeded path of the step; `<k>` is the path's position in the step's `writablePaths`, from 0 | Init container | The step's runtime's | `/tools/yoink seed-path <path> /run/yoink/seed` | `/tools`, read-only, and the path's empty directory at `/run/yoink/seed` |
| 4 | `<step>`, such as `capture-1` | Init container | The step's runtime's | `/tools/yoink procedure-step --digest <step digest>` | `/tools` read-only, `/tmp`, `/point`, `/work`, the paths of [a step's run](#a-steps-run), its writable paths, and, only when the step binds, the binding's credentials |
| 5 | `done` | The Pod's one container | The platform's | `/yoink procedure-done` | None |

The rows 3 and 4 repeat for every step of the group, in the steps' order. Kubernetes runs the init containers one
after the other and stops at the first that fails.

| Part of the Job | Value in a Job of the coordinator | What the dispatcher admits |
| --- | --- | --- |
| `spec.suspend` | `true` | `true` only |
| `spec.activeDeadlineSeconds` | The step deadline times the number of steps | A positive value |
| `spec.backoffLimit` | 0 | Any |
| Pod `restartPolicy` | `Never` | `Never` only |
| Pod `automountServiceAccountToken` | `false` | An explicit `false` only |
| Pod `serviceAccountName` | `yoink-step`; for prepare steps `yoink-prepare` | A non-empty name |
| Every image | `<repository>@sha256:<digest>` | A reference that ends in `@sha256:` and 64 hexadecimal digits; a step's and a seed's image ends in the step's `runtime.digest` |
| Every command | An absolute program and the arguments above | The first word starts with `/`, and the words after it are exactly the row's arguments |
| A step's user and capabilities | The runtime's `user` and `capabilities`; without `user` the Pod's user 65532 | `runAsUser` unset for a runtime without `user`, else that user; exactly the runtime's capabilities added |
| A step's resources | The step's `resources`, else the coordinator's default | Exactly the step's `resources` when the step declares them, else any |
| Service account tokens | The account's token in `claim` alone | The account's token in the first init container alone; a token of the approval's `grantAudience` in step containers alone, read-only |
| ConfigMap volumes | The plan | None but the ConfigMap of the ticket's name; in a projected volume none but `kube-root-ca.crt` and the approval's `grantConfigMap` |
| Read-only claims | The granted volume's copy | None but the approval's `grantVolume` |
| Credentials (Secret volumes, projections of a Secret, a token or a granted ConfigMap, read-only claims, variables from a Secret) | In the containers of the steps that bind | None in the container of a step that binds nothing; none mounted at, below or above a mount of a volume that several containers mount |
| Labels of the Job and the Pod | `yoink-backup.org/run`, `yoink-backup.org/step`, `yoink-backup.org/data-set`, `app.kubernetes.io/name` | Any |

## The approval

The approval is one JSON document that pins a Job and its steps. `procedure-dispatch` reads it from `--approval` and
compares its SHA-256 with `--digest`. The coordinator stores each approval once, as the key `approval.json` of the
immutable Secret `<Job name>-approval` of the journal namespace, releases with the stored bytes and deletes the Secret
once the run ended. A field the tables do not list is refused.

| Field | Type | Holds |
| --- | --- | --- |
| `version` | Integer | 1 |
| `cluster` | String | The installation's name |
| `subjectUID` | String | The UID of the binding source: the catalog's `subjectUID`; for prepare steps the UID of the store as the coordinator found it |
| `job` | A `batch/v1` Job | The suspended Job as the API server admitted it, with its UID and defaulted spec |
| `journal` | String | The journal namespace |
| `ticket` | String | The ticket's name |
| `steps` | List of 1 to 32 steps | The Job's frozen steps, in order |
| `stepDigest` | String | The group digest of `steps`, which the ticket and the claim name |
| `expiresAt` | RFC 3339 time | When the approval expires. The coordinator gives 10 minutes from the approval |
| `captureInputs` | Map of input name to `{uid, resourceVersion}`, optional | For a capture: the catalog's `captureInputs`. No other phase has any |
| `identity` | `{cluster, namespace, apiVersion, kind, name}`, optional | For a prepare, restore, verify, into or recover step: the identity of the data set whose point the steps restore, the store the catalog's DataSet protects. A capture has none |
| `grantSecret` | Pinned object, optional | The Job's own copy of the granted Secret keys and secret files |
| `grantConfigMap` | Pinned object, optional | The Job's own copy of the granted ConfigMap files |
| `grantVolume` | Pinned object, optional | The Job's own claim with the copy of the granted volume |
| `grantAudience` | String, optional | The audience of the one projected token the step containers mount |
| `restoreRequest` | A stored Restore, optional | The Restore of a request-bound approval: its `apiVersion`, `kind`, `metadata` (`namespace`, `name`, `uid`) and `spec` (`mode`, `dataSetRef.name`, `recoveryPointRef.id`, `authorization`). The coordinator's approvals have none |

| Field of a step | Type | Holds |
| --- | --- | --- |
| `container` | String | The name of the init container that runs the step: a DNS label other than `claim`, `install` and `done`, once per approval |
| `step` | String | The launch document's exact bytes in standard base64 |
| `stepDigest` | String | The launch document's digest |

| Field of a pinned object | Type | Holds |
| --- | --- | --- |
| `name` | String | The object's name in the Job's namespace |
| `uid` | String | Its UID |
| `resourceVersion` | String | Its resource version. The dispatcher does not compare a claim's |

The group digest is `sha256:` followed by the hexadecimal SHA-256 of the line `yoink-step-group`, a newline and the
steps' digests in order, joined by newlines.

The dispatcher refuses an approval with these messages, before it reads the cluster:

| Message | Refused when |
| --- | --- |
| `dispatch approval differs from its pin or exceeds size limit` | The file exceeds 2 MiB, or `--digest` is not its SHA-256 |
| `trailing dispatch approval data` | Bytes follow the JSON document |
| `dispatch approval belongs to another cluster` | `cluster` is not `--cluster` |
| `an approval names between 1 and 32 steps` | `steps` is empty or longer |
| `invalid step container "<name>"` | A step's `container` is no DNS label, is `claim`, `install` or `done`, or is named twice |
| `the approval's digest is not its steps'` | `stepDigest` is not the group digest of `steps` |
| `an approval's steps share one phase, data set, run and grant` | The steps differ in phase, DataSet, `recoveryPointID` or `runID`, or two steps bind different bindings or grants |
| `step differs from the original Restore registration or action` | A step of a request-bound approval is no restore or verify step, or differs from `restoreRequest` in namespace, DataSet, point, cluster, DataSet UID or generation, or subject UID |
| `only capture approvals bind live inputs, and only capture, prepare and into approvals a granted Secret` | Another phase than `capture` has `captureInputs`, or a restore, verify or extra step has `grantSecret` |
| `a Restore's step's approval names its point's data set identity, and only one` | A prepare, restore, verify, into or recover step has no `identity`, or another step has one |
| `expected an admitted suspended Job and a one-use step approval` | `version` is not 1, `cluster`, `subjectUID` or `expiresAt` is missing, a step is not of version 2, `job` is no `batch/v1` Job with a UID and valid names, is being deleted, is not suspended or already carries the annotation `yoink-backup.org/dispatch-approval`, or `journal`, `ticket` or `stepDigest` is malformed |
| `expected an isolated native step with a claim init container and a Job deadline` | The Pod's `restartPolicy`, `automountServiceAccountToken` or `serviceAccountName`, its one container, its init containers or the Job's deadline are not as [the step Job](#the-step-job) lists them |
| `only capture and prepare steps are granted a token` | A restore, verify or extra step has `grantAudience` |
| `only the claim init container may mount a service account token, and the step containers their granted one` | Another container than the first init container mounts the account's token, or another than a step container mounts the granted one, or a step container mounts the granted one writable |
| `a step mounts no ConfigMap but its plan`, `a step mounts no ConfigMap but its granted files' copy`, `a step mounts no claim read-only but its granted volume's copy` | The Pod mounts another ConfigMap or another read-only claim |
| `the container <name> mounts the credential <volume> at <path>, beside the shared directory <directory>` | A credential is mounted at, below or above a mount of a volume that several containers mount |
| `the claim must claim the approved steps` | The first init container does not run `procedure-claim` with the approval's `journal`, `ticket` and `stepDigest`, or has a restart policy |
| `the Pod ends with the platform's done container alone` | The Pod's container is not named `done`, does not run `procedure-done`, or has a mount or a variable |
| `the program's install follows the claim` | The second init container is not named `install`, runs `procedure-step` or has a restart policy |
| `the Job runs no step <container>` | The Job has no init container left for an approved step |
| `the Job seeds no directory <path> of <container>` | The Job has no init container left for a seeded path |
| `the seed of <container>'s directory <path> must copy it out of the step's image alone` | A seed container's name, command, image, variables or number of mounts are not as the step Job lists them |
| `the seed of <container>'s directory <path> must run as the step's runtime's user`, `the seed of <container>'s directory <path> must add its runtime's capabilities alone` | A seed container's user or capabilities are not the runtime's |
| `the seed container <name> mounts <volume> at <path>` | A seed container mounts something other than `/tools` read-only and, at `/run/yoink/seed`, the volume the step mounts at the seeded path |
| `the step container <container> must run its approved step` | The container's name is not the step's, it has a restart policy, or it does not run `procedure-step --digest` with the step's digest |
| `the step container <container> binds nothing, so it receives no credential` | The container of a step without `bind` mounts a credential or takes a variable from a Secret |
| `the image of <container> differs from the frozen runtime` | The container's image does not end in `@` and the step's `runtime.digest` |
| `the step container <container> must run as its runtime's user`, `the step container <container> must add its runtime's capabilities alone` | The container's user or capabilities are not the runtime's |
| `the resources of <container> differ from the frozen procedure's` | The step declares `resources` and the container's are not exactly those |
| `the Job runs an init container that no approved step declares` | An init container follows the last approved step's |
| `dispatch requires digest-pinned container images` | An image of the Pod is not pinned by a `sha256:` digest |
| `--follow requires a stored Restore` | `--follow` is given for an approval without `restoreRequest` |
| `request dispatch needs --history, --receipt and --history-key` | An approval with `restoreRequest` is given without all three |
| `request dispatch requires a stored Restore in the pinned approval` | One of the three is given for an approval without `restoreRequest` |
| `verify requested point: <reason>` | `restoreRequest` is no valid stored Restore, the signed history does not verify or belongs to another DataSet registration, or the history does not hold the point |

## The ticket and its claim

The ticket is one `coordination.k8s.io/v1` Lease of the journal namespace, named by the approval's `ticket`. The
dispatcher creates it without a holder and without an acquisition time, with the label `yoink-backup.org/run` of a
Job that has one, and with these annotations:

| Annotation | Holds |
| --- | --- |
| `yoink-backup.org/dispatch-approval` | The approval's digest |
| `yoink-backup.org/step-digest` | The approval's `stepDigest`, the group digest |
| `yoink-backup.org/job-uid` | The Job's UID |
| `yoink-backup.org/account` | `system:serviceaccount:<Job namespace>:<Job account>` |
| `yoink-backup.org/expires-at` | The approval's `expiresAt`, RFC 3339 in UTC |
| `yoink-backup.org/token-audience` | The approval's `grantAudience`; absent without one |

`procedure-claim` makes four requests with the token of its container: it creates a SelfSubjectReview, reads the
ticket, reads its own Pod and updates the ticket once, with the resource version it read, setting the holder to its
Pod's UID and the acquisition time to now. It never repeats the update. A ticket is claimed once: a second claim fails,
from the same Pod too.

The ticket expires at `expires-at`, or 10 minutes after the Pod's start when that is later.

| Message | Refused when |
| --- | --- |
| `review claimant identity: <reason>` | The SelfSubjectReview fails |
| `claim needs a Pod-bound service account` | The token is no service account's, or names not exactly one Pod name and one Pod UID |
| `read step ticket: <reason>` | The ticket cannot be read |
| `step ticket unavailable or already claimed` | The ticket is being deleted, or has a holder or an acquisition time |
| `ticket does not authorize this account and step` | The ticket's `account` is not the claimant, or its `step-digest` is not `--digest` |
| `read bound Pod: <reason>` | The Pod cannot be read |
| `bound Pod does not belong to the authorized Job` | The Pod's UID is not the token's, the Pod is being deleted, runs as another account, or its controller is not the `batch/v1` Job of the ticket's `job-uid` |
| `step Pod requires restartPolicy Never and explicit token mounts` | The Pod's `restartPolicy` is not `Never`, or its `automountServiceAccountToken` is not an explicit `false` |
| `step Pod exposes a service account projection outside its trusted init containers` | A container other than a plain init container that does not run `procedure-step` mounts the account's token, or the token of `token-audience` is mounted outside the step containers or writable |
| `step ticket has no valid deadline` | `expires-at` does not parse |
| `step ticket expired at <time>` | The ticket has expired |
| `consume step ticket: <reason>` | The update fails |

## The release

The dispatcher (`procedure-dispatch`, and the coordinator in its own process) releases an approval in this order:

1. It reads the live Job and compares its UID and its spec, apart from `suspend`, with the approval's `job`.
2. It reads the ticket and compares the annotations of a ticket that exists with the approval's. When the Job is
   already released with this approval's digest, the release ends here without an error: a retry after a lost answer
   changes nothing.
3. It requires a Job that is suspended, carries no `dispatch-approval` annotation and has no start time and no
   active, failed or succeeded Pod, and an approval that has not expired.
4. It checks the current registration of the steps' DataSet. For a capture, the current DataSet's UID and generation
   and the subject's UID are the approval's and every input has the UID and resource version of `captureInputs`. For
   every other phase, the current DataSet has the approval's `identity`. For a request-bound approval, the Restore of
   `restoreRequest` exists unchanged, is not being deleted and has the phase `Pending`, `Restoring` or none.
5. For a capture, prepare, into or recover step, it holds every Secret reference of the Pod to `grantSecret`. When the
   approval has a `grantSecret`, it reads that Secret and checks its UID and resource version, its immutability, its
   type `Opaque`, its one owner (the Job), its annotations `yoink-backup.org/step-digest`,
   `yoink-backup.org/grant-source-uid`, `yoink-backup.org/grant-ref` and `yoink-backup.org/grant-config-ref`, and its
   keys, which are exactly the keys the Pod selects.
6. It reads `grantConfigMap` (UID, resource version, immutability, the Job as its one owner) and `grantVolume` (UID,
   the Job as its one owner).
7. It creates the ticket, unless the ticket exists.
8. It checks the expiry once more, sets the Job's annotation `yoink-backup.org/dispatch-approval` to the approval's
   digest and `suspend` to `false`, in one update with the resource version it read.

With `--follow`, `procedure-dispatch` then reads the Job every 2 seconds, through temporary API failures, until the
Job completes or fails. It writes one entry named `<phase> step <n>` (for several steps `<phase> steps <n>-<m>`) to
the `status.steps` of the Restore of `restoreRequest`, with the Job's start time, its state and the time of its final
condition, and sets `status.run` to the steps' `runID` and `status.phase` to `Restoring`, or to `Failed` when the Job
failed.

| Message | Refused when |
| --- | --- |
| `current Job no longer matches the authorized Job` | The live Job has another UID, is being deleted or differs in its spec |
| `step ticket is being deleted` | The ticket has a deletion timestamp |
| `step ticket belongs to another approval` | An annotation of the existing ticket is not the approval's |
| `step ticket already consumed` | The existing ticket has a holder or an acquisition time and the Job is not released with this approval |
| `refusing to authorize an already released or previously started Job` | The Job is not suspended, carries a `dispatch-approval` annotation, or has a start time or an active, failed or succeeded Pod |
| `step approval expired`, `step approval expired before Job release` | The time is not before `expiresAt`, at the first check or at the second |
| `check current DataSet registration: <reason>` | The registration check fails; for a capture the reason is `capture approval must identify every registered input`, `missing capture identity for input "<name>"`, `read capture input "<name>": <reason>` or `capture input "<name>" differs from the approved object version` when an input is the cause, and for a request-bound approval `live Restore differs from the approved request` or `restore request is no longer awaiting recovery work` |
| `the current DataSet protects another store than the point's` | For a prepare, restore, verify, into or recover step: the current DataSet is of another cluster or identity than the approval's |
| `current DataSet or subject differs from the step approval` | For a capture step: the current DataSet's cluster, UID or generation or the subject's UID is not the approval's |
| `capture Secret reference requires a pinned grant and explicit required key` | The Pod names a Secret other than `grantSecret`, a key that is no valid key, or an optional reference |
| `capture Secret volume must explicitly select each key` | A Secret volume or projection lists no items |
| `capture cannot import a whole Secret as its environment` | A container takes its environment from a whole Secret |
| `only step containers receive native binding credentials` | A container that does not run `procedure-step` as an init container takes a variable from a Secret |
| `capture binding volume belongs only in a read-only step mount` | Such a container mounts a Secret volume, or a step container mounts one writable |
| `capture Secret volume has no native mount` | No container mounts a Secret volume of the Pod |
| `capture binding requires an exact Secret identity and declared credential consumer` | `grantSecret` lacks its UID, resource version or a valid name, the binding step has no grant, or the Pod selects no key |
| `a prepare binding reads the store it restores into only`, `an into binding, and only one, writes into its target`, `invalid capture binding source` | The binding's `from` does not suit the step's phase |
| `capture grant is mutable, replaced or lacks exclusive Job ownership` | The Secret's UID or resource version is not the pinned one, or the Secret is being deleted, not immutable, not of type `Opaque` or has not exactly one owner |
| `capture grant differs from the frozen step, Job or binding source` | The Secret's owner is not the Job, or one of its four annotations is not the approval's `stepDigest`, the binding source's UID, or the binding's `grantRef` or `configRef` |
| `capture grant must contain exactly the selected keys`, `capture grant lacks a selected key` | The Secret's keys are not exactly the keys the Pod selects |
| `the granted files' copy is mutable, replaced or not the step Job's` | `grantConfigMap` is not the pinned object, is being deleted, not immutable or not the Job's alone |
| `the granted volume's copy is replaced or not the step Job's` | `grantVolume` has another UID, is being deleted or is not the Job's alone |
| `issue step ticket: <reason>` | The ticket cannot be created |
| `released Job outcome: <reason>` | With `--follow`: the reason is `procedure Job failed` for a failed Job, `job is no longer the released attempt` for a Job that was replaced, suspended or released by another approval, `live Restore differs from the approved request` for a changed Restore, and `restore already belongs to another run`, `restore step belongs to another Job`, `restore step already has a terminal result` or `restore is no longer accepting progress` for a Restore whose status contradicts the entry |

The release and the claim make these requests of the API server; [permissions](procedure-runs.md#permissions) names
where each component's requests are declared.

| Request | Object | Made by |
| --- | --- | --- |
| `get`, `update` | The Job, in its namespace | The release |
| `get`, `create` | The ticket, in the journal namespace | The release |
| `get` | `grantSecret`, `grantConfigMap` and `grantVolume`, in the Job's namespace | The release |
| `get` | The DataSet, and the further reads of its registration check; for a capture the metadata of each input object | The release |
| `get` | The Restore of `restoreRequest` | A request-bound release |
| `get`, and `update` of `status` | The Restore of `restoreRequest` | `--follow` |
| `create` | A SelfSubjectReview | The claim |
| `get`, `update` | The ticket | The claim |
| `get` | The claimant's own Pod | The claim |

## A boot and runtime kit bound to a signed set

A signed set ([set attestations](s3-recovery-stores.md#set-attestations)) binds a kit with its field `kitSHA256`: the
`sha256:` digest of the payload of a DSSE envelope with the payload type
`application/vnd.yoink.recovery-kit.v1+json`. For such
a set, `yoink --offline restore-set` takes the kit's flags, and for a set without `kitSHA256` it refuses each of them.
[Restore a coordinated set](../how-to/restore-a-coordinated-set.md) is the how-to guide for `restore-set`.

| Flag | Value |
| --- | --- |
| `--kit <file>` | The kit's signed envelope |
| `--kit-key <PEM>` (repeatable, 1 to 32) | A public key of the execution authority. None of them is one of the `--set-key` keys |
| `--kit-platform <os>/<architecture>` | The kit's `platform`; a kit of another platform is refused |
| `--kit-media <OCI layout>` (repeatable, 1 to 32, tried in order) | A local OCI image layout that holds the kit's files as `blobs/sha256/<hex>` and its runtime images |
| `--kit-archives` | The command writes each runtime as an OCI archive instead of an OCI layout |

The kit's payload is one JSON document:

| Field | Type | Holds |
| --- | --- | --- |
| `version` | Integer | 1 |
| `platform` | String | `linux/amd64` or `linux/arm64` |
| `runtimes` | List of 1 to 64 distinct strings | The `sha256:` manifest digests of the runtime images |
| `files` | List of at most 128 files | Each file's `name` (1 to 127 lower-case letters, digits, `.`, `_` and `-`, starting with a letter or a digit and not ending in `.`), `role`, `size` (1 byte to 16 GiB) and `sha256` (its `sha256:` digest) |

| Role | How many | Written to |
| --- | --- | --- |
| `launcher`, `kernel`, `guest-rootfs`, `guest-executor` | Exactly one file each | `kit/boot` |
| `launcher-library` | Any number | `kit/boot` |
| `host-isolator` | At most one | `kit/isolation` |
| `host-isolator-library` | Any number, and none without a `host-isolator` | `kit/isolation` |

A file's name is unique within its directory. The command writes into its output directory `ready`:

| Path | Holds |
| --- | --- |
| `kit/boot/<name>`, `kit/isolation/<name>` | The kit's files |
| `kit/images/<manifest hex>` | Each runtime as an OCI image layout; with `--kit-archives` a directory with the file `image.tar` |
| `kit/inventory.json` | The kit's signed payload |

For each file and each runtime the command tries the media in order until one yields the signed bytes, and prints a
warning for each medium that fails. It checks the kit and every member of the set before it renames its work
directory to `ready`, so `ready` holds either all of them or does not exist.

| Message | Refused when |
| --- | --- |
| `requested set has no signed recovery kit binding` | A kit flag is given for a set without `kitSHA256` |
| `this set requires the signed recovery kit, independent keys, platform and local media` | The set has `kitSHA256` and `--kit`, `--kit-key`, `--kit-platform` or `--kit-media` is missing, or more than 32 media are given |
| `recovery authorities have overlapping trust keys` | A `--kit-key` is also a `--set-key` |
| `recovery kit differs from the selected set` | The SHA-256 of the kit's payload is not the set's `kitSHA256` |
| `unsupported recovery kit platform, version or contents` | `version` is not 1, `platform` is not `--kit-platform` or neither of the two platforms, or `files` or `runtimes` exceed their limits |
| `unknown recovery kit file role` | A file's `role` is none of the seven |
| `invalid or duplicate recovery kit file` | A file's name, digest or size is invalid, or two files of one directory share a name |
| `host isolation libraries require a host-isolator` | A `host-isolator-library` has no `host-isolator` |
| `expected at most one host-isolator in recovery kit` | The kit has several |
| `expected exactly one <role> in recovery kit` | The kit has none or several of `launcher`, `kernel`, `guest-rootfs` or `guest-executor` |
| `invalid or duplicate kit runtime digest` | A runtime's digest is malformed or listed twice |
| `stage <name>: <reason>`, `stage runtime <digest>: <reason>` | No medium yields the file or the runtime image |
