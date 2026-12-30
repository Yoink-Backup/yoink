# Concepts

This page explains the resources and parts of Yoink!, why they are divided as they are and how they fit together. It
is for anyone who is about to install, operate or use the platform: the [quickstart](quickstart.md) and the
[how-to guides](operations.md) use these terms, and the [reference](reference.md) describes each part in full.

The program is one static binary written in Go, because a restore has to run where nothing of the platform is
available: there is no interpreter, runtime or package to install, and nothing to fetch when it starts. One machine
builds it for Linux, macOS and Windows on amd64 and arm64 without cgo, and the build is reproducible, so a workstation
that cannot reach the platform can check the binary against the build's checksums.

Yoink! separates three roles:

| Role | Decides | Through |
| --- | --- | --- |
| Platform admin | Where backups go, how often, how long they are kept, how they are tested, how much they may store | Cluster-scoped tiers, plans, sites, backup stores, retention strategies, procedures, enrollment policies, storage quotas |
| App operator | Which tier protects the app's data, and how much one data set may store within the namespace's quota | The annotation `yoink-backup.org/tier` on the namespace or the store; the DataSet's `spec.quota` |
| Person restoring | When to test or restore, and why | A `Restore` (or a `Backup` on demand) made with their own identity |

Every kind has the API version `backup.yoink-backup.org/v1alpha2`, except the archive API's kinds
(`archive.yoink-backup.org/v1alpha1`). The [resources](resources.md) pages list every field of every kind.

## What is protected

