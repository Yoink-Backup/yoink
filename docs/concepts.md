# Concepts

## Overview

This page explains the resources Yoink! works with and how they fit together. Read it before you install: the
[quickstart](quickstart.md) and [operations](operations.md) pages assume these terms. Every resource is in the API group
`backup.yoink-backup.org/v1alpha2`, except the archive API's (`archive.yoink-backup.org/v1alpha1`). The
[reference](reference.md) describes each part in full.

Yoink! separates three roles:

| Role | Decides | Through |
| --- | --- | --- |
| Platform admin | Where backups go, how often, how long they are kept, how they are tested, how much they may store | Cluster-scoped tiers, plans, sites, stores, retention strategies, procedures, enrollment policies, storage quotas |
| App operator | Which tier protects the app's data, and how much one data set may store within the namespace's quota | The annotation `yoink-backup.org/tier` on the namespace or the store; the DataSet's `spec.quota` |
| Person restoring | When to test or restore, and why | A `Restore` (or a `Backup` on demand) made with their own identity |

## What is protected

A **store** is a Kubernetes object that holds data: a database cluster of an operator, a bucket claim, a volume
claim. Which kinds count as stores is the hosting's choice (its enrollment policies and procedures, see the
[hosting contract](hosting-contract.md#subject-kinds)).

A **DataSet** registers one store for protection. It names its subject (the store's `apiVersion`, `kind` and `name`),
its inputs (the store's credentials and other objects a backup reads), its procedure and its tier. Enrollment creates
DataSets for you; you rarely write one by hand.

A DataSet's points are the platform's own unless it says otherwise. `spec.points: External` declares that someone
else makes them, such as the snapshots a store's provider takes on its own schedule: Yoink! never captures, copies or
retains such points, and they hold no lock of the platform's.

!!! warning
    An External DataSet is no backup of record. It registers no protection of its store and counts as no copy of any
    plan: only the store's Sealed DataSet does. A DataSet stays Sealed or External for good.

An External DataSet that is only **observed** names a `spec.source` instead of a subject and a procedure. Yoink! then
reads how old the newest point there is and serves the data set's age against the interval you expect, so the alert
that judges your backups' age judges it too. Nothing of an observed data set is tested or restored. The one source so
far is `objectPrefix`, the newest object under a prefix of a bucket (see the
[reference](reference/copier-and-age-reader.md#observed-data-sets)).

An **ExternalPointPolicy** observes the points a provider makes of a whole kind of store, such as the snapshots of
every managed database. It names the stores, a procedure of External points whose `list` action lists the points
with the provider's own tool, and the credential the listing runs with. Enrollment registers one External DataSet per
store beside its Sealed one, and the coordinator records in each how many points there are, how old the newest is,
where they lie and the schedule the provider follows. The platform reads that schedule and never sets it (see the
[reference](reference/external-points.md)).

**Enrollment** (`yoink enrollment`) reads the admins' `BackupEnrollmentPolicy` objects, finds matching stores through
the metadata API and registers each as a DataSet. The tier comes from the store's own `yoink-backup.org/tier`
annotation, else its namespace's, else the policy's cluster default. A value that names no tier leaves the DataSet
`InvalidAnnotation`. An opt-out keeps the DataSet and its points.

## How a backup is made

A **procedure** (`BackupProcedure` in a namespace, `ClusterBackupProcedure` for the whole cluster) describes how to back
up and restore one kind of store: its `capture` steps, its `restore` and `verify` steps, optional `prepare` steps,
optional named extra actions that work on a point (`actions.extra.<name>`, run by a person's replay),
whether a restore `beside` the live data is safe, and which failures its tool's error output reveals. A step is a
command in a **runtime** (`BackupRuntime`, `ClusterBackupRuntime`): a container image pinned by digest, the store's own
project's upstream image or another project's, such as an interpreter's, unchanged, with files declared inline such as
the procedure's scripts (`files`). Each step names the one runtime it runs in, and steps hand each other files in
`/work`. Yoink builds no image for a store: everything a procedure needs is declared in these resources. A procedure
that changes may declare the earlier generations its points froze replaced (`replaces`), so they restore with it, and a
runtime may declare an earlier image replaced. The coordinator proves each such replacement: it runs a restore test of
the oldest and the newest retained point of every replaced generation or image of every data set, one at a time in the
cluster, and records the results on the declaration's status (condition `ReplacementsVerified`).

A step gets credentials only through a **grant** (`ClusterBackupGrant`), which says per subject kind which Secret of the
namespace holds the credential and which keys the step receives, and a **binding format** (`ClusterBindingFormat`),
which maps those keys to environment variables and files. Neither the procedure nor the app operator names a Secret.

The **coordinator** (`yoink coordinator`) runs the schedule. For every registered DataSet it creates one **Backup** per
slot of its tier's interval, freezes the declarations the run uses (procedure, runtimes, grants, target profile) into
an immutable catalog, runs each capture step as a Job in the data's namespace under the account `yoink-step`, and then
seals the point: a seal Job (`yoink-seal`) cuts every file the steps wrote into content-defined chunks, stores each
chunk the data set's newest point does not hold already, compressed and encrypted, in the objects repository, and
writes the point's index of its files and chunks, with its manifest last, into the repository. The point is then
immutable. What the steps needed in the cluster while they ran (the frozen catalog, each step group's plan and
approval) goes once the run has ended, so a kept Backup or Restore costs the cluster's store only its own object. Three backups of a database that changed a little need about one copy of it plus the changed chunks.

!!! warning
    Procedures must not compress backup data. Write dumps and archives uncompressed (`pg_dump --compress=0`, a plain
    tar): the platform compresses each chunk itself, at the level the tier allows. A compressed file differs throughout
    after a small change, so none of its chunks is found again in the next point and every backup stores a full copy.

How chunks are compressed is CRD data: a tier's `compression` sets the default and the range (algorithm `zstd` with a
level, or `none`), and a procedure or a DataSet chooses within it ([reference](reference/repository.md#chunks-and-compression)).

The **broker** is the one holder of the cluster's writer key. Steps hold no storage key: the seal and fetch Jobs ask the
broker, which checks their ServiceAccount token and hands out presigned requests for exactly one run's objects.

## Where backups go

| Resource | Scope | What it is |
| --- | --- | --- |
| `BackupStore` | cluster | One bucket: its backend's driver (`s3`, `azureBlob`, `gcs`), endpoint and its compliance lock in days |
| `BackupSite` | cluster | A failure domain with its stores by store class (the chart's `points`, `objects` and `records`) |
| `BackupPlan` | cluster | The copies of a point: each copy names a site and a store class, and where it reads from |
| `RetentionStrategy` | cluster | Which points each copy keeps for how long (`calendar/v1`: daily, weekly, monthly windows) |
| `BackupTier` | cluster | What an app operator chooses: an interval (`captureEvery`), a plan, a retention strategy and restore-test rules |

A plan has exactly one copy that reads from `capture`: the copy at the cluster's own site, which the seal writes. The
**copier** (`yoink copier`) writes every other copy, unchanged, from the copies it reads from. It sends no lock headers;
each bucket's default compliance lock locks the copy from the copier's write. The **reader** (`yoink reader`) checks
every copy's presence and lock and serves metrics on the backups' age, their copies and their restore tests.

A point's objects are encrypted with [age](https://age-encryption.org/v1) to two recipients: the escrow key of the trust
zone, whose private half lies only in your escrow, and the namespace's key, which the broker derives for the scheduled
restore tests. A **repository** is a bucket of one site and one retention class; it is its own catalog, so one program
finds and restores a point from the bucket alone.

## How much is stored

Every recovery point has two sizes. Its **logical** size is what it captured, before compression and encryption: what
a restore of it writes. Its **stored** size is what the repositories hold for it, per copy and site: the copy's own
objects and every object it references.

!!! note
    The points of one data set share chunks, and a point's stored size counts the chunks it shares in full. So the
    points' stored sizes add up to more than their data set holds. A copy's **unique** size counts only what no other
    point of the data set at that site references: what the site holds for that point alone.

What a data set holds is therefore measured on its own, never summed from its points: the reader counts every object
of the data set in each repository, per site.

### Storage quotas

A **storage quota** limits the stored bytes of a scope: what the platform's own repositories hold of it, all copies at
all sites. No quota means no limit. Points the platform only observes and did not make count toward no quota.

| Level | Set by | Through |
| --- | --- | --- |
| The cluster | Platform admin | A `BackupQuota` of scope `Cluster` |
| A namespace | Platform admin | A `BackupQuota` of scope `Namespace`, for the namespaces it names or for every one |
| One data set | App operator | The DataSet's `spec.quota` |

`BackupQuota` is cluster-scoped, so a namespace's operators cannot raise their own limit. Every quota that applies to
a data set applies at once, and the one with the least room left **binds**. A data set's own quota therefore never
allows more than its namespace's: it can only narrow it.

!!! warning
    A quota never deletes a backup. The repositories lock every object until its retention ends, so nothing over a
    quota can be removed early, and stopping backups to stay below a limit would trade a storage bill for lost
    recovery points.

So a quota reports first and stops only when you ask it to:

- At 80 % of its limit a scope is in state `Warning`, at its limit `Exceeded`. Backups go on.
- A quota with `enforcement: Refuse` refuses new captures in its scope while it is exceeded, and a cluster's or
  namespace's also the enrollment of new data sets there. The DataSet's status names the quota; existing points stay
  restorable, and backups start again once the scope is below its limit.
- Each scope also shows its **projected** size: what it will hold once as much expires as is written, from its recent
  growth and its repositories' locks. A projection over the limit says the quota will be exceeded before it is.

## How a backup is tested and restored

A **Restore** asks for one recovery point of one DataSet, in one mode:

| Mode | What happens |
| --- | --- |
| `drill` | Restores into a throwaway target that can reach nothing, verifies it, removes it, and writes a record |
| `beside` | Restores into a new copy next to the live data; only for kinds whose procedure declares `beside`, the new store it creates |
| `into` | Takes a final point and restores it into another existing, empty store of the namespace; with `spec.import`, restores another cluster's point into the data set's own store instead, and takes no final point; only on a person's request with a reason |
| `recover` | Overwrites the data set's own store with a chosen point, after a final point of what it holds and a drill of the chosen one; only for kinds whose procedure declares `recover`, on a person's request with a reason |

A **restore test** is a drill the coordinator schedules from the tier's `restoreTests` rules. It runs the same steps as
a person's restore. The coordinator fetches the point (`yoink-fetch`), runs the procedure's `prepare` steps, starts the
**target profile**'s services and runs the `restore` and `verify` steps against them.

A procedure may name the step output that counts what its restore wrote (`spec.restoredCount`, a string output of a
restore or verify step). A restore whose count is 0 succeeds with the reason `RestoredNothing` instead of `Verified`,
in a Restore's status, a replay's report and a switchover's step, so a restore that took nothing of its point is never
mistaken for a full one.

A **target profile** (`RecoveryTargetProfile`, `ClusterRecoveryTargetProfile`) says what a restore runs against: the
**recovery services** (`ClusterRecoveryService`, or a namespace's `RecoveryService`), each one Pod on a request-scoped
volume with generated credentials. Before a service starts, its first init container runs `yoink isolation-check`,
which proves from inside the target that it reaches no DNS server, no API server and none of the endpoints you name.
A target that reaches anything fails the restore as `TargetNotIsolated` before any data is restored
([security model](security-model.md#restore-targets)).

**Restore admission** (`yoink restore-admission`) checks every new Restore: the person must be allowed to update the
store the DataSet protects, and the webhook stamps the data set's identity onto the request.

## Reading the history

The **archive API** (`yoink api`, an aggregated Kubernetes API) serves two read-only kinds through the API server, so
`kubectl`, the console and the MCP server read with the person's own identity:

- `StepLog`: what one attempt of a step wrote to its error output, kept encrypted in a log bucket outside the cluster's
  state, readable by whoever may read the namespace's Pod logs.
- `RecoveryPoint`: one point in the repositories, with its copies, their state and their locks, listed even after its
  Backup or DataSet is gone.

The **console** (`yoink web`) shows data sets, runs, recovery points and restore history for one cluster or a fleet. It
acts only with the signed-in person's token; its forms create the same `Backup`, `Restore` and stop requests as the
command line.

## Further reading

- [Hosting contract](hosting-contract.md): what your platform must provide.
- [Security model](security-model.md): the boundaries these parts keep.
- [Reference](reference.md): every component, command and format.
