# Procedure restore admission

## Overview

`yoink restore-admission` is the webhook that decides whether a person may create a `Restore`. This page lists what
the webhook checks and stamps, its flags and endpoints, what the modes `beside` and `recover` need from a procedure,
and what the coordinator does for a Restore in either mode, for whoever writes a procedure, deploys the webhook or
reads why a Restore was refused. The [concepts](../concepts.md) describe the four modes.

```text
restore-admission --cluster <installation> --cert <serving-cert> --key <serving-key>
```

The command serves `POST /validate-restore` on HTTPS port 8443 for a proposed v1alpha2 `Restore`, which names a local
DataSet and a recovery-point ID.

## Flags and endpoints

| Flag | Meaning |
| --- | --- |
| `--cluster <name>` | The installation's cluster identity, which the webhook stamps into `spec.authorization` (required) |
| `--cert <file>`, `--key <file>` | The mounted serving certificate and key, read again at each connection so a rotated certificate needs no restart (required) |
| `--listen <address>` | The HTTPS address (default `:8443`) |
| `--bind-requests` | Also serve `POST /bind-restore` and require a binding on every new Restore |
| `--scheduler <user name>` | The coordinator's user name, whose restore tests of a tier rule, a replacement check or a change test the webhook admits without an access review; nobody else may record those |
| `--stop-delay <duration>` | How long the webhook keeps taking requests, with its readiness failing, after it is told to stop and before it drains |

| Endpoint | Webhook | What it does |
| --- | --- | --- |
| `POST /validate-restore` | Validating | Allows or refuses a Restore by [the webhook's checks](#what-the-webhook-checks). With `--bind-requests` it also refuses a new Restore whose authorization differs from what it would stamp |
| `POST /bind-restore` | Mutating, served with `--bind-requests` | Makes the same checks, patches `spec.authorization` onto a new Restore (with its requester and, for `into`, its target) and makes the DataSet the Restore's owner |

An update of a Restore made before binding stays unbound.

## Deployment

The chart deploys the command with `--bind-requests` and with `--scheduler` set to its coordinator's ServiceAccount,
and installs both webhook configurations (`ValidatingWebhookConfiguration` and `MutatingWebhookConfiguration`).

| The webhook needs | Detail |
| --- | --- |
| Its identity's rights | Reads of DataSets, procedures, enrollment policies, namespace and subject metadata, and permission to create SubjectAccessReviews |
| Reachability | Restricted to the API server |
| Its validating webhook configuration | A trusted service certificate and fail-closed admission |

## What the webhook checks

1. Kubernetes first checks the caller's permission to create the request.
2. The webhook resolves the DataSet's current subject and asks Kubernetes whether the same user, UID, groups and extra
   claims may update that exact resource. A restore test (`mode: drill`) skips this check: it restores into a private
   target that is deleted afterwards and never touches the live data, so the permission to create Restores is enough.
   The same holds for stopping one.
3. The webhook checks enrollment again, so an instance opt-out, a source replacement or a conflicting registration
   takes effect before the next reconciliation.
4. The webhook stamps `spec.authorization`.

| Field of `spec.authorization` | Holds |
| --- | --- |
| `cluster`, `store` | The data set's identity: the cluster, and the `apiVersion`, `kind` and `name` of the store the DataSet protects |
| `dataSetUID`, `dataSetGeneration`, `subjectUID` | The registration the webhook found, as a record |

The webhook resolves no point. The coordinator restores only a point of that identity, whichever registration took
it, and the dispatcher releases the restore's steps only while the current DataSet has that identity.

| Refused | Message or rule |
| --- | --- |
| The store or the DataSet does not exist | `the store <kind>/<name> does not exist in <namespace>; recreate it to restore this point` (or it names the missing DataSet), so a client offers the restore once both exist again |
| `beside` of a procedure without `beside` | `<procedure kind> <name> does not declare beside: beside restores only kinds whose data is inert without its app; restore this kind as a restore test or a switch` |
| `beside` from a requester who may not `create` the store's kind in the store's namespace | The coordinator creates the new store with its own account, so the requester needs that right besides the right to update the store |
| `recover` of a procedure without `recover` | `<procedure kind> <name> does not declare recover: its points restore only as a restore test, beside or into another store` |
| `recover` of External points | External points are never recovered |

!!! note
    Admission records permission to request recovery. Execution separately verifies the selected point, the grants
    and the frozen procedure, rechecks authorization and provisions an isolated target. Cutover requires its own
    confirmation.

## Restore beside the live data

A restore `beside` puts a copy next to the live data, where the namespace's apps may reach it. That is safe only for a
kind whose data is inert without its app (a PostgreSQL database, a bucket, a state file). A kind whose restore runs
the restored service itself (a secrets store, an identity provider, a source code host) restores only as a restore
test, into a target proven unreachable, or by a switch of the store's owner. So a procedure whose kind restores
`beside` declares it:

```yaml
spec:
  beside:
    store:                              # the new store the coordinator creates
      copy: [spec.instanceRef, spec.size]
  intoBindings:
    targetOwner: {from: target, grantRef: <grant on the store kind>, configRef: <binding format>}
  actions:
    into:                               # the same steps a Restore in mode into runs
      - bind: targetOwner
        exec: [<restore tool>, ...]
```

A procedure whose `beside` declares no store, copies a field outside `spec`, or comes without into steps registers
nothing (`InvalidProcedure`), and the CRD's validation refuses it.

### The new store

| Property | Value |
| --- | --- |
| Kind and place | An object of the subject's own API version and kind, in the subject's namespace |
| Name | `<subject>-restore-<the first 8 characters of the Restore's UID>`, with the subject's name shortened so that the whole name stays within 63 characters |
| Label | `backup.yoink-backup.org/restore: <Restore UID>` |
| Annotation | The Restore's name |
| Owner | None |
| Spec | The subject's fields that `spec.beside.store.copy` names: dot-separated paths below `spec` (at most 32), such as the instance that places a database next to the live one. A field the subject does not set stays unset, and nothing else is copied |

### What the coordinator does

1. It fetches the point.
2. Step `store`: it creates the store and records it in the Restore's `status.target` (`apiVersion`, `kind`, `name`,
   `uid`) as soon as it exists. The step then waits until the store connects, that is until the grant of every into
   binding that the into steps bind resolves on the new store to Secrets and ConfigMaps that hold the granted keys,
   and until the store is Ready if it or the live store reports a `Ready` condition: a provisioner may write the
   connection before the store's user may use the store, and before the new store reports any condition.
