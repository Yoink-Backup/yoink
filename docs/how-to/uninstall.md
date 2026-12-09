# Uninstall Yoink!

This guide describes how to remove Yoink! from a cluster and what stays behind. Uninstalling removes the program's
workloads and stops every schedule; it deletes no backup.

## Before you start

- You may uninstall the Helm release `yoink` in the namespace `yoink-system`.
- You know what stays behind (below) and who disposes of it.

## Steps

1. Uninstall the release:

    ```shell
    helm uninstall yoink --namespace yoink-system
    ```

2. Decide what happens to what the uninstall leaves:

    - the CRDs (`crds.keep`) and with them every DataSet, Backup, Restore and placement object;
    - the journal namespace (`coordinator.journalNamespace`) with the restore records, and the external points'
      namespace;
    - the Secrets you created (keys, restore master, archive seed) and the escrow key outside the cluster;
    - every bucket and every backup in it.

3. Delete the CRDs only once no object of their kinds is needed.

!!! warning
    Deleting a CRD deletes all its objects.

## What happens to the backups

No key can delete a locked object, so the backups stay restorable with `yoink --offline restore` until their locks
end ([restore without the cluster](restore-without-the-cluster.md)). Your provider's lifecycle rules dispose of them
afterwards.

## Related

- [The CRDs](../reference/crds.md): `crds.keep`.
- [Install Yoink!](install.md)
