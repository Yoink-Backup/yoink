# Procedure restore admission

## Overview

The in-cluster `restore-admission --cluster <installation> --cert <serving-cert> --key <serving-key>` command serves `POST /validate-restore` on HTTPS port 8443. It checks a proposed v1alpha2 `Restore` for an isolated drill or separate copy. The request names a local DataSet and a recovery-point ID. Kubernetes first checks the caller’s permission to create the request. The webhook resolves the DataSet’s current subject and asks Kubernetes whether the same user, UID, groups and extra claims may update that exact resource. It checks enrollment again so an instance opt-out, source replacement or conflicting registration takes effect before the next reconciliation. It stamps `spec.authorization` with the data set's identity (`cluster` and `store`: the `apiVersion`, `kind` and `name` of the store the DataSet protects) and, as a record, the registration it found (`dataSetUID`, `dataSetGeneration`, `subjectUID`). The webhook resolves no point: the coordinator restores only a point of that identity, whichever registration took it, and the dispatcher releases its steps only while the current DataSet is of it. A Restore needs its DataSet and its store to exist: without them the webhook refuses with "the store <kind>/<name> does not exist in <namespace>; recreate it to restore this point" (or names the missing DataSet), so a client offers the restore once both exist again.

A restore `beside` puts a copy next to the live data, where the namespace's apps may reach it. That is safe only for a kind whose data is inert without its app (a PostgreSQL database, a bucket, a state file), so a procedure declares how: `spec.beside.store`, the new store the coordinator creates, and the into steps (`actions.into`, through `intoBindings` with `from: target`) that write into it, the same steps a Restore in mode `into` runs. A procedure that declares no `beside` refuses it. A kind whose restore runs the restored service itself (a secrets store, an identity provider, a source code host) restores only as a drill, into a target proven unreachable, or by a switch of the store's owner. The new store is an object of the subject's own API version and kind in the subject's namespace, named `<subject>-restore-<the first 8 characters of the Restore's UID>` (the subject's name shortened so the name stays within 63 characters), labelled `backup.yoink-backup.org/restore: <Restore UID>` and annotated with the Restore's name, without an owner. Its spec holds the subject's fields that `spec.beside.store.copy` names, as dot-separated paths below `spec` (at most 32), such as the instance that places a database next to the live one; a field the subject does not set stays unset, and nothing else is copied. For example:

```yaml
spec:
  beside:
    store:
      copy: [spec.instanceRef, spec.size]
  intoBindings:
    targetOwner: {from: target, grantRef: <grant on the store kind>, configRef: <binding format>}
  actions:
    into:
      - bind: targetOwner
        exec: [<restore tool>, ...]
```

The coordinator fetches the point first, then creates the store and records it in the Restore's `status.target` (`apiVersion`, `kind`, `name`, `uid`) as soon as it exists, in the step `store`. That step waits until the store connects: until the grant of every into binding the into steps bind resolves on the new store to Secrets and ConfigMaps that hold the granted keys, which the store's provisioner writes once the store is ready. A store that does not connect within the step deadline fails the Restore as `Timeout`. Then the into steps write the point into the new store through grants on it and report what they checked (`status.checked`), and the Restore succeeds as `Restored`, naming the store. The coordinator never deletes the new store, not when the Restore fails, is stopped or is deleted: it stays until a person removes it, and a failed Restore's message says so. A store of that name the Restore did not create (no label of its UID) fails it as `InvalidDeclaration` and is left untouched. The coordinator creates the store with its own account, so its ClusterRole grants `create` on the store kinds (`enrollment.clusterSubjectReads`) besides `get` and `list`; the webhook therefore admits a new Restore in mode `beside` only from a requester who may `create` the data set's kind in its namespace, besides updating its store. It refuses one whose DataSet's procedure declares no beside with "<procedure kind> <name> does not declare beside: beside restores only kinds whose data is inert without its app; restore this kind as a drill or a switch", and the coordinator fails one it meets anyway as `InvalidDeclaration`, by the point's frozen procedure. A procedure whose `beside` declares no store, copies a field outside `spec`, or comes without into steps registers nothing (`InvalidProcedure`), and the CRD refuses it.

A restore in mode `recover` overwrites the data set's own store (its subject) with a chosen point: the recovery of a store whose data was lost or damaged. A procedure declares how in `spec.recover`: a `description` of what a recover overwrites and loses, in plain words, where `$(point.time)` becomes the time of the point's run; the workloads of the namespace that must run no Pod while it writes (`stopped`, Deployments and StatefulSets by name); and the recover steps (`actions.recover`, commands only), which bind the live subject through `recoverBindings` (`from: subjectRef`) and check what they wrote. For example:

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

The webhook admits a new recover only from a person who may update the store, with a reason, naming its point and neither a target nor an import, of a DataSet whose procedure declares `recover`; it refuses one whose procedure does not with "<procedure kind> <name> does not declare recover: its points restore only as a drill, beside or into another store", and External points never recover. `spec.finalPoint` (`Take`, the default, or `Skip`) is a recover's alone. The coordinator records the description with the point's time in `status.overwrites` before anything runs; takes a final point of the subject with a Backup of its own unless the Restore skips it (`status.finalBackup`, `status.finalPoint`); restores the chosen point into its private target and verifies it there, as a drill does (the step `drill`), and removes that target; fails the Restore as `SubjectNotReady` while a stopped workload asks for or runs a Pod, checked again before each recover step, which runs in a Job of its own; then runs the recover steps through grants on the subject as admission found it, records their string outputs in `status.checked`, and succeeds as `Recovered`, naming the final point. A point whose frozen procedure declares no recover, or whose procedure declares a chain, fails as `InvalidDeclaration`. The platform never stops an app: `yoink restore --mode recover` stops the stopped workloads with the person's identity and keeps them in the Restore's annotation `yoink-backup.org/stopped-workloads` (kind, name, replicas), starts them again once the recover passed, and leaves them stopped when it failed. While a recover runs, the chart's policy `yoink-recover-hold` (`files/policies/recover-hold.yaml`, with its binding always installed) refuses scaling a stopped workload above 0, through its scale subresource too, changing its Pod template, and creating a deleted one again above 0 (as a self-healing deployment tool would), naming the Restore: the coordinator writes its parameter object, a ConfigMap of the journal namespace labelled `yoink-backup.org/recover-hold` with the recover's namespace, its stopped workloads and the Restore, when the recover starts, and removes it before the Restore says it ended. While a recover runs, every other Backup of its DataSet waits for it, naming the Restore, since a capture would read a store half restored; the recover's own final Backup does not. The coordinator's ClusterRole reads Deployments and StatefulSets (`get`) for the check.

The webhook identity needs reads of DataSets, procedures, enrollment policies, namespace and subject metadata, and permission to create SubjectAccessReviews. Restrict reachability to the API server and configure its validating webhook with a trusted service certificate and fail-closed admission. Admission records permission to request recovery. Execution must separately verify the selected point, grants and frozen procedure, recheck authorization, and provision an isolated target. Cutover requires its own confirmation.

## Flags and endpoints

| Flag | Meaning |
| --- | --- |
| `--cluster <name>` | The installation's cluster identity, which the webhook stamps into `spec.authorization` (required) |
| `--cert <file>`, `--key <file>` | The mounted serving certificate and key, read again at each connection so a rotated certificate needs no restart (required) |
| `--listen <address>` | The HTTPS address (default `:8443`) |
| `--bind-requests` | Also serve `POST /bind-restore` and require a binding on every new Restore |
| `--scheduler <user name>` | The coordinator's user name, whose drills of a tier rule, a replacement check or a change test it admits without an access review; nobody else may record those |
| `--stop-delay <duration>` | How long it keeps taking requests, its readiness failing, after it is told to stop and before it drains |

`POST /validate-restore` is the validating webhook: it allows or refuses a Restore as described above. `POST
/bind-restore`, served with `--bind-requests`, is the mutating webhook: it makes the same checks, patches
`spec.authorization` onto a new Restore (with its requester and, for `into`, its target) and makes the DataSet the
Restore's owner, and the validating webhook then refuses a new one whose authorization differs
from what it would stamp. An update of a Restore made before binding stays unbound. The chart runs the command with
`--bind-requests` and `--scheduler` set to its coordinator's ServiceAccount, and registers both webhooks
(`ValidatingWebhookConfiguration` and `MutatingWebhookConfiguration`).
