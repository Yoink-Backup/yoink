# Install Yoink!

This guide describes how to install Yoink! on one cluster from a snapshot build and how to get the matching `yoink`
program onto your workstation. You follow it once per cluster, as a platform admin, when the hosting meets the
[hosting contract](../hosting-contract.md). To move an installed cluster to a newer build, follow
[Upgrade Yoink!](upgrade.md) instead.

## Before you start

- The hosting provides what the [hosting contract](../hosting-contract.md) lists: the buckets, the keys as Secrets,
  the escrow recipients, the network isolation and the certificates.
- You may install a Helm release with cluster-scoped objects (CRDs, namespaces, admission policies) on the cluster.
- Your workstation has `helm`, `kubectl` and `gh`.
- You know the short commit of the snapshot build of `main` that you install. Its chart has the version
  `0.0.0-main.g<short commit>` ([releasing](../releasing.md)).

## Steps

1. Get the workstation program. It is the image's binary, and only the pipeline builds it
   ([releasing](../releasing.md)). Copy `/yoink` out of the image of the snapshot you install, check the copy,
   then put it on your `PATH`:

    ```shell
    gh attestation verify ./yoink --owner Yoink-Backup
    ./yoink version
    ```

    `gh` confirms the attestation. `yoink version` prints the program's version, the system it was built for and the
    newest backup format it reads, and makes no network call.

2. Write your values file. The values name your stores, sites, tiers and keys, the network isolation provider and the
   images; `deploy/charts/yoink/values.yaml` describes every key.

3. If the platform's workloads must run with a PriorityClass, set `workloadPriorityClassName` to an existing one. The
   chart passes it to the coordinator as `--workload-priority-class-name`. The class applies to backup steps, restore
   steps and target Pods, restore tests, external-point Jobs, recovery bundles, and the copier and enrollment CronJobs,
   from the next workload created. With an empty value the workloads get the cluster's defaults.

4. Render the chart with your values and check the render against the build's binary:

    ```shell
    helm template yoink oci://ghcr.io/yoink-backup/charts/yoink --version 0.0.0-main.g<short commit> --values <your-values.yaml> > rendered.yaml
    yoink check-deployment --image ghcr.io/yoink-backup/yoink@sha256:<digest> rendered.yaml
    ```

    The command exits with 0 when the build accepts the render. It fails on:

    - a container whose command, flags or mounted files the build does not accept;
    - a policy or procedure of external points with a step the coordinator would refuse;
    - a rendered CRD whose schema lacks a field of the build's own CRDs, which the API server would prune from what
      the build writes.

5. If you apply the CRDs outside the release (`crds.install: false`), apply the `crds.yaml` of the same build before
   you install the chart ([the CRDs](../reference/crds.md)):

    ```shell
    kubectl apply --server-side -f crds.yaml
    ```

    With `crds.install: true`, the default, the chart installs the CRDs with the release, and you skip this step.

6. Install the chart, pinned by version:

    ```shell
    helm upgrade --install yoink oci://ghcr.io/yoink-backup/charts/yoink --version 0.0.0-main.g<short commit> \
      --namespace yoink-system --create-namespace --values <your-values.yaml>
    ```

    `helm` reports the release `yoink` as deployed.

7. Check that the workstation program reaches the cluster as you:

    ```shell
    yoink status --cluster <cluster>
    ```

    The command prints a JSON inventory of the cluster's DataSets and retained Restores.
    [The kubeconfig the program reads](#the-kubeconfig-the-program-reads) says which file and context the program
    uses for `<cluster>`.

8. Exclude the step and target containers from your log shipper.

!!! warning
    The step and target containers' output may quote data. The platform keeps each step's error output itself, as a
    `StepLog` ([troubleshoot](troubleshoot.md#find-the-logs)).

## The kubeconfig the program reads

Commands that act on a cluster use your own kubeconfig, so the cluster's RBAC decides what you may do and its audit
log names you. The program reads the first of these files that applies:

1. `--kubeconfig <file>`.
2. `$YOINK_KUBE_DIR/<cluster>.yaml`, if that file exists.
3. `$KUBECONFIG` or `~/.kube/config`.

The program uses the context that `--context` names. Without `--context` it uses the current context of file 1 or 2;
in file 3, the context that `$YOINK_KUBE_CONTEXT` names, with `{cluster}` replaced by the cluster's name, or else the
context `<cluster>`.

## If it fails

| What you see | Cause | What to do |
| --- | --- | --- |
| `yoink check-deployment` fails | The render does not fit the build (step 4 lists what the command checks) | Correct your values and render again |
| The coordinator refuses to start | A kind or a served version it needs is missing ([the CRDs](../reference/crds.md#what-the-coordinator-checks-at-start)) | Apply the build's CRDs (step 5) |
| A `yoink` command reaches the wrong cluster or none | The program read another kubeconfig file or context than you meant | Name them with `--kubeconfig` and `--context` |

## Related

- [Hosting contract](../hosting-contract.md): what the hosting must provide, and the [order](../hosting-contract.md#install-order) in which the chart's objects are applied.
- [Enroll data](enroll-data.md): the next task after an installation.
- [Monitor backups and restore tests](monitor.md): the chart's metrics and alerts, which are off by default.
- [Commands](../reference/commands.md): every command of `yoink`. `yoink permissions` prints the roles each
  component of the build needs; each image carries the same roles at `/permissions.yaml`.
