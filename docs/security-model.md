# Security model

## Overview

A backup platform holds every application's data and the means to bring it back, so a weakness in it is a weakness in
all of them. This page states the boundaries Yoink! keeps, what enforces each one and how you can check it. The
[hosting contract](hosting-contract.md) lists what your platform must provide for them to hold. Report a way across
one of them privately ([SECURITY.md](../.github/SECURITY.md)).

## Boundaries

| Boundary | Enforced by |
| --- | --- |
| No key in a cluster can delete a backup | Compliance locks on every bucket; writers only add objects (`If-None-Match: *`, or an Azure grant that may only create); the copier never deletes or replaces an object and sends no lock headers |
| Data is encrypted before it leaves its namespace | The seal Job encrypts each part with age in the data's namespace; the broker hands out presigned PUTs, never a key |
| A namespace reaches only its own backups | The broker reads the namespace from the caller's ServiceAccount token (TokenReview) and grants only that namespace's objects, for one run |
| A cluster reads and writes only its own backups, but for a switchover | Each cluster's broker key writes only its own prefix and site; the copier and reader keys are per site. A `ClusterBackupImport` lets a successor read named data sets of its predecessor's repositories for at most a day, with a reader credential issued for it and the mapped namespaces' keys only |
| Restore targets change nothing | Zero-egress network policy, no ServiceAccount token, and a fail-closed isolation check from inside the target |
| Only the coordinator runs the platform's Jobs | Admission policies reserve the step, seal, fetch, prepare and target accounts, their bindings, Jobs and Pods |
| A step never signs in to the cluster, with one exception | Steps run without a ServiceAccount token, and the coordinator refuses a grant's projected token for the API server's audiences; only an `apiServerToken` grant gives a step a token for the cluster, when the platform's grant, the platform's list of accounts and the account's own annotation all name it (see below) |
| A person acts as themselves | The command line, the console and the MCP server act only with the person's own token; the cluster's RBAC and audit log decide and record |
| No call-home | The program contacts only the stores and APIs you configure: no telemetry, no update check |

## Keys and encryption

Every part of a point is an age file encrypted to two recipients: the trust zone's escrow key, whose private half is
never in a cluster, and the namespace's key, which the broker derives (HKDF-SHA-256) from the cluster's restore master
for the scheduled restore tests. The manifest holds no data and no secret, only sizes and SHA-256 digests. A point's
files lie as chunks, each its own age file under a random ID; which chunk is which, and their plaintext digests, only
the encrypted chunk index says. The chunk boundaries come from a gear table keyed per namespace (HKDF-SHA-256 of the
restore master), so the stored sizes do not reveal a known file, and chunks are never shared across data sets. A disaster
restore needs the escrow key, a reading key for the buckets and the binary: no cluster, no secret store, no sign-in.

Steps hold no storage key. The broker holds the cluster's writer key and signs requests for one object at a time:
uploads only for a seal of a `Backup` that finished its capture, reads only while an unfinished `Restore` names the
point.

A person or agent downloads a point's files without a restore only with the right `get` on `recoverypoints/download` in
its namespace, which reading a point does not include and no built-in role aggregates. The broker decrypts the
download itself, for the archive API's account only, after it asked the cluster with a SubjectAccessReview whether the
person the API server authenticated holds that right; no key leaves it, so the console, the MCP server and the archive
API never hold one. Every download is recorded as an Event on its DataSet, in the broker's log and in its metrics.

## Restore targets

A restore test runs restored data, which may contain anything the app ever stored, including its credentials. The
target must not be able to use them. Four layers hold it:

1. **Network policy.** The chart's isolation policy (AdminNetworkPolicy, Cilium or NetworkPolicy, see the
   [hosting contract](hosting-contract.md#network-isolation)) admits only the step Pods on the services' ports and lets
   targets reach nothing, not even DNS.
2. **No identity.** A target Pod mounts no ServiceAccount token.
3. **Per-Restore credentials.** A target's services take credentials generated for its Restore, which only that
   Restore's step Pods receive. They are what keeps another namespace's step Pods out: the admin and cilium providers'
   cluster-wide policies cannot name the subject's own namespace, so they admit step Pods of any namespace on the
   targets' ports. The kubernetes provider's namespaced policies admit only the namespace's own.
4. **Proof.** Before a service starts, `yoink isolation-check` (`internal/isolation`) runs as its first init container.
   It sends DNS queries over UDP and TCP to the cluster's DNS servers, connects to the API server and to every endpoint
   of the coordinator's `--isolation-probe` flags, each within 2 s, and looks for a mounted token. Only checks that
   reached nothing count as passed: a check that reached a host, found a token, could not tell or left no readable
   report fails the Restore as `TargetNotIsolated` before any restore step runs. `status.isolation` records the outcome
   and every check.

!!! note
    The check is what makes the network policy verifiable: if your network plugin does not enforce the chosen
    provider's policies, every drill fails with `TargetNotIsolated` instead of restoring into a reachable target.

## Admission and authorization

- **Restore admission** lets a person create a `Restore` only if Kubernetes allows that same person to update the store
  the DataSet protects. It stamps the data set's identity onto the request; the coordinator restores only points of that
  identity, and the dispatcher releases a step only while the current DataSet is of it.
- **Imports.** A `Restore` from another cluster's backups (`spec.import`) needs, besides the right to update the store,
  the right to `use` its `ClusterBackupImport`, which only a person with the platform admins' role should hold. The
  import lasts at most a day, lists every pair of data sets it serves, and its Secrets hold a reader credential for the
  other cluster's repositories that never writes or deletes and the keys of the mapped namespaces only. The broker,
  which reads those Secrets in the platform's namespace, checks the import before every read and keeps no verdict on
  it.
- **Step tickets.** A step's Job starts only after the coordinator issues a one-use ticket (a Lease in the journal
  namespace) for the Job's steps in order. An admission policy lets a step account claim only a ticket issued to it, once, for its own Pod.
