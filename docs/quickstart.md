# Quickstart: a first backup and restore on kind

In this tutorial you set up Yoink! on a local [kind](https://kind.sigs.k8s.io/) cluster, back up one PostgreSQL
database, test the backup's restore in an isolated target, and then restore the backup on your workstation after you
delete the cluster. At the end you have the restored point's files in a directory, read from the buckets with the
escrow key alone. The steps take about 20 minutes. The tutorial is for someone who meets Yoink! for the first time: do
it before you plan a real installation against the [hosting contract](hosting-contract.md).

![The lab: Yoink! in a kind cluster backs up to an S3-compatible server outside the cluster, and you restore from that server on the workstation once the cluster is gone](figures/quickstart-lab.svg)

!!! warning
    The lab keeps its keys in plain Secrets and its "escrow" key on your disk. It is a lab: never put real data into it.

## Before you start

You need on your workstation:

- `kind`, `kubectl`, `helm` and a container runtime;
- `age-keygen` of the [age](https://age-encryption.org) tool;
- a clone of the repository at the commit you install: the commands name its `examples/` directory;
- the `yoink` program of the same snapshot build: the binaries of every platform are the artifact of the build's
  workflow run, and the image `ghcr.io/yoink-backup/yoink:main-<short commit>` holds the linux/amd64 one at `/yoink`
  ([releasing](releasing.md)).

Commands that use placeholders in angle brackets need your values. `<short commit>` names the snapshot build you
install, whose chart has the version `0.0.0-main.g<short commit>` ([Install Yoink!](how-to/install.md)).

The [concepts](concepts.md) page explains every term the steps use; you do not need to read it first.

## Create the cluster

1. Create the cluster and select its context:

    ```shell
    kind create cluster --name yoink-lab
    kubectl config use-context kind-yoink-lab
    ```

2. Install cert-manager as its documentation describes. cert-manager issues the serving certificates of the archive
   API and the admission webhook.

3. Check the cluster:

    ```shell
    kubectl get nodes
    kubectl get pods --all-namespaces
    ```

You see one node in the state `Ready` and cert-manager's Pods in the state `Running`.

!!! note
    kind's default network plugin, kindnet, enforces Kubernetes NetworkPolicy, so the lab uses the chart's
    `kubernetes` isolation provider. On a cluster whose plugin enforces AdminNetworkPolicy, keep the default `admin`.

## Run object storage

The lab has one S3-compatible server that stands for two sites, `site-a` in `region-a` and `site-b` in `region-b`.

1. Run an S3-compatible server as a container on the `kind` network of your container runtime, outside the cluster,
   so that the server outlives the cluster. Any server that supports versioning, object lock in compliance mode and
   HTTPS works; pick one whose licence suits you.

2. Give the server a certificate that the components and your workstation trust: issue it from a lab CA that the
   images trust, or use a server name with a public certificate. Add the CA to your workstation's trust store for the
   restore at the end.

3. Create three buckets per site and one `logs` bucket:

    | Bucket | Store class | Versioning | Default lock |
    | --- | --- | --- | --- |
    | `points-<site>` | `points` | on | COMPLIANCE, 1 day |
    | `objects-<site>` | `objects` | on | COMPLIANCE, 31 days (the points' day plus the reuse window of 30) |
    | `records-<site>` | `records` | on | COMPLIANCE, 2 days |
    | `logs` (one) | | on | none |

4. Create the keys of the [hosting contract](hosting-contract.md#keys) as Secrets of the namespace `yoink-system`. In
   the lab one S3 key serves them all:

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

5. List the Secrets:

    ```shell
    kubectl -n yoink-system get secrets
    ```

You see seven Secrets: `yoink-writer-key`, `yoink-copier-key`, `yoink-reader-key`, `yoink-catalog-key`,
`yoink-archive-key`, `yoink-restore-master` and `yoink-archive-seed`. Your server lists seven buckets.

## Make the escrow key

1. Generate an age key and print its public half:

    ```shell
    age-keygen -o escrow.key
    grep 'public key' escrow.key
    ```

You see one line that ends in the public half, `age1…`. The public half goes into the chart's values in the next
section. The file `escrow.key` stays on your disk, as a real escrow keeps the private half outside the cluster.

## Install the chart

The lab's values name your storage, the escrow recipient and the placement: two sites, one plan, one retention
strategy and the tier `lab` ([Concepts](concepts.md#where-backups-go) shows that placement).

1. Open [examples/kind/values.yaml](../examples/kind/values.yaml) and fill in its placeholders:

    | Placeholder | Value |
    | --- | --- |
    | `image.digest` | The image digest of the snapshot you install |
    | `escrow.recipients` | The public half of your escrow key |
    | The sites' `endpoint` and `coordinator.isolationProbes` | Your storage's host |
    | `networkPolicy.objectStorage` | Your storage's IP address |
    | `networkPolicy.apiServer` | The API server's address, which `kubectl get endpoints kubernetes` prints |

2. In the same file, replace `stores.example.com` and its kinds in `enrollment.clusterSubjectReads` with those of the
   PostgreSQL operator you install in the next section.

3. The chart installs its [recipes](recipes.md) by default, among them the PostgreSQL procedure
   ([postgres](../procedures/postgres/README.md)). Add values that set that procedure's kind of database to your
   operator's ([Change a recipe](how-to/change-a-recipe.md)). The procedure's steps read each database with the login
   in the Secret `<database>-readonly` of the database's namespace and write an `into` target with the login in
   `<database>-owner`. Each Secret has the keys `host`, `port`, `dbname`, `username`, `password` and `sslmode`. If
   your operator names its logins' Secrets otherwise, change the suffixes in the recipe's `sharedGrants`.

4. Install the chart:

    ```shell
    helm install yoink oci://ghcr.io/yoink-backup/charts/yoink --version 0.0.0-main.g<short commit> \
      --namespace yoink-system -f examples/kind/values.yaml
    ```

5. Check what the chart installed:

    ```shell
    kubectl -n yoink-system get pods
    kubectl get backuptiers,backupsites,backupstores
    ```

You see the components' Pods reach the state `Running`, among them the broker, the coordinator, the reader, the
archive API and restore admission. You see the tier `lab`, the sites `site-a` and `site-b`, and six stores, each named
after its bucket.

`deploy/charts/yoink/values.yaml` documents every value, and `deploy/charts/yoink/ci/example-values.yaml` is a
complete example.

## Enroll a database

1. Install a PostgreSQL operator.

2. Create the namespace `shop` and choose the tier `lab` for it:

    ```shell
    kubectl create namespace shop
    kubectl annotate namespace shop yoink-backup.org/tier=lab
    ```

3. Create a database in the namespace `shop` with your operator.

4. Wait up to five minutes, then list the data sets. A CronJob of the chart runs enrollment every five minutes
   (`enrollment.schedule`):

    ```shell
    kubectl -n shop get datasets
    ```

You see one DataSet for the database, with `lab` in the column `Tier`. Enrollment registers the database only if the
chart's enrollment policy covers the database's kind and a shipped procedure names that kind: if no DataSet appears,
check steps 2 and 3 of the previous section. `kubectl -n shop get dataset <name> -o yaml` shows the DataSet's
`status.enrollment`.

## Back up and test a restore

1. Ask for a backup and watch it:

    ```shell
    yoink backup shop/<data set> --cluster lab --context kind-yoink-lab --reason "first backup"
    kubectl -n shop get backups -w
    ```

    You see one Backup whose `Phase` ends at `Succeeded`. Stop the watch with Ctrl-C.

2. Ask for a restore test and read its result:

    ```shell
    yoink restore shop/<data set> --cluster lab --context kind-yoink-lab --mode drill --request-name first-test --reason "first restore test"
    kubectl -n shop get restore first-test -o yaml
    ```

You see `status.phase: Succeeded` once the restore test ends, and under `status.isolation` the line
`result: Isolated` and each isolation check of the throwaway target. That result means the target could reach no DNS server, no API server and no
probed endpoint, and held no token, before anything was restored into it.

!!! note
    If the restore test fails with `TargetNotIsolated`, the network plugin does not enforce the chosen provider's
    policies. The check then works as intended: fix the provider or the plugin, never the check.

## Restore without the cluster

1. Wait until the copier has written the point's copy to the second site. The copier is a CronJob of the chart that
   runs every 15 minutes (`copier.schedule`). The point's RecoveryPoint lists its copies:

    ```shell
    kubectl -n shop get recoverypoints -o yaml
    ```

    You see one RecoveryPoint with a copy per repository that holds the point. Go on once it lists the copy in
    `points-site-b`.

2. Delete the cluster:

    ```shell
    kind delete cluster --name yoink-lab
    ```

3. List what the second site's bucket holds:

    ```shell
    yoink --offline status --region-endpoint region-b=https://<storage host> --s3-path-style --bucket region-b/points-site-b
    ```

    You see your data set with its newest backup.

4. Restore the backup from the buckets with the escrow key alone:

    ```shell
    yoink --offline restore shop/<data set> --region-endpoint region-b=https://<storage host> --s3-path-style \
      --bucket region-b/points-site-b --object-bucket region-b/objects-site-b --identity escrow.key --to ./restored
    ```

You see the point's plaintext as a `.tar` file and a copy of its manifest in `./restored`. You restored a backup with
no cluster, from the copy the copier wrote to the second site.

## Clean up

1. Remove the restored files and the lab's key:

    ```shell
    rm -r ./restored escrow.key
    ```

2. Stop and remove the storage server's container with your container runtime.

## Next steps

- [Concepts](concepts.md): the resources and parts you just used, and how they fit.
- [Hosting contract](hosting-contract.md): what a real installation needs from your hosting.
- [How-to guides](operations.md): one page per task, such as installing, enrolling, restoring and monitoring.
- [Run the cluster-loss exercise](how-to/run-the-cluster-loss-exercise.md): the same loss and recovery as one Go
  test, with an optional handoff to another operator.
- [Write a procedure](write-a-procedure.md): back up a store of your own kind.
