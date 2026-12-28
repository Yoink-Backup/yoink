# Cluster state recipe

## Overview

The recipe `cluster-state` declares how to back up the cluster itself: every Kubernetes object the API server stores,
Secrets included, as one point of one DataSet, encrypted, locked, copied and restore-tested like every other point.
Platform admins use it so that a cluster can be rebuilt after a disaster. A restore of such a point brings back what
Git lacks:

- generated passwords and keys that exist only as Secrets;
- certificates already issued;
- the external names that tie managed cloud resources to their objects;
- objects people created by hand.

The data of the stores comes back through their own DataSets.

The recipe is an example of the [procedure](../../docs/procedures.md) mechanism and a starting point to change
([Recipes](../../docs/recipes.md)). It requires the recipe [`kubernetes-api`](../kubernetes-api/README.md), whose
binding format its steps sign in to API servers with.

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/cluster-state.yaml`](../../deploy/charts/yoink/recipes/cluster-state.yaml) |
| The script of the runtime `cluster-state` | [`cluster_state.py`](./cluster_state.py) |
| The policy documents of the runtime `cluster-state` | [`policies/`](./policies) |
| The subject and the DataSet, which you apply | [`subject.yaml`](./subject.yaml) |

## What it does

Every step runs `cluster_state.py` in the upstream Python image, pinned by digest.

| Phase | Step | What it does |
| --- | --- | --- |
| capture | `cluster_state.py capture` | Lists every resource with paginated, consistent reads and writes the archive and its index |
| restore | `cluster_state.py restore` | Checks the archive against its index and creates its objects in dependency order |
| verify | `cluster_state.py verify` | Checks each object the restore created, as it is in the target |
| extra action | `classify` | The dry run of a restore under the [policy documents](#policy-documents): each class's objects counted per resource, what the mode takes, and every object no class takes |
| extra action | `freeze`, `release` | Stop a live cluster's controllers from acting, and take that back ([Freeze and release](#freeze-and-release)) |
| extra action | `compare`, `reconcile` | Compare external names with a live cluster's, and bring a restored cluster up to a newer point ([Compare and reconcile](#compare-and-reconcile)) |

A person replays the extra actions.

### The restore test

![The restore step creates the point's objects in a throwaway API server, and the verify step checks them there](../../docs/figures/recipes-cluster-state-restore-test.svg)

The restore test creates every object of the tested point in a throwaway API server without network access, then
checks each one there. The test proves that the point is complete, that its objects are accepted by their definitions
in the order below, and that owners and dependents link up again. It runs no workload and reaches no real system:
restoring a cluster for real is a person's replay ([Restore a cluster](#restore-a-cluster)).

### The order of a restore

1. Custom resource definitions. The restore waits until they are established.
2. Namespaces.
3. The other cluster-scoped objects.
4. Service accounts, Secrets, ConfigMaps, roles and their bindings.
5. The other namespaced objects.
6. Workloads.
7. Admission webhooks, admission policies and aggregated APIs, last, so that none refuses an object before its server
   exists.

Within that order, owners come before their dependents, and each dependent's `ownerReferences` take its owner's new
UID. A reference to an owner the point does not hold is dropped, so the garbage collector does not delete the
dependent.

### What a restore changes

| The restore | Why |
| --- | --- |
| Removes UIDs, resource versions, timestamps, `managedFields` and `status` | The API server sets them |
| Removes Service addresses and node ports, and the volume bindings of claims | They belong to the old cluster |
| Leaves PersistentVolumes out | Storage is provisioned again, and the data comes back through its own DataSets |
| Skips an object that exists already and lists it in its report | A restore never overwrites an object |

!!! warning
    A Job or Pod is never captured, so a restore never runs a finished job again. Workloads come back as their
    controllers, which start their Pods once the cluster runs controllers.

## Install

The chart installs the recipe by default, with the recipe `kubernetes-api`. Nothing is backed up until you apply a
subject and a DataSet:

1. Choose the namespace that holds the DataSet. Its points hold every Secret of the cluster, encrypted to the escrow
   and to this namespace's key, so choose one only platform admins can use.
2. Replace `<namespace>` in the ClusterRoleBinding of [`subject.yaml`](./subject.yaml), then apply the file in that
   namespace:

   ```shell
   kubectl apply -n <namespace> -f procedures/cluster-state/subject.yaml
   ```

   The file holds the ServiceAccount `cluster-state-reader`, whose annotation consents to the grant, a ClusterRole
   that allows reading every object and changing none, the role's binding, and the DataSet `cluster-state` with the
   procedure `cluster-state-v1`.

3. List the account in the chart's `coordinator.apiServerTokenAccounts`, so that the coordinator may request its
   token. Without that entry the coordinator requests none:

   ```shell
   helm upgrade yoink oci://ghcr.io/yoink-backup/charts/yoink --version <installed version> \
     --namespace yoink-system --reuse-values --set 'coordinator.apiServerTokenAccounts={cluster-state-reader}'
   ```

The tier's interval is how often the cluster state is captured. The DataSet's tier, like every DataSet's, comes from
the annotation `yoink-backup.org/tier` on the DataSet or its namespace, else the cluster's default tier.

To opt out of the recipe, set `recipes.cluster-state.enabled: false` ([Recipes](../../docs/recipes.md)).

!!! note
    The capture reads with paginated, consistent lists (500 objects a page, no `resourceVersion`), which current API
    servers serve from their watch cache, and sends at most ten requests a second. It never lists with
    `resourceVersion=0`, which makes the API server answer a whole resource at once.

## Its declaration

The procedure's head and its capture action, abridged from the recipe file:

```yaml
procedureCatalog:
  sharedProcedures:
    cluster-state-v1:
      subjectTypes: [{apiVersion: v1, kind: ServiceAccount}]
      runtimeRef: {kind: ClusterBackupRuntime, name: cluster-state}
      targetProfileRef: empty-kubernetes-api
      captureBindings:
        clusterReader: {from: subjectRef, grantRef: cluster-state-reader, configRef: kubernetes-api}
      artifacts:
        objects: {path: /point/cluster-state.tar}
      restoredCount: {output: restored}
      actions:
        capture:
          - bind: clusterReader
            exec: [python3, /procedure/cluster_state.py, capture, '$(parameters.server[*])', --credentials,
                   /bindings/clusterReader, '$(parameters.exclusions[*])']
            stdout: {artifact: objects}
