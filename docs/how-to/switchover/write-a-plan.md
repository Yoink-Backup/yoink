# Write a switchover plan

This guide shows how to write the `SwitchoverPlan` of one switchover, from a complete example that you change. You
write a plan once per pair of source and target, before the first [review](review-a-plan.md).

## Before you start

- You know the mode the switchover takes, `fresh` or `adopt` ([The two modes](../../switchover.md#the-two-modes)).
- You have the chart rendered with your values (`helm template`), which holds the shipped
  [switchover recipes'](../../../procedures/switchover/README.md) actions, runtimes and binding formats.
- You know where the source's points lie: each site's buckets and endpoint.
- You know the data sets to move, and the data set of the source's cluster state.

## Write the plan

1. Copy [the complete plan](#a-complete-plan) below into a file of your own, and set `mode`, the source's and the
   target's cluster names and the `repositories`. In `fresh` mode, give the target a cluster name of its own and no
   `freeze` steps; in `adopt` mode, give the target the source's cluster name.
2. Declare each binding the steps need in `bindings`, with the format of its keys. For a binding that a step of the
   plan writes, such as the target's API binding, name the step's output as `from`. Give every step that needs the
   source `when: sourceReachable`: the run asks for a binding only when a step uses it, so the plan then runs when
   the source is gone. `required: false` only shows the binding as optional in the review.
3. Name the object restore in `objects`: the data set, the procedure's parameters that receive the plan's settings,
   and the procedure's classifying action
   ([The `objects` settings](../../reference/switchover-plans.md#the-objects-settings)).
4. List the policy documents in `objects.policy` in merge order. The first matching class and identity rule decides,
   so list a document whose rules must win before the shipped ones.
5. Map each data set to move in `data.map` ([Restore the data](#restore-the-data)).
6. Fill each phase with its steps ([Step types](../../reference/switchover-plans.md#step-types),
   [Step fields](../../reference/switchover-plans.md#step-fields)). For a tool no recipe covers,
   [write an action](write-an-action.md).
7. Set `confirm: before` on each procedure step that lets restored objects act, such as a wave of the cluster-state
   recipe's `release`.
8. Add a step for each system outside both clusters that refers to the source and that you know: allow lists, a
   peer's VPN, monitoring ([Limits](../../switchover.md#limits)).
9. If the plan is `fresh` and its data sets' target namespaces run writers, add the steps of
   [Hold a fresh target's writers](hold-writers.md).
10. If names move to the target, add the steps of [Move names between clusters](#move-names-between-clusters).
11. Write the declarations no recipe ships into a second file
    ([What the complete plan needs of your hosting](#what-the-complete-plan-needs-of-your-hosting)).
12. [Review the plan](review-a-plan.md). The plan is ready when the review names no problem.

## An example to start from

### A complete plan

A run of this `fresh` plan restores into a second cluster from the first cluster's points while the first keeps
running, checks the second cluster, and moves no traffic. The plan uses most fields a plan has. It is valid with the
recipes the chart ships ([`kubernetes-api`](../../../procedures/kubernetes-api/README.md),
[`switchover-kubernetes`](../../../procedures/switchover/kubernetes/README.md) and
[`switchover-crossplane`](../../../procedures/switchover/crossplane/README.md)) and the five declarations of
[your hosting](#what-the-complete-plan-needs-of-your-hosting) below; a test validates it against both.

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverPlan
metadata:
  name: <source>-to-<target>
spec:
  mode: fresh                          # or adopt
  source:
    cluster: <source>                  # the cluster name its points were taken under
    apiBinding: sourceApi
  target:
    cluster: <target>
    apiBinding: targetApi
  # where the points lie, one entry per site; the run reads them from your workstation
  repositories:
    - {site: <site-a>, bucket: <region-a>/<points bucket>, objectBucket: <region-a>/<objects bucket>, endpoint: https://s3.<region-a>.example.com}
    - {site: <site-b>, bucket: <region-b>/<points bucket>, objectBucket: <region-b>/<objects bucket>, endpoint: https://s3.<region-b>.example.com}
  bindings:
    - {name: sourceApi, formatRef: kubernetes-api, required: false}   # the run goes on when the source is gone
    - {name: targetApi, formatRef: kubernetes-api, from: {phase: provision, step: kubeconfig, output: api}}
    - {name: repositoryReader, formatRef: s3-key}
    - {name: restoreMaster, formatRef: restore-master}
    - {name: cloud, formatRef: cloud-credentials}
  objects:
    # the data set whose points the object restore takes; here the cluster-state recipe's procedure
    dataSet: <namespace>/<cluster-state data set>
    # the procedure's parameters that receive the settings below and the run's mode and ID
    parameters: {policy: policy, mode: mode, unmatched: unmatched, run: run}
    # the procedure's extra action that classifies a point under the policy, and the report it writes to /work
    check: {action: classify, report: classify.json}
    policy:                            # in merge order; the first matching rule decides
      - /procedure/policy-base.json
      - /procedure/policy-kubernetes.json
      - policy-hosting.yaml            # a file beside the plan
    unmatched: fail
  data:
    via: cluster                       # restore in the target cluster, as its own Restores
    namespace: yoink
    defaults: {point: latest}          # latest, final or a point's ID
    map:
      - {from: shop/orders, to: shop/orders}
      - {from: shop/images, to: shop/images}
  phases:
    provision:
      steps:
        - name: kubeconfig
          type: action
          actionRef: cluster-kubeconfig
          with: {cluster: <target>}
          bind: {cloud: cloud}
          network: default
        - name: stores-ready
          type: action
          actionRef: crossplane-await-ready
          with: {categories: [composite], timeout: 30m}
          bind: {api: targetApi}
          network: default
          timeout: 45m                 # the step's own deadline
    restore:
      steps:
        - name: final-backup
          type: backup
          when: sourceReachable        # only while the source answers
          dataSets: [shop/orders]
          final: true
        - name: objects
          type: procedure
          dataSet: cluster-state/cluster-state
          point: latest
          action: restore
          bind: {targetWriter: targetApi}
        - name: data
          type: data
          select: [shop/orders, shop/images]   # pairs of spec.data.map; all by default
          bind: {reader: repositoryReader, master: restoreMaster}
    precheck:
      steps:
        - name: no-shared-external-names
          type: procedure
          dataSet: cluster-state/cluster-state
          action: compare
          set: {expect: [--expect, disjoint]}
          bind: {targetWriter: targetApi}
        - name: source-gone
          type: confirm
          when: sourceUnreachable      # only when the source does not answer
          message: The source does not answer. Confirm that it is lost before the target takes over.
    activate:
      steps:
        - name: nothing-to-switch
          type: confirm
          message: This run moves no traffic. Confirm to go on to the checks.
    verify:
      steps:
        - name: shop-answers
          type: action
          actionRef: smoke-http
          where: target                # as a Pod in the target cluster
          namespace: yoink-switchover
          with: {url: https://shop.<target>.example.com/healthz, status: ["200"]}
          onFailure: continue          # record the failure and go on
    discard:
      steps:
        - name: remove-target
          type: confirm
          message: Delete the target cluster, then confirm.
```

[SwitchoverPlan](../../resources/switchoverplan.v1alpha2.md) lists every field.

### What the complete plan needs of your hosting

No recipe declares how your cloud issues a cluster's credentials or what format your keys have, so the plan names
five declarations of your own: the action that writes the target's API binding, that action's runtime, and the formats
of the three bindings no shipped action reads. Give them to the run in a `--plan` file:

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBindingFormat
metadata:
  name: s3-key
spec:
  description: An object store's access key, as the run's data restore reads it.
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBindingFormat
metadata:
  name: restore-master
spec:
  description: The source cluster's restore master key.
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBindingFormat
metadata:
  name: cloud-credentials
spec:
  description: Your cloud's credentials, as files your cloud's CLI reads.
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupRuntime
metadata:
  name: cloud-cli
spec:
  image:
    platform: linux/amd64
    digest: sha256:<digest of your cloud's CLI image>
    sources:
      - registry: <registry>/<your cloud's CLI image>
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata:
  name: cluster-kubeconfig
spec:
  description: Writes the named cluster's API binding (server, token and ca.crt) from the cloud's credentials.
  runtimeRef: {kind: ClusterBackupRuntime, name: cloud-cli}
  parameters:
    cluster: {type: string}
  bindings:
    cloud: {formatRef: cloud-credentials}
  run:
    exec: [<your cloud's CLI>, <write the credentials of>, $(parameters.cluster), <to>, /work/out/api]
  outputs:
    - {name: api, path: /work/out/api, binding: true, secret: true}   # becomes the plan's binding targetApi
  idempotent: true
```

`policy-hosting.yaml`, the file beside the plan, holds the rules of your own that must win over the shipped
[policy documents](../../../procedures/cluster-state/README.md#policy-documents):

```yaml
format: cluster-state-policy/v1
classes:
  - name: identity
    match:
      - {namespace: kube-system, resource: core/secrets, name: "mesh-*"}
fresh:
  restore: [carried]
  transforms:
    - match: {class: carried}
      dropAnnotations: [argocd.argoproj.io/tracking-id, kubectl.kubernetes.io/last-applied-configuration]
```

## Restore the data

A `data` step restores each pair of `data.map` that it selects, all by default, into the target's store
([Data steps](../../reference/switchover-plans.md#data-steps)).

1. Set `data.namespace` to the target's platform namespace, and map each data set:

    ```yaml
      data:
        via: cluster
        namespace: <platform namespace>   # the target's platform namespace, whose broker serves imports
        defaults: {point: latest}         # latest, final, a run's ID or a point's ID
        map:
          - {from: <namespace>/<data set>, to: <namespace>/<data set>}
      phases:
        restore:
          steps:
            - name: data
              type: data
              bind: {reader: <repository reader binding>, master: <restore master binding>}
    ```

2. Issue the credential of the `reader` binding so that it permits reading the source's repositories only, and only
   for the switchover's duration: the target holds the credential while the step runs. The `reader` binding serves
   the import in the target cluster, so the object store's policy may admit that credential from the target's egress
   addresses alone.
3. To shrink what a `fresh` switchover loses, put a `backup` step right before the `data` step. To lose nothing, stop
   the writes through the apps' owner first and give the `backup` step `final: true`; the data step then takes
   `point: final` ([Limits](../../switchover.md#limits)).

## Move names between clusters

In `fresh` mode both clusters run at once, so a name that moves needs one owner at every moment.

1. Let each cluster publish only names that carry its own label (`app.cluster-a.example.com`), each with its own DNS
   registry owner.
2. Make every name that moves an alias that your infrastructure code owns and points at one cluster's name.
3. Issue the certificates for each alias in both clusters before the switch.
4. Switch with one reviewed change: `git-commit-and-wait`, or `dns-alias` where the zone takes signed updates. The
   action's undo reverts the change.

Where your DNS provider has weighted records, a weighted record set per cluster shifts traffic gradually instead.

!!! warning
    Do not hand a record over between two DNS controllers or migrate a registry owner in a shared zone: the records
    disappear or alternate during the handover.

## If it fails

The review names each problem of a plan and what causes it: see [Review a plan](review-a-plan.md#if-it-fails).

## Related

- [How a switchover works](../../switchover.md)
- [Switchover plans and runs](../../reference/switchover-plans.md)
- [Switchover actions](../../../procedures/switchover/README.md), the shipped recipes
