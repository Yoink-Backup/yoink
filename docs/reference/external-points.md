# External points

## Overview

External points are recovery points someone else makes, such as the snapshots a provider takes of a managed database
on its own schedule. Yoink! lists them, so that a schedule that stops, a snapshot that goes missing and the points'
age are seen like a backup's. They are never a backup of record (see the
[security model](../security-model.md#external-points)).

A procedure of External points declares how to list them. Its steps run the provider's own tool in the provider's own
image, and `externalPoints` says where each of a point's fields stands in the tool's JSON, so no script lies between:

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

An `ExternalPointPolicy` says which stores to observe with it:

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

A policy names `subjects`, `resources` or both. A resource is a store that no Kubernetes object stands for, such as
a database another tool manages, whose ID that tool reports. Enrollment keeps one External DataSet per resource
under the name it gives, with the label and annotations a subject's DataSet carries and the annotation
`yoink-backup.org/external-point-resource: "true"`, and deletes it when the policy no longer names the resource. It
reads no store kind for them. No two resources of a policy name one DataSet. A resource whose DataSet a subject's
store has gets none: the subject's DataSet keeps its one owner, and the policy's condition `ResourceConflict` names
the resource until the two differ. A point of a resource's DataSet restores like a store's, with the right to update
the DataSet in place of the store's, and since there is no store to bind, a verify step reads the copy with a
[run secret](#restore-verify-and-release-a-copy) rather than `bind: store`.

| Part | What it does |
| --- | --- |
| Enrollment | Reads each store the policy selects and registers one External DataSet per resource, `<store><suffix>` in the store's namespace, as the store's child. The DataSet carries the label `yoink-backup.org/external-point-policy` and the annotation `yoink-backup.org/external-resource`, which follows the store. With `resourceIDPattern`, an RE2 with exactly one capture group, the group's match within the value at `resourceIDFrom` is the resource, for a store that names it with more than the points do (such as `<region>/<id>`); a value it does not match names no resource yet, and a pattern that does not compile or has other than one group fails the policy. A store that names no resource yet gets its DataSet once it does; a store marked by `notOwnerWhen` gets none; of two stores that own one resource, the first by name has the DataSet. Enrollment never deletes a DataSet |
| Coordinator | Runs one Job per policy and poll in the namespace for external points (`--external-points-namespace`, the chart's `externalPoints.namespace`): each list step in its runtime's image by digest, started by the platform's program, with the policy's credential as its environment. The last container holds no credential, maps the files to points and prints the listing, which the coordinator reads from its log. A Job stays for an hour after it ended, with its steps' logs |
| Status | Each DataSet's `status.external`: `resource` (`id`, `location`), `points`, `newest`, `oldest`, `storedBytes`, `schedule` (`every`, `retention`, `disabled`), `removedEarly`, `lastListed` and `listError`. Only points that are ready count. The policy's status holds `lastListed`, `points`, `unattributedPoints` and `listError`. The whole listing is one ConfigMap per policy in the journal, rewritten only when its points change |
| Age reader | Serves `yoink_newest_timestamp_seconds` and `yoink_interval_seconds` (the provider's schedule) for each listed DataSet with `dataset` `<namespace>/<name>` and `location` the points' location, so the alert that judges every data set's age judges these too |

A listing that fails is never an empty listing: the DataSets keep what the last one showed, `listError` says why, and
`yoink_external_list_up{source}` (the policy) turns 0. `yoink_external_list_timestamp_seconds{source}` is when the
last listing succeeded, `yoink_external_points_unattributed{source}` counts its points that name no resource, and `yoink_external_points_removed_early_total{dataset}` counts the points that left a
listing before the time their maker said they expire.
`yoink_external_schedule_disabled{dataset, location}` is 1 while the points' maker reports its schedule as switched
off, and `yoink_external_dataset_info{dataset, location, source}` joins a data set to the policy that lists it. The
chart's rules alert on each ([operations](../operations.md)).

A listed point whose resource path is missing or empty, such as a snapshot its maker keeps of a store it deleted,
belongs to no store: the listing skips it and counts it in the policy's `status.unattributedPoints`, and the
coordinator logs the count once per listing. A point that names a resource still fails the listing when it lacks
its ID or its creation time.

!!! note
    A list step reads only `$(source.<name>)` and the credential's variables. It sees no store, no data and no
    Secret of a data namespace, and its runtime's `files` are not mounted.

## Restore, verify and release a copy

A procedure of External points may also declare how to restore a point: as a copy at the points' maker, which the
`verify` steps read and the `release` steps remove again. Declare these three and `inspect`, the step that reads the
copy at its maker right before every step that acts on it, to make a policy's points restorable; without them the
points are observed only. Two optional declarations keep a copy from staying on a public endpoint:
a `close` action, and where the list action shows copies (`externalPoints.copies`).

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

| Action | Runs with | Reads |
| --- | --- | --- |
| `restore` | The policy's restore credential (`credentials.restoreSecretRef`) | `$(point.id)`, `$(point.location)`, `$(point.outputs.<name>)`, `$(resource.id)`, `$(copy.name)`, `$(source.<name>)`; after the step that writes the copy's file, `$(copy.id)`; and after a step that writes the file of `copy.state`, `$(copy.outputs.<name>)` as that file stands right before the step; `$(run.<name>)` |
| `verify` | No credential of the points' maker; a step with `bind: store` gets the store's own, through `verifyBinding` | `$(copy.id)`, `$(copy.name)`, `$(copy.outputs.<name>)`, `$(source.<name>)`, `$(run.<name>)` |
| `release` | The policy's restore credential | `$(copy.id)`, `$(copy.name)`, `$(copy.outputs.<name>)`, `$(point.location)`, `$(source.<name>)` |
| `close` | The policy's restore credential | What a release step reads, and `$(run.<name>)` |
| `inspect` | The policy's restore credential | `$(copy.id)`, `$(copy.name)`, `$(point.location)`, `$(source.<name>)` |

The steps are commands of the tool's own image like list steps: `exec`, `env`, `resources`, `runtimeRef`,
`writablePaths` and, for restore, verify, close and inspect, `stdout.file`. A step whose runtime declares `files` has
them read-only at the runtime's `files.mountPath`, from a ConfigMap of the Job's name that the Job owns, as a step
of Sealed points does; the deployment check refuses a step that runs a file under that path the runtime does not
hold. A path in `externalPoints` may name an item of a list by
its position (`endpoints.0.ip`). A step's file is never replaced, except the file of `copy.state` by a later restore
step, so that the steps after it read the copy as it is then. `copy.from` and `copy.state.from` may name the same
file; it is then written once, and a copy read again needs a state file of its own.

The release deletes at the points' maker with a credential that could delete a live store, so the copy's ID reaches
it one way only:

- **The platform names the copy.** `$(copy.name)` starts with `yoink-copy-` and ends with the Restore's UID. The
  step that makes the copy must report that name back at `copy.name`; an output under any other name, or without an
  ID, is no copy and fails the restore.
- **A release names only that copy.** Its steps get `$(copy.id)` from the same run's restore report and nothing else
  that names an object: `$(point.id)` and `$(resource.id)` are not theirs, and a step that still names a value it was
  not given never starts its tool. The step's own program refuses to start without the copy's ID and prefixed name.
  A close step is held to the same.
- **Every call on the copy is inspected first.** Right before each release and close step, and each restore step
  that names `$(copy.id)` or `$(copy.outputs.<name>)`, the platform runs the inspect step (container `inspect-<n>`
  before step `<n>`). It reads the object the copy's ID names at the points' maker into the file of
  `copy.inspect`. The next step's own program starts its tool only when that file shows the copy's ID at
  `inspect.id` and this run's `$(copy.name)` at `inspect.name`, and each inspect serves one step. Otherwise the step
  fails without calling its tool: a restore step as a failed restore step, whose copy is still reported and
  released, a release or close step as a failed attempt. So even an ID that resolves to another object never reaches
  a call that changes it.
- **A step names only what its file holds.** A restore step that names `$(copy.outputs.<name>)` before a step wrote
  that output into the file of `copy.state` fails without calling its tool.
- **A failed restore still reports.** A restore step that fails keeps the later ones from running, and the Job's last
  container reports the copy made so far, so it is released.

`externalPoints.runSecrets` names values that exist only for one Restore. Before its restore steps, the coordinator
mints one fresh random value per name (32 characters of letters, digits and -_.~, with at least one of each) into a Secret of the namespace for external points,
`yoink-run-<the Restore's UID, 12 hex digits>`, labelled `yoink-backup.org/component: external-run-secrets` and
`yoink-backup.org/run: <uid>`. A restore, verify or close step that names `$(run.<name>)` in its environment gets
the value as a variable of its container from that Secret (`valueFrom.secretKeyRef`), and the step's own program
fills it into the tool's environment: the plan in the Job holds only the placeholder, the Pod's spec only the
Secret's key, and the tool does not inherit the variable. A step never names one in an argument, which the system's
process list and a crash's dump show: the coordinator refuses such a procedure before any Job, naming the step and
the secret, and the step's program never starts a tool with one. List, inspect and release steps never get one. The program replaces every value with `[redacted]` in the tool's output and standard error and
in its own messages, so the values stand in no Restore status, record, journal entry, event, step message or kept
log. The Secret is deleted when the Restore ends, after its release or close, and a leftover one of a Restore that
ended or was deleted goes on the coordinator's next pass.

Use a run secret where the copy needs a credential the live store must not hand out: a restore step sets a one-off
password on the copy's admin user, and the verify step connects to the copy with it, so verifying needs no
credential of the live store.

!!! note
    A tool that writes a value in another form, such as encoded or split, is not redacted. A tool that takes a
    password only as an argument cannot be given a run secret: call its API with a client that reads it from the
    environment instead.

A copy may also be **restricted**: reachable from outside, but only from named addresses. The policy names them
(`copyAccess.allowedAddresses`, CIDRs of at most a /24 of IPv4 or a /56 of IPv6, never every address), and the
procedure says where the copy's access list stands (`copy.state.restricted: {from, items, address}`: a file of its
own or the state's, the list in it, its top level when `items` is unset, and each rule's address or CIDR). After each
step the copy is private when `state.public` does not hold, restricted when it holds and every rule lies within the
allowed addresses, and public otherwise, also for an access list that is missing, empty or unreadable. A restricted
copy passes to verify and does not count as exposed; a copy that is kept (`beside`) must still be private, so a
restricted one is closed or released, and the Restore says so. The restore and close steps read the allowed
addresses as `$(copy.allowedAddresses)`: an argument that is exactly that becomes one argument per address, as a
tool that takes a list of positional arguments needs; anywhere else, such as in `env`, they are joined by commas.

Further values of the copy may come from files of their own (`copy.state.fileOutputs: {<name>: {from, path}}`), such
as its certificate, read like `outputs`. A restore or verify step that needs one as a file names it in `files`, a path
under `/tmp` or `/work` and its content, such as `{/tmp/ca.pem: "$(copy.outputs.ca)"}`; its program writes the file
before the tool starts. A file holds values of the copy alone, never `$(run.<name>)` or `$(each.…)`, and a restore
step that names the copy in a file runs right after an inspect, like one that names it in its arguments.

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

A restore or close step may run once per item of a list that an earlier step of the same action wrote, for a tool
without a shell that takes one item per call: `forEach: {from, items, as, where}` names the file, the list in it (its
top level when `items` is unset), the name the step reads an item by and, optionally, which items count
(`where: {path, equals}`, `{path, notEquals}` or `{path, prefix}`), with `whereAll`, a list of further conditions of
that form, each of which an item must meet as well. A boolean or number reads as its JSON text (`equals: "false"`). The step's arguments and environment read the item's fields as
`$(each.<as>.<path>)`. An empty list runs the tool not at all, the first call that fails ends the step, an item that
lacks a field the step names fails it before any call, and all calls share the step's own time. Such a step writes
no file, and only such a step names `$(each.…)`.

```yaml
    restore:
      - exec: [<cli>, database, list, "instance-id=$(copy.id)", --output, json]
        stdout: {file: /work/dbs.json}
      - forEach: {from: dbs.json, as: db, where: {path: name, notEquals: <system-database>}}
        exec: [<cli>, privilege, set, "instance-id=$(copy.id)", "database-name=$(each.db.name)", user-name=<verifier>, permission=readonly]
```

The copy counts as reachable publicly until a restore step's output shows that `state.public` does not hold. A
condition (`{items, path, equals}`) holds when any item has a value at `path`, equal to `equals` when set; with
`absent: true` it holds when an item has none there. Write the public condition as what a private endpoint has, with
`absent: true`, rather than what a public one has: a tool that leaves out an empty field of a public endpoint, or one
that shows an endpoint in a shape the procedure does not know, then counts the copy as public instead of private.

!!! warning
    A provider CLI may omit an empty object from its JSON, such as a public endpoint's `load_balancer: {}`. A public
    condition on that field then never holds and every copy counts as private. Name the private endpoint's field with
    `absent: true` instead.

It is exposed while a step's state shows it admitting addresses beyond the policy's allowed ones (any address, without
`copyAccess.allowedAddresses`): from the end of the step whose state first shows it so to the end of the step whose
state shows it restricted or private, or to its close or release. The Restore's `exposedSeconds` sums these stretches,
the measure `yoink_external_copy_exposed_seconds` follows while one is open. A procedure whose maker's copies are never public, or that accepts a
public copy, sets `externalPoints.allowPublicVerify: true`; without it the verify steps do not start for a copy that
is not shown private.

A copy is never kept while it is reachable publicly. When a restore that keeps its copy (`beside`) ends, however it
ends, and its copy is not shown private, the coordinator runs the `close` steps once. One of them writes the file of
`copy.state` again; the copy stays only if that file then shows that `state.public` does not hold. Without a close
action, after close steps that fail and for a copy still shown public, the copy is released like a restore test's,
and the Restore fails (`TargetNotIsolated`) unless it had failed already.

`externalPoints.copies` says where a file of the list action shows the copies restores made: `from`, `items`, `id`
and `name` as for the points, and `public`, the condition that holds while a copy is reachable publicly (without it
every listed copy counts as public). The platform reads only items whose name starts with `yoink-copy-`. It uses
them to find a copy whose restore steps ended without reporting it, such as a restore Job that was ended after its
time, and to watch every copy that is not dealt with independently of what its steps report.

While a copy of one of the policy's DataSets is not dealt with, from the start of its restore steps until it is gone,
the policy's listing runs every 30 seconds instead of at `pollEvery`, with the list credential. Where the procedure says
where the listing holds each copy's access list (`copies.restricted: {from, items, address}`: a file that maps each
copy's ID to its access list, `items` and `address` within that list as for `copy.state.restricted`), a listed copy
that is public and whose list does not lie within `copyAccess.allowedAddresses` is exposed; without `restricted`,
every public listed copy is. The ledger records since when the listing shows a copy exposed (`observedExposedSince`)
and for how long it did in stretches that ended (`observedExposedSeconds`), and
`yoink_external_copy_exposed_seconds` counts from the older of that and the steps' own observation, and `yoink_external_copy_exposed_since_timestamp_seconds` is that start as a Unix time, which the chart's `YoinkExternalCopyExposed` ages itself (`time() - …> 60`), so it fires between the coordinator's passes. Once the listing
has shown a copy exposed for longer than `copyAccess.releaseExposedAfter` (default `1m`), the coordinator ends the
restore: it deletes its running restore, verify or close Job, fails the Restore (`TargetNotIsolated`), takes the
copy's ID from the listing where no report named it yet, and starts the release at once, also for a `beside`. It
records every list Job that ended before it judges, so a listing that ended since the last pass and shows the copy
restricted, private or gone ends the stretch first; a list Job that ended without a listing leaves it open. The
Restore's `exposedSeconds` then adds the listing's stretch from its start, or from `copy.exposedUntil` (when the
steps' newest stretch ended) where that is later, so the time both saw counts once.

Between listings the coordinator can read one copy itself, where the procedure declares an `access` action and
`externalPoints.copies.access: {from, id, name, public, restricted}`. Its steps read the copy by `$(copy.id)` with
the policy's list credential in the platform's namespace for external points, and may name `$(copy.name)` and the
policy's `$(source.<name>)`, never a run secret or the point. A reading counts only when the object in `from` has the
copy's ID and name; a reading that fails, or shows another object, is unknown and counts as exposed. A known reading
that shows the copy restricted or private ends the stretch at the end of its Job, an exposed or unknown one opens a
stretch if none is open, and the limit stays `releaseExposedAfter`. The coordinator reads the copy every 10 seconds,
one reading at a time, while its stretch is open or its newest reading was unknown, and records every ended reading
before it judges, as it does the listings. A restore step with `restricts: true`, the step whose output first shows
the copy restricted (it writes the file `copy.state.restricted` reads, such as the read of the access list right after
the step that sets it), is followed by a `hold-<n>` container that names the copy and holds the restore
for 30 seconds; the coordinator reads the copy at once while its maker shows it stable, and the restore goes on after
the hold whatever that reading shows. The steps count the copy exposed until a step's file shows it restricted, so a
hold before that step would count as exposure. Admission refuses `restricts` without an `access` action, `restricts`
on a step that does not write the file `copy.state.restricted` reads, and an `access` action without `copies.access`.

A list step may run once per item of a list an earlier list step wrote, such as once per listed copy for a tool that
shows one access list per call: `forEach: {from, items, as, where, key}` as for a restore step, with `where.prefix`
to pick the items whose field starts with a value. Its file maps each item's value at `key` to what the tool printed
for it, and is `{}` for no item.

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

!!! warning
    A release step may run again after it succeeded. Write its command so that it does not fail for a copy that is
    already gone, or wrap the tool's own "ignore missing" option.

!!! warning
    Without `externalPoints.copies` the platform cannot find a copy that its restore steps did not report. The data
    set then warns until a person looks for the copy's name at the points' maker, removes the copy there and
    confirms it (see [copies that are not dealt with](#copies-that-are-not-dealt-with)). Declare it whenever the
    maker's listing can show copies.

A `Restore` of an External DataSet names the point by its maker's ID and runs as a drill or beside the store:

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

Admission asks what it asks of every Restore, the right to update the store, and refuses a data set whose policy
names no restore credential or whose procedure declares no restore action: its points are observed only. The
coordinator then runs one Job per action in the namespace for external points:

1. **List again.** The list action, with the list credential. The point must stand in this listing as a ready point
   of the DataSet's own resource; a stale listing is never restored from.
2. **Restore.** The restore steps, with the restore credential. The Restore fails before this Job when that Secret is
   missing or has not changed for longer than `restoreMaxAge`, so nothing is made with a credential that looks
   long-lived.
3. **Gate.** A copy that is neither shown reachable only privately nor restricted fails the Restore before verify,
   unless the procedure sets `allowPublicVerify`.
4. **Verify.** The verify steps, without any credential of the points' maker. For a step with `bind: store` the
   coordinator copies exactly the keys the grant gives of the store's Secret into the namespace for external points,
   as a Secret the verify Job owns, and the format names the variables.
5. **Find.** Only when the restore steps ended without reporting a copy (the Job was ended, its Pod is gone, or its
   steps failed before they named one) and the procedure declares `externalPoints.copies`: the list action again,
   every 10 minutes, until the listing holds a copy under this Restore's name. That copy passes the release's guard
   and is then closed or released like a reported one. A listing started an hour after the restore steps ended that
   holds no such copy shows that none was made.
6. **Close or release.** For a drill the release always, also after a failure or a stop: one Job per attempt, a new
   one every minute while the copy is not shown reachable only privately and every 10 minutes otherwise, until one
   succeeds. Every attempt inspects the copy first, so one whose inspect cannot show this run's copy fails without
   calling the tool. Where the procedure declares `externalPoints.copies`, a failed attempt is followed by a listing
   (Job `x-gone-<attempt>`): when it holds no copy of the copy's name, the copy counts as gone at its maker, such as
   one a person deleted there, and is released. A beside keeps its copy for the person, and the outcome names it, unless
   the copy is not shown reachable only privately: then the close steps run, and a copy they do not show private is
   released.

### Copies that are not dealt with

From the start of its restore steps a copy counts as reachable publicly, until a step shows it private, it is
released, or it is known that none was made. The DataSet's `status.external.openCopies` lists every copy that is
reachable publicly, not released where a release was due, or left by a Restore that was deleted before it ended.
The list comes from a ledger of copies in the journal, so deleting a Restore never removes a copy from it. A copy leaves it when:

- a release removed it or a close showed it private;
- a search found that it was never made;
- a person confirms that it is gone, by naming it in the DataSet's annotation
  `yoink-backup.org/external-copies-gone` (the copies' names, separated by commas or spaces). The coordinator
  records the confirmation in the journal, after which the annotation may go. A copy whose Restore still runs
  cannot be confirmed.

Use the annotation for a copy the platform cannot release itself: one its restore steps did not report where the
procedure declares no `externalPoints.copies`, or one of a Restore that was deleted while it ran. Look for the name
`yoink-copy-<the Restore's UID, 12 hex digits>` at the points' maker first, and remove the copy there.

| Where | What it records |
| --- | --- |
| The Restore's `status.external` | The restore's record: `point` (`id`, `created`, `location`), `copyName`, `copy` (`id`, `name`, `outputs`, `public`, `restricted`, `created`, `privateSince`, `shownPublic`, `exposedSeconds`), `exposedSeconds` (how long the copy was exposed, all stretches summed), `isolation: provider`, `credentialAgeSeconds`, `publicSince` (since when the copy counts as reachable publicly), `closed`, `exposedRelease` (when the coordinator ended the restore for an exposure its listing saw), `findAttempts`, `findTried`, `released`, `releaseAttempts`, `releaseTried` and `unreleased` (why a copy may still exist) |
| The journal and the DataSet's `status.restores` | The [restore's record](procedure-runs.md#restore-records), which outlives the Restore, with the whole `status.external`; the DataSet's status shows `copy`, `exposedSeconds`, `released` and `unreleased` of it, which the console lists on the data set's page under **Restores of these points** |
| The Restore's steps | `list`, `restore`, `verify`, `find`, `close` and `release`, each with its state and message; the Jobs stay for an hour with their steps' logs |
| The journal's ledger of copies and the DataSet's `status.external.openCopies` | The copies that are not dealt with (`copyName`, `id`, `restore`, `uid`, `finished`, `publicSince`, `exposedSince`, `restricted`, `unreleased`, and the listing's `observed`, `observedID`, `observedExposedSince`, `observedExposedSeconds`), from the start of the restore steps and also of Restores that are deleted: one ConfigMap per data set (`yoink-external-copies-<digest of namespace/name>`, annotated `yoink-backup.org/data-set`, key `copies.json.gz`), which also keeps `confirmedGone` for a copy a person confirmed gone. The console lists them on the data set's page under **Copies that are not dealt with** |
| The DataSet's condition `ExternalCopyUnreleased` | True while a copy may still exist that should be gone: a release was due and did not succeed, the copy was not reported, or its Restore was deleted before it ended. It names the Restores; `yoink_external_copies_unreleased{dataset}` counts them |
| The DataSet's condition `ExternalCopyPublic` | True while a copy is not shown reachable only privately, with the Restores' names and since when; `yoink_external_copies_public{dataset}` counts them and `yoink_external_copy_public_seconds{dataset}` is how long the oldest has counted as public. `yoink_external_copy_exposed_seconds{dataset}` is how long the oldest has been exposed by its steps' own state: from the end of the step whose `copy.state` file first showed `state.public` holding without the access list's restriction, while no later one showed it private or restricted, and 0 while no state showed it public, such as while the copy is provisioned without an endpoint, and once it is released. Alert on it for a short exposure limit |
| The policy's condition `RestoreCredentialFresh` | False while the restore credential is missing or older than `restoreMaxAge`; `yoink_external_restore_credential_age_seconds{source}` is its age |

A tier schedules the restore tests of its stores' external points:

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupTier
metadata: {name: <tier>}
spec:
  externalPoints:
    restoreTests:
      - {every: 7d, select: [latest]}   # a drill of the newest listed point, once per slot
```

The scheduler creates one drill per rule and slot for each External DataSet whose store a Sealed DataSet registers
with that tier, of the DataSet's `status.external.newestPoint`, and records the next one in the DataSet's
`status.nextRestoreTest`. A store that no Sealed DataSet registers, such as one whose own data the platform does not
back up, may name its tier itself: the policy's `tierAnnotation` (or a subject's own, which stands before it) names
the store's annotation, such as `yoink-backup.org/tier`. Enrollment copies its value onto the External DataSet as
the annotation `yoink-backup.org/external-tier` and follows it when it changes, and the scheduler tests the points on
that tier's rules. The tier of a Sealed registration always wins over the annotation. A store without a tier, such as
one opted out on purpose, gets no restore tests: its external points stay observed only. A tier the annotation names
that no BackupTier declares tests nothing either: the DataSet's condition `TierKnown` turns False with reason
`UnknownTier`, `yoink_external_tier_unknown{namespace, data_set}` is 1 and the chart's `YoinkExternalTierUnknown`
warns. The tier's own `restoreTests` never apply to external points. For a copy that
stays, request a Restore with `mode: beside` and a reason.

The record says `isolation: provider`, since the platform's isolation check cannot run inside a copy its maker
hosts, and the outcome says that an external point has no capture to compare the copy with: verify shows that the
copy reads, not that it equals something sealed. The record lies in the journal like every restore's, which the
coordinator writes with its own role, so it needs no grant from the broker.

!!! warning
    A copy whose ID the platform does not know is never released by guesswork. When a restore Job ends without its
    report (its node was lost, say), or reports something that is not this run's copy, the Restore fails, its
    `status.external.unreleased` names the copy a person must look for at the points' maker
    (`yoink-copy-<restore>`), and the DataSet's condition stays True until that Restore is deleted.

!!! note
    The credential's age counts from the Secret's last change (its creation, or the newest write its metadata
    records). The coordinator reads the Secret's metadata for it and never uses its keys.
