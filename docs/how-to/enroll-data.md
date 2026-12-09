# Enroll data

This guide describes how a store gets backed up: a platform admin defines the tiers and the enrollment policies, and
an app operator chooses a tier for a namespace or for one store. You follow it after an installation and whenever a
new kind of store or a new app needs backups.

## Before you start

- Yoink! is installed on the cluster, and the `yoink` program on your workstation reaches the cluster
  ([install](install.md#the-kubeconfig-the-program-reads)).
- As a platform admin, you may create `BackupTier`, `BackupPlan`, `RetentionStrategy` and `BackupEnrollmentPolicy`
  objects, or change the chart's values.
- As an app operator, you may annotate your namespace or your stores.

## Define the tiers and the policies

You do this part as a platform admin.

1. Define the tiers: a `BackupTier` each, with its `BackupPlan` and `RetentionStrategy`.

2. Define a `BackupEnrollmentPolicy` per store kind.

3. Preview what a policy would register, without changing anything:

    ```shell
    yoink preview-enrollment --cluster <cluster> --policy <policy.yaml>
    ```

    The command prints the decision for each subject the policy selects.
    [Enrollment](../reference/enrollment-qualification.md) lists the decisions and what prevents a registration.

## Choose a tier

You do this part as an app operator.

1. Annotate the namespace, to choose the tier of every store of the namespace:

    ```shell
    kubectl annotate namespace <namespace> yoink-backup.org/tier=<tier>
    ```

2. If one store needs another tier, annotate the store. The store's annotation wins over the namespace's:

    ```shell
    kubectl -n <namespace> annotate <kind>/<name> yoink-backup.org/tier=<tier>
    ```

3. Read the DataSet's `status.enrollment`. It says whether the data set is registered and, if not, why:

    ```shell
    kubectl get datasets -n <namespace> -o yaml
    ```

## If it fails

| What you see | Cause | What to do |
| --- | --- | --- |
| `status.enrollment` says `InvalidAnnotation` | The annotation names no tier | Correct the annotation to the name of an existing `BackupTier` |
| Another reason in `status.enrollment` | The policy does not register the store | Look the reason up in [enrollment](../reference/enrollment-qualification.md) |

## Related

- [Enrollment](../reference/enrollment-qualification.md): how a subject gets its tier, and the coverage metrics.
- [Back up and test now](back-up-and-test-now.md): a first backup outside the schedule.
- [Set storage quotas](set-storage-quotas.md)
