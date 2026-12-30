# Monitor backups and restore tests

This guide describes how to watch the runs of a cluster and how to wire the platform's metrics and alerts into your
Prometheus, so that a backup that ages, a copy that is missing and a restore test that fails reach a person. You
follow the first part whenever you look at a run, and the second part once per cluster, as a platform admin.
[Alerts](../reference/alerts.md) lists every alert the chart ships and the metrics behind them.

## Before you start

- The `yoink` program on your workstation reaches the cluster ([install](install.md#the-kubeconfig-the-program-reads)).
- To wire the alerts: you may change the chart's values, and the cluster has a Prometheus. The chart's monitoring
  objects need the Prometheus Operator's CRDs.

## Watch runs

Look where the question is answered:

| Where | What |
| --- | --- |
| `yoink status --cluster <cluster> [--namespace <ns>]` | Inventory of DataSets and retained Restores, as JSON in a pipe or with `--format json` |
| `kubectl get backups,restores -n <namespace>` | Runs with their phase |
| The console (`yoink web`), **Runs** | Every backup, restore test and restore, why it started, its steps and their logs |
| The console, **Data sets** and a data set's page | What each data set, namespace and cluster stores per site and repository, and its storage quotas with the one that binds |
| `kubectl get steplogs -n <namespace>` | Kept step logs, if you may read the namespace's Pod logs |
| The reader's metrics | Age of the newest point per site, copies against the plan, lock findings, restore test results, stored and logical bytes per site and repository |

A failed run names a class of the failure catalog in `reason` (for example `OutOfMemory`, `QuotaExceeded`,
`StorageQuotaExceeded`, `AuthenticationFailed`, `TargetNotIsolated`), which the console explains.
[Troubleshoot](troubleshoot.md) lists causes and fixes.

## Wire the metrics and the alerts

1. Turn on the chart's monitoring objects in your values. Both are off by default:

    ```yaml
    metrics:
      podMonitors: true        # Prometheus Operator PodMonitors for the components' metrics
      prometheusRules: true    # the platform's alerts as PrometheusRules
    ```

    If the cluster lacks the Prometheus Operator's CRDs, leave both off, scrape the Pods and load the rules of the
    chart's `templates/alerts.yaml` your own way ([hosting contract](../hosting-contract.md#monitoring)).
    A scrape configuration of your own must set `honor_labels: true` (`honorLabels` in a PodMonitor). Otherwise the
    label `namespace` of a series, the namespace of what it measures, becomes `exported_namespace`, and the alerts name
    the platform's namespace.

2. If the isolation provider (`networkPolicy.provider`) is `cilium` or `kubernetes`, set
   `networkPolicy.metricsNamespace` to the namespace of the Prometheus that scrapes the broker's `/metrics`. The `admin`
   provider needs none.

3. Apply the values ([upgrade](upgrade.md), step 4) and check that your Prometheus lists the rule groups whose names
   start with `yoink-` ([alerts](../reference/alerts.md)).

4. Add your own alerts on backups. The chart ships no rule for these three:

    - `yoink_newest_timestamp_seconds` against the tier's interval;
    - `yoink_point_domains` below `yoink_required_domains`;
    - `yoink_object_lock_wrong`.

    A data set without any point has no age series. The chart's alert `YoinkBackupSubjectNotReady` covers a data set
    whose first backup did not run ([alerts](../reference/alerts.md#backups)).

5. If you use [external points](../reference/external-points.md), take the data sets of a policy whose listing fails
   out of your alert on a data set's age for that time, so that a failing listing pages once
   (`YoinkExternalListFailed`) and not once per data set. While a policy's listing fails, the age of its data sets is
   only what the last listing found:

    ```yaml
    # the age alert's expression, with the data sets of a policy whose listing fails taken out
    expr: |
      (time() - max by (dataset, location) (yoink_newest_timestamp_seconds)
        > 2 * max by (dataset, location) (yoink_interval_seconds) + 3600)
      unless on (dataset)
        (yoink_external_dataset_info * on (source) group_left () (yoink_external_list_up == 0))
    ```

    `yoink_external_dataset_info{dataset, location, source}` joins a data set to its policy. To mute with an
    Alertmanager inhibit rule instead, give the age alert the policy as a label with
    `* on (dataset) group_left (source) yoink_external_dataset_info` for these data sets and inhibit it by
    `YoinkExternalListFailed` on equal `source`.

6. Route the alerts on external copies by what they mean. `YoinkExternalCopyPublic` fires during every restore of an
   external point for the minutes the restore's steps take to close the copy: route it as information.
   `YoinkExternalCopyPublicTooLong` is critical: page on it.

7. To hold a tier to its recovery objectives, add alerts on `yoink_restore_seconds` and
   `yoink_restore_data_age_seconds` by `tier` with your own thresholds. Take `select=""` for a recovery point
   objective: restore tests of the oldest or a random point restore old data on purpose. Take `location=""` as well where
   a rule names a site, unless the objective covers a restore from that site. The chart's rules judge the
   restore tests' outcome and arrival, not your recovery objectives.

8. Watch what your object storage holds:

    | Watch | For |
    | --- | --- |
    | `yoink_stored_bytes` per data set, site and repository | What your object storage holds |
    | `yoink_projected_stored_bytes` | What it will hold once the retention is full |

## If it fails

| What you see | Cause | What to do |
| --- | --- | --- |
| `YoinkSizesUnknown` fires | The reader does not run, is not scraped, or follows no plan | Check the reader's Pod and that your Prometheus scrapes it (step 1) |
| An alert fires and you do not know why | Each alert's description names where the cause shows | Look the alert up in [alerts](../reference/alerts.md) |

## Related

- [Alerts](../reference/alerts.md): every alert and the metrics behind it.
- [The copier and the reader](../reference/copier-and-age-reader.md): what the reader's metrics measure.
- [Troubleshoot](troubleshoot.md)
