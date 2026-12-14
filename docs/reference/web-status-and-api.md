# Web status and API

## Overview

`yoink web` serves the console: the pages that show backups, restores and recovery points, the same status as JSON,
the forms and API that start and stop runs, and an MCP server. Every request acts with the signed-in person's own
Kubernetes credential, so the cluster's RBAC and admission decide what they see and do. This page lists the console's
flags, pages, URLs, API, MCP tools and the rights each view needs, for whoever deploys the console, links to it or
calls it from a program. [Run the console](../how-to/run-the-console.md) shows how to deploy it.

| Console | Command | Serves |
| --- | --- | --- |
| A cluster's console | `yoink web --cluster <name>` | The local cluster's status at `/`, the same view as JSON at `GET /api/v1/status`, and the cluster's MCP server at `POST /mcp` |
| A fleet console | `yoink web --fleet /etc/yoink/clusters.json` | Every cluster's status in one place, each cluster under `/clusters/<name>/`, and each cluster's MCP server at `POST /clusters/<cluster>/mcp` |

## Flags and chart values

| Flag | Chart value | Meaning |
| --- | --- | --- |
| `--cluster <name>` | `cluster.name` | Serves that cluster's console |
| `--fleet <file>` | `web.fleet.enabled`, `web.fleet.clusters` | Serves a fleet console from [the fleet inventory](#the-fleet-inventory) |
| `--kube-ca <file>` | The chart mounts the cluster's `kube-root-ca.crt` ConfigMap there | The public CA bundle of the local Kubernetes API (default `/etc/yoink/kubernetes/ca.crt`) |
| `--enable-jobs` | `web.enableJobs` | Turns on `POST /api/v1/jobs` and the MCP tools that start and stop runs. Without it the console only reads |
| `--job-origin <https origin>` | `web.jobOrigin`, the console's external origin; needs `--enable-jobs` | Turns on the browser forms at `POST /jobs`, which must come from exactly that `Origin` |
| `--right-holders <file>` | `web.rightHolders`, which the chart mounts at the default path | The map of [who holds a right](#the-forms) (default `/etc/yoink-rights/holders.json`) |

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
- With actions enabled, a submission goes only to that cluster's API and must pass its usual authorization and
  admission checks. The fleet root accepts no job submissions.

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
| A recovery point | `/clusters/<cluster>/namespaces/<namespace>/datasets/<name>/points/<run>` |
| Switchovers | `/switchovers`, `?cluster=<cluster>` for one cluster's |
| A switchover | `/clusters/<cluster>/switchovers/<run ID>`, `#step-<phase>.<step>` for one step |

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
  clears it; a running or stopped retry leaves it visible.
- **Overdue** is measured against the tier's cadence (`BackupTier` `captureEvery`). The next due times are those the
  coordinator records on the DataSet, in slots counted from midnight UTC.
- **Backups refused** is the state of a data set whose backups a [quota](storage-quotas.md) refuses; it counts as
  failed. Sizes last measured over three hours ago are marked as not current.
- **Finished restores** come from the [records](procedure-runs.md#restore-records) the DataSet's status keeps after
  their Restores are deleted.
- For **a failed run** and each failed step the page says what happened and what to do, from the failure class the
  platform records and its shared catalog, besides the platform's own message.

### Observed data sets

A data set whose points someone else makes ([external points](external-points.md)) shows as **Observed**, never as
Protected, however fresh its points are. The console offers no backup, restore test or restore of it. Its state takes
a color only when a person should act:

| State | When |
| --- | --- |
| `Listing failed`, `Schedule off`, `No point` | As named |
| `Overdue` | The newest point is older than one and a half times the maker's interval |
| `Points removed early` | For one hour after the listing detects an increase; the total stays on the data set |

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

### Switchovers

**Switchovers** shows the record each [switchover](../switchover.md) run writes into its target cluster, its source
cluster or both, while it runs and when a command ends ([The run's record](../switchover.md#the-runs-record)).
Switchovers are cluster-scoped, so the namespace does not narrow the list.

- **The list** shows each run once, newest first: its outcome, the step it is at while it runs or the steps that
  failed, its clusters, and how long it took or has run so far. A run whose source and target both hold a copy shows
  the copy written last and names both clusters.
- **A run's page** shows every phase and step. While the run runs, it names the step the run is at, how long each
  step ran or has run so far, and the time an action step may take. A record that says `Running` but that the run has
  not written for two minutes shows as `Silent`: the command that ran it may have ended without a word, and
  `switchover status` reads its journal.

## Live updates

Every page updates from one server-sent event stream (`GET /events`) scoped like the page. For the stream the console
watches the DataSets, Restores, Backups and the Jobs of their steps in that scope, with the person's token, from the
versions the page was read at. The Switchovers pages also watch the Switchover records (`follow=switchovers`).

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
  updating the data set's store for any restore, and creating a store of its kind in its namespace for a separate
  copy. It stays locked and names the rights you lack when one is missing. Stopping a restore needs the right to
  update the store as well.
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

| Tool | Takes or returns | Served by |
| --- | --- | --- |
| `backup_status` | Optionally `namespace` | A cluster's console and the fleet |
| `list_point_files` | A point: its files, with whether the caller may download them | A cluster's console and the fleet |
| `read_point_file` | A range of one file of at most 1 MiB, as text or a base64 blob | A cluster's console and the fleet |
| `start_backup`, `start_restore_test` | `namespace`, `dataSet`, `reason` | Only a cluster's own console |
| `request_point_drill` | `namespace`, `dataSet`, `requestName`, optionally `point` (the newest sealed one without it) | Only a cluster's own console |
| `request_point_beside` | The same, with `point` and `reason` required | Only a cluster's own console |
| `stop_run` | `namespace`, `run`, `reason` | Only a cluster's own console |

## The status JSON

`GET /api/v1/status` returns the view of `/` as JSON; `?namespace=<namespace>` narrows it to one namespace.

- The field `inventoryScope` is `registeredDataSets`. Stores without a DataSet have no entry.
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
| Switchovers | `list` on `switchovers` (or `get` on one) |
| Sizes and quotas | Nothing further: they come from the DataSets' `status.storage` |

Operators with namespace-only access can open a known namespace from the access prompt. Where a right is missing, an
API does not answer or a cluster does not serve a kind, the page says so instead of showing an empty list. Where the
platform records a fact nowhere (the frozen definition, a step's log after its Pod is gone), the page says so in one
sentence.
