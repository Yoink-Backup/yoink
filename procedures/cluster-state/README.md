# Cluster state recipe

## Overview

The recipe `cluster-state` backs up the cluster itself: every Kubernetes object the API server stores, Secrets included, as one
point of one DataSet. Its restore creates the objects again in dependency order, and its restore test does that in a
throwaway API server that has no controllers and reaches nothing, then checks every created object there. The point is
encrypted, locked, copied and restore-tested like every other point.

Use it so that a cluster can be rebuilt after a disaster. Git does not hold everything a cluster needs. It lacks
generated passwords and keys that exist only as Secrets, certificates already issued, the external names that tie
managed cloud resources to their objects, and objects people created by hand. The data of the stores comes back
through their own DataSets. This point brings back the objects around them.

It is an example of the [procedure](../../docs/procedures.md) mechanism, declared exactly as you would declare your
own, and a starting point to change ([Recipes](../../docs/recipes.md)). Its steps run in upstream images by digest. The
capture, restore and verify steps run in the Python image with `cluster_state.py`. The test target runs in the Kubernetes
project's `kube-apiserver` and `etcd` images. It signs in to API servers with the binding format of the recipe
[`kubernetes-api`](../kubernetes-api/README.md), which it requires.

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/cluster-state.yaml`](../../deploy/charts/yoink/recipes/cluster-state.yaml) |
| The script of the runtime `cluster-state` | [`cluster_state.py`](./cluster_state.py) |
| The policy documents of the runtime `cluster-state` | [`policies/`](./policies) |
| The subject and the DataSet, which you apply | [`subject.yaml`](./subject.yaml) |

## What it does

| Phase | Steps |
| --- | --- |
| capture | `cluster_state.py capture` lists every resource with paginated, consistent reads and writes the archive and its index |
| restore | `cluster_state.py restore` checks the archive against its index and creates its objects in order |
| (dry run) | `cluster_state.py classify` prints each object's class under the policy and what a restore would take |
| verify | `cluster_state.py verify` checks each object the restore created, as it is in the target |

The restore creates the objects in this order:

1. Custom resource definitions, and waits until they are established.
2. Namespaces.
3. The other cluster-scoped objects.
4. Service accounts, Secrets, ConfigMaps, roles and their bindings.
5. The other namespaced objects.
6. Workloads.
7. Admission webhooks, admission policies and aggregated APIs, last, so that none refuses an object before its server
   exists.

Within that order, owners come before their dependents, and each dependent's `ownerReferences` take its owner's new UID.
A reference to an owner the point does not hold is dropped, so the garbage collector does not delete the dependent.

The restore also changes some objects:

- It removes what the API server sets: UIDs, resource versions, timestamps, `managedFields` and `status`.
- It removes the old cluster's Service addresses and node ports, and the volume bindings of claims.
- It leaves PersistentVolumes out: storage is provisioned again, and the data comes back through its own DataSets.
- It skips an object that exists already and lists it in its report.

What a restore takes and how it keeps controllers from acting on what it creates is decided by
[policy documents](#policy-documents), the procedure's parameter `policy`. In the default mode, `adopt`, a restore
takes every object, and the shipped documents stop controllers from acting on them before you check them:

- `crossplane.json` sets `crossplane.io/paused: "true"` on the resources of the categories `managed`, `composite` and
  `claim`. Restored with their `crossplane.io/external-name`, they then attach to the existing cloud resources instead
  of creating new ones.
- `argo-cd.json` holds the automated sync of Argo CD's Applications and ApplicationSets: the field is left out until
  unpause. Their tracking annotations stay, so Argo CD adopts the restored objects.

`cluster_state.py unpause` takes back exactly what the restore added.

!!! warning
    A Job or Pod is never captured, so a restore never runs a finished job again. Workloads come back as their
    controllers, which start their Pods once the cluster runs controllers.

## Policy documents

A policy document (format `cluster-state-policy/v1`, JSON) sorts every object of a point into one class and says, per
mode, which classes a restore takes. The procedure merges the documents of its parameter `policy` in the order
given, one path per document, and the first matching class and identity rule decides. `cluster_state.py` takes each as
`--policy <file>`, or a document inline as `--policy-json <document>`, interleaved as you like. `cluster_state.py classify` prints the dry run of
a restore under them: each class's objects counted per resource, and every object no class takes.

| Class | Meaning |
| --- | --- |
| `binding` | Binds an external resource by a name the provider assigned, such as a managed cloud resource |
| `declared` | A configuration manager renders it from a source it owns: a GitOps tool, Helm |
| `derived` | A controller of the cluster makes it again from another object, such as an issued certificate's Secret |
| `identity` | Is the cluster's own identity towards others, such as its mesh settings or a provider credential |
| `carried` | Exists only in the cluster and nothing makes it again, such as a key an app generated |
| `ephemeral` | Records transient source-cluster state, such as a membership heartbeat that the application writes again on startup |

A policy can classify transient records already present in an older point as `ephemeral`. Fresh and adopt restores
omit that class by default and count it in the restore report. A mode can explicitly include it in its restore list.
Capture exclusions still control which objects are written to new points.

An object takes the class of the first rule that matches, in document order. One that no rule matches is unmatched:
`--unmatched fail` stops restore and reconcile before either writes anything and reports the unmatched objects.
`skip` leaves them out and `carry` (the default) takes them.

```json
{
 "format": "cluster-state-policy/v1",
 "classes": [
  {"name": "binding", "match": [{"category": "managed"}]},
  {"name": "declared", "match": [{"label": "app.kubernetes.io/managed-by=Helm", "annotation": "meta.helm.sh/release-name"}]},
  {"name": "carried", "match": [{"resource": "core/secrets", "namespace": "<namespace>", "name": "<name>"}]}
 ],
 "fresh": {
  "restore": ["carried"],
  "transforms": [
   {"match": {"class": "carried"}, "dropAnnotations": ["argocd.argoproj.io/tracking-id"]},
   {"match": {"resource": "core/secrets", "name": "<name>"},
    "patch": [{"op": "test", "path": "/data/endpoint", "value": "https://old.example.com"},
              {"op": "replace", "path": "/data/endpoint", "value": "https://new.example.com"}]}
  ]
 },
 "stamp": {"label": "example.org/restore"},
 "adopt": {
  "restore": ["binding", "declared", "derived", "identity", "carried"],
  "pause": [{"category": "managed", "annotation": "crossplane.io/paused", "value": "true"}],
  "hold": [
   {"kind": "argoproj.io/Application", "path": "spec.syncPolicy.automated"},
   {"kind": "kustomize.toolkit.fluxcd.io/Kustomization", "path": "spec.suspend", "value": true}
  ]
 }
}
```

- A **selector** matches when every key it names matches: `resource` (`<group>/<resource>`, `core` for the core
  group), `group`, `namespace` and `name` (glob patterns), `kind` (`<Kind>` or `<group>/<Kind>`), `category`, `label`
  and `annotation` (a key, or `key=value`; a list where each must hold), `field` (`<path>=<value>`, the path's names
  separated by dots), `owner` (`<group>/<Kind>` of an owner reference), `ownerCategory` (a category of an owner's
  kind) and `coveredByDataSet` (`true` or `false`: whether a DataSet of the point covers the object, as its subject or
  as a claim of a subject StatefulSet's `volumeClaimTemplates`, so that its data set restores the data). A `namespace`
  pattern never matches a cluster-scoped object.
- The **modes**: `adopt` (the default) restores objects to take over what the point's cluster ran, paused and held;
  `fresh` restores only what a new cluster built by its own configuration management lacks. Each mode's `restore`
  lists its classes; a later document's list replaces an earlier one's. A restore also creates the Namespace objects
  and custom resource definitions the objects it takes need.
- In `adopt` mode, a **pause** sets the annotation an owner documents as its pause on every object its selector
  matches, and a **hold** leaves a field out, or sets it to `value`, until unpause sets it back to its captured value.
  Pause and hold entries of all documents apply.
- In `fresh` mode, **transforms** change the objects the restore takes, in order: each names a `match` (a selector,
  and optionally the `class`) and any of `dropAnnotations`, `dropLabels`, `namespace` (the namespace the object moves
  to; the Namespace object of the one it came from moves along, unless the point holds one of the new name) and
  `patch`, a JSON patch (RFC 6902) whose `test` operations guard it: when one fails, nothing of that patch applies. In
  a Secret, `/data/<key>` addresses the decoded value and other entries may contain arbitrary binary data. A transform that cannot apply fails its object. `classify` and
  the restore's report list each object's changes, never a value.
- `fresh.seed` selects the objects a restore with `--seed` takes, the few that must exist before a new cluster's
  configuration management starts; the restore afterwards skips them as existing.
- `fresh.onExisting` is `skip` (the default) or `fail`: whether an object the restore would take that exists already
  is left as it is or fails the restore. A restore never overwrites an object.
- `stamp` names a label (`{"label": "<key>"}`) that every object the restore creates carries, with `--run-id` as its
  value, so that you can tell them apart later.
- `adopt.dormant` makes workloads dormant until release: `{"workloads": "all"}` or a list of selectors, and
  `except` selectors. A Deployment, StatefulSet or ReplicaSet is scaled to zero, a CronJob suspended, and a
  DaemonSet's Pods kept off every node (the node label `yoink-backup.org/dormant`). A workload a controller owns is
  left to its owner, which is dormant itself.
- `identities` say where objects keep their external name, the field that binds them to a resource outside the
  cluster: `{"match": {"category": "managed"}, "field": "metadata.annotations.crossplane\\.io/external-name"}` (a dot
  inside a field name is escaped with a backslash). `compare` checks them. `"field": null` says the objects bind no
  external resource by a name of their own, so `compare` leaves them out: objects named only inside a server that
  another object reaches, such as provider-sql's roles, grants and databases, whose names a fresh target's own
  server holds too without sharing anything. The shipped `crossplane.json` says so for every provider-sql group
  (`*.sql.crossplane.io`, `*.sql.m.crossplane.io`) ahead of its rule for managed resources; a document before it may
  name a field for them instead.
- `adopt.release` lists the waves in which a release takes the changes back, in order: each names which pauses
  (`pause`: categories or selectors, or `all`), holds (`hold`: selectors or `all`) and dormant workloads (`dormant`:
  selectors, or `rest` for whatever no earlier wave took) it releases, and a `gate` the switchover checks after it.

The documents in [`policies/`](./policies) cover the tools they are named after; the runtime carries each as
`/procedure/policy-<name>.json`. The recipe's parameter `policy` names `base.json`, `crossplane.json` and
`argo-cd.json`. Add the others your cluster runs, and a document of your own for what only your cluster knows
([Customise it](#customise-it)).

## An empty restore

The restore writes how many objects it created or found to `/work/restored`, the procedure's `restoredCount` output,
and so does verify. When the mode takes none of the point's objects, as a fresh restore whose objects are all
declared, derived, bound or the cluster's identity, the restore says so on its error output ("0 objects restored:
every object of the point was declared 1694, derived 1444, … under mode fresh; mode fresh restores only carried
objects"), verify says "verified nothing: the restore restored 0 objects", and the Restore, the replay or the
switchover step ends with the reason `RestoredNothing` instead of a plain success.

## Freeze and release

An adopt restore records every change it makes so that no controller acts on an object (a pause, a hold, a dormant
workload) on the object itself, in the annotation `yoink-backup.org/switchover-frozen`, with the value before. The same
changes can be made to a live cluster and taken back exactly:

- `cluster_state.py freeze --record <file>` changes the live cluster in this order: every hold first, so that the
  configuration manager does not undo the rest, then dormant workloads, then pauses. Each object's changes are
  recorded on the object and in the record file before the next, so an interrupted freeze is released exactly.
  `--only <wave>` freezes just what the named release waves take back. Running it again changes only what is not
  frozen yet.
- `cluster_state.py release` takes the changes back: `--wave <name>` those of the named waves, without it all of them,
  in the reverse order of a freeze (pauses, dormant workloads, holds last). It reads what to take back from the
  objects, so it needs neither the point nor, unless you want only the objects a freeze changed, its record.
- `cluster_state.py verify --expect-cold` checks that every restored object is paused, held and dormant as the policy
  wants. `--stamp-check` checks that every created object keeps its stamp and that no field manager but the
  procedure's own (`yoink-cluster-state`) wrote it.

The procedure declares `freeze` and `release` as extra actions, with the parameters `only` and `waves`, and the
verify's further checks as the parameter `checks`.

## Compare and reconcile

- `cluster_state.py compare --expect disjoint|subset` compares the external names of the point's objects with those of
  a live cluster's. A new cluster that must not touch the old one's resources needs `disjoint`: the run fails on every
  name both hold, so a resource a new cluster derived from the same inputs is found before anything uses it. A cluster
  that takes over the old one's resources needs `subset`: every live object has a name, and the point holds it.
- `cluster_state.py reconcile --run-id <id>` brings a cluster restored from an older point up to a newer one of the
  same data set, as a last round after the old cluster stopped. It touches only objects that carry the policy's stamp
  with the run's ID: a missing object is created, a changed one replaced with the point's content, and one the point no
  longer holds deleted. When replacing an existing object, it keeps the target’s finalizers,
  labels and annotations. Values specified by the point and explicit metadata policy changes take precedence.
  Cleanup checks the resource types listed in the newer point, including types with zero objects.
  Objects the run did not create are left as they are. With `--namespace`, deletion is limited to namespaced objects
  in the selected namespaces. Shared cluster-scoped dependencies are preserved. A failed policy transform defers
  cleanup until reconciliation can determine which objects to keep.

The procedure declares both as extra actions; `compare` takes the parameter `expect`.

## What is left out

The capture leaves out:

- Resources that hold no state of their own (`DEFAULT_EXCLUDE` in `cluster_state.py`): Events, Leases, Pods, Jobs,
  ControllerRevisions, Nodes, CSINodes, VolumeAttachments, CertificateSigningRequests, ComponentStatuses and Bindings,
  cert-manager's CertificateRequests, Orders and Challenges, the API server's IPAddresses of Services' cluster IPs, and
  Yoink!'s own Backups and Restores, whose history lies in the repositories and which would run again.
- What controllers make again: Endpoints and EndpointSlices of Services with a selector, ReplicaSets a Deployment owns,
  service account token Secrets, the Secrets Yoink! makes for one of its runs (label `yoink-backup.org/run`), and the
  `kube-root-ca.crt` ConfigMaps. A restore also leaves these out of a point that an older capture made, so no policy needs
  to class them.
- Objects being deleted.
- Aggregated APIs, which the API server does not store.

Each object is stored without its `managedFields`, `resourceVersion`, `generation` and `status`, which change with every write
while a restore sets none of them, so an unchanged object stores as before. `--keep-status <group>/<resource>` keeps
the status of a resource whose status you want in the point. `--drop-annotation <key>` leaves out an annotation that changes
without the object changing, such as a controller's heartbeat; the index records it.

Exclusions work at two levels, and every exclusion is recorded in the point's index (`excluded`):

- **Platform admins** decide in the procedure's parameter `exclusions`:
  - `--exclude <group>/<resource>` leaves a resource out of every point; `*/<resource>` names it in every group,
    such as the usage records each provider of a kind keeps.
  - `--include <group>/<resource>` keeps one the defaults leave out.
  - `--force-include <group>/<resource>[@<owner category>]` names what no namespace may leave out. For example,
    `core/secrets@managed` keeps the connection Secrets that managed resources write in every point: they hold the
    only copy of generated credentials.
- **App operators** decide for their own namespace only:
  - The annotation `yoink-backup.org/cluster-state-exclude` on the namespace lists resources (`<group>/<resource>`)
    or single objects (`<group>/<resource>/<name>`), separated by commas. The core group is `core`, for example
    `core/configmaps,core/secrets/cache-token`.
  - The label `yoink-backup.org/cluster-state-exclude: "true"` leaves out one object.

  Neither reaches beyond the namespace, the Namespace object itself, or anything the platform force-includes.

The restore prints what its point left out and adds it to its report.

## Its resources

The recipe file declares these entries of `procedureCatalog`:

1. **Grant** `cluster-state-reader` ([ClusterBackupGrant](../../docs/resources/clusterbackupgrant.v1alpha2.md)): for a
   subject that is a ServiceAccount, an `apiServerToken`, a token of that account for the API server, which the
   coordinator requests for one step and binds to it. The capture reads the cluster with it; it is the one way a step
   signs in to the cluster ([Coordinate procedure runs](../../docs/reference/procedure-runs.md)).
2. **Runtimes** ([ClusterBackupRuntime](../../docs/resources/clusterbackupruntime.v1alpha2.md)): `cluster-state`, the
   Python image by digest with `cluster_state.py` and the policy documents at `/procedure`, in which every step runs;
   `cluster-state-apiserver` and `cluster-state-etcd`, the Kubernetes project's images of the test target. The
   API server's image needs the capability `NET_BIND_SERVICE`, which its program carries as a file capability.
3. **Recovery service** `empty-kubernetes-api`
   ([ClusterRecoveryService](../../docs/resources/clusterrecoveryservice.v1alpha2.md)): `kube-apiserver` with no
   controllers and its `etcd` beside it in the same Pod, on `127.0.0.1` only, with a certificate and a token generated
   for each Restore. Without controllers nothing acts on what is restored: no garbage collection, no workloads. Its
   output `api` offers `server`, `token` and `ca.crt`.
4. **Target profile** `empty-kubernetes-api`
   ([ClusterRecoveryTargetProfile](../../docs/resources/clusterrecoverytargetprofile.v1alpha2.md)): a private,
   encrypted target with that one service, whose output becomes the binding `targetWriter` of the format
   `kubernetes-api`.
5. **Procedure** `cluster-state-v1`
   ([ClusterBackupProcedure](../../docs/resources/clusterbackupprocedure.v1alpha2.md)): its subject is a ServiceAccount;
   its capture binding `clusterReader` joins the grant and the format `kubernetes-api`; its one artifact is the archive
   `/point/cluster-state.tar`; `restoredCount` names the restore's output `restored` ([An empty restore](#an-empty-restore)).
   Its actions are `capture`, `restore` and `verify`, and the extra actions `classify`, `freeze`, `compare`,
   `reconcile` and `release`, which a person replays or a switchover plan names.

The chart creates no subject and no DataSet for it: you apply them ([Install](#install)).

## Customise it

The procedure's parameters are where to start. A replay or a switchover plan's `procedure` step sets them for one run
(`--set`, `set`); your values change their defaults key by key:

| Parameter | Recipe's value | What it holds |
| --- | --- | --- |
| `server` | `[--server, https://kubernetes.default.svc]` | The cluster's API server, as the capture step reaches it |
| `exclusions` | `[--force-include, core/secrets@managed]` | The platform's exclusions besides the defaults ([What is left out](#what-is-left-out)) |
| `policy` | `[/procedure/policy-base.json, /procedure/policy-crossplane.json, /procedure/policy-argo-cd.json]` | The policy documents, one path per document, merged in order |
| `mode` | `[adopt]` | The restore's mode, `adopt` or `fresh` |
| `unmatched` | `[carry]` | What a restore does with an object no class takes: `fail`, `skip` or `carry` |
| `run` | `[]` | The run's ID, which the policy's stamp label carries on every object a restore creates |
| `only` | `[]` | What a freeze changes (`--only <wave>`); everything when empty |
| `waves` | `[]` | What a release takes back (`--wave <name>`); everything when empty |
| `checks` | `[]` | The verify's further checks (`--expect-cold`, `--stamp-check`) |
| `expect` | `[--expect, disjoint]` | What `compare` expects of the external names |

`policy`, `mode`, `unmatched` and `run` hold plain values, and the steps put the options before them themselves
(`--policy <file>...`, `--mode`, `--unmatched`, `--run-id`), so that a switchover plan hands its object settings to
them without knowing the script ([Cluster switchover](../../docs/switchover.md#procedure-steps)). The others hold the
options with their values.

For example, to add the documents of the tools your cluster runs and one of your own, which must come first so that
its rules win:

```yaml
procedureCatalog:
  sharedRuntimes:
    cluster-state:
      files:
        items:
          policy-local.json: |
            {"format": "cluster-state-policy/v1", "classes": [...]}
  sharedProcedures:
    cluster-state-v1:
      parameters:
        policy:
          - /procedure/policy-local.json
          - /procedure/policy-base.json
          - /procedure/policy-flux.json
          - /procedure/policy-cert-manager.json
```

The runtime's `files.items` is a map, so your document joins the recipe's files; `policy` is a list and replaces the
recipe's whole. Choose the `kube-apiserver` image of your clusters' minor version or a newer one in
`sharedRuntimes.cluster-state-apiserver`.

## Install

The chart installs the recipe by default, with the recipe `kubernetes-api`, which it requires; opt out with
`recipes.cluster-state.enabled: false`. It backs up nothing until you give it a subject and a DataSet:

1. Choose the namespace that holds the DataSet. Its points hold every Secret of the cluster, encrypted to the escrow
   and to this namespace's key, so choose one only platform admins can use.
2. Replace `<namespace>` in the ClusterRoleBinding of [`subject.yaml`](./subject.yaml), then apply it there: the
   ServiceAccount `cluster-state-reader`, whose annotation consents to the grant, a ClusterRole that reads every
   object and changes nothing, its binding, and the DataSet `cluster-state` with the procedure `cluster-state-v1`.

   ```shell
   kubectl apply -n <namespace> -f procedures/cluster-state/subject.yaml
   ```

3. List the account in the chart's `coordinator.apiServerTokenAccounts`, so that the coordinator may request its
   token; without it the coordinator requests none:

   ```yaml
   coordinator:
     apiServerTokenAccounts: [cluster-state-reader]
   ```

The DataSet's tier, like every DataSet's, comes from the annotation `yoink-backup.org/tier` on the DataSet or its
namespace, else the cluster's default tier: the tier's interval is how often the cluster state is captured.

The capture reads with paginated, consistent lists (500 objects a page, no `resourceVersion`), which current API servers
serve from their watch cache, at most ten requests a second. It never lists with `resourceVersion=0`, which makes the API
server answer a whole resource at once.

## Restore a cluster

After a disaster, build the new cluster and let it run its base components. Then:

1. Replay the newest point against the new cluster's API server with `yoink --offline replay`. The target binding
   `targetWriter` is a directory holding the keys `server`, `token` and `ca.crt` of an account that may create every
   object. The restore skips what the new cluster already has.
2. Restore the stores' data through their own DataSets.
3. Check the cluster. Then run `cluster_state.py unpause` with the same policy arguments, from the point's runtime,
   against the same API server.

Before the restore, the procedure's extra action `classify` shows what it would do, from the point alone:

```shell
yoink --offline replay <point>.tar --in <private dir> --catalog <declarations> --action classify --keep \
  --set 'mode=["fresh"]' --set 'unmatched=["fail"]'
```

It writes the report to `classify.json` in the replay's work directory (`work/` of the directory `report.json` names).
The same `--set` values choose the mode of a replayed restore.

To restore only some namespaces, pass `--namespace <name>` once per namespace. The restore then takes their objects,
their Namespace objects and the custom resource definitions of the kinds they hold.

!!! note
    The recipe file embeds `cluster_state.py` and the documents of `policies/`. After you change one, copy it there
    too; `procedure_test.go` checks that the copies are equal. Its unit tests are `tests/test_cluster_state.py`. With `YOINK_PROCEDURE_IMAGES=1`,
    `procedure_test.go` also restores, captures, restores again and verifies between two throwaway API servers in the
    upstream images.