- **Reserved accounts.** Admission policies reserve `yoink-step`, `yoink-seal`, `yoink-fetch`, `yoink-prepare` and
  `yoink-target`, their bindings, Jobs and Pods to the coordinator.
- **API server tokens.** A procedure whose store is the cluster's own state, such as one that backs up all its
  objects, reads it through the API server. That is the one deliberate exception to "a step never signs in to the
  cluster", because the API server is the only source of that state and no other credential reaches it. A
  `ClusterBackupGrant` rule `apiServerToken` gives the step a token of its subject, a ServiceAccount of the DataSet's
  namespace, and only when three parties agree: the platform's grant names it, the platform lists the account in the
  chart's `coordinator.apiServerTokenAccounts` (the only accounts whose tokens the coordinator's role may request), and
  the account's annotation `yoink-backup.org/api-server-token` names the grant. The coordinator requests the token per
  step with the TokenRequest API, for the API server's audiences, expiring with the step's deadline (at most after
  the grant's `expirationSeconds`, 10 to 60 minutes) and bound to a Secret the step's Job owns, so the API server stops
  accepting it once the Job is gone. What the token may do is what the platform's RBAC gives that account: grant it
  read access only, and keep the account and its namespace to the platform admins, since a reader of all Secrets reads
  every credential of the cluster.
- **Tiers.** Only platform admins may write tiers, plans, sites, stores and retention strategies; app operators choose a
  tier by annotation.
- **Switching an app to restored data** is always a person's act under their own identity. The platform's identities
  never stop an app or change what it serves.

## External points

Points someone else makes, such as a provider's snapshots, hold no lock of the platform's: whoever administers the
provider's account can delete them, and they lie where the store lies. Yoink! therefore lists them and never counts
them: an External DataSet is no registration of its store, no copy of any plan and no part of any quota, and a store
with nothing else is `ObservedOnly`. The list Jobs run in a namespace of their own with the policy's credential, in
the provider's own image by digest; the container that reports the listing holds no credential, and listing
writes nothing to the provider. A point that leaves a listing before the time its maker said it expires is counted
(`yoink_external_points_removed_early_total`), since that is the sign of a deletion by hand.

Restoring an external point makes a copy at the provider and, for a restore test, deletes it again, with a second
credential that could delete a live store. Seven things bound it:

- **The credential is short-lived.** The hosting mints it; a Secret unchanged for longer than `restoreMaxAge` starts
  no restore. Only the restore and release steps get it, never the list or verify steps.
- **A release names only this run's copy.** The platform names the copy (`yoink-copy-<restore>`), accepts its ID only
  from a restore output that reports that name back, refuses an ID that is the store's or the point's, and gives the
  release steps nothing else that names an object.
- **Every call on the copy is checked at the provider first.** Right before each release and close step, and each
  restore step that names the copy, the procedure's inspect step reads the object the copy's ID names, and the step's
  own program starts its tool only when that object carries this run's copy ID and `yoink-copy-<restore>` name. A
  procedure that restores must declare the inspect, so no step acts on an object the run did not make.
- **A public copy is not read.** Verify does not start while the copy is not shown reachable only privately, and the
  record holds the seconds it was exposed.
- **A public copy is not kept.** A copy that is not shown reachable only privately when its restore ends, however
  it ends, is closed by the procedure's close action or released. The data set warns from the start of the restore
  steps until then (`ExternalCopyPublic`), and the warning outlives the Restore: deleting it removes nothing.
- **A lost copy is looked for.** A copy its restore steps did not report is found by its name in the list action's
  output, where the procedure declares how that shows copies. Without that declaration the platform cannot find it:
  the data set warns until a person removes the copy at the provider and confirms it.
- **The store's credential stays scoped.** Verify gets exactly the granted keys, in a Secret its Job owns. A
  credential the restore steps set on the copy itself is a run secret: random per Restore, given only to the restore,
  verify and close steps that name it, redacted from what they write, and deleted when the Restore ends.

The copy's isolation is its provider's, which the record states (`isolation: provider`).

## Roles

Every Kubernetes request a component makes is declared in `internal/permissions/declared`, and every package's tests
fail on a request their roles do not grant. The chart's roles are generated from those declarations, so they grant
exactly what the code uses. Review the coordinator's role in particular: it reads Secrets and creates Jobs, Pods,
Services, RoleBindings and Secrets in the namespaces it protects. Its role `yoink-coordinator-api-tokens`, which exists
only when `coordinator.apiServerTokenAccounts` names accounts, lets it request tokens of exactly those accounts.

## Logs

A step's tool writes its error output to the step's container; its standard output carries data and goes only where
the procedure says. The coordinator keeps each attempt's log as a `StepLog` of the archive API, encrypted in a log bucket
outside the cluster's state, readable only by a person who may read the namespace's Pod logs. Exclude the step and
target containers from your cluster's log shipping: their output may quote data.

## Further reading

- [Concepts](concepts.md)
- [Hosting contract](hosting-contract.md)
- [Reference](reference.md)