| Term | Meaning |
| --- | --- |
| **Store** | A Kubernetes object that stands for stored data, such as an operator's database cluster, a bucket claim or a volume claim. Which kinds count is the hosting's choice ([hosting contract](hosting-contract.md#subject-kinds)) |
| **DataSet** | Registers one store for protection: its subject (the store's `apiVersion`, `kind` and `name`), its inputs (the credentials and other objects a backup reads), its procedure and its tier |
| **Enrollment** | `yoink enrollment` reads the admins' `BackupEnrollmentPolicy` objects, finds matching stores through the metadata API and registers each as a DataSet. A DataSet is therefore rarely written by hand |

Enrollment takes a DataSet's tier from the first of these that is set:

1. the store's own annotation `yoink-backup.org/tier`,
2. the annotation of the store's namespace,
3. the policy's cluster default.

An annotation value that names no tier leaves the DataSet in the state `InvalidAnnotation`. After an opt-out, the
DataSet and its points are kept. [Enroll data](how-to/enroll-data.md) has the commands.

### Points someone else makes

Yoink! makes a DataSet's points (`Sealed`) unless the DataSet declares `spec.points: External`: then a provider makes
them, such as the snapshots a store's provider takes on its own schedule.

| | Sealed | External | External, observed only |
| --- | --- | --- | --- |
| Who makes the points | Yoink! | A provider | A provider |
| Captured, copied, retained, locked by Yoink! | Yes | No | No |
| Counts as a copy of a plan | Yes | No | No |
| Restore-tested | Yes | By the tier's rules for external points | No |
| Declares | A subject and a procedure | A subject and a procedure of External points | A `spec.source` instead |

!!! warning
    An External DataSet is no backup of record. It registers no protection of its store: only the store's Sealed
    DataSet does. A DataSet stays Sealed or External for good.

- With an **observed** data set, the alert on the backups' age also covers a backup someone else makes: the reader
  reads the age of the newest point at the source and serves it as a metric beside the expected interval. The one
  source so far is `objectPrefix`, the newest object under a prefix of a bucket
  ([reference](reference/copier-and-age-reader.md#observed-data-sets)).
- An **ExternalPointPolicy** declares how Yoink! observes the points a provider makes of every store of a kind. The
  policy names the stores, a procedure whose `list` action lists the points with the provider's own tool, and the
  credential the listing runs with. Enrollment registers one External DataSet per store beside the store's Sealed one.
  The coordinator records in each External DataSet how many points there are, how old the newest is, where they lie and
  the schedule the provider follows; the coordinator reads that schedule and never sets it
  ([reference](reference/external-points.md)).

## How a backup is made

![The coordinator runs the capture steps in the data's namespace, the seal stores the encrypted point through the broker, the copier writes the other copies and the reader checks them](figures/backup-flow.svg)

A **procedure** declares how to back up and restore one kind of store: its steps, the **runtimes** (images) the steps
run in, and the **grants** and **binding formats** through which the steps get the store's credential. A procedure is
data in resources, and Yoink! builds no image for any store. A step is one command in one runtime, steps hand each
other files in `/work`, and neither the procedure nor the app operator names a Secret.
[Procedures](procedures.md) explains why, and lists what each resource declares.

The **coordinator** (`yoink coordinator`) makes the scheduled backups. For every registered DataSet and every slot of
its tier's interval the coordinator:

1. creates one **Backup**;
2. freezes the declarations the run uses (procedure, runtimes, grants, target profile) into an immutable catalog;
3. runs each capture step as a Job in the data's namespace, under the account `yoink-step`;
4. seals the point: a seal Job, under the account `yoink-seal`, cuts the steps' files into content-defined chunks,
   stores each chunk the data set's newest point does not hold already, compressed and encrypted, and writes the
   point's index and, last, its manifest. An artifact a step writes on its standard output streams into the seal while
   the step writes it, so no run volume holds it. The point is then immutable;
5. removes what the steps needed in the cluster (the frozen catalog, each step group's plan and approval), so a kept
   Backup or Restore leaves only its own object in the cluster.

Only the **broker** holds the cluster's writer key. Steps hold no storage key: the seal and fetch Jobs ask
the broker, which checks their ServiceAccount token and hands out presigned requests for exactly one run's objects.

Points of one data set share chunks: three backups of a database that changed a little store about one copy of the
database plus the changed chunks.

!!! warning
    Sharing chunks is why a procedure must not compress backup data: it writes dumps and archives uncompressed
    (`pg_dump --compress=0`, a plain tar). A compressed file differs throughout after a small
    change, so none of its chunks is found again and every backup stores a full copy. The platform compresses each
    chunk itself: a tier's `compression` sets the default and the range (`zstd` with a level, or `none`), and a
    procedure or a DataSet chooses within it ([reference](reference/repository.md#chunks-and-compression)).

A procedure or a runtime that changes may declare its earlier generations or images replaced (`replaces`), so the points
taken with them restore with the new one. The coordinator verifies each replacement: it restore-tests the oldest stored
and the newest retained point of every replaced generation or image of every data set, one at a time, and records the
results on the declaration's status (condition `ReplacementsVerified`).

## Where backups go

![A DataSet names a procedure and a tier; the tier names a plan and a retention strategy; the plan's copies each name a site, whose stores are buckets](figures/resources.svg)

The placement is five cluster-scoped resources, of which an app operator names only one, the tier:

| Resource | Scope | What it is |
| --- | --- | --- |
| `BackupStore` | cluster | One bucket: its backend's driver (`s3`, `azureBlob`, `gcs`), endpoint and its compliance lock in days |
| `BackupSite` | cluster | A failure domain with its backup stores by store class (the chart's `points`, `objects` and `records`) |
| `BackupPlan` | cluster | The copies of a point: each copy names a site and a store class, and what it is copied from (`from`) |
| `RetentionStrategy` | cluster | Which points are kept in each copy, and for how long (`calendar/v1`: daily, weekly, monthly windows) |
| `BackupTier` | cluster | What an app operator chooses: an interval (`captureEvery`), a plan, a retention strategy and restore-test rules |

The chart renders them from its values. This is the placement of the [quickstart](quickstart.md)'s lab
([examples/kind/values.yaml](../examples/kind/values.yaml)): a backup every six hours, two copies of every point in two
failure domains, each kept for a day, and a daily restore test of the latest point.

```yaml
storageCatalog:
  plans:
    lab:
      copies:
        - {name: local, siteRef: site-a, storeClass: points, from: [capture]}
        - {name: remote, siteRef: site-b, storeClass: points, from: [local]}
      recordCopies:
        - {siteRef: site-a, storeClass: records}
      requiredIndependentDomains: 2
  retentionStrategies:
    lab:
      engine: calendar/v1
      windows:
        - {select: {everySealedPoint: true}, keepFor: 1d, copies: [local, remote]}
  tiers:
    lab: {interval: 6h, planRef: lab, retentionRef: lab, restoreTest: {interval: 24h, select: [latest]}}
```

- A plan has exactly one copy whose `from` is `capture`: the copy at the cluster's own site, which the seal writes.
- The **copier** (`yoink copier`) writes every other copy, unchanged, from the copies its `from` names. The copier
  sends no lock headers: each bucket's default compliance lock locks the copy from the copier's write.
- The **reader** (`yoink reader`) checks every copy's presence and lock and serves metrics on the backups' age,
  their copies and their restore tests.
- A **repository** is a bucket of one site and one retention class. The bucket is also the repository's catalog, so
  the program finds and restores a point from the bucket alone.
- A point's objects are encrypted with [age](https://age-encryption.org/v1) to two recipients: the escrow key of the
  trust zone, whose private half lies only in the hosting's escrow, and the namespace's key, which the broker derives
  for the scheduled restore tests ([security model](security-model.md#keys-and-encryption)).

## How much is stored

Every point has three sizes:

| Size | Counts |
| --- | --- |
| **Logical** | What the point captured, before compression and encryption: what a restore of it writes |
| **Stored** | What the repositories hold for it, per copy and site: the copy's own objects and every object it references |
| **Unique** | Only what no other point of the data set at that site references: what the site holds for that point alone |

!!! note
    The points of one data set share chunks, and a point's stored size counts the chunks it shares in full. So the
    points' stored sizes add up to more than their data set holds. What a data set holds is therefore measured on
    its own: the reader counts every object of the data set in each repository, per site.

### Storage quotas

A **storage quota** limits the stored bytes of a scope: what the platform's own repositories hold of it, all copies
at all sites. No quota means no limit. Points the platform only observes count toward no quota.

| Scope | Set by | Through |
| --- | --- | --- |
| The cluster | Platform admin | A `BackupQuota` of scope `Cluster` |
| A namespace | Platform admin | A `BackupQuota` of scope `Namespace`, for the namespaces it names or for every one |
| One data set | App operator | The DataSet's `spec.quota` |

Every quota that applies to a data set applies at once, and the one with the least room left **binds**.
`BackupQuota` is cluster-scoped, so a namespace's operators cannot raise their own limit: a data set's own quota can
only narrow its namespace's.

!!! warning
    A quota never deletes a backup. The repositories lock every object until its retention ends, so nothing over a
    quota can be removed early.

A quota only reports, unless it declares `enforcement: Refuse`:

| State | When | Effect |
| --- | --- | --- |
| `Warning` | At 80 % of the limit | None. Backups go on |
| `Exceeded` | At the limit | None, unless the quota says `enforcement: Refuse` |
| `Exceeded` with `enforcement: Refuse` | At the limit | New captures in the scope are refused, and for a cluster's or namespace's quota also the enrollment of new data sets. The DataSet's status names the quota. Existing points stay restorable, and backups start again once the scope is below its limit |

Each quota's status also reports its scope's **projected** size: what the scope is expected to hold once as much
expires as is written, computed from its recent growth and its repositories' locks. A projection over the limit
announces that the quota will be exceeded, before it is ([reference](reference/storage-quotas.md)).
[Set storage quotas](how-to/set-storage-quotas.md) has the steps.

## How a backup is tested and restored

A **Restore** asks for one point of one DataSet, in one mode:

| Mode | What happens |
| --- | --- |
| `drill` | Restores into a throwaway target that can reach nothing, verifies it, removes it, and writes a record |
| `beside` | Restores into a new copy next to the live data; only for kinds whose procedure declares `beside`, the new store the coordinator creates |
| `into` | Takes a final point of the data set and restores that point into another existing, empty store of the namespace; with `spec.import`, restores another cluster's point into the data set's own store instead, and takes no final point; only on a person's request with a reason |
| `recover` | Overwrites the data set's own store with a chosen point, after a final point of what it holds and a restore test of the chosen one; only for kinds whose procedure declares `recover`, on a person's request with a reason |

A **restore test** is a Restore in mode `drill`. The coordinator schedules restore tests from the tier's `restoreTests`
rules, of the newest, the oldest or a random kept point, at the capture site or from [the copy at another
site](reference/procedure-runs.md#which-copy-a-restore-test-reads), and a person can ask for one. Either way these steps
follow:

1. The coordinator fetches the point (`yoink-fetch`).
2. The coordinator runs the procedure's `prepare` steps.
3. The coordinator starts the services of the **target profile** (`RecoveryTargetProfile`,
   `ClusterRecoveryTargetProfile`): the **recovery services** (`RecoveryService`, `ClusterRecoveryService`), each one
   Pod on a request-scoped volume with generated credentials.
4. Before a service starts, the service's first init container runs `yoink isolation-check`, which proves from inside
   the target that the target reaches no DNS server, no API server and none of the endpoints the hosting names. A
   target that reaches anything fails the restore as `TargetNotIsolated` before any data is restored
   ([security model](security-model.md#restore-targets)).
5. The coordinator runs the `restore` and `verify` steps against the services.

| Part | What it adds |
| --- | --- |
| **Restore admission** (`yoink restore-admission`) | A webhook that checks every new Restore: the person must be allowed to update the store the DataSet protects, except for a restore test, which needs only the right to create Restores. The webhook stamps the data set's identity onto the Restore |
| `spec.restoredCount` of a procedure | Names the step output that counts what the restore wrote. A restore whose count is 0 succeeds with the reason `RestoredNothing` instead of `Verified`, in a Restore's status and a replay's report, so a restore that took nothing of its point is never mistaken for a full one |

## Reading the history

The **archive API** (`yoink api`, an aggregated Kubernetes API) serves two read-only kinds through the API server,
so `kubectl`, the console and the MCP server read with the person's own identity:

| Kind | What it is |
| --- | --- |
| `StepLog` | What one attempt of a step wrote to its error output, kept encrypted in a log bucket outside the cluster's state, readable by whoever may read the namespace's Pod logs |
| `RecoveryPoint` | One point in the repositories, with its copies, their state and their locks, listed even after its Backup or DataSet is gone |

The **console** (`yoink web`) shows data sets, runs, recovery points and restore history for one cluster or a fleet.
It acts only with the signed-in person's token; its forms create the same `Backup`, `Restore` and stop requests as
the command line.

## Further reading

- [Procedures](procedures.md): why a procedure is data and what it declares.
- [Hosting contract](hosting-contract.md): what the hosting provides.
- [Security model](security-model.md): the boundaries these parts keep.
- [Reference](reference.md): every component, command and format.
