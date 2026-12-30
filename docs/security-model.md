# Security model

This page explains the boundaries Yoink! keeps, the threat each one answers, what enforces it and how its hold can
be checked. It is for security reviewers and for platform admins who must judge what a compromised key, namespace or
restored copy could reach. A backup platform holds every application's data and the means to bring it back, so a
weakness in it is a weakness in all of them.

The [hosting contract](hosting-contract.md) lists what the hosting must provide for the boundaries to hold. Report a
way across a boundary privately ([SECURITY.md](../.github/SECURITY.md)).

## Boundaries

The boundaries, each with what enforces it:

| Boundary | Enforced by |
| --- | --- |
| No key in a cluster can delete a backup | Compliance locks on every bucket; writers only add objects (`If-None-Match: *`, or an Azure grant that may only create); the copier never deletes or replaces an object and sends no lock headers |
| Data is encrypted before it leaves its namespace | The seal Job encrypts each part with age in the data's namespace; the broker hands out presigned PUTs, never a key |
| A namespace reaches only its own backups | The broker reads the namespace from the caller's ServiceAccount token (TokenReview) and grants only that namespace's objects, for one run |
| A cluster reads and writes only its own backups, except through an import | Each cluster's writer key reaches only its own prefix and site; the copier and reader keys are per site, and so are the broker's test reader keys. A `ClusterBackupImport` lets a cluster read named data sets of another cluster's repositories for at most a day ([imports](#imports)) |
| A restore test's target reaches nothing | Zero-egress network policy, no ServiceAccount token, and a fail-closed isolation check from inside the target ([restore targets](#restore-targets)) |
| Only the coordinator runs the platform's Jobs | Admission policies reserve the accounts `yoink-step`, `yoink-seal`, `yoink-fetch`, `yoink-prepare` and `yoink-target`, their bindings, Jobs and Pods to the coordinator |
| A step never signs in to the cluster, with one exception | Steps run without a ServiceAccount token, and the coordinator refuses a grant's projected token for the API server's audiences; only an `apiServerToken` grant gives a step a token for the cluster ([API server tokens](#api-server-tokens)) |
| A person acts as themselves | The command line, the console and the MCP server act only with the person's own token; the cluster's RBAC and audit log decide and record |
| The console and MCP server recover or preserve only what a plan showed | The second call takes the plan's signed confirmation, bound to the caller and the state the plan read, which expires and works once ([web](reference/web-status-and-api.md#plan-first-then-confirm)). It binds no one who writes to the cluster's API themselves |
| No call-home | The program contacts only the stores and APIs the hosting configures: no telemetry, no update check |

## Keys and encryption

![Which component holds which key and what it reaches in the repositories](figures/security-keys.svg)

| Key | Held by | Used for |
| --- | --- | --- |
| The trust zone's escrow key (age) | The hosting's escrow; its private half is never in a cluster | Every part of every point is an age file encrypted to it |
| The namespace's key (age) | The broker, which derives it (HKDF-SHA-256) from the cluster's restore master | The second recipient of every part, for the scheduled restore tests |
| The cluster's writer key | The broker alone | Signing requests for one object at a time, at the capture site only. Steps hold no storage key |
| A test reader key per further site, where restore tests name one (none by default) | The broker alone | Signing reads of the copies at that site for those restore tests. It writes nothing |
| The copier's, the reader's and the archive API's keys | Each component, its own | [What each may do](hosting-contract.md#keys) |

The broker signs for one object only while a run needs it:

- **Uploads** only for a seal of a `Backup` that finished its capture.
- **Reads** only while an unfinished `Restore` names the point.
- **Reads at another site than the capture site** only while the unfinished `Restore` is a restore test whose schedule
  names that site. Only the scheduler sets a schedule, from a tier's rule, and no one can change it afterwards. The
  broker never answers from another copy than the named one, and never uses the writer key for it.

For a scheduled restore test of an older point the broker also names one of a data set's points to the coordinator,
from the capture site's listing and manifests. For the replacement checks it names a data set's oldest kept point of
each procedure generation and set of runtimes, with the names and digests the point's catalog froze. It grants and
decrypts nothing with either answer.

Whoever reads a repository without a key learns little from it:

- The manifest holds no data and no secret, only sizes and SHA-256 digests.
- A point's files are stored as chunks, each its own age file under a random ID. Only the encrypted chunk index says
  which chunk is which and what their plaintext digests are.
- The chunk boundaries come from a gear table keyed per namespace (HKDF-SHA-256 of the restore master), so the stored
  sizes do not reveal a known file. Chunks are never shared across data sets.

A disaster restore needs the escrow key, a reading key for the buckets and the binary: no cluster, no secret store, no
sign-in ([Restore without the cluster](how-to/restore-without-the-cluster.md)).

### Downloads

A person or agent downloads a point's files without a restore only with the right `get` on `recoverypoints/download`
in the point's namespace, which reading a point does not include and no built-in role aggregates.

- The broker decrypts the download itself, for the archive API's account only, after it asked the cluster with a
  SubjectAccessReview whether the person the API server authenticated holds that right.
- For a download no key leaves the broker, so the console, the MCP server and the archive API never hold one.
- Every download is recorded as an Event on its DataSet, in the broker's log and in its metrics.

## Restore targets

A restore test runs restored data, which may contain anything the app ever stored, including its credentials. The
target must not be able to use them. Four layers prevent that:

1. **Network policy.** The chart's isolation policy (AdminNetworkPolicy, Cilium or NetworkPolicy, see the
   [hosting contract](hosting-contract.md#network-isolation)) admits only the step Pods on the services' ports and lets
   targets reach nothing, not even DNS.
2. **No identity.** A target Pod mounts no ServiceAccount token.
3. **Per-Restore credentials.** A target's services take credentials generated for its Restore, which only that
   Restore's step Pods receive. These credentials are what keeps another namespace's step Pods out: the admin and
   cilium providers' cluster-wide policies cannot name the subject's own namespace, so they admit step Pods of any
   namespace on the targets' ports. The kubernetes provider's namespaced policies admit only the namespace's own.
4. **Proof.** Before a service starts, `yoink isolation-check` (`internal/isolation`) runs as its first init container.
   Only checks that reached nothing count as passed.

The isolation check:

- sends DNS queries over UDP and TCP to the cluster's DNS servers;
- connects to the API server and to every endpoint of the coordinator's `--isolation-probe` flags, each within 2 s;
- looks for a mounted token.

A check that reached a host, found a token, could not tell or left no readable report fails the Restore as
`TargetNotIsolated` before any restore step runs. `status.isolation` records the outcome and every check.

!!! note
    The check is what makes the network policy verifiable: if the network plugin does not enforce the chosen
    provider's policies, every restore test fails with `TargetNotIsolated` instead of restoring into a target that
    reaches something.

## Admission and authorization

| Subject | Rule |
| --- | --- |
| Restore admission | A person creates a `Restore` only if Kubernetes allows that same person to update the store the DataSet protects. A restore test (`mode: drill`) needs only the right to create Restores, since it restores into a private target and never touches the live data. Admission stamps the data set's identity onto the request; the coordinator restores only points of that identity, and the coordinator's dispatcher releases a step only while the current DataSet has that identity |
| Step tickets | A step's Job starts only after the coordinator issues a one-use ticket (a Lease in the journal namespace) for the Job's steps in order. An admission policy lets a step account claim only a ticket issued to it, once, for its own Pod |
| Preservations | A person with ClusterRole `yoink-point-preserver` in a namespace creates a `Preservation` there. Admission records who asked, the request cannot change, and only the copier writes its status. Its reason and requester are stored unencrypted beside the locked copy. ClusterRole `yoink-preservation-remover` deletes the object, not the copy, which ends its measuring |
| Tiers | Only platform admins may write tiers, plans, sites, stores and retention strategies; app operators choose a tier by annotation |
| Switching an app to restored data | Always a person's act under their own identity. The platform's identities never stop an app or change what it serves |

### Imports

A `Restore` from another cluster's backups (`spec.import`) needs, besides the right to update the store, the right to
`use` its `ClusterBackupImport`, which only a person with the platform admins' role should hold. The import:

- lasts at most a day and lists every pair of data sets it serves;
- has Secrets that hold a reader credential for the other cluster's repositories, which never writes or deletes, and
  the keys of the mapped namespaces only;
- is checked by the broker, which reads those Secrets in the platform's namespace, before every read. The broker
  keeps no verdict on it.

### API server tokens

The steps of a procedure whose store is the cluster's own state, such as all the cluster's objects, read that state
through the API server. That is the one deliberate exception to "a step never signs in to the cluster", because the
API server is the only source of that state and no other credential reaches it.

A `ClusterBackupGrant` rule `apiServerToken` gives the step a token of its subject, a ServiceAccount of the DataSet's
namespace, only when three declarations agree:

1. The platform's grant declares the rule.
2. The platform lists the account in the chart's `coordinator.apiServerTokenAccounts`, the only accounts whose tokens
   the coordinator's role may request.
3. The account's annotation `yoink-backup.org/api-server-token` names the grant.

The coordinator requests the token per step with the TokenRequest API. The token's audience is the API server's. The
token expires at the step's deadline, at the latest after the grant's `expirationSeconds` (10 to 60 minutes). The
token is bound to a Secret the step's Job owns, so the API server stops accepting the token once the Job is gone
([reference](reference/procedure-runs.md)).

!!! warning
    What the token may do is what the platform's RBAC gives that account. The account is safe only with read access
    alone, and only while the account and its namespace are the platform admins': a reader of all Secrets reads every
    credential of the cluster.

## External points

Points someone else makes, such as a provider's snapshots, carry no lock of the platform's: whoever administers the
provider's account can delete them, and they lie where the store lies. Yoink! therefore lists them and never counts
them:

- An External DataSet is no registration of its store, no copy of any plan and no part of any quota. A store with
  nothing else is `ObservedOnly`.
- The list Jobs run in a namespace of their own with the policy's credential, in the provider's own image by digest.
  The container that reports the listing holds no credential, and listing writes nothing to the provider.
- A point that leaves a listing before the time its maker said it expires is counted
  (`yoink_external_points_removed_early_total`), since that is the sign of a deletion by hand.

Restoring an external point makes a copy at the provider and, for a restore test, deletes it again, with a second
credential that could delete a live store. Seven bounds limit such a restore:

| Bound | How it holds |
| --- | --- |
| The credential is short-lived | The hosting mints it ([hosting contract](hosting-contract.md#external-points)); a Secret unchanged for longer than `restoreMaxAge` starts no restore. Only the restore and release steps get it, never the list or verify steps |
| A release names only this run's copy | The platform names the copy (`yoink-copy-<restore>`), accepts its ID only from a restore output that reports that name back, refuses an ID that is the store's or the point's, and gives the release steps nothing else that names an object |
| Every call on the copy is checked at the provider first | Right before each release and close step, and each restore step that names the copy, the procedure's inspect step reads the object the copy's ID names. The step's own program starts its tool only when that object carries this run's copy ID and `yoink-copy-<restore>` name. A procedure that restores must declare the inspect, so no step acts on an object the run did not make |
| A public copy is not read | Verify does not start while the copy is not shown reachable only privately, and the record holds the seconds it was exposed |
| A public copy is not kept | A copy that is not shown reachable only privately when its restore ends, however it ends, is closed by the procedure's close action or released. The data set warns from the start of the restore steps until then (`ExternalCopyPublic`), and the warning outlives the Restore, also a deleted one |
| A lost copy is looked for | A copy its restore steps did not report is found by its name in the list action's output, where the procedure declares how that shows copies. Without that declaration the platform cannot find it: the data set warns until a person removes the copy at the provider and confirms it |
| The store's credential stays scoped | Verify gets exactly the granted keys, in a Secret its Job owns. A credential the restore steps set on the copy itself is a run secret: random per Restore, given only to the restore, verify and close steps that name it, redacted from what they write, and deleted when the Restore ends |

The copy's isolation is its provider's, which the record states (`isolation: provider`). The
[external points reference](reference/external-points.md) describes each mechanism in full.

## Roles

Every Kubernetes request a component makes is declared in `internal/permissions/declared`, and every package's tests
fail on a request the component's role does not grant. The chart's roles are generated from those declarations, so
they grant exactly what the code uses. `yoink permissions` prints them as RBAC rules by role.

Two roles in particular deserve a review:

| Role | Why |
| --- | --- |
| The coordinator's | It reads Secrets and creates Jobs, Pods, Services, RoleBindings and Secrets in the namespaces it protects |
| `yoink-coordinator-api-tokens` | It lets the coordinator request tokens of exactly the accounts `coordinator.apiServerTokenAccounts` names, and exists only when that value names accounts |

## Logs

| Output of a step's tool | Goes to |
| --- | --- |
| Standard output | Only where the procedure says: it carries data |
| Error output | The step's container. The coordinator keeps each attempt's log as a `StepLog` of the archive API, encrypted in a log bucket outside the cluster's state, readable only by a person who may read the namespace's Pod logs |

!!! warning
    The output of the step and target containers may quote data. That is why the
    [hosting contract](hosting-contract.md#log-shipping) keeps those containers out of the cluster's log shipping.

## Further reading

- [Concepts](concepts.md): the parts these boundaries run between.
- [Hosting contract](hosting-contract.md): what the hosting provides for the boundaries to hold.
- [Compliance](compliance.md): what the locks, the encryption and the records can serve as evidence for.
- [Reference](reference.md): each component's checks in full.
