# Cluster state procedure

## Overview

`cluster-state` backs up the cluster itself: every Kubernetes object the API server stores, Secrets included, as one
point of one DataSet. Its restore creates the objects again in dependency order, and its restore test does that in a
throwaway API server that has no controllers and reaches nothing, then checks every created object there. The point is
encrypted, locked, copied and restore-tested like every other point.

Use it so that a cluster can be rebuilt after a disaster. Git does not hold everything a cluster needs. It lacks
generated passwords and keys that exist only as Secrets, certificates already issued, the external names that tie
managed cloud resources to their objects, and objects people created by hand. The data of the stores comes back
through their own DataSets. This point brings back the objects around them.

`manifests.yaml` holds the procedure as objects of one namespace. Its steps run in upstream images by digest. The
capture, restore and verify steps run in the Python image with `cluster_state.py`. The test target runs in the Kubernetes
project's `kube-apiserver` and `etcd` images.

## What it does

| Phase | Steps |
| --- | --- |
| capture | `cluster_state.py capture` lists every resource with paginated, consistent reads and writes the archive and its index |
| restore | `cluster_state.py restore` checks the archive against its index and creates its objects in order |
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

Two parameters stop controllers from acting on what is restored before you check it:

- `--pause`: objects of a category get an annotation. The shipped procedure sets `crossplane.io/paused: "true"` on
  the resources of the categories `managed`, `composite` and `claim`. Restored with their `crossplane.io/external-name`, they then
  attach to the existing cloud resources instead of creating new ones.
- `--hold`: a field is left out until unpause. The shipped procedure holds the automated sync of Argo CD's
  Applications and ApplicationSets. Their tracking annotations stay, so Argo CD adopts the restored objects.

`cluster_state.py unpause` takes back exactly what the restore added.

!!! warning
    A Job or Pod is never captured, so a restore never runs a finished job again. Workloads come back as their
    controllers, which start their Pods once the cluster runs controllers.

## What is left out

The capture leaves out:

- Resources that hold no state of their own (`DEFAULT_EXCLUDE` in `cluster_state.py`): Events, Leases, Pods, Jobs,
  ControllerRevisions, Nodes, CSINodes, VolumeAttachments, CertificateSigningRequests, and cert-manager's
  CertificateRequests, Orders and Challenges, the API server's IPAddresses of Services' cluster IPs, and Yoink!'s own Backups and Restores, whose history lies in the
  repositories and which would run again.
- What controllers make again: Endpoints and EndpointSlices of Services with a selector, ReplicaSets a Deployment owns,
  service account token Secrets, and the `kube-root-ca.crt` ConfigMaps.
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

## Install

1. Install the chart, whose coordinator requests the reader's token (the grant `apiServerToken` in the
   [reference](../../docs/reference.md)).
2. Choose the namespace that holds the DataSet. Its points hold every Secret of the cluster, encrypted to the escrow
   and to this namespace's key, so choose one only platform admins can use.
3. Replace `<namespace>` in the ClusterRoleBinding, then apply the objects there:

```shell
kubectl apply -n <namespace> -f procedures/cluster-state/manifests.yaml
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
3. Check the cluster. Then run `cluster_state.py unpause` with the same `--pause` and `--hold` arguments, from the
   point's runtime, against the same API server.

To restore only some namespaces, pass `--namespace <name>` once per namespace. The restore then takes their objects,
their Namespace objects and the custom resource definitions of the kinds they hold.

!!! note
    `manifests.yaml` embeds `cluster_state.py`. After you change the script, copy it there too; `procedure_test.go`
    checks that the copies are equal. Its unit tests are `tests/test_cluster_state.py`. With `YOINK_PROCEDURE_IMAGES=1`,
    `procedure_test.go` also restores, captures, restores again and verifies between two throwaway API servers in the
    upstream images.
