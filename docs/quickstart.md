# Quickstart

## Overview

With this page you set up Yoink! on a local [kind](https://kind.sigs.k8s.io/) cluster: object storage with versioning
and compliance locks, the chart, one tier and a PostgreSQL database enrolled by annotation. You then make a backup and
test its restore in an isolated target. The steps take about 20 minutes. Use the lab to learn how the parts fit before
you plan a real installation against the [hosting contract](hosting-contract.md).

![The lab: Yoink! in a kind cluster backs up to an S3-compatible server outside the cluster, and you restore from that server on the workstation once the cluster is gone](figures/quickstart-lab.svg)

You need:

- `kind`, `kubectl`, `helm`, a container runtime and `age-keygen` of the [age](https://age-encryption.org) tool;
- a clone of the repository, whose `procedures/` and `examples/` the commands below name, at the commit you install;
- the `yoink` program of the same snapshot build on your workstation: the binaries of every platform are the artifact of
  the build's workflow run, and the image `ghcr.io/yoink-backup/yoink:main-<short commit>` holds the linux/amd64 one at `/yoink`
  ([releasing](releasing.md)).

Commands that use placeholders in angle brackets need your values: `<short commit>` names the snapshot build you
install, whose chart has the version `0.0.0-main.g<short commit>` (see [Install and upgrade](operations.md#install-and-upgrade)).

!!! warning
    The lab keeps its keys in plain Secrets and its "escrow" key on your disk. It is a lab: never put real data into it.

## Create the cluster

kind's default network plugin, kindnet, enforces Kubernetes NetworkPolicy. The lab uses the chart's `kubernetes`
isolation provider, which works with kindnet; on a cluster whose plugin enforces AdminNetworkPolicy, keep the default
`admin`.

```shell
kind create cluster --name yoink-lab
kubectl config use-context kind-yoink-lab
```

Install cert-manager as its documentation describes; cert-manager issues the
serving certificates of the archive API and the admission webhook.

## Run object storage

The lab has one S3-compatible server that stands for two sites (`site-a` in `region-a`, `site-b` in `region-b`). Run
the server outside the cluster, as a container on the `kind` network of your container runtime, so that it outlives the
cluster: at the end you restore from it with the cluster gone. Any server that supports versioning, object lock in
compliance mode and HTTPS works; pick one whose licence suits you and create three buckets per site and one `logs`
bucket:

| Bucket | Store class | Versioning | Default lock |
| --- | --- | --- | --- |
| `points-<site>` | `points` | on | COMPLIANCE, 1 day |
| `objects-<site>` | `objects` | on | COMPLIANCE, 31 days (the points' day plus the reuse window of 30) |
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
    The server's certificate must be one the components and your workstation trust. Issue it from a lab CA that the
    images trust, or use a server name with a public certificate, and add the CA to your workstation's trust store for the
    offline restore.

## Make the escrow key

```shell
age-keygen -o escrow.key   # the age tool (https://age-encryption.org)
grep 'public key' escrow.key
```

The public half (`age1…`) goes into the chart's values; the file stays on your disk, as a real escrow keeps the
private half outside the cluster.

## Install the chart

The lab's values name your storage, the escrow recipient and the placement. The chart renders the placement as
resources: one BackupSite per site with a BackupStore per bucket, the plan, the retention strategy and the tier `lab`.
`deploy/charts/yoink/values.yaml` documents every value, and `deploy/charts/yoink/ci/example-values.yaml` is a complete
example.

Copy [examples/kind/values.yaml](../examples/kind/values.yaml) and fill in its placeholders: the image digest of
the snapshot you install (`image.digest`), your escrow recipient, your storage's host (the sites' `endpoint` and
`coordinator.isolationProbes`) and IP (`networkPolicy.objectStorage`), and the API server's address
(`networkPolicy.apiServer`, `kubectl get endpoints kubernetes`). Replace `stores.example.com` and its kinds in
`enrollment.clusterSubjectReads` with those of your PostgreSQL operator.

Install the chart. It installs its [recipes](recipes.md) by default, among them the PostgreSQL procedure
([postgres](../procedures/postgres/README.md)); before you install, set that procedure's kind of database to your
operator's in your values. The procedure's steps read each database with the login in the Secret `<database>-readonly`
of the database's namespace and write an `into` target with the login in `<database>-owner`, each Secret with the keys
`host`, `port`, `dbname`, `username`, `password` and `sslmode`; change the suffixes in the recipe's `sharedGrants` if
your operator names its logins' Secrets otherwise.

```shell
helm install yoink oci://ghcr.io/yoink-backup/charts/yoink --version 0.0.0-main.g<short commit> \
  --namespace yoink-system -f examples/kind/values.yaml
kubectl -n yoink-system get pods
kubectl get backuptiers,backupsites,backupstores
```

`yoink copier --check-placement <manifests>` reads the placement from a file of rendered manifests, prints the work
the copier plans per site, writes nothing, and fails on a plan the copier cannot carry out.

## Enroll a database

Install a PostgreSQL operator, create a database in the namespace `shop`, and choose the tier `lab` for the namespace:

```shell
kubectl create namespace shop
kubectl annotate namespace shop yoink-backup.org/tier=lab
kubectl -n shop get datasets
```

Enrollment registers the database as a DataSet within five minutes (a CronJob of the chart runs enrollment every five
minutes, `enrollment.schedule`), provided the chart's enrollment policy covers the database's kind and a shipped
procedure names that kind. `kubectl -n shop get dataset <name> -o yaml` shows the DataSet's `status.enrollment`.

## Back up and test a restore

```shell
yoink backup shop/<data set> --cluster lab --context kind-yoink-lab --reason "first backup"
kubectl -n shop get backups -w
yoink restore shop/<data set> --cluster lab --context kind-yoink-lab --mode drill --request-name first-test --reason "first restore test"
kubectl -n shop get restore first-test -o yaml
```

The Restore's `status.isolation` shows each isolation check of the target. `result: Isolated` means the target could
reach no DNS server, no API server and no probed endpoint, and held no token, before anything was restored into it.

!!! note
    If the restore test fails with `TargetNotIsolated`, the network plugin does not enforce the chosen provider's
    policies. The check then works as intended: fix the provider or the plugin, never the check.

## Restore without the cluster

Delete the cluster and restore from the buckets with the escrow key alone:

```shell
kind delete cluster --name yoink-lab
yoink --offline status --region-endpoint region-b=https://<storage host> --s3-path-style --bucket region-b/points-site-b
yoink --offline restore shop/<data set> --region-endpoint region-b=https://<storage host> --s3-path-style \
  --bucket region-b/points-site-b --object-bucket region-b/objects-site-b --identity escrow.key --to ./restored
```

## PostgreSQL cluster-loss exercise

On Linux/amd64, run this standalone exercise from a checkout, with Go, kind, kubectl and Podman (or Docker, with
`YOINK_ENGINE=docker`). The exercise is one Go test. The test uses a fresh kubeconfig, a randomly named kind cluster
and two local S3 test servers, and pulls the pinned public kind and procedure images. It needs no installed Yoink!
release, cloud credentials or paid services.

```shell
YOINK_KIND_LAB=1 YOINK_PROCEDURE_IMAGES=1 YOINK_ENGINE=podman go test -count=1 -timeout=30m -v -run '^TestPostgresClusterLoss$' ./procedures/postgres
```

The test exercises the recovery data path; chart installation, controller scheduling and cloud retention enforcement
are covered separately. It:

1. runs the shipped logical capture procedure against a real PostgreSQL pod and seals its point;
2. copies the point from the primary S3 server to the secondary with the copier;
3. stops the primary server, deletes the cluster and removes the plaintext capture;
4. restores from the secondary server in a clean directory, over TLS, with a read-only credential and the escrowed key;
5. replays the point into a new PostgreSQL server and queries that server: the two committed orders must be there, the rolled-back one
   not;
6. prints the point ID and the time from loss to that query, and cleans up.

### Hand the recovery to another operator

Add `YOINK_DRILL_HANDOFF=1` to the test command. After the loss, the test prints the path of a temporary kit
directory and waits up to 20 minutes. Leave the test running. Give the operator that path and this section. The
operator works in a second shell under the same local account, so that they can read the kit and reach the container
engine. The kit holds a lab escrow key, a read-only site key, a trusted CA certificate, the procedure declarations,
the `yoink` binary and the credentials for the empty target.

Set `KIT` to the printed absolute path. Run the following in the second shell:

```shell
(
  set -eu
  . "$KIT/lab.env"
  export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
  export KUBECONFIG="$KIT/no-cluster"
  cd "$(mktemp -d "$KIT/recovery.XXXXXX")"
  SSL_CERT_FILE="$KIT/store-ca.pem" "$KIT/yoink" --offline restore shop/orders \
    --region-endpoint "region-b=$ENDPOINT" --s3-path-style --bucket region-b/b-r30 \
    --object-bucket region-b/b-r60 --identity "$KIT/escrow.key" --to .
  "$KIT/yoink" --offline replay ./*.tar --in . --catalog "$KIT/declarations.yaml" \
    --worker "$KIT/yoink" --engine "$ENGINE" --network "$NETWORK" \
    --bind "targetWriter=$KIT/target.env" --bind "targetReader=$KIT/target.env" --value database=restored
  "$ENGINE" exec "$TARGET" psql -X -At -v ON_ERROR_STOP=1 -U postgres -d restored \
    -c 'SELECT id, cents FROM orders ORDER BY id'
  touch "$KIT/complete"
)
```

The expected rows are `1|125` and `2|375`. The test queries the target itself before it reports success. The elapsed
time the test prints includes the handoff. Record the commit SHA, the point ID, the elapsed time and any instruction
that was unclear in the exercise's record.

## Further reading

- [Concepts](concepts.md)
- [Operations](operations.md)
- [Hosting contract](hosting-contract.md)
