# Web status and API

## Overview

`yoink web` serves the console: the pages that show backups, restores and recovery points, the same status as JSON,
the forms and API that start and stop runs, the forms that preserve a recovery point, and an MCP server. Every request acts with the signed-in person's own
Kubernetes credential, so the cluster's RBAC and admission decide what they see and do. This page lists the console's
flags, pages, URLs, API, MCP tools and the rights each view needs, for whoever deploys the console, links to it or
calls it from a program. [Run the console](../how-to/run-the-console.md) shows how to deploy it.

| Console | Command | Serves |
| --- | --- | --- |
| A cluster's console | `yoink web --cluster <name>` | The local cluster's status at `/`, the same view as JSON at `GET /api/v1/status`, and the cluster's MCP server at `POST /mcp` |
| A fleet console | `yoink web --fleet /etc/yoink/clusters.json` | Every cluster's status in one place, each cluster under `/clusters/<name>/`, and one MCP server for all of them at `POST /mcp` |

## Flags and chart values

| Flag | Chart value | Meaning |
| --- | --- | --- |
| `--cluster <name>` | `cluster.name` | Serves that cluster's console |
| `--fleet <file>` | `web.fleet.enabled`, `web.fleet.clusters` | Serves a fleet console from [the fleet inventory](#the-fleet-inventory) |
| `--kube-ca <file>` | The chart mounts the cluster's `kube-root-ca.crt` ConfigMap there | The public CA bundle of the local Kubernetes API (default `/etc/yoink/kubernetes/ca.crt`) |
| `--enable-jobs` | `web.enableJobs` | Turns on `POST /api/v1/jobs` and the MCP tools that start and stop runs and preserve points. Without it the console only reads |
| `--job-origin <https origin>` | `web.jobOrigin`, the console's external origin; needs `--enable-jobs` | Turns on the browser forms at `POST /jobs`, which must come from exactly that `Origin` |
| `--right-holders <file>` | `web.rightHolders`, which the chart mounts at the default path | The map of [who holds a right](#the-forms) (default `/etc/yoink-rights/holders.json`) |
| `--confirmation-key <file>` | `web.confirmationKeySecret`, an existing Secret with the key `key` | At least 32 random bytes that every replica signs [confirmations](#plan-first-then-confirm) with. Without it each replica signs with a random key of its own |

The chart deploys the console into a namespace of its own with `web.namespace` and disables ServiceAccount token
automounting.

### The fleet inventory

The inventory is a JSON array with one object per cluster. It is public connection data supplied by the hosting.

| Field | Value |
| --- | --- |
| `name` | Unique |
| `server` | The cluster's HTTPS Kubernetes origin |
| `caData` | The base64-encoded PEM CA bundle |
| `kubeContext` | The chart fills it in from `web.fleet.kubeContextFormat` where the entry sets none |
| `logExplore` | Optional, such as `{"origin":"https://grafana.example.org","dataSource":"loki"}`; the chart fills it in from `web.fleet.logExplore` where the entry sets none |

The chart renders the inventory from `web.fleet.clusters` (`web.fleet.enabled`).

## Sign-in and the cluster's API

- Each request needs the person's Kubernetes-audience bearer token in the Authorization header. Kubernetes
  authenticates the token and authorizes the reads.
- The browser route needs an internal ingress that signs the person in and supplies their token.
- The server connects directly over TLS to the local Kubernetes Service IP and port, using the public CA bundle
  mounted at `--kube-ca`.
- Every request that starts or stops a run is made with the person's identity, so the cluster's RBAC and admission
  decide it.

## A fleet console

- Each request uses the signed-in operator's credential against the selected APIs.
- Cluster and namespace filters apply to both the HTML and `GET /api/v1/status`.
- An inaccessible cluster is identified independently of the results from its peers.
- Each DataSet links to the cluster that owns it under `/clusters/<name>/`. The cluster path also scopes watches,
  recovery points, exports and action forms.
- With actions enabled, a submission, from a form, the API or an MCP tool, goes only to that cluster's API and must
  pass its usual authorization and admission checks. The fleet root takes a submission only from an MCP tool, which
  names its cluster.

**Log links.** With `logExplore` set, the Runs page links to archived worker outcomes in that cluster and namespace,
and each run links to its pod logs over its execution window. Grafana applies the operator's sign-in and its own log
retention. The console sends no credentials to Grafana.

## Pages

| Page | URL |
| --- | --- |
| Overview | `/` |
| Data sets | `/datasets`, `?cluster=<cluster>&namespace=<namespace>` |
| A data set | `/clusters/<cluster>/namespaces/<namespace>/datasets/<name>`, `?tab=points`, `?tab=runs`, `?tab=events` |
| Runs | `/runs` |
| A run | `/clusters/<cluster>/namespaces/<namespace>/runs/<name>`, `#step-<n>` opens one step |
| Recovery points | `/points`, `?dataset=<name>` with a namespace for one data set's |
| [Coverage](#stores-without-a-backup) | `/coverage`, `?cluster=<cluster>&namespace=<namespace>` |
| A recovery point | `/clusters/<cluster>/namespaces/<namespace>/datasets/<name>/points/<run>` |

Every filter is part of the page's URL, so a copied link shows its receiver the same scope, rows, order and choices.
All times are UTC. Links from earlier versions (`/clusters/<cluster>/datasets`, `/restores`, `/runs/detail?…`) still
open the page that replaced them.

| Page | Filters in the query |
| --- | --- |
| Data sets | `?status=fail\|late\|copy\|ok\|off\|running`, `?tier=`, `?kind=`, `?q=` |
| Runs | kind `backup\|test\|restore`, outcome, data set, `by=schedule\|person`, `from`, `to`, `sort=oldest\|problems` |

### What the pages say

The pages show what the resources' status holds and explain themselves; this section lists only what a reader cannot
see on them.

- **Never empty without a reason.** Where a right is missing, an API does not answer or a cluster does not serve a
  kind, the page says so instead of showing an empty list. A data set without results shows "No results yet", never
  OK.
- **Needs attention** on the Overview shows the newest outstanding failure of each restore check. A successful retry
  clears it. A running or stopped retry leaves it visible. For a replacement check, the console also compares the
  requested point with the successful Backups of that data set. A failure moves off the overview when the point
  is absent from a complete, readable listing that contains another sealed point for the same data set. If the
  data set UID no longer matches or the inventory is unavailable, the failure stays visible. Runs keeps the
  original outcome.
- **Overdue** is measured against the tier's cadence (`BackupTier` `captureEvery`). The next due times are those the
  coordinator records on the DataSet, in slots counted from midnight UTC.
- **On demand** is the state of a data set in a cluster whose coordinator runs with
  [`--periodic-runs=false`](procedure-runs.md#scheduling): no backup of it is due, so it is never overdue. A failed
  backup or restore test of it still shows as failed.
- **Backups refused** is the state of a data set whose backups a [quota](storage-quotas.md) refuses; it counts as
  failed. Sizes last measured over three hours ago are marked as not current.
- **Finished restores** come from the [records](procedure-runs.md#restore-records) the DataSet's status keeps after
  their Restores are deleted.
- For **a failed run** and each failed step the page says what happened and what to do, from the failure class the
  platform records and its shared catalog, besides the platform's own message.

### Stores without a backup

Overview and Data sets count data sets, so they leave out a store that has none. **Coverage** lists, per cluster, every
subject a `BackupEnrollmentPolicy` selects that has no `Registered` DataSet, and every DataSet no policy selects
(`Unmatched`): the decisions of [the preview](enrollment-qualification.md#the-preview), which the console makes with
your sign-in when you open the page. The page does not update itself.

| List | Holds |
| --- | --- |
| Without a backup | The subjects that are not opted out, each with its state and what the state means |
| Opted out on purpose | The subjects whose state is `Disabled` or `ObservedOnly` |
| Not known | The subjects whose state your sign-in may not learn |

A subject in none of the lists has a `Registered` DataSet. That says that the platform schedules its backups, not that
they succeed.

The lists are complete only when the page names nothing you may not read. Where you may not list a subject kind, the
page names the kind and lists no subject of it. Where you may not list the policies or the DataSets of the scope, the
page shows that cluster as `Access denied`. A cluster that fails does not hide the others.

A fleet console decides each cluster's enrollment by the cluster's `name` in [the inventory](#the-fleet-inventory), so
that name must be the cluster's `cluster.name`.

### Observed data sets

A data set whose points someone else makes ([external points](external-points.md)) shows as **Observed**, never as
Protected, however fresh its points are. The console offers no backup, restore test or restore of it. Its state takes
a color only when a person should act:

| State | When |
| --- | --- |
| `Listing failed`, `Schedule off`, `No point` | As named |
| `Overdue` | The newest point is older than one and a half times the maker's interval |
| `Points removed early` | For one hour after the listing detects an increase; the total stays on the data set |

### Retired external resources

After retiring an external resource, an operator can set the DataSet annotation `yoink-backup.org/retired-resource`
to the exact resource ID in `yoink-backup.org/external-resource`. The console shows **Retired** outside Needs attention
only when the policy last listed that same resource successfully with no points, stored bytes, schedule or open
copies. A recent early removal still needs attention for one hour. A new resource ID, a listing error or returning
points restore the usual checks. Remove the annotation to undo the decision. The marker changes only the display.
The coordinator continues listing points and retains the history.

### Recovery points

The console reads the points with your sign-in from the archive API's `recoverypoints` (`yoink api`), which lists what
the repositories hold. So a point stays listed after its Backup is gone and after its data set is deleted.

| Copy state | Meaning |
| --- | --- |
| Complete, parts missing, not checked | The reader's state of the copy |
| Missing | The plan of the point's tier names a site without a copy |
| Unplanned | A copy lies at a site no plan names |

Per site, **Stored** is what the site holds for the copy, every chunk it needs in full, and **Only this point** what
no other point of the data set there shares.

**Downloads.** A person who may download the point (`get` on `recoverypoints/download` in its namespace) can download
each file, or all of them as one tar, at `.../points/<run>/download` (`?path=<file>` for one). The console streams
each file from the archive API in ranges with the person's sign-in, holding nothing, and checks it against the file's
SHA-256. Anyone else reads which right they lack and, where `web.rightHolders` names it
(`get recoverypoints/download.archive.yoink-backup.org`), the group that holds it.

**Restore from a point.** The page offers **Test a restore** and **Restore a separate copy** only when a registered
DataSet of that name protects the store the point was taken of. Otherwise it says why: no DataSet (recreate the store,
and its DataSet comes back), another store, a DataSet that is not registered, or a point that records no store or no
ID.

## Live updates

Every page updates from one server-sent event stream (`GET /events`) scoped like the page. For the stream the console
watches the DataSets, Restores, Backups and the Jobs of their steps in that scope, with the person's token, from the
versions the page was read at.

- Without the stream for 5 s the scope bar says "Live updates interrupted · retrying" and relative times stop
  counting. On reconnect the page's script fetches the page again.
- A resource the person may not watch is not watched.

## Start and stop runs

The console only reads unless write actions are turned on with `--enable-jobs` and `--job-origin`
([flags](#flags-and-chart-values)). A procedure-bound data set's backup is a `Backup` with `trigger: request` created
with the person's identity. Stop sets the run's `spec.stop`; the run's page then says who stopped it and why.


### The forms

| Action | Where | URL |
| --- | --- | --- |
| **Back up now** | A data set's header | `?do=backup` |
| **Test a restore** | A data set's header | `?do=test`, with `&point=<id>` for a chosen sealed point |
| **Restore a separate copy** | A data set's header | `?do=beside`, with `&point=<id>` for a chosen sealed point |
| **Stop** | A running run's page | `?do=stop` |

A chosen point is one of the data set's Backups or of the repositories. A form:

- says what will happen and whether you may do it (the cluster's `SelfSubjectAccessReview` with your sign-in). When
  not, it names the missing right and the group that holds it, so you can ask to join it or send the link to someone
  in it;
- takes your reason, which the run shows. The reason is marked required exactly where the platform requires one: a
  separate copy;
- shows how to do the same from the command line, with kubectl and through MCP, and opens the run's page once sent.

A restore's form does more:

- It asks the cluster for every right the restore admission asks of its requester, not only for creating Restores:
  for a separate copy, updating the data set's store and creating a store of its kind in its namespace. A restore
  test needs only the right to create Restores. It stays locked and names the rights you lack when one is missing.
  Stopping a restore needs the right to update the store as well, but stopping a restore test does not.
- It names both kinds of restore (a restore test and a separate copy) with what each does and touches, so you can
  change from one to the other.
- It lists the data set's sealed points to choose from, each with when it was sealed, its size and how its last
  restore test in the cluster ended.
- It carries the UID and generation of the displayed DataSet. On submission, the console asks Kubernetes to dry-run
  the Restore as the operator, compares the admitted registration to the form, and sends that complete admission
  binding with the real create. A stale tab can reopen the current DataSet, and a duplicate request name links to the
  existing request.

**Who holds a right.** The group comes from the platform's map, a JSON object from `<verb> <resource>.<group>` to a
group name, such as `update <resource>.<group>` and `create <resource>.<group>`. The console reads it at start from
`--right-holders` (default `/etc/yoink-rights/holders.json`, which the chart mounts from `web.rightHolders`). Without
the file the forms say that the console is not told who holds a right.

### Plan first, then confirm

Preserving a recovery point and [recovering](#recover) to one each take two calls, which the console enforces for its
forms and its MCP tools alike:

1. The first call only reads. It returns the plan and a confirmation.
2. The second call takes the confirmation and the person's reason, and does what the plan says.

A confirmation is bound to the caller as the cluster's API server authenticates them, the action, the cluster, the
data set, the point and the state the plan was made from: for a preservation the preservation class, the data set's
UID and generation and what the plan said of the point; for a recover what [Recover](#recover) names.
The console refuses a second call when one of these differs, when the confirmation is older than five minutes, or when
it was used.

!!! warning
    With more than one replica, set `web.confirmationKeySecret`. Without it a replica refuses the confirmations of the
    others, and the caller plans again until one replica serves both calls.

A form that preserves is the plan: opening `?do=preserve` on a data set's page, with `&point=<id>` for another point
than the newest, is the first call, and its button is the second. The form is shown only where the actions are on and
`--job-origin` is set.

!!! note
    A replica remembers the confirmations it used. Another replica refuses a used confirmation because the plan it
    reads again no longer matches: the point is being preserved already, or the data set has another recover.

### Recover

The console recovers a data set's live store to a point as `yoink restore --mode recover` does
([Recover a store](../how-to/recover-a-store.md)), with these differences:

- It always takes a final point first. A store that holds nothing to take one from is recovered with the command line.
- The confirmation is bound to the data set's, its store's UID and generation, the Restore's name, what the plan says
  is overwritten and the stopped workloads' replicas. Planning reads everything with your token and asks admission by a
  dry run, which stores nothing.
- While a recover of the data set is unfinished, the console refuses to plan another. Two confirmations of the same
  plan name the same Restore, so the API server takes one. The command line and kubectl are not checked.
- Once confirmed, a dropped connection does not stop the call. It waits up to four minutes for the stopped workloads'
  Pods to end, then requests the Restore and answers without waiting for it to end.
- Starting the stopped workloads is a call of its own (`finish_recover`, or **Start the stopped workloads**). It starts
  them only once the newest recover passed, and only those the console stopped for it.

The console keeps nothing of a recover: it reads the Restores, and the annotation
`yoink-backup.org/stopped-for-recover` it puts on a workload as it stops it, with the Restore's name and the replicas it
ran with. `recover_status` and the **Recover** form say from these what is stopped, what comes next and the `kubectl`
commands that start the workloads by hand. An attempt that stopped workloads and requested no Restore, because the
console restarted or their Pods did not end, is taken up by planning again.

You need what the command line needs (create Restores, update the data set's store, scale the stopped workloads), and to
get and list the DataSet, its procedure, the Restores, the recovery points and the store.

### POST /api/v1/jobs

The request takes the person's bearer token, no `Origin` header and one JSON object:

```json
{"namespace": "<namespace>", "dataSet": "<data set>", "kind": "backup", "reason": "<why>"}
```

| `kind` | Further fields |
| --- | --- |
| `backup` | |
| `test` (a restore test) | |
| `request-point-drill` | `point` and `requestName` |
| `request-point-beside` | `point` and `requestName`; a separate copy needs a `reason` |
| `stop-run` | `run` (the Backup or Restore) instead of `dataSet` |

| Answer | When |
| --- | --- |
| `201` with `{"namespace", "name"}` (and `requestedPoint` for a point) | A new run |
| `202` | A stop |
| `404` | No procedure-bound DataSet or no such run |
| `409` | A conflict, such as a request name in use |
| `400`, `401`, `403`, `415`, `422`, `503` | Otherwise |

### MCP tools

Each console has one MCP server, at `POST /mcp`, whose tools take a `cluster`. On a fleet console `backup_status` and
`backup_coverage` cover every cluster without it, and every other tool needs it and acts in that cluster alone. A
cluster that could not be read has a `state` other than `Available` in the answer and hides no other. A console with
one cluster needs no `cluster`.

| Tool | Takes or returns | Served by |
| --- | --- | --- |
| `backup_status` | Optionally `cluster` and `namespace`: per cluster each data set's health and why, its newest point, its newest scheduled restore test and its next backup, the runs in progress and the failed restores that need attention. With `cluster`, `namespace` and `dataSet`: that data set's full record. Its ten newest restores and those that did not pass come with their steps | A cluster's console and the fleet |
| `backup_coverage` | Optionally `cluster` and `namespace`: per cluster the [stores without a backup](#stores-without-a-backup), as `unprotected`, `optedOut`, `unknown`, what each state means (`reasons`) and what you may not read (`unread`) | A cluster's console and the fleet |
| `list_point_files` | A point: its files, with whether the caller may download them | A cluster's console and the fleet |
| `read_point_file` | A range of one file of at most 1 MiB, as text or a base64 blob | A cluster's console and the fleet |
| `start_backup`, `start_restore_test` | `namespace`, `dataSet`, `reason` | A cluster's console and the fleet, with `--enable-jobs` |
| `request_point_drill` | `namespace`, `dataSet`, `requestName`, optionally `point` (the newest sealed one without it) | A cluster's console and the fleet, with `--enable-jobs` |
| `request_point_beside` | The same, with `point` and `reason` required | A cluster's console and the fleet, with `--enable-jobs` |
| `stop_run` | `namespace`, `run`, `reason` | A cluster's console and the fleet, with `--enable-jobs` |
| `plan_preserve` | `namespace`, `dataSet`, `point`, optionally `class`: the plan and its [confirmation](#plan-first-then-confirm) | A cluster's console and the fleet, with `--enable-jobs` |
| `preserve` | `namespace`, `dataSet`, `point`, `confirmation`, `reason` (up to 256 characters) | A cluster's console and the fleet, with `--enable-jobs` |
| `plan_recover` | `namespace`, `dataSet`, `point`: the plan and its [confirmation](#plan-first-then-confirm) | A cluster's console and the fleet, with `--enable-jobs` |
| `recover` | `namespace`, `dataSet`, `point`, `confirmation`, `reason` (up to 1024 characters) | A cluster's console and the fleet, with `--enable-jobs` |
| `recover_status`, `finish_recover` | `namespace`, `dataSet` | A cluster's console and the fleet, with `--enable-jobs` |

The console makes no second copy of a point that is `Preserved` or being preserved in the class; the command line's
`--another` has no counterpart in the console.

## The status JSON

`GET /api/v1/status` returns the view of `/` as JSON; `?namespace=<namespace>` narrows it to one namespace.

- The field `inventoryScope` is `registeredDataSets`. Stores without a DataSet have no entry; the Coverage page and
  the MCP tool `backup_coverage` list [them](#stores-without-a-backup).
- The data set list shows each procedure-bound DataSet's tier, its newest backup and restore test, and its next ones.
  A missing tier means the enrollment has yet to report it.
- Restore history lists retained Restore requests with their steps and times.
- Scheduled test history covers the latest test reported on each DataSet; earlier ones are in the data set's
  [restore records](procedure-runs.md#restore-records).
## Rights the console reads with

| To see | The person needs |
| --- | --- |
| Data sets and restores | `datasets` and `restores` |
| Backups and tiers | `get`, `list` and `watch` on `backups` and `get` on `backuptiers`; without them the console shows the Backups as not readable |
| A run's Jobs, Pods and logs | The target API authorizes each read with the person's own token. A Job's environment is never shown |
| A kept log after its Pods are gone | The right to read Pod logs in the namespace (a StepLog of the [archive API](archive-api.md)) |
| Events of a run or a data set | `list` on `events` in that namespace (`SelfSubjectAccessReview`); anyone else reads one sentence saying that the steps or the data set's status carry the same facts |
| Recovery points | `list` on the archive API's `recoverypoints` |
| A point's files as a download | `get` on `recoverypoints/download` in its namespace |
| Sizes and quotas | Nothing further: they come from the DataSets' `status.storage` |
| Stores without a backup | `list` on `backupenrollmentpolicies`, `datasets` and each subject kind the policies select; `get` on their `namespaces` and on their `backupprocedures` or `clusterbackupprocedures`; `list` on `backuptiers` and `backupquotas` to tell an unknown tier and a refusing quota |

To preserve a point, a person needs ClusterRole `yoink-point-preserver`
([preserve a point](../how-to/preserve-a-point.md)). The console asks for nothing further.

Operators with namespace-only access can open a known namespace from the access prompt. Where a right is missing, an
API does not answer or a cluster does not serve a kind, the page says so instead of showing an empty list. Where the
platform records a fact nowhere (the frozen definition, a step's log after its Pod is gone), the page says so in one
sentence.