3. The into steps write the point into the new store through grants on it and report what they checked
   (`status.checked`).
4. The Restore succeeds as `Restored`, naming the store.

| Failure | Class |
| --- | --- |
| The store does not connect or is not Ready within the step deadline | `Timeout` |
| A store of that name exists that the Restore did not create (no label of its UID); it is left untouched | `InvalidDeclaration` |
| The point's frozen procedure declares no beside, for a Restore the coordinator meets anyway | `InvalidDeclaration` |

!!! warning
    The coordinator never deletes the new store, not when the Restore fails, is stopped or is deleted. The store
    stays until a person removes it, and a failed Restore's message says so.

The coordinator's ClusterRole grants `create` on the store kinds (`enrollment.clusterSubjectReads`) besides `get` and
`list`.

## Recover the data set's own store

A restore in mode `recover` overwrites the data set's own store (its subject) with a chosen point: the recovery of a
store whose data was lost or damaged. A procedure declares how in `spec.recover`:

```yaml
spec:
  recover:
    description: rolls the store back to $(point.time); everything written since then is lost
    stopped: [{kind: Deployment, name: <the app's writer>}]
  recoverBindings:
    owner: {from: subjectRef, grantRef: <grant on the store kind>, configRef: <binding format>}
  actions:
    recover:
      - bind: owner
        stdin: {artifact: <artifact>}
        exec: [<restore tool>, ...]
```

| Field | Meaning |
| --- | --- |
| `recover.description` | What a recover overwrites and loses, in plain words; `$(point.time)` becomes the time of the point's run |
| `recover.stopped` | The workloads of the namespace that must run no Pod while the recover writes: Deployments and StatefulSets by name |
| `actions.recover` | The recover steps, commands only. They bind the live subject through `recoverBindings` (`from: subjectRef`) and check what they wrote |
| The Restore's `spec.finalPoint` | `Take` (the default) or `Skip`; only a recover takes this field |

The webhook admits a new recover only when the requester may update the store, the Restore gives a reason, names its
point and names neither a target nor an import, and the DataSet's procedure declares `recover`.

### What the coordinator does

1. It records the description with the point's time in `status.overwrites`, before anything runs.
2. It takes a final point of the subject with a Backup of its own, unless the Restore skips it (`status.finalBackup`,
   `status.finalPoint`).
3. Step `drill`: it restores the chosen point into a throwaway target, verifies the point there as a restore test
   does, and removes that target.
4. Before each recover step, it checks the stopped workloads. When one of them asks for or runs a Pod, the Restore
   fails as `SubjectNotReady`.
5. It runs the recover steps, each in a Job of its own, through grants on the subject as admission found it, and
   records their string outputs in `status.checked`.
6. The Restore succeeds as `Recovered`, naming the final point.

A recover of a point whose frozen procedure declares no recover, or whose procedure declares a chain, fails as
`InvalidDeclaration`. While a recover runs, every other Backup of its DataSet waits for the recover, naming the
Restore, since a capture would read a store half restored; the recover's own final Backup does not wait.

### The stopped workloads

The platform never stops an app with an account of its own.

| Who | Does what |
| --- | --- |
| `yoink restore --mode recover` | Stops the stopped workloads with the person's identity, records them in the Restore's annotation `yoink-backup.org/stopped-workloads` (kind, name, replicas), starts them again once the recover has passed, and leaves them stopped when the recover has failed |
| The chart's policy `yoink-recover-hold` (`files/policies/recover-hold.yaml`, with its binding always installed) | While a recover runs, refuses scaling a stopped workload above 0 (through its scale subresource too), changing its Pod template, and creating a deleted one again above 0, as a self-healing deployment tool would. The refusal names the Restore |
| The coordinator | Writes the policy's parameter object when the recover starts and removes it before the Restore reports its end: a ConfigMap of the journal namespace labelled `yoink-backup.org/recover-hold`, with the recover's namespace, its stopped workloads and the Restore. The coordinator's ClusterRole grants `get` on Deployments and StatefulSets for the check |
