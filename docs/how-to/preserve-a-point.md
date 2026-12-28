# Preserve a recovery point

This guide describes how to keep one recovery point beyond its normal retention, such as the last good point before
an incident. The copier writes a second, complete copy of the point into a preservation class, whose bucket locks it
for longer.

!!! warning
    A preservation cannot be undone. No key of the platform can shorten the lock or delete the copy before it ends,
    and the storage stays occupied until then. Deleting the `Preservation` object deletes no data.

!!! warning
    The reason and your user name are stored unencrypted beside the copy (`preservation.json`) and cannot be removed
    before the lock ends. Put no personal data and no secrets in the reason.

## Before you start

- A platform admin has [declared a preservation class](#declare-a-preservation-class) on the plan of the point's tier.
- ClusterRole `yoink-point-preserver` is bound to you in the data set's namespace.
- The `yoink` program on your workstation reaches the cluster ([install](install.md#the-kubeconfig-the-program-reads)),
  and the archive API runs, which names the recovery points.
- You know the point's ID:

    ```shell
    kubectl get recoverypoints -n <namespace> -o custom-columns=POINT:.spec.id,DATASET:.spec.dataSet.name,RUN:.spec.run
    ```

## Preserve the point

1. Ask what the preservation would make. Without `--confirm` the command requests nothing:

    ```shell
    yoink preserve <namespace>/<data set> --cluster <cluster> --point <sha256:…> --reason <why>
    ```

    It prints the point's size and until when the copy stays locked. It reads the class and its days from the plan,
    which needs the right to read tiers, plans, sites and stores. These kinds are cluster-scoped:
    `yoink-point-preserver` grants the right only through a ClusterRoleBinding, which also lets you preserve in every
    namespace. Without the right, name the class with `--class`, and the command prints no end date.

2. Run it again with `--confirm <namespace>/<data set>`.
3. Wait for the phase `Preserved`:

    ```shell
    kubectl get preservations -n <namespace>
    ```

The copier works at its next run. `status.until` is the earliest lock it read back from the copy.

| Phase | Meaning |
| --- | --- |
| `Copying` | The copier is writing or checking the copy; `status.message` says what it waits for |
| `Preserved` | Every object of the copy is locked in compliance mode until at least `status.until` |
| `NotPreserved` | The copy was begun and cannot be completed, or is locked too short. What was written stays locked and is no promise |
| `Refused` | Nothing was written: `status.message` says why |

A preservation is refused when no single store holds the whole point, when the point's plan declares no class of that
name, or when the point continues a chain of points, whose restore needs the earlier ones.

!!! note
    The command refuses a point that is `Preserved` or being preserved in the class already; `--another` asks for one
    more full copy. Two `Preservation` objects created through the Kubernetes API both run.

A point near the end of its lock can expire before the copy is complete. Preserve a point as early as you can.

## Watch a preservation

The age reader checks each preserved copy at every poll until `status.until`: that it still holds as many objects and
bytes, and that each object is locked until then ([alerts](../reference/alerts.md#preservations)).

## Remove a preservation

A `Preservation` that ended `Refused` or `NotPreserved` raises an alert until it is deleted. Deleting one needs
ClusterRole `yoink-preservation-remover`, which the chart binds to nobody and which is not part of
`yoink-point-preserver`; cluster admins have the right too.

```shell
kubectl delete preservation -n <namespace> <preservation>
```

!!! warning
    Deleting a `Preservation` deletes no data: its copy stays locked. From then on **nothing measures that copy**. RBAC
    cannot limit the right to failed ones, so give the role only to people who may end the watch over a `Preserved` copy.

## Restore a preserved point

A preserved point restores without the cluster, from the preservation bucket alone:

```shell
yoink --offline status --preservations --bucket <region>/<bucket> --region-endpoint <region>=<base URL>
yoink --offline restore <namespace>/<data set> --preserved <uid> \
  --bucket <region>/<bucket> --region-endpoint <region>=<base URL> --to <dir>
```

The restore needs what every [restore without the cluster](restore-without-the-cluster.md) needs: a key that reads the
bucket, the escrowed key or the restore master, and the runtime images for a replay.

The first command prints each preservation's UID in the column `PRESERVATION`. The second writes the point as
`<cluster>-<namespace>-<data set>-<run>.tar` into `<dir>`. To get a running target from it, [replay](replay-a-point.md)
it:

```shell
yoink --offline replay <dir>/<cluster>-<namespace>-<data set>-<run>.tar --in <private dir> \
  --catalog declarations.json --bundle <recovery bundle> --keep
```

!!! warning
    A replay needs the binding formats, which neither the point nor its preservation holds. Keep the current
    declarations with your recovery material, and renew them when they change:
    `kubectl get clusterbindingformats,clusterbackupprocedures,clusterbackupruntimes -o json > declarations.json`.

The age reader checks that a preserved copy is whole and locked, not that it decrypts. Prove that from time to time,
with the escrowed key piped in from its escrow; `--verify-only` writes no plaintext:

```shell
<print the escrowed key of the zone> | yoink --offline restore <namespace>/<data set> --preserved <uid> \
  --bucket <region>/<bucket> --region-endpoint <region>=<base URL> --identity /dev/stdin --verify-only
```

## Preserve through the console or an AI client

Where the console's actions are on ([run the console](run-the-console.md#turn-on-the-actions)), you can preserve
without the program. The console shows the plan first and sends nothing until you confirm it
([plan first, then confirm](../reference/web-status-and-api.md#plan-first-then-confirm)).

- On the data set's page, choose **Preserve a point**, read the plan, give your reason and send the form.
- An AI client that acts for you calls `plan_preserve`, shows you the plan, and calls `preserve` once you agree.

## Declare a preservation class

A platform admin declares the classes on a plan, each with a site and a store class of that site:

```yaml
storageCatalog:
  sites:
    - name: <site>
      # ...
      stores:
        - {class: preserved, days: 3650, bucket: <preservation bucket>}
  plans:
    <plan>:
      # ...
      preservation:
        - {name: <class>, siteRef: <site>, storeClass: preserved}
```

The class's store must lock longer than the tier keeps any copy, and no copy, record or objects store may use its
bucket. Before you declare a class:

1. Create the bucket with a default lock in compliance mode of the class's days, and a lifecycle rule that removes
   what is no longer locked.
2. Grant the copier's and the reader's keys of that site their actions for preservation buckets
   ([storage permissions](../reference/storage-permissions.md)). Do this before you declare the class: a copy the
   reader may not read raises `YoinkPreservationNotMeasured`.
3. Make sure that what a restore needs lasts as long as the class's days
   ([hosting contract](../hosting-contract.md#preservation-classes)).
4. To limit how many preservations a namespace makes, set a `ResourceQuota` on
   `count/preservations.backup.yoink-backup.org`.

The chart installs the kind `Preservation`, its admission policies and its roles only where a plan declares a class.

### Remove the last class

When no plan declares a class any more, the chart renders none of these, and the copier looks at no `Preservation`.
An unfinished one stays as it is until a class of its name is declared again. What a preservation wrote stays locked in
its bucket either way, and [restores without the cluster](#restore-a-preserved-point). What happens to the
`Preservation` objects depends on `crds.keep`:

| `crds.keep` | The CRD and the `Preservation` objects |
| --- | --- |
| `true` (default) | Stay. Helm keeps the CRD, and with the default `crds.annotations` Argo CD does not prune it |
| `false` | A `helm upgrade` removes the CRD, which **deletes every `Preservation` object** |

!!! warning
    A deployment tool that prunes what the chart no longer renders, without honouring these annotations, deletes the
    CRD and with it the objects.
