# Hold a fresh target's writers

This guide shows how to keep the apps of a `fresh` target from writing into their stores before the switchover's data
step restores into them, and how to release them afterwards. Do this for every `fresh` plan whose data map names
namespaces in which the target's own apps start with the cluster.
[Why a fresh target's writers are held](../../switchover.md#why-a-fresh-targets-writers-are-held) explains the design.

## Before you start

- You can change the target cluster's chart values through the tool that applies them.
- You know the target namespaces of the plan's data map.
- For each data set whose store's servers run in a held namespace, such as a database server or a repository server,
  you know the workloads that run them.

## Hold the namespaces

1. Set the target cluster's chart value `switchover.holdNamespaces` to the data map's target namespaces:

    ```yaml
    switchover:
      holdNamespaces: [<namespace>, <namespace>]
    ```

    The chart then renders the admission policy `yoink-restore-hold`, its binding and its parameter object. In the
    held namespaces, the cluster refuses every workload that Yoink! does not create
    ([The restore hold](../../reference/switchover-plans.md#the-restore-hold)).

2. If a store's own servers run in a held namespace, declare those workloads on the data set, label them, and list
   them in the hold:

    ```yaml
    # the DataSet in the target
    spec:
      storeServers:
        - {kind: StatefulSet, name: <store server>}
    ---
    # the workload's pod template, which every chart lets you label
    spec:
      template:
        metadata:
          labels: {yoink-backup.org/store-server: <data set>}
    ---
    # the target cluster's chart values
    switchover:
      holdNamespaces: [<namespace>]
      holdStoreServers: [<namespace>/<data set>/StatefulSet/<store server>]
    ```

    Render `holdStoreServers` from the same declaration as the data sets' `storeServers`, so that the two never
    differ.

3. If a store server writes into another pair's store, such as a web service that writes to the database it stores
   its data in, have its pair come after that pair in the plan's data map, and keep its data set waiting in the hold:

    ```yaml
    # the plan's data map
    spec:
      data:
        map:
          - {from: <namespace>/<database data set>, to: <namespace>/<database data set>}
          - {from: <namespace>/<data set>, to: <namespace>/<data set>, after: [<namespace>/<database data set>]}
    ---
    # the target cluster's chart values
    switchover:
      holdWaitingDataSets: [<namespace>/<data set>]
    ```

    The server's Pods then start only once the data step restored the pairs before it
    ([The order of the pairs](../../reference/switchover-plans.md#the-order-of-the-pairs)).

4. If your hosting runs a chart of its own, apply the static policy file
   `deploy/charts/yoink/files/policies/restore-hold.yaml` unchanged, and render the binding and the parameter object
   yourself:

    ```yaml
    apiVersion: admissionregistration.k8s.io/v1
    kind: ValidatingAdmissionPolicyBinding
    metadata:
      name: yoink-restore-hold
    spec:
      policyName: yoink-restore-hold
      paramRef: {name: yoink-restore-hold, namespace: <platform namespace>, parameterNotFoundAction: Allow}
      validationActions: [Deny]
    ---
    apiVersion: v1
    kind: ConfigMap
    metadata:
      name: yoink-restore-hold
      namespace: <platform namespace>
    data:
      # comma-separated lists
      namespaces: <namespace>,<namespace>
      workloadWriters: system:serviceaccount:<platform namespace>:yoink-coordinator,system:serviceaccount:kube-system:job-controller,system:serviceaccount:kube-system:generic-garbage-collector
      podAccounts: yoink-step,yoink-prepare,yoink-seal,yoink-fetch,yoink-target
      # <namespace>/<data set>/<kind>/<name> of each store server, as holdStoreServers lists them; may be empty
      storeServers: <namespace>/<data set>/StatefulSet/<store server>
      # <namespace>/<data set> of each waiting data set, as holdWaitingDataSets lists them; may be empty
      waitingDataSets: <namespace>/<data set>
    ```

## Hold, restore, release

The release is a change of the target's chart values, so it goes through the tool that applies them.

1. With Argo CD, add these steps to the plan:

    ```yaml
      phases:
        provision:
          steps:
            # every Application but the held ones: those fail their sync on the refused workloads
            - name: target-synced
              type: action
              actionRef: argo-await-synced
              with: {exceptNamespaces: [<namespace>, <namespace>]}
              bind: {api: targetApi}
        restore:
          steps:
            - {name: data, type: data, bind: {reader: <reader binding>, master: <master binding>}}
            # the release: the cleared hold, for a person to review and merge, applied by the cluster's own app
            - name: release
              type: action
              actionRef: git-commit-and-wait
              with:
                path: clusters/<target>/yoink-values.yaml
                template: "switchover:\n  holdNamespaces: []\n"
                reviewBranch: switchover/<run>-release
                reviewRequest: gitlab    # or github: opens the request to merge, labelled for your review flow
                reviewLabels: [<label>]
                waitResource: argoproj.io/applications
                waitNamespace: argocd
                waitName: <the target's Yoink! app>
                timeout: 24h             # a person reviews and merges the release
              bind: {repository: <git binding>, api: targetApi}
            # the held Applications, synced again however long the hold lasted
            - name: held-synced
              type: action
              actionRef: argo-sync
              with: {namespaces: [<namespace>, <namespace>]}
              bind: {api: targetApi}
        precheck:
          steps:
            # every Application synced already: a drift the restore caused fails at once instead of being waited for
            - {name: all-synced, type: action, actionRef: argo-await-synced, with: {failOn: [pendingPrune, outOfSync]}, bind: {api: targetApi}}
    ```

    The release needs `argo-sync`: Argo CD does not sync a held Application again by itself once the hold is gone
    ([why, and what `argo-sync`
    requests](../../../procedures/switchover/argo-cd/README.md#releasing-held-applications)).

2. With Flux, use the [Flux actions](../../../procedures/switchover/flux/README.md) in the same steps:

    | Step | With Flux |
    | --- | --- |
    | The release | `git-commit-and-wait` waits for the Kustomization that applies the values: `waitResource: kustomize.toolkit.fluxcd.io/kustomizations`, `revisionField: status.lastAppliedRevision` |
    | `argo-await-synced`, `argo-sync` | `flux-await-ready` with the held namespaces' Kustomizations |

    Flux needs no sync request: its controller applies a Kustomization again at its `retryInterval` (its `interval`
    when unset) after a failed apply, whether or not the revision changed.

3. With another tool that applies the cluster's configuration, [write an action](write-an-action.md) of your own that
   waits for that tool.
4. After the run's release step, check that `switchover.holdNamespaces` is empty again in the target's values. With
   an empty list, the normal setting, the chart renders none of the three objects, and the cluster admits every
   workload again.

## If it fails

| What you see | Cause | Fix |
| --- | --- | --- |
| The data step's Restore refuses, because the target store is not empty | A writer of the namespace ran before the hold, or the namespace is not held | Have the store's owner empty the store, hold the namespace, and resume the run |
| The cluster refuses a workload and names the hold | The workload's namespace is held | Release the hold as above, or wait for the run's release step |
| The cluster refuses a store server and says which half is missing | The hold lists the server without the label on its pod template, or the template carries the label and the hold does not list it | Add the missing half: the entry of `holdStoreServers`, or the label `yoink-backup.org/store-server: <data set>` |
| The cluster refuses a store server's Pod and says it waits | Its data set is in `holdWaitingDataSets` and the data step has not restored the pairs before it | Wait for the data step; if its pair has no `after`, add it to the data map |
| An Application of a held namespace stays out of sync after the release | Argo CD does not sync a held Application again by itself | Add the `argo-sync` step |
| The policy holds nothing with a chart of your own | The parameter object is missing, or its `namespaces` is empty | Render the ConfigMap `yoink-restore-hold` with the held namespaces |

## Related

- [The restore hold](../../reference/switchover-plans.md#the-restore-hold): what the hold admits and refuses
- [Held namespaces](../../reference/copier-and-age-reader.md#held-namespaces): the scheduler starts no scheduled
  Backup and no restore test there
- [Write a switchover plan](write-a-plan.md)
