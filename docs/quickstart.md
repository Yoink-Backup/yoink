# Quickstart

## Overview

This page runs Yoink! on a local [kind](https://kind.sigs.k8s.io/) cluster: object storage with versioning and
compliance locks, the chart, one tier, a PostgreSQL database enrolled by annotation, a backup and a restore test into an
isolated target. It takes about 20 minutes. Use it to learn how the parts fit before you plan a real installation
against the [hosting contract](hosting-contract.md).

You need `kind`, `kubectl`, `helm` and a container runtime. Commands that use placeholders in angle brackets need your
values: `<commit>` is the commit of the snapshot build you install (see [Install and upgrade](operations.md#install-and-upgrade)).

!!! warning
    The lab keeps its keys in plain Secrets and its "escrow" key on your disk. It is a lab: never put real data into it.

## Create the cluster

kind's default network plugin, kindnet, enforces Kubernetes NetworkPolicy. The lab uses the chart's `kubernetes`
isolation provider, which works with it; on a cluster whose plugin enforces AdminNetworkPolicy, keep the default
`admin`.

```shell
kind create cluster --name yoink-lab
kubectl config use-context kind-yoink-lab
```

Install cert-manager as its documentation describes; it issues the
serving certificates of the archive API and the admission webhook.

## Run object storage

The lab runs one S3-compatible server standing for two sites (`site-a` in `region-a`, `site-b` in `region-b`). Run it
outside the cluster, as a container on the `kind` network of your container runtime, so that it outlives the cluster:
the last step restores from it with the cluster gone. Any server that supports versioning, object lock in compliance
mode and HTTPS works; pick one whose licence suits you and create, per site:

| Bucket | Store class | Versioning | Default lock |
| --- | --- | --- | --- |
| `points-<site>` | `points` | on | COMPLIANCE, 1 day |
| `objects-<site>` | `objects` | on | COMPLIANCE, 2 days |
| `records-<site>` | `records` | on | COMPLIANCE, 2 days |
| `logs` (one) | | on | none |

Then create the keys of the [hosting contract](hosting-contract.md#keys) as Secrets of the namespace `yoink-system`.
In the lab one S3 key may serve them all:

```shell
kubectl create namespace yoink-system
for name in yoink-writer-key yoink-copier-key yoink-reader-key yoink-catalog-key; do
  kubectl -n yoink-system create secret generic "$name" \
    --from-literal=site-a_access_key=<key> --from-literal=site-a_secret_key=<secret> \
    --from-literal=site-b_access_key=<key> --from-literal=site-b_secret_key=<secret>
done
kubectl -n yoink-system create secret generic yoink-archive-key --from-literal=access_key=<key> --from-literal=secret_key=<secret>
kubectl -n yoink-system create secret generic yoink-restore-master --from-literal=master="$(head -c 32 /dev/urandom | base64)"
kubectl -n yoink-system create secret generic yoink-archive-seed --from-literal=seed="$(head -c 32 /dev/urandom | base64)"
```

!!! note
    The server's certificate must be one the components and your notebook trust. Issue it from a lab CA that the
    images trust, or use a server name with a public certificate, and add the CA to your notebook's trust store for the
    offline restore.

## Make the escrow key

```shell
age-keygen -o escrow.key   # the age tool (https://age-encryption.org)
grep 'public key' escrow.key
```

The public half (`age1…`) goes into the chart's values; the file stays on your disk, as a real escrow would keep it
outside the cluster.

## Install the chart

The lab's values hold your storage, the escrow recipient and the placement. The chart renders the placement:
one BackupSite per site with a BackupStore per bucket, the plan, the retention strategy and the tier `lab`.
`deploy/charts/yoink/values.yaml` documents every value, and `deploy/charts/yoink/ci/example-values.yaml` is a complete
example.

Copy [examples/kind/values.yaml](../examples/kind/values.yaml) and fill in its placeholders: the image digests of
the snapshot you install, your escrow recipient, your storage's host and addresses, and the API server's address
(`kubectl get endpoints kubernetes`).

Install it with the PostgreSQL procedure ([procedures/postgres](../procedures/postgres/README.md)), whose values you
adapt to your operator's kind first:

```shell
helm install yoink oci://ghcr.io/yoink-backup/charts/yoink --version 0.0.0-main.g<commit> \
  --namespace yoink-system -f procedures/postgres/values.yaml -f examples/kind/values.yaml
kubectl -n yoink-system get pods
kubectl get backuptiers,backupsites,backupstores
```

`yoink copier --check-placement <manifests>` prints what the copier would do with a placement and fails on one it
cannot follow.

## Enroll a database

Install a PostgreSQL operator and a database in the namespace `shop`, and choose the tier `lab` for the namespace:

```shell
kubectl create namespace shop
kubectl annotate namespace shop yoink-backup.org/tier=lab
kubectl -n shop get datasets
```

Enrollment registers the database as a DataSet within a minute, provided the chart's enrollment policy covers its kind
and a shipped procedure backs it up. `kubectl -n shop get dataset <name> -o yaml` shows its `status.enrollment`.

## Back up and test a restore

```shell
yoink backup shop/<data set> --cluster lab --context kind-yoink-lab --reason "first backup"
kubectl -n shop get backups -w
yoink restore shop/<data set> --cluster lab --context kind-yoink-lab --mode drill --request-name first-drill --reason "first drill"
kubectl -n shop get restore first-drill -o yaml
```

The Restore's `status.isolation` shows each isolation check of the target. `result: Isolated` means the target could
reach no DNS server, no API server and no probed endpoint, and held no token, before anything was restored into it.

!!! note
    If the drill fails with `TargetNotIsolated`, the network plugin does not enforce the chosen provider's policies. That
    is the check working: fix the provider or the plugin, never the check.

## Restore without the cluster

Delete the cluster and restore from the buckets with the escrow key alone:

```shell
kind delete cluster --name yoink-lab
yoink --offline status --s3-endpoint region-b=https://<storage host> --s3-path-style --bucket region-b/points-site-b
yoink --offline restore shop/<data set> --s3-endpoint region-b=https://<storage host> --s3-path-style \
  --bucket region-b/points-site-b --identity escrow.key --to ./restored
```

## Further reading

- [Concepts](concepts.md)
- [Operations](operations.md)
- [Hosting contract](hosting-contract.md)
