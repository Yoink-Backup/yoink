# Upgrade Yoink!

This guide describes how to move an installed cluster to a newer snapshot build: the CRDs, the chart with its image,
and the workstation program. You follow it as a platform admin, one snapshot build at a time.

Upgrades keep every existing point restorable: a newer program reads every older backup format, and the program warns
about a backup in a newer format and goes on.

## Before you start

- Yoink! is installed as the Helm release `yoink` in the namespace `yoink-system` ([install](install.md)).
- You have the values file of that release and the short commit of the next snapshot build.
- You have the new build's workstation program: get and verify it as [Install Yoink!](install.md#steps), step 1,
  describes.

- Check that the old platform and runtime images remain available by digest while runs are active. A coordinator
  with support for `status.stepImage` reuses that image for later jobs of the same run. New runs use the new
  default image unless a change test specifies its own. Only the coordinator may write run status.
- Before rolling back, check that the destination build honors the recorded step image and supports the installed
  CRDs, broker protocol and run records. If it does not, let active runs finish before changing builds.

## Steps

1. Read the changelog entries between the two builds ([releasing](../releasing.md)).

2. Render the new chart with your values and run the new build's `yoink check-deployment` on the render, as
   [Install Yoink!](install.md#steps), step 4, describes. Go on only when the command exits with 0.

3. Apply the new CRDs. With `crds.install` on, `helm upgrade` applies them in the next step. Otherwise apply the new
   build's `crds.yaml` now, before or together with the program:

    ```shell
    kubectl apply --server-side -f crds.yaml
    ```

4. Upgrade the chart:

    ```shell
    helm upgrade --install yoink oci://ghcr.io/yoink-backup/charts/yoink --version 0.0.0-main.g<short commit> \
      --namespace yoink-system --create-namespace --values <your-values.yaml>
    ```

    The chart pins its build's image by digest, so the program and the chart change together.

5. Wait for the rollout to end, then check that the metric `yoink_crd_schema_differs` names no CRD version any more
   and that no new `CRDSchemaDiffers` Event appears on a CRD. While the rollout is halfway, both are normal
   ([the CRDs](../reference/crds.md#what-the-coordinator-checks-at-start)).

6. Replace the workstation program with the new build's.

## If it fails

| What you see | Cause | What to do |
| --- | --- | --- |
| `yoink check-deployment` fails | The render does not fit the new build | Correct your values and render again |
| The coordinator refuses to start | A kind or a served version it needs is missing | Apply the new build's CRDs (step 3) |
| A `CRDSchemaDiffers` Event or `yoink_crd_schema_differs` outlasts the rollout | The CRDs and the program are of different builds | Apply the program's CRDs (step 3) |

## Related

- [The CRDs](../reference/crds.md): the chart's values for them and the API's versions.
- [Releasing](../releasing.md): what a snapshot build publishes and how to verify it.
- [Install Yoink!](install.md)