```

The recipe file declares these entries of `procedureCatalog`:

| Entry | Kind | What it declares |
| --- | --- | --- |
| `cluster-state-reader` | [ClusterBackupGrant](../../docs/resources/clusterbackupgrant.v1alpha2.md) | For a ServiceAccount subject, an `apiServerToken`: a token of that account for the API server, which the coordinator requests for one step and binds to that step. An `apiServerToken` is the one way a step signs in to the cluster ([Coordinate procedure runs](../../docs/reference/procedure-runs.md)) |
| `cluster-state` | [ClusterBackupRuntime](../../docs/resources/clusterbackupruntime.v1alpha2.md) | The Python image with `cluster_state.py` and the policy documents at `/procedure` |
| `cluster-state-apiserver`, `cluster-state-etcd` | ClusterBackupRuntime | The Kubernetes project's images of the test target. The API server's needs the capability `NET_BIND_SERVICE`, which its program carries as a file capability |
| `empty-kubernetes-api` | [ClusterRecoveryService](../../docs/resources/clusterrecoveryservice.v1alpha2.md) | `kube-apiserver` with no controllers, so no garbage collection and no workloads, and its `etcd` in the same Pod on `127.0.0.1` only. A certificate and a token are generated for each Restore. Its output `api` offers `server`, `token` and `ca.crt` |
| `empty-kubernetes-api` | [ClusterRecoveryTargetProfile](../../docs/resources/clusterrecoverytargetprofile.v1alpha2.md) | A private, encrypted target with that one service, whose output becomes the binding `targetWriter` of the format `kubernetes-api` |
| `cluster-state-v1` | [ClusterBackupProcedure](../../docs/resources/clusterbackupprocedure.v1alpha2.md) | The procedure above. `restoredCount` names the restore's output `restored` ([An empty restore](#an-empty-restore)) |

## Adapt it to your hosting

Start with the procedure's parameters. Your values change their defaults key by key. A replay (`--set`) sets
them for one run.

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
| `checks` | `[]` | The verify's further checks (`--expect-cold`, `--stamp-check`, `--expect-classified`) |
| `expect` | `[--expect, disjoint]` | What `compare` expects of the external names |

`policy`, `mode`, `unmatched` and `run` hold plain values: the steps put the options before them (`--policy <file>...`,
`--mode`, `--unmatched`, `--run-id`), so that a replay's `--set` gives them without naming the script's options. The
others hold the options with their values.

The runtime carries each document of [`policies/`](./policies) as `/procedure/policy-<name>.json`: `argo-cd`, `base`,
`cert-manager`, `crossplane`, `external-secrets`, `flux`, `helm` and `kubernetes`. Add the documents of the tools
your cluster runs, and a document of your own for what is particular to your cluster. Put yours first, so that its
rules win:

```yaml
procedureCatalog:
  sharedRuntimes:
    cluster-state:
      files:
        items:
          policy-local.json: |
            {"format": "cluster-state-policy/v1", "classes": [
              {"name": "carried", "match": [{"resource": "core/secrets", "namespace": "<namespace>", "name": "<name>"}]}]}
  sharedProcedures:
    cluster-state-v1:
      parameters:
        policy:
          - /procedure/policy-local.json
          - /procedure/policy-base.json
          - /procedure/policy-flux.json
          - /procedure/policy-cert-manager.json
