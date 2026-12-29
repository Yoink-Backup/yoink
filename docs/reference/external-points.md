# External points

## Overview

External points are recovery points someone else makes, such as the snapshots a provider takes of a managed database
on the provider's own schedule. Yoink! lists them, so that a schedule that stops, a snapshot that goes missing and the
points' age show as a backup's do, and Yoink! can restore and test the points as copies at their maker. They are never
a backup of record (see the [security model](../security-model.md#external-points)). This page is for whoever writes a
procedure of External points or an `ExternalPointPolicy`, or reads a policy's or its DataSets' status. The
[hosting contract](../hosting-contract.md#external-points) lists what the hosting provides for external points, and
[observe external points](../how-to/observe-external-points.md) shows how to set them up.

## The list action

A procedure of External points declares how to list them. Its list steps are commands of the provider's own tool in
the provider's own image, and `externalPoints` says where each of a point's fields stands in the tool's JSON, so the
procedure needs no script:

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupProcedure
metadata:
  name: <provider>-database-snapshots
spec:
  points: External                      # no capture: the points are someone else's
  subjectTypes:
    - {apiVersion: stores.example.com/v1, kind: Database}
  runtimeRef: {kind: ClusterBackupRuntime, name: <provider-cli>}   # the provider's own image, by digest
  actions:
    list:                               # each step's standard output becomes a file of /work
      - exec: [<cli>, snapshot, list, "project=$(source.project)", --output, json]
        stdout: {file: /work/snapshots.json}
      - exec: [<cli>, instance, list, "project=$(source.project)", --output, json]
        stdout: {file: /work/instances.json}
  externalPoints:
    points:
      from: snapshots.json              # a list of items, or name the list's place with items
      id: id
      resource: instance_id             # which store a point belongs to
      createdAt: created_at             # RFC 3339
      expiresAt: expires_at
      ready: {path: status, equals: ready}
      sizeBytes: size
      location: region                  # the series' location
    schedule:                           # read, never set
      from: instances.json
      resource: id
      everyHours: backup_schedule.frequency
      retentionDays: backup_schedule.retention
      disabled: backup_schedule.disabled
```

!!! note
    A list step reads only `$(source.<name>)`, the credential's variables and, with
    [`forEach`](#run-a-step-once-per-item), `$(each.…)`. It is given no store, no data and no Secret of a data
    namespace.

## The policy

An `ExternalPointPolicy` says which stores to observe with the procedure:

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ExternalPointPolicy
metadata:
  name: database-snapshots
spec:
  procedureRef: {kind: ClusterBackupProcedure, name: <provider>-database-snapshots}
  pollEvery: 15m
  credentials:
    secretRef: {name: <lister-key>}     # in the namespace for external points; its keys are the steps' environment
    restoreSecretRef: {name: <restore-key>}   # optional: the restore and release steps' credential, short-lived
    restoreMaxAge: 2h                   # how old it may grow before the policy says it looks long-lived
  source:
    project: <project>                  # $(source.project) in the list steps
  subjects:
    - apiVersion: stores.example.com/v1
      kind: Database
      resourceIDFrom: status.instanceId # where the store names its resource at the provider
      resourceIDPattern: '^[a-z0-9-]+/(.+)$'   # optional: the one group is the resource, as the points name it
      notOwnerWhen: {path: spec.observeOnly, equals: "true"}   # a store that only reads another's database
  dataSetName: {suffix: -snapshots}
  tierAnnotation: yoink-backup.org/tier   # optional: the store's annotation that names its tier; a subject may name its own
  resources:                            # optional: stores no Kubernetes object stands for
    - resourceID: <id>                  # as a listed point's resource names it
      dataSet: {namespace: <namespace>, name: <data-set>}   # the External DataSet, by this name
      tier: <tier>                      # optional: as a store's tierAnnotation would name it
```

A policy names `subjects`, `resources` or both. Enrollment registers one External DataSet per resource at the provider:

| Property | A subject's store | An entry of `resources` |
| --- | --- | --- |
| What it is | A Kubernetes object that names its resource at `resourceIDFrom` | A store that no Kubernetes object stands for, such as a database another tool manages, whose ID that tool reports |
| DataSet | `<store><suffix>` in the store's namespace, as the store's child | The name and namespace the entry gives; no store kind is read |
| Marks | The label `yoink-backup.org/external-point-policy` and the annotation `yoink-backup.org/external-resource`, which enrollment keeps at the resource the store names | The same label and annotation, and the annotation `yoink-backup.org/external-point-resource: "true"` |
| Deleted | Never by enrollment | By enrollment, when the policy no longer names the resource |

Rules for subjects:

- **`resourceIDPattern`** is an RE2 with exactly one capture group: the group's match within the value at
  `resourceIDFrom` is the resource, for a store that names it with more than the points do (such as `<region>/<id>`).
  A value the pattern does not match names no resource yet. A pattern that does not compile or has other than one
  group fails the policy.
- A store that names no resource yet gets its DataSet once it does.
- A store marked by `notOwnerWhen` gets no DataSet.
- Of two stores that own the same resource, the first by name gets the DataSet.

Rules for entries of `resources`:

- No two entries of a policy name the same DataSet.
- An entry that names the DataSet of a subject's store gets no DataSet: that DataSet keeps its one owner, and the
  policy's condition `ResourceConflict` reports the conflict until the two DataSet names differ.
- A point of an entry's DataSet restores like a point of a store's DataSet, except that the requester needs the right
  to update the DataSet in place of the right to update the store (a restore test needs neither). There is no
  store to bind, so a verify step reads the copy with a [run secret](#run-secrets) rather than `bind: store`.

## How a listing runs

The coordinator runs one Job per policy and poll in the namespace for external points (`--external-points-namespace`,
the chart's `externalPoints.namespace`):

1. Each list step runs in its runtime's image by digest, started by the platform's program, with the policy's
   credential as its environment.
2. A list step may declare `failures` as [a procedure step does](procedure-runs.md#why-a-step-failed). A run that
   fails with a declared transient class (`SourceUnreachable`, `SourceBusy`) runs again after 10, 30, 60 and 90
   seconds, for a step with [`forEach`](#run-a-step-once-per-item) only the failed item's run; a step that still
   fails ends the Job and writes its declared class into its container's termination message.
3. The last container holds no credential. It maps the files to points and prints the listing, which the coordinator
   reads from its log.
4. The coordinator writes each DataSet's `status.external` and the policy's status. The whole listing is one
   ConfigMap per policy in the journal, rewritten only when its points change.

A Job stays for an hour after it ended, with its steps' logs.

| Listed | What happens |
| --- | --- |
| A point that is not ready | It does not count: only ready points do |
| A point whose resource path is missing or empty, such as a snapshot its maker keeps of a store it deleted | It belongs to no store: the listing skips it and counts it in the policy's `status.unattributedPoints`, and the coordinator logs the count once per listing |
| A point that names a resource but lacks its ID or its creation time | The listing fails |
| A listing that fails | It never counts as an empty listing: the DataSets keep what the last successful listing showed, and `listError` says why |
| A point an earlier listing held that this one lacks before its expiry | It counts as removed early once the next listing lacks it too, before its expiry; one the next listing holds again counts as none. A maker's listing in pages can skip a point while the maker deletes another one on an earlier page |

## Status and metrics

| Where | Fields |
| --- | --- |
| Each DataSet's `status.external` | `resource` (`id`, `location`), `points`, `newest`, `oldest`, `storedBytes`, `schedule` (`every`, `retention`, `disabled`), `removedEarly`, `lastListed`, `listError` |
| The policy's status | `lastListed`, `points`, `unattributedPoints`, `listError` |

The reader serves the two measures of the table's first row for each listed DataSet, so the alert that judges
every data set's age judges the listed DataSets too. The chart's rules alert on `yoink_external_list_up`,
`yoink_external_points_removed_early_total` and `yoink_external_schedule_disabled`
([alerts](alerts.md)).

| Measure | Says |
| --- | --- |
| `yoink_newest_timestamp_seconds`, `yoink_interval_seconds` | The newest point's time and the provider's schedule, with `dataset` `<namespace>/<name>` and `location` the points' location |
| `yoink_external_list_up{source}` | 0 while the policy's listing fails |
| `yoink_external_list_timestamp_seconds{source}` | When the last listing succeeded |
| `yoink_external_points_unattributed{source}` | The listing's points that name no resource |
| `yoink_external_points_removed_early_total{dataset}` | The points that two listings in a row lacked before the time their maker said they expire |
| `yoink_external_schedule_disabled{dataset, location}` | 1 while the points' maker reports its schedule as switched off |
| `yoink_external_dataset_info{dataset, location, source}` | Joins a data set to the policy that lists it |

## Restore, verify and release a copy

A procedure of External points may also declare how to restore a point: as a copy at the points' maker, which the
`verify` steps read and the `release` steps remove again.

![A Restore of an external point lists again, makes a copy, gates and verifies it, then releases it or keeps it private](../figures/external-copy-life.svg)

| Declaration | Needed | For |
| --- | --- | --- |
| `actions.restore`, `verify`, `release` and `inspect` | To make a policy's points restorable; without them the points are observed only | Making, reading and removing the copy, and reading it at its maker right before each restore, close or release step that names it |
| `actions.close` | Optional | Closing the public access of a copy that is kept |
| `externalPoints.copies` | Optional | Finding and watching copies in the list action's output |
| `actions.access` with `externalPoints.copies.access` | Optional | Reading one copy between listings |

```yaml
spec:
  points: External
  actions:
    restore:                            # makes the copy, under the name the platform gives it
      - exec: [<cli>, snapshot, restore, "$(point.id)", "name=$(copy.name)", "size=$(point.outputs.size)", --wait, --output, json]
        stdout: {file: /work/copy.json}
      - exec: [<cli>, instance, get, "$(copy.id)", --output, json]
        stdout: {file: /work/ready.json}                  # the copy as it is now
      - exec: [<cli>, endpoint, delete, "$(copy.outputs.publicEndpoint)"]   # read from ready.json as it stands
      - exec: [<cli>, endpoint, create, "$(copy.id)", "private-network=$(source.network)"]
      - exec: [<cli>, instance, get, "$(copy.id)", --output, json]
        stdout: {file: /work/ready.json}                  # read again: the steps after this one see the new state
    verify:                             # reads the copy with the store's own tool and credential
      - runtimeRef: {kind: ClusterBackupRuntime, name: <store-image>}
        bind: store
        env: {HOST: "$(copy.outputs.host)", PORT: "$(copy.outputs.port)"}
        exec: [<dump-tool>, --file, /dev/null]
    release:                            # removes the copy; safe to run again
      - exec: [<cli>, instance, delete, "$(copy.id)", "region=$(point.location)", --wait]
    inspect:                            # one step: reads the object the copy's ID names, right before each step that acts on it
      - exec: [<cli>, instance, get, "$(copy.id)", --output, json]
        stdout: {file: /work/inspected.json}
    close:                              # optional: closes the public access of a copy that is kept
      - exec: [<cli>, endpoint, delete-public, "$(copy.id)"]
      - exec: [<cli>, instance, get, "$(copy.id)", --output, json]
        stdout: {file: /work/ready.json}                  # the copy's state again, which must show it private
  externalPoints:
    points:
      outputs: {size: node_type}        # further values of a point, $(point.outputs.<name>)
    copy:
      from: copy.json                   # the file the step that makes the copy writes
      id: id                            # $(copy.id) in the steps after it
      name: name                        # must report $(copy.name) back
      state:
        from: ready.json                # what a later step read of the finished copy
        outputs: {host: endpoints.0.ip, port: endpoints.0.port, publicEndpoint: endpoints.0.id}
        public: {items: endpoints, path: private_network, absent: true}   # an endpoint without a private network is public
      inspect:                          # where the inspect step's file names the object it read
        from: inspected.json
        id: id                          # must be the copy's ID
        name: name                      # must be $(copy.name)
    copies:                             # optional: where the list action's output shows copies
      from: instances.json              # a file a list step writes
      id: id
      name: name                        # only names that start with yoink-copy- are read
      public: {items: endpoints, path: private_network, absent: true}
    verifyBinding: {grantRef: <store-reader>, configRef: <store-env>}
    runSecrets: [<name>]                # optional: fresh random values per Restore, $(run.<name>)
```

### What each action runs with and reads

| Action | Runs with | Reads |
| --- | --- | --- |
| `restore` | The policy's restore credential (`credentials.restoreSecretRef`) | `$(point.id)`, `$(point.location)`, `$(point.outputs.<name>)`, `$(resource.id)`, `$(copy.name)`, `$(source.<name>)`; after the step that writes the copy's file, `$(copy.id)`; and after a step that writes the file of `copy.state`, `$(copy.outputs.<name>)` as that file stands right before the step; `$(run.<name>)` |
| `verify` | No credential of the points' maker; a step with `bind: store` gets the store's own, through `verifyBinding` | `$(copy.id)`, `$(copy.name)`, `$(copy.outputs.<name>)`, `$(source.<name>)`, `$(run.<name>)` |
| `release` | The policy's restore credential | `$(copy.id)`, `$(copy.name)`, `$(copy.outputs.<name>)`, `$(point.location)`, `$(source.<name>)` |
| `close` | The policy's restore credential | What a release step reads, and `$(run.<name>)` |
| `inspect` | The policy's restore credential | `$(copy.id)`, `$(copy.name)`, `$(point.location)`, `$(source.<name>)` |

Like list steps, these steps are commands of the tool's own image:

- **Fields.** `exec`, `env`, `resources`, `runtimeRef`, `writablePaths` and, for restore, verify, close and inspect,
  `stdout.file`.
- **Runtime files.** A step whose runtime declares `files` has them read-only at the runtime's `files.mountPath`,
  from a ConfigMap of the Job's name that the Job owns, as a step of Sealed points does. The deployment check refuses
  a step that runs a file under that path the runtime does not hold.
- **Paths.** A path in `externalPoints` may name an item of a list by its position (`endpoints.0.ip`).
- **Files of `/work`.** A step's file is never replaced, except the file of `copy.state` by a later restore or close
  step, so that the steps after that step read the copy as it is then. `copy.from` and `copy.state.from` may name the
  same file; that file is then written once, and a procedure that reads the copy again needs a state file of its own.

### How a release names only this run's copy

The release deletes at the points' maker with a credential that could delete a live store, so the copy's ID reaches
it one way only:

- **The platform names the copy.** `$(copy.name)` starts with `yoink-copy-` and ends with the Restore's UID. The
  step that makes the copy must report that name back at `copy.name`; an output under any other name, or without an
  ID, is no copy and fails the restore.
- **A release names only that copy.** Its steps get `$(copy.id)` from the same run's restore report and nothing else
  that names an object: `$(point.id)` and `$(resource.id)` are not theirs, and a step that still names a value it was
  not given never starts its tool. The step's own program refuses to start without the copy's ID and prefixed name.
  A close step is held to the same.
- **The copy is inspected before each step that acts on it at its maker.** Right before each release and close step,
  and each restore step that names `$(copy.id)` or `$(copy.outputs.<name>)`, the inspect step runs (container
  `inspect-<n>` before step `<n>`). The inspect step reads the object the copy's ID names at the points' maker into
  the file of `copy.inspect`. The next step's own program starts its tool only when that file shows the copy's ID at
  `inspect.id` and this run's `$(copy.name)` at `inspect.name`, and each inspect serves one step. Otherwise the step
  fails without calling its tool: a restore step as a failed restore step, whose copy is still reported and
  released, a release or close step as a failed attempt. So even an ID that resolves to another object never reaches
  a call that changes that object.
- **A step names only what its file holds.** A restore step that names `$(copy.outputs.<name>)` before a step wrote
  that output into the file of `copy.state` fails without calling its tool.
- **A failed restore still reports.** A restore step that fails keeps the later ones from running, and the Job's last
  container reports the copy made so far, so the copy is released.

!!! warning
    A release step may run again after it succeeded, so its command must not fail for a copy that is already gone, as
    with the tool's own "ignore missing" option.

### Run secrets

`externalPoints.runSecrets` names values that exist only for one Restore. A run secret serves where the copy needs a
credential the live store must not hand out: a restore step sets a one-off password on the copy's admin user, and the
verify step connects to the copy with it, so verifying needs no credential of the live store.

| Of a run secret | |
| --- | --- |
| Value | Fresh and random per name: 32 characters of letters, digits and `-_.~`, with at least one of each |
| Minted | By the coordinator, before the Restore's restore steps |
| Kept in | The Secret `yoink-run-<the Restore's UID, 12 hex digits>` of the namespace for external points, labelled `yoink-backup.org/component: external-run-secrets` and `yoink-backup.org/run: <uid>` |
| Given to | A restore, verify or close step that names `$(run.<name>)` in its environment. List, inspect and release steps never get one |
| Deleted | When the Restore ends, after its release or close. The coordinator deletes a leftover one of a Restore that ended or was deleted on its next pass |

How the value stays out of sight:

- The step gets it as a variable of its container from that Secret (`valueFrom.secretKeyRef`), and the step's own
  program fills it into the tool's environment. The plan in the Job holds only the placeholder, the Pod's spec only
  the Secret's key, and the tool does not inherit the variable.
- A step must not name one in an argument, since the system's process list and a crash's dump show arguments. The
  coordinator refuses such a procedure before any Job, naming the step and the secret, and the step's program never
  starts a tool with one in an argument.
- The step's program replaces every value with `[redacted]` in the tool's output and standard error and in its own
  messages, so no Restore status, record, journal entry, event, step message or kept log holds one as written.

!!! note
    A value that a tool writes in another form, such as encoded or split, is not redacted. A tool that takes a
    password only as an argument cannot be given a run secret; a client of the tool's API that reads the password
    from the environment can.

### Private, restricted and public copies

After each step the copy is in one of three states:

| State | When | Effect |
| --- | --- | --- |
| Private | `state.public` does not hold | Passes to verify; may be kept |
| Restricted | `state.public` holds and every rule of the copy's access list lies within the policy's allowed addresses | Reachable from outside, but only from named addresses. Passes to verify and does not count as exposed. A copy that is kept (`beside`) must still be private, so a restricted one is closed or released, and the Restore says so |
| Public | Otherwise, also for an access list that is missing, empty or unreadable | Verify does not start, unless the procedure sets `externalPoints.allowPublicVerify: true` (for a maker whose copies are never public, or a procedure that accepts a public copy) |

The copy counts as reachable publicly from the start of its restore steps until a restore step's output shows that
`state.public` does not hold.

**The public condition.** A condition (`{items, path, equals}`) holds when any item has a value at `path`, equal to
`equals` when set; with `absent: true` it holds when an item has none there.

!!! warning
    The safe public condition says what a private endpoint has, with `absent: true`, rather than what a public one
    has. A provider CLI may omit an empty object from its JSON, such as a public endpoint's `load_balancer: {}`: a
    public condition on that field then never holds and every copy counts as private. With `absent: true`, a field a
    tool leaves out, or an endpoint in a shape the procedure does not describe, makes the copy count as public.

**The allowed addresses.** The policy names them, and the procedure says where the copy's access list stands:

```yaml
spec:
  copyAccess:                           # in the ExternalPointPolicy
    allowedAddresses: [192.0.2.0/24]
---
  externalPoints:                       # in the procedure
    copy:
      state:
        from: ready.json
        public: {items: endpoints, path: private_network, absent: true}
        restricted: {from: acl.json, address: ip}           # a restore step: <cli> acl set $(copy.allowedAddresses) ...
        fileOutputs: {ca: {from: cert.json, path: content}}
  actions:
    verify:
      - files: {/tmp/ca.pem: "$(copy.outputs.ca)"}
        exec: [<dump-tool>, "sslrootcert=/tmp/ca.pem"]
```

| Field | Meaning |
| --- | --- |
| `copyAccess.allowedAddresses` | CIDRs of at most a /24 of IPv4 or a /56 of IPv6, never every address |
| `copy.state.restricted: {from, items, address}` | A file of its own or the state's, the list in it (its top level when `items` is unset), and each rule's address or CIDR |
| `$(copy.allowedAddresses)` | Read by the restore and close steps. An argument that is exactly that becomes one argument per address, as a tool that takes a list of positional arguments needs; anywhere else, such as in `env`, the addresses are joined by commas |
| `copy.state.fileOutputs: {<name>: {from, path}}` | Further values of the copy from files of their own, such as its certificate, read like `outputs` |
| A step's `files` | For a restore or verify step that needs a value as a file: a path under `/tmp` or `/work` and its content. The step's program writes the file before the tool starts. A file holds values of the copy alone, never `$(run.<name>)` or `$(each.…)`, and a restore step that names the copy in a file runs right after an inspect, like one that names it in its arguments |

**Exposure.** A copy is exposed while a step's state shows it admitting addresses beyond the policy's allowed ones
(any address, without `copyAccess.allowedAddresses`): from the end of the step whose state first shows it exposed to
the end of the step whose state shows it restricted or private, or to its close or release. The Restore's
`exposedSeconds` is the sum of these stretches. `yoink_external_copy_exposed_seconds{dataset}` is how long the data
set's oldest copy has been exposed; it is 0 while no state showed a copy public, such as while the copy is provisioned
without an endpoint, and once the copy is released. An alert on this measure enforces a short exposure limit.

**A copy is never kept while it is reachable publicly.** When a restore that keeps its copy (`beside`) ends, however
it ends, and its copy is not shown private, the coordinator runs the `close` steps once. One of them writes the file
of `copy.state` again; the copy stays only if that file then shows that `state.public` does not hold. Without a
close action, after close steps that fail, or when the copy is still shown public, the copy is released like a restore
test's, and the Restore fails (`TargetNotIsolated`) unless it had failed already.

### Run a step once per item

A restore, close or list step may run once per item of a list that an earlier step of the same action wrote, for a
tool without a shell that takes one item per call:

```yaml
    restore:
      - exec: [<cli>, database, list, "instance-id=$(copy.id)", --output, json]
        stdout: {file: /work/dbs.json}
      - forEach: {from: dbs.json, as: db, where: {path: name, notEquals: <system-database>}}
        exec: [<cli>, privilege, set, "instance-id=$(copy.id)", "database-name=$(each.db.name)", user-name=<verifier>, permission=readonly]
```

| `forEach` field | Meaning |
| --- | --- |
| `from`, `items` | The file and the list in it (its top level when `items` is unset) |
| `as` | The name the step reads an item by: `$(each.<as>.<path>)` in its arguments and environment |
| `where` | Optional: which items count, as `{path, equals}`, `{path, notEquals}` or `{path, prefix}`. A boolean or number reads as its JSON text (`equals: "false"`) |
| `whereAll` | A list of further conditions of that form, each of which an item must meet as well |
| `key` | List steps only: the step's file maps each item's value at `key` to what the tool printed for it, and is `{}` for no item |

- For an empty list the tool does not run, and the first call that fails ends the step.
- An item that lacks a field the step names fails the step before any call.
- All calls share the step's own time.
- A restore or close step with `forEach` writes no file, and only such a step names `$(each.…)`.

A list step with `forEach` runs, for example, once per listed copy, for a tool that shows one access list per call:

```yaml
  actions:
    list:
      - exec: [<cli>, instance, list, --output, json]
        stdout: {file: /work/instances.json}
      - forEach: {from: instances.json, as: copy, key: id, where: {path: name, prefix: yoink-copy-}}
        exec: [<cli>, acl, list, "instance-id=$(each.copy.id)", --output, json]
        stdout: {file: /work/acls.json}
  externalPoints:
    copies:
      from: instances.json
      id: id
      name: name
      public: {items: endpoints, path: private_network, absent: true}
      restricted: {from: acls.json, address: ip}
```

### Watch the copies in the listing

`externalPoints.copies` says where a file of the list action shows the copies that restores made. The coordinator
uses it to find a copy whose restore steps ended without reporting it, such as the copy of a restore Job that was
ended at its deadline, and to watch every copy that is not dealt with, independently of what its steps report.

| Field of `copies` | Meaning |
| --- | --- |
| `from`, `items`, `id`, `name` | As for the points. The platform reads only items whose name starts with `yoink-copy-` |
| `public` | The condition that holds while a copy is reachable publicly; without it every listed copy counts as public |
| `restricted: {from, items, address}` | A file that maps each copy's ID to its access list; `items` and `address` within that list as for `copy.state.restricted`. A listed copy that is public and whose list does not lie within `copyAccess.allowedAddresses` is exposed. Without `restricted`, every public listed copy is exposed |

!!! warning
    Without `externalPoints.copies` the platform cannot find a copy that its restore steps did not report. The
    DataSet's condition `ExternalCopyUnreleased` then stays True until a person looks for the copy's name at the
    points' maker, removes the copy there and confirms it gone (see
    [copies that are not dealt with](#copies-that-are-not-dealt-with)). `externalPoints.copies` belongs in every
    procedure whose maker's listing can show copies.

While a copy of one of the policy's DataSets is not dealt with, from the start of its restore steps until it is gone,
the policy's listing runs every 30 seconds instead of at `pollEvery`, with the list credential.

What the coordinator does with an exposure the listing shows:

1. It records in the ledger since when the listing has shown a copy exposed (`observedExposedSince`) and for how long
   the listing did in stretches that ended (`observedExposedSeconds`).
2. `yoink_external_copy_exposed_seconds` counts from the older of `observedExposedSince` and the start the steps'
   own states showed. `yoink_external_copy_exposed_since_timestamp_seconds` is that older start as a Unix time. The
   chart's alert `YoinkExternalCopyExposed` computes the age from it (`time() - … > 60`), so the alert also fires
   between the coordinator's passes.
3. Before it judges, the coordinator records every list Job that ended. A listing that ended since the last pass and
   shows the copy restricted, private or gone ends the stretch first; a list Job that ended without a listing leaves
   the stretch open.
4. Once the listing has shown a copy exposed for longer than `copyAccess.releaseExposedAfter` (default `1m`), the
   coordinator ends the restore: it deletes the Restore's running restore, verify or close Job, fails the Restore
   (`TargetNotIsolated`), takes the copy's ID from the listing where no report named it yet, and starts the release
   at once, also for a `beside`.
5. The Restore's `exposedSeconds` then adds the listing's stretch from its start, or from `copy.exposedUntil` (when
   the steps' newest stretch ended) where that is later, so the time both saw counts once.

### Read one copy between listings

Between listings the coordinator reads single copies, where the procedure declares an `access` action and
`externalPoints.copies.access: {from, id, name, public, restricted}`.

| Of the access action | |
| --- | --- |
| Steps | Read the copy by `$(copy.id)` with the policy's list credential, in the platform's namespace for external points. They may name `$(copy.name)` and the policy's `$(source.<name>)`, never a run secret or the point |
| When | Every 10 seconds, one reading at a time, while the copy's stretch is open or its newest reading was unknown |
| A known reading | Counts only when the object in `from` has the copy's ID and name. One that shows the copy restricted or private ends the stretch at the end of its Job |
| An unknown reading | A reading that fails, or shows another object. It counts as exposed |
| An exposed or unknown reading | Opens a stretch if none is open; the limit stays `releaseExposedAfter` |

The coordinator records every ended reading before it judges, as it does the listings.

A restore step with `restricts: true` is the step whose output first shows the copy restricted: it writes the file
that `copy.state.restricted` reads, such as the step that reads the access list right after the step that sets it. A
`hold-<n>` container follows the step, names the copy and holds the restore for 30 seconds. During the hold the
coordinator reads the copy at once with the access action, while the copy is stable at its maker, and the restore
goes on after the hold whatever that reading shows. The coordinator looks for holds every 2 seconds, in addition to
its passes, so a pass that takes longer than the hold does not miss the hold. The steps count the copy exposed until
a step's file shows it restricted, so a hold before that step would count as exposure.

Admission refuses:

- `restricts` without an `access` action;
- `restricts` on a step that does not write the file that `copy.state.restricted` reads;
- an `access` action without `copies.access`.

### Request a Restore

A `Restore` of an External DataSet names the point by the ID its maker gave it and runs as a restore test (mode
`drill`) or beside the store:

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: Restore
metadata: {namespace: <namespace>, generateName: <store>-snapshots-}
spec:
  dataSetRef: {name: <store>-snapshots}
  mode: drill                           # or beside; never into
  recoveryPointRef: {id: <point id>}    # as the listing names it
  reason: "Check the snapshot from before the upgrade"
```

Admission asks what it asks of every Restore: for a `beside`, the right to update the store (the DataSet, for the
DataSet of an entry of `resources`), and for a `drill` only the right to create Restores. It refuses a Restore of a
data set whose policy names no restore credential or whose procedure declares no restore action: that data set's
points are observed only.

### What the coordinator does

The coordinator runs each action as a Job in the namespace for external points:

1. **List again.** The list action, with the list credential. The point must stand in this listing as a ready point
   of the DataSet's own resource; a stale listing is never restored from. A list Job that fails fails the step
   `list` with the declared class its failed step wrote into its termination message, else `ToolFailed`, so a change
   test whose list step stayed `SourceBusy` is tried once more.
2. **Restore.** The restore steps, with the restore credential. The Restore fails before this Job when the
   credential's Secret is missing or has not changed for longer than `restoreMaxAge`, so nothing is made with a
   credential that looks long-lived.
3. **Gate.** A copy that is neither shown private nor restricted fails the Restore before verify, unless the
   procedure sets `allowPublicVerify`.
4. **Verify.** The verify steps, without any credential of the points' maker. For a step with `bind: store` the
   coordinator copies exactly those keys of the store's Secret that the grant gives into the namespace for external
   points, as a Secret the verify Job owns, and the format names the variables.
5. **Find.** Only when the restore steps ended without reporting a copy (the Job was ended, its Pod is gone, or its
   steps failed before they named one) and the procedure declares `externalPoints.copies`: the list action again,
   every 10 minutes, until the listing holds a copy under this Restore's name. That copy passes the release's guard
   and is then closed or released like a reported one. A listing started at least an hour after the restore steps
   ended that holds no such copy shows that none was made.
6. **Close or release.**
    - A restore test's copy is always released, also after a failure or a stop: one Job per attempt, a new one every
      minute while the copy is not shown private and every 10 minutes otherwise, until one succeeds.
    - Every attempt inspects the copy first, so an attempt whose inspect cannot show this run's copy fails without
      calling the tool.
    - Where the procedure declares `externalPoints.copies`, a failed attempt is followed by a listing (Job
      `x-gone-<attempt>`): when that listing holds no copy of the copy's name, the copy counts as gone at its maker,
      such as one a person deleted there, and is released.
    - A beside keeps its copy for the person, and the outcome names the copy, unless the copy is not shown private:
      then the copy is [closed or released](#private-restricted-and-public-copies).

!!! warning
    A copy whose ID the platform does not know is never released by guesswork. When a restore Job ends without its
    report (its node was lost, say), or reports something that is not this run's copy, the Restore fails, its
    `status.external.unreleased` names the copy a person must look for at the points' maker
    (`yoink-copy-<restore>`), and the DataSet's condition `ExternalCopyUnreleased` stays True until a person
    [confirms the copy gone](#copies-that-are-not-dealt-with).

The record says `isolation: provider`, since the platform's isolation check cannot run inside a copy its maker
hosts, and the outcome says that an external point has no capture to compare the copy with: verify shows that the
copy is readable, not that it equals something sealed. Like every restore's record, this record is in the journal,
which the coordinator writes with its own role, so the record needs no grant from the broker.

### Copies that are not dealt with

From the start of its restore steps a copy counts as reachable publicly, until a step shows it private, it is
released, or it is known that none was made. The DataSet's `status.external.openCopies` lists every copy that is
reachable publicly, not released where a release was due, or left by a Restore that was deleted before it ended.
The list comes from a ledger of copies in the journal, so deleting a Restore never removes a copy from the list. A
copy leaves the list when:

- a release removed it or a close showed it private;
- a search found that it was never made;
- a person confirms that it is gone.

| Of a confirmation | |
| --- | --- |
| The copy's name at the points' maker | `yoink-copy-<the Restore's UID, 12 hex digits>` |
| Where a person confirms | The DataSet's annotation `yoink-backup.org/external-copies-gone`: the copies' names, separated by commas or spaces |
| What the coordinator does | It records the confirmation in the journal (`confirmedGone`); the annotation is not needed after that |
| Meant for | A copy the platform cannot release itself: one its restore steps did not report where the procedure declares no `externalPoints.copies`, or one of a Restore that was deleted while it ran |
| Refused | A copy whose Restore still runs cannot be confirmed |

[Observe external points](../how-to/observe-external-points.md#if-it-fails) gives the steps.

### What is recorded

| Where | What it records |
| --- | --- |
| The Restore's `status.external` | `point` (`id`, `created`, `location`), `copyName`, `copy` (`id`, `name`, `outputs`, `public`, `restricted`, `created`, `privateSince`, `shownPublic`, `exposedSeconds`), `exposedSeconds` (how long the copy was exposed, all stretches summed), `isolation: provider`, `credentialAgeSeconds`, `publicSince` (since when the copy counts as reachable publicly), `closed`, `exposedRelease` (when the coordinator ended the restore for an exposure its listing saw), `findAttempts`, `findTried`, `released`, `releaseAttempts`, `releaseTried` and `unreleased` (why a copy may still exist) |
| The journal and the DataSet's `status.restores` | The [restore's record](procedure-runs.md#restore-records), which outlives the Restore, with the whole `status.external`; the DataSet's status shows `copy`, `exposedSeconds`, `released` and `unreleased` of it, which the console lists on the data set's page under **Restores of these points** |
| The Restore's steps | `list`, `restore`, `verify`, `find`, `close` and `release`, each with its state and message; the Jobs stay for an hour with their steps' logs |
| The journal's ledger of copies and the DataSet's `status.external.openCopies` | The copies that are not dealt with (`copyName`, `id`, `restore`, `uid`, `finished`, `publicSince`, `exposedSince`, `restricted`, `unreleased`, and the listing's `observed`, `observedID`, `observedExposedSince`, `observedExposedSeconds`), from the start of the restore steps and also of Restores that are deleted: one ConfigMap per data set (`yoink-external-copies-<digest of namespace/name>`, annotated `yoink-backup.org/data-set`, key `copies.json.gz`), which also keeps `confirmedGone` for a copy a person confirmed gone. The console lists them on the data set's page under **Copies that are not dealt with** |

| Condition | True or False while | Measures |
| --- | --- | --- |
| The DataSet's `ExternalCopyUnreleased` | True while a copy may still exist that should be gone: a release was due and did not succeed, the copy was not reported, or its Restore was deleted before it ended. It names the Restores | `yoink_external_copies_unreleased{dataset}` counts those copies |
| The DataSet's `ExternalCopyPublic` | True while a copy is not shown private, with the Restores' names and since when | `yoink_external_copies_public{dataset}` counts those copies; `yoink_external_copy_public_seconds{dataset}` is how long the oldest has counted as public |
| The policy's `RestoreCredentialFresh` | False while the restore credential is missing or older than `restoreMaxAge` | `yoink_external_restore_credential_age_seconds{source}` is its age |

!!! note
    The credential's age counts from the Secret's last change (its creation, or the newest write its metadata
    records). The coordinator reads the Secret's metadata for the age and never uses the Secret's keys.

### Restore tests by tier

A tier declares how often its stores' external points are restore-tested:

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupTier
metadata: {name: <tier>}
spec:
  captureEvery: 6h
  planRef: <plan>
  retentionRef: <retention>
  restoreTests: [{every: 7d, select: [latest], copies: onlineOnly}]   # of the tier's own points
  externalPoints:
    restoreTests:
      # a restore test of the newest listed point, once per slot
      - {every: 7d, select: [latest], copies: onlineOnly}
```

The coordinator creates one restore test per rule, selection and slot and
[chooses its point](procedure-runs.md#which-point-a-restore-test-restores): `latest` is the DataSet's
`status.external.newestPoint`, `oldest` and `random` come from the policy's listing, among the ready points of the
DataSet's store that do not expire within 24 hours. It records the next one in the DataSet's `status.nextRestoreTest`. The tier's `restoreTests` outside `externalPoints`
never apply to external points. A copy that stays comes from a Restore with `mode: beside` and a reason.

| The store | Its external points are tested by |
| --- | --- |
| A Sealed DataSet registers it with a tier | That tier's rules. The tier of a Sealed registration always wins over the annotation |
| No Sealed DataSet registers it, such as a store whose own data the platform does not back up, and it names a tier by annotation | The named tier's rules. The policy's `tierAnnotation` (or a subject's own, which takes precedence) names the store's annotation, such as `yoink-backup.org/tier`. Enrollment copies the annotation's value onto the External DataSet as the annotation `yoink-backup.org/external-tier` and updates the copy when the value changes |
| It has no tier, such as a store opted out on purpose | No rules: its external points stay observed only |
| Its annotation names a tier that no BackupTier declares | No rules: the DataSet's condition `TierKnown` turns False with reason `UnknownTier`, `yoink_external_tier_unknown{namespace, data_set}` is 1 and the chart's `YoinkExternalTierUnknown` warns |
