# Set storage quotas

This guide describes how to limit what a cluster, a namespace or a data set stores, and what to do when a quota is
exceeded. Set a quota when a scope must not store more than a limit; without one a scope is unlimited
([concepts](../concepts.md#storage-quotas)). [Storage quotas](../reference/storage-quotas.md) has the rules: what a
quota counts, which one binds, and its states.

## Before you start

- As a platform admin, you may change the chart's values or create `BackupQuota` objects, which are cluster-scoped.
- As an app operator, you may patch the DataSets of your namespace.

## Set a quota

1. As a platform admin, declare the cluster's and the namespaces' quotas in the chart's values (`storageQuotas`) or
   as `BackupQuota` objects:

    ```yaml
    storageQuotas:
      - {name: cluster, scope: Cluster, storedBytes: 2Ti}                 # every data set together
      - {name: per-namespace, scope: Namespace, storedBytes: 200Gi}       # each namespace on its own
      - {name: <namespace>, scope: Namespace, namespaces: [<namespace>], storedBytes: 50Gi, enforcement: Refuse}
    ```

2. As an app operator, narrow one data set within its namespace's quota:

    ```shell
    kubectl -n <namespace> patch dataset <data set> --type merge -p '{"spec":{"quota":{"storedBytes":"20Gi"}}}'
    ```

3. Check the result:

    | To see | Read |
    | --- | --- |
    | Each quota's state | `kubectl get backupquotas` |
    | What a data set stores, the quotas that apply to it and which one binds | The DataSet's `status.storage` |
    | What a scope will hold once its retention is full, to size a quota | `yoink_quota_projected_bytes`, or the quota's `status.scopes[].projectedBytes` |

!!! warning
    Keep `enforcement: Warn` unless running out of storage is worse than missing backups. `Refuse` stops new recovery
    points of every data set in the quota's scope while the quota is exceeded, and since locked points cannot be removed
    early, the scope gets below its limit again only when you raise the quota or points expire.

## Handle an exceeded quota

1. Find what grew: `yoink_stored_bytes` per data set, site and repository, or the console's sizes.

2. Raise the quota, or lower what the scope keeps from now on (a tier with a shorter retention or a longer interval).
   Stored points stay until their locks end.

3. If the quota refuses captures and backups must go on meanwhile, set its `enforcement` to `Warn`.

## If it fails

| What you see | Cause | What to do |
| --- | --- | --- |
| A run fails with `StorageQuotaExceeded`, and the quota's state is **Backups refused** | A storage quota with `enforcement: Refuse` is exceeded | Follow [Handle an exceeded quota](#handle-an-exceeded-quota) |

## Related

- [Storage quotas](../reference/storage-quotas.md): the rules, the metrics and the permissions.
- [Alerts](../reference/alerts.md#storage-quotas): the chart's alerts on quotas.
- [Monitor backups and restore tests](monitor.md)