```

- The runtime's `files.items` is a map, so your document joins the recipe's files.
- `policy` is a list, so your list replaces the recipe's whole list.
- Choose the `kube-apiserver` image of your clusters' minor version or a newer one in
  `sharedRuntimes.cluster-state-apiserver`.

## How it is tested

| Test | What it checks | Runs |
| --- | --- | --- |
| `tests/test_cluster_state.py` | The script's unit tests | Always |
| `procedure_test.go` | The recipe file embeds `cluster_state.py` and the documents of `policies/` unchanged | Always |
| `procedure_test.go` | Restores a seed, captures it, restores that point, verifies it and takes its pauses back, between two throwaway API servers in the upstream images | With `YOINK_PROCEDURE_IMAGES=1` |
| `e2e_test.go` | A real point, sealed and read back by the offline restore, replays with `yoink --offline replay` into the recovery service | With `YOINK_PROCEDURE_IMAGES=1` |

```shell
pytest tests/test_cluster_state.py
YOINK_PROCEDURE_IMAGES=1 go test -count=1 -v ./procedures/cluster-state/
```

The tests with images need a container engine (docker or podman). After you change the script or a policy document,
copy it into the recipe file too.

## Restore a cluster

After a disaster, build the new cluster and let it run its base components. Then:

1. See what the restore would do, from the point alone, with the extra action `classify`:

   ```shell
   yoink --offline replay <point>.tar --in <private dir> --catalog <declarations> --action classify --keep \
     --set 'mode=["fresh"]' --set 'unmatched=["fail"]'
   ```

   The action writes its report to `classify.json` in the replay's work directory (`work/` of the directory
   `report.json` names). The same `--set` values choose the mode of a replayed restore.
2. Replay the newest point against the new cluster's API server with `yoink --offline replay`. The target binding
   `targetWriter` is a directory holding the keys `server`, `token` and `ca.crt` of an account that may create every
   object. The restore skips what the new cluster already has.
3. Restore the stores' data through their own DataSets.
4. Check the cluster. Then run `cluster_state.py unpause` with the same policy arguments, from the point's runtime,
   against the same API server. `unpause` takes back exactly what the restore added.

To restore only some namespaces, pass `--namespace <name>` once per namespace. The restore then takes their objects,
their Namespace objects and the custom resource definitions of the kinds they hold.

## What is left out

The capture leaves out:

| Left out | Which |
| --- | --- |
| Resources that hold no state of their own (`DEFAULT_EXCLUDE` in `cluster_state.py`) | Events, Leases, Pods, Jobs, ControllerRevisions, Nodes, CSINodes, VolumeAttachments, CertificateSigningRequests, ComponentStatuses and Bindings; cert-manager's CertificateRequests, Orders and Challenges; the API server's IPAddresses of Services' cluster IPs; Yoink!'s own Backups and Restores, whose history lies in the repositories and which would run again; Yoink!'s Preservations, each of which would have the copier write another locked copy |
| What controllers make again | Endpoints and EndpointSlices of Services with a selector, ReplicaSets a Deployment owns, service account token Secrets, the Secrets Yoink! makes for one of its runs (label `yoink-backup.org/run`), the `kube-root-ca.crt` ConfigMaps and the IPAddresses the API server allocates (label `ipaddress.kubernetes.io/managed-by: ipallocator.k8s.io`), which stay out with `--include` too. A restore also leaves these out of a point that an older capture made, so no policy needs to class them, and says how many of each |
| Objects being deleted | |
| Aggregated APIs | The API server does not store them |
| `managedFields`, `resourceVersion`, `generation` and `status` of each object | They change with every write while a restore sets none of them, so an unchanged object stores as before |

Two options of `capture` change what an object keeps:

- `--keep-status <group>/<resource>` keeps the status of a resource whose status you want in the point.
- `--drop-annotation <key>` leaves out an annotation that changes without the object changing, such as a controller's
  heartbeat. The index records it.

### Exclusions

Exclusions work at two levels. Every exclusion is recorded in the point's index (`excluded`), and the restore prints
what its point left out and adds it to its report.

| Who | How | Effect |
| --- | --- | --- |
| Platform admins, in the parameter `exclusions` | `--exclude <group>/<resource>` | Leaves a resource out of every point. `*/<resource>` names it in every group, such as the usage records each provider of a kind keeps |
| | `--include <group>/<resource>` | Keeps a resource the defaults leave out |
| | `--force-include <group>/<resource>[@<owner category>]` | Names what no namespace may leave out. `core/secrets@managed` keeps the connection Secrets that managed resources write in every point: they hold the only copy of generated credentials |
| App operators, for their own namespace | The annotation `yoink-backup.org/cluster-state-exclude` on the namespace | Lists resources (`<group>/<resource>`) or single objects (`<group>/<resource>/<name>`), separated by commas. The core group is `core`: `core/configmaps,core/secrets/cache-token` |
| | The label `yoink-backup.org/cluster-state-exclude: "true"` on an object | Leaves out that one object |

An app operator's exclusion never applies outside the namespace, to the Namespace object itself, or to anything the
platform force-includes.

## Policy documents

A policy document (format `cluster-state-policy/v1`, JSON) declares the rules that sort a point's objects into
classes and says, per mode, which classes a restore takes. It also says how a restore keeps controllers from acting on
what the restore creates.

`cluster_state.py` merges the documents of the procedure's parameter `policy` in the order given. It takes each as
`--policy <file>`, or a document inline as `--policy-json <document>`, and you may mix both forms.

### Modes

| Mode | Use | What the shipped `base.json` lets it take |
| --- | --- | --- |
| `adopt` (the default) | Take over what the point's cluster ran, paused and held | `binding`, `declared`, `derived`, `identity` and `carried` |
| `fresh` | Give a new cluster, built by its own configuration management, only what it lacks | `carried` |

Each mode's `restore` lists its classes, and a later document's list replaces an earlier one's. A restore also creates
the Namespace objects and custom resource definitions that the objects it takes need.

The shipped documents stop controllers in `adopt` mode like this:

| Document | What a restore does under it |
| --- | --- |
| `crossplane.json` | Sets `crossplane.io/paused: "true"` on the resources of the categories `managed`, `composite` and `claim`. Restored with their `crossplane.io/external-name`, they attach to the existing cloud resources instead of creating new ones |
| `argo-cd.json` | Holds the automated sync of Argo CD's Applications and ApplicationSets: the field is left out until unpause. Their tracking annotations stay, so Argo CD adopts the restored objects |

### Classes

| Class | Meaning |
| --- | --- |
| `binding` | Binds an external resource by a name the provider assigned, such as a managed cloud resource |
| `declared` | A configuration manager renders it from a source it owns: a GitOps tool, Helm |
| `derived` | A controller of the cluster makes it again from another object, such as an issued certificate's Secret |
| `identity` | Is the cluster's own identity towards others, such as its mesh settings or a provider credential |
| `carried` | Exists only in the cluster and nothing makes it again, such as a key an app generated |
| `ephemeral` | Records transient source-cluster state, such as a membership heartbeat that the application writes again on startup |

An object takes the class of the first rule that matches, in document order. An object no rule matches is unmatched:
`--unmatched fail` stops restore and reconcile before either writes anything and reports the unmatched objects, `skip`
leaves them out and `carry` (the default) takes them.

To keep a restore carrying what nobody classed yet while its restore tests find it, put `--expect-classified` into
the parameter `checks`: the verify then fails when a rule classes no object of the point, and names each such object
on its own line of its error output (`unmatched: <group>/<resource> <namespace>/<name>`), so that a rule for it can be
written. A person's replay of a real restore can leave the check out with `--set 'checks=[]'`.

A policy can classify transient records already present in an older point as `ephemeral`. Fresh and adopt restores
omit that class by default and count it in the restore report. A mode can explicitly include it in its restore list.
Capture exclusions still control which objects are written to new points.

### An example document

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

### Selectors

A selector matches when every key it names matches:

| Key | Matches |
| --- | --- |
| `resource` | `<group>/<resource>`, `core` for the core group |
| `group`, `namespace`, `name` | Glob patterns. A `namespace` pattern never matches a cluster-scoped object |
| `kind` | `<Kind>` or `<group>/<Kind>` |
| `category` | A category of the object's resource, as the point's index records it |
| `label`, `annotation` | A key, or `key=value`; a list where each must hold |
| `field` | `<path>=<value>`, the path's names separated by dots |
| `owner` | `<group>/<Kind>` of an owner reference, a glob pattern: `*` matches an object with any owner |
| `ownerCategory` | A category of an owner's kind |
| `coveredByDataSet` | `true` or `false`: whether a DataSet of the point covers the object, as its subject or as a claim of a subject StatefulSet's `volumeClaimTemplates`, so that its data set restores the data |

### Keys of a document

| Key | Mode | What it does |
| --- | --- | --- |
| `stamp` | both | Names a label (`{"label": "<key>"}`) that every object the restore creates carries, with `--run-id` as its value, so that you can tell them apart later |
| `identities` | both | Say where objects keep their external name, the field that binds them to a resource outside the cluster. `compare` checks them |
| `adopt.pause` | `adopt` | Sets the annotation an owner documents as its pause on every object its selector matches. Pause entries of all documents apply |
| `adopt.hold` | `adopt` | Leaves a field out, or sets it to `value`, until unpause sets it back to its captured value. Hold entries of all documents apply |
| `adopt.dormant` | `adopt` | Makes workloads dormant until release: `{"workloads": "all"}` or a list of selectors, and `except` selectors |
| `adopt.release` | `adopt` | Lists the waves in which a release takes the changes back, in order |
| `fresh.transforms` | `fresh` | Change the objects the restore takes, in order |
| `fresh.seed` | `fresh` | Selects the objects a restore with `--seed` takes: the few that must exist before a new cluster's configuration management starts. The restore afterwards skips them as existing |
| `fresh.onExisting` | `fresh` | `skip` (the default) or `fail`: whether an object the restore would take that exists already is left as it is or fails the restore. A restore never overwrites an object |

**Identities.** An entry names a selector and a field:
`{"match": {"category": "managed"}, "field": "metadata.annotations.crossplane\\.io/external-name"}`. A dot inside a
field name is escaped with a backslash. `"field": null` says the objects bind no external resource by a name of their
own, so `compare` leaves them out. That fits objects named only inside a server that another object reaches, such as
provider-sql's roles, grants and databases: a fresh target's own server holds the same names without sharing anything.
The shipped `crossplane.json` says so for every provider-sql group (`*.sql.crossplane.io`, `*.sql.m.crossplane.io`)
ahead of its rule for managed resources: the first matching identity rule decides. A document before it may name a
field for them instead.

**Dormant workloads.** How a workload becomes dormant depends on its kind:

| Workload | Dormant means |
| --- | --- |
| Deployment, StatefulSet, ReplicaSet | Scaled to zero |
| CronJob | Suspended |
| DaemonSet | Its Pods kept off every node (the node label `yoink-backup.org/dormant`) |
| A workload a controller owns | Left to its owner, which is dormant itself |

**Release waves.** Each wave of `adopt.release` names what it releases:

| Key of a wave | Releases |
| --- | --- |
| `pause` | Pauses: categories or selectors, or `all` |
| `hold` | Holds: selectors or `all` |
| `dormant` | Dormant workloads: selectors, or `rest` for whatever no earlier wave took |

**Transforms.** Each transform names a `match` (a selector, and optionally the `class`) and any of:

| Key of a transform | What it does |
| --- | --- |
| `dropAnnotations`, `dropLabels` | Remove the named annotations or labels |
| `namespace` | The namespace the object moves to. The Namespace object of the one it came from moves along, unless the point holds one of the new name |
| `patch` | A JSON patch (RFC 6902) whose `test` operations guard it: when one fails, nothing of that patch applies. In a Secret, `/data/<key>` addresses the decoded value, and other entries may contain arbitrary binary data |

A transform that cannot apply fails its object. `classify` and the restore's report list each object's changes, never
a value.

## Freeze and release

An adopt restore changes objects so that no controller acts on them: a pause, a hold, a dormant workload. It records
each change on the object itself, in the annotation `yoink-backup.org/cluster-state-frozen`, with the value before the
change. The same changes can be made to a live cluster and taken back exactly.

| Command | What it does |
| --- | --- |
| `cluster_state.py freeze --record <file>` | Changes the live cluster: every hold first, so that the configuration manager does not undo the rest, then dormant workloads, then pauses. Each object's changes are recorded on the object and in the record file before the next, so an interrupted freeze is released exactly. `--only <wave>` freezes only what the named release waves take back. Running it again changes only what is not frozen yet |
| `cluster_state.py release` | Takes the changes back in the reverse order: pauses, dormant workloads, holds last. `--wave <name>` takes back those of the named waves, without it all of them. It reads what to take back from the objects, so it needs neither the point nor, unless you want only the objects a freeze changed, the freeze's record |
| `cluster_state.py verify --expect-cold` | Checks that every restored object is paused, held and dormant as the policy wants |
| `cluster_state.py verify --stamp-check` | Checks that every created object keeps its stamp and that no field manager but the procedure's own (`yoink-cluster-state`) wrote it |

The procedure declares `freeze` and `release` as extra actions, with the parameters `only` and `waves`, and the
verify's further checks as the parameter `checks`.

## Compare and reconcile

The procedure declares `compare` and `reconcile` as extra actions. `compare` takes the parameter `expect`.

`cluster_state.py compare --expect disjoint|subset` compares the external names of the point's objects with those of a
live cluster's:

| `--expect` | For | Fails when |
| --- | --- | --- |
| `disjoint` | A new cluster that must not touch the old one's resources | Both hold a name. A resource a new cluster derived from the same inputs is found before anything uses it |
| `subset` | A cluster that takes over the old one's resources | A live object has no name, or the point does not hold its name |

`cluster_state.py reconcile --run-id <id>` brings a cluster restored from an older point up to a newer one of the same
data set, as a last round after the old cluster stopped. It touches only objects that carry the policy's stamp with
the run's ID:

| Object | What reconcile does |
| --- | --- |
| Missing | Creates it |
| Changed | Replaces it with the point's content. It keeps the target's finalizers, labels and annotations; values specified by the point and explicit metadata policy changes take precedence |
| No longer in the point | Deletes it. Cleanup checks the resource types listed in the newer point, including types with zero objects |
| Not created by the run | Leaves it as it is |

- With `--namespace`, deletion is limited to namespaced objects in the selected namespaces. Shared cluster-scoped
  dependencies are preserved.
- A failed policy transform defers cleanup until reconciliation can determine which objects to keep.

## An empty restore

The restore writes how many objects it created or found to `/work/restored`, the procedure's `restoredCount` output,
and so does verify. A mode can take none of the point's objects, as in a fresh restore of a point whose objects
are all declared, derived, bound or the cluster's identity. Then:

| Who | Says |
| --- | --- |
| The restore, on its error output | `0 objects restored: every object of the point was declared 1694, derived 1444, … under mode fresh; mode fresh restores only carried objects` |
| Verify | `verified nothing: the restore restored 0 objects` |
| The Restore or the replay | Ends with the reason `RestoredNothing` instead of a plain success |
