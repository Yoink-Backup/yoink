# Cluster switchover

## Overview

A cluster switchover moves a cluster's state and data from a source cluster to a target cluster. It runs outside both
clusters, on a workstation, with the identity and credentials of the person who starts it: `yoink --offline
switchover`. Its steps run in upstream images by digest, as a replay's do, and are declared in custom resources, so
the program knows no tool it drives.

There are two modes:

- **`fresh`**: the target is a cluster of its own, built by its own configuration management from its own
  definition, with new external resources. The switchover restores only the data and the few objects nothing else
  makes. The source is untouched, and both run in parallel.
- **`adopt`**: the target becomes the source. Its objects come from the source's cluster-state point, paused and
  held; the source is frozen; the target then takes over the surviving external resources by their names.

The hard requirement is that a switchover never fights configuration management: it writes no object a manager
declares or a controller derives in `fresh` mode, restores before any manager runs in `adopt` mode, and never lets
two controllers act on one external resource. The cluster-state procedure's [policy
documents](../procedures/cluster-state/README.md#policy-documents) say what each object is; its `freeze`, `release`,
`compare` and `reconcile` actions do the work on the clusters.

## Resources

All are cluster-scoped, in `backup.yoink-backup.org/v1alpha2`. The program reads them from files (a rendered chart,
`kubectl get -o yaml`, a directory of manifests); applying them to a cluster only validates them.

| Kind | What it is |
| --- | --- |
| `SwitchoverPlan` | One switchover: mode, source, target, repositories, bindings, object policy, data mapping and the steps of each phase |
| `SwitchoverAction` | One reusable step: a runtime, a command, its parameters, the bindings it needs, its outputs, and optionally `check` and `undo` |
| `Switchover` | The record of one run, which the run writes into its target when it ends: its phases and steps, who confirmed what, its outcome |

The chart's [switchover recipes](../procedures/switchover/README.md) declare actions for Kubernetes, Argo CD, Flux,
crossplane.io, Git, OpenTofu and DNS as a starting point; a hosting's own actions are written the same way, and the
program knows none of them.

A plan's phases are `provision`, `restore`, `precheck`, `freeze` (adopt only), `activate` and `verify`, which a run
takes in order, and `retire`, `rollback` and `discard` (fresh only), which are commands of their own. A step is one of five types:

| Type | What runs |
| --- | --- |
| `action` | A `SwitchoverAction` in its runtime, with the step's parameters (`with`) and bindings (`bind`) |
| `procedure` | An action of a point's frozen procedure (`restore`, `verify` or an extra action such as `compare`), with parameters set for the step (`set`, each a list of arguments as the procedure declares it) |
| `data` | A restore of each mapped data set's point into the target's store |
| `backup` | Backups on request in the source, awaited until they are sealed and copied |
| `confirm` | Stops until a person confirms |

A plan's `objects.policy` lists the object restore's policy documents in order: a path inside the procedure's runtime
(beginning with `/`, such as `/procedure/policy-argo-cd.json`), a file beside the plan, or a document inline. The
plan's order is the merge order, whatever kind each entry is, and the first matching class and identity rule decides,
so list a document whose rules must win before the shipped ones. The run hands a file beside the plan or an inline
document to the step as a file of its `/work` (`/work/policies/<n>.json`, n its place in the list), so a point that
froze an older procedure merges them in the plan's order too.

### A complete plan

This `fresh` plan restores a second cluster from the first one's points while the first keeps running, checks it,
and moves no traffic. It shows every field a plan has; the actions it names are those of
[`procedures/switchover`](../procedures/switchover/README.md) or a hosting's own.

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
          message: A drill moves no traffic. Confirm to go on to the checks.
    verify:
      steps:
        - name: shop-answers
          type: action
          actionRef: smoke-http
          where: target                # as a Pod in the target cluster
          namespace: yoink-switchover
          with: {url: https://shop.<target>.example.com/healthz, expectStatus: 200}
          bind: {api: targetApi}
          onFailure: continue          # record the failure and go on
    discard:
      steps:
        - name: remove-target
          type: confirm
          message: Delete the target cluster, then confirm.
```

`required: false` shows a binding as optional in the review, such as the source's API when the source may be lost;
the run asks for a binding only when a step uses it, so the steps that need the source carry `when: sourceReachable`. `onFailure: continue` records a failed step and goes on
(default `stop`). `timeout` bounds an action step (default one hour). A `data` step's `select` names the pairs of
`spec.data.map` it restores, by source data set.

## Review a plan

`switchover plan` changes nothing. It checks the plan against its actions, runtimes and binding formats and prints the
review document: every step with what it runs and its undo, every confirmation point, the bindings to give with
`--bind`, and every problem that keeps the plan from running.

```shell
yoink --offline switchover plan --plan <plan>.yaml --plan <actions>.yaml [--json]
```

It exits 1 when the plan cannot run, naming each problem: an action, runtime or binding format the files do not
declare, a step that binds too little or a binding of another format, a parameter the action lacks or of the wrong
type, a value the parameter's `enum` does not take (for a list, each item), a binding used before the step that
provides it, or a mode's rule broken (a `fresh` target takes a name of its own and freezes nothing; an `adopt` target
takes the source's).

An action that waits on a condition names the parameters of the resource and the condition in its `waits` (as
`wait-condition` does), and the review refuses a condition the resource's kind never sets. It knows a kind from a
`CustomResourceDefinition` among the `--plan` files, else from the platform's own CRDs: a CRD whose annotation
`backup.yoink-backup.org/condition-types` lists the condition types its controllers set (the platform's CRDs carry
it) takes only those, and a CRD whose status has no `conditions` takes none. Add the annotation to your own tools'
CRDs and give them with `--plan` to have their waits checked too; a kind the review does not know is not checked. A
DataSet sets no `Ready` condition: wait on `status.enrollment.state=Registered` with `field` instead, and on a
Backup's `status.phase`.

## Run a switchover

`switchover run` takes the plan's phases in order, up to `--until` (`verify` by default), in a private directory on an
encrypted disk that you name with `--in`:

```shell
yoink --offline switchover run --plan <plan>.yaml --plan <actions>.yaml --in <private dir> \
  --bind <binding>=<directory of key files>... [--until precheck]
```

`run`, `rollback`, `retire` and `discard` take the same options:

| Option | What it does |
| --- | --- |
| `--plan <file>` | A file of the plan, its actions, runtimes and binding formats (repeatable) |
| `--in <dir>` | The run's private directory on an encrypted disk: empty for a new run, the run's to resume |
| `--until <phase>` | The last phase `run` takes (default `verify`) |
| `--bind <binding>=<dir>` | A binding's directory of key files (repeatable) |
| `--confirm <phase>.<step>=<phrase>` | A confirmation given ahead, for a run another tool drives (repeatable) |
| `--resolve <phase>.<step>=done\|redo` | Whether an interrupted step that cannot tell took effect |
| `--bundle <OCI layout>` | A recovery bundle's OCI layout, tried for the steps' images before any registry (repeatable, in order) |
| `--engine podman\|docker` | The container engine; by default podman, else docker, on the `PATH` |
| `--worker <file>` | The Linux `yoink` the procedure steps run; by default this program, on Linux |
| `--catalog <file>` | The current declarations (JSON or YAML): the procedures' extra actions and replacements |
| `--identity <file>` | The escrowed key the points are fetched with; asked for without it |
| `--point <namespace>/<data set>=<point>.tar` | A point restored before (`--offline restore`), taken instead of fetching it (repeatable) |
| `--lease-namespace <ns>` | The namespace of the run's Leases (default `kube-system`); `""` takes none |
| `--accept-plan-change` | Take a plan that changed in steps the run has not done (see below) |

- **Action steps** run in their runtime's image as the platform runs a step: a read-only root, every capability
  dropped but the runtime's, the runtime's files read-only at their mount path, the step's work directory at `/work`
  (its outputs in `/work/out`, its record for the undo in `/work/record.json`), a private `/tmp`, and each binding's
  keys at `/bindings/<name>` with its format's environment variables. A step reaches no network unless it names one
  (`network: default` or an engine network).
- **Outputs**: a plain output goes into the journal; a binding output becomes the plan binding that names it as `from`;
  a secret output stays in the program's memory only and is removed from the disk.
- **Journal**: `switchover.json` in `--in` records every step, attempt, exit code, output and confirmation. Each step's
  output goes to `logs/<phase>-<nn>-<step>.log` (`<nn>` its place in the phase, from `01`), its action's `check` and
  `undo` to the same name ending in `-check.log` and `-undo.log`.
- **Resume**: run again with the same `--in`. Ctrl-C or SIGTERM stops a run as `Interrupted`, not `Failed`: the
  step it stopped in, its phase and the run say so, and a confirmation it waited for is asked again. A finished step
  never runs again. A step the program was interrupted in runs its action's `check` (exit 0: done); without one it
  runs again if the action is `idempotent`, and otherwise the run stops until you say what happened with
  `--resolve <phase>.<step>=done` or `=redo`. Bindings that came from a secret output are gone with the program: give
  them again with `--bind`.
- **One plan per run**: the journal pins the plan's digest, which covers what the run executes: the plan, the actions
  its steps name (a `removesTarget` step's `goneWhen` included) with their runtimes (image and inline scripts), its
  bindings' formats and the content of its policy documents beside the plan or inline (a path inside the procedure's
  runtime is the point's, which its ID pins). The run hands its steps the policy documents as it read them with the
  plan. The journal also pins each step's digest.
  A plan that changed only in what the run has not done is taken with `--accept-plan-change`: phases it has not
  started, and in a started phase steps that are pending, failed or interrupted (both may have acted in part and run
  again), so you can fix a step that failed (a policy that missed objects) and resume, or roll back, the same run. A
  change of a step that succeeded, was skipped or runs is refused, and so is one of a failed or interrupted action
  with an undo in a phase the run takes (a rollback undoes it as it ran; no rollback undoes a step of `retire`,
  `rollback` or `discard`, which therefore take a fix) or a new order of the steps that ran: start a new run.
  `switchover discard` and `switchover rollback` run none of the run's steps again, so with `--accept-plan-change`
  they also take a change of a step that succeeded or was skipped, such as a fix of an action's code that a discard step needs after an earlier step used the action: the journal records
  each such step with the digest of the plan it ran under (`earlierPlan`), `switchover status` names it, and `run`
  refuses the run from then on. A rollback still refuses a change of a step whose undo it would run, as it would run
  the changed undo. A run of an older program, whose journal has no step digests, takes
  no change of a started phase. An action, runtime or format no step names is not part of the digest.
- **One release**: before it acts on a cluster whose API binding it has, the run checks that the cluster's Yoink!
  takes what this program writes there (Backups, the import, Restores, DataSets and the run's record): each of
  those CRDs as the cluster serves it must keep every field of this program's, take the values it takes and require
  nothing more; their status does not matter. A cluster whose Yoink! does not is refused, naming its release (the
  annotation `backup.yoink-backup.org/version` that the chart stamps on its CRDs) and this program's, and what
  differs: run the switchover with the yoink of the cluster's release, or update the cluster first. A target without
  Yoink! yet, as before its provision, is checked again before each step until it has one, and a data or backup step
  needs it. `switchover plan --bind <binding>=<dir>` checks the clusters of the bindings you give the same way.
- **One run per cluster**: the run holds a Lease `yoink-switchover` in the namespace `--lease-namespace` (default
  `kube-system`; an empty one takes none) of each cluster whose API binding it has as a directory, with the person's
  identity; a second run is refused and told who holds it. It takes the target's Lease only before the first step that
  reaches the target, since a target a step provides may become reachable only after a step between, and the source's
  only while the source answers. The run gives the Leases back when it ends; `switchover abandon` gives back those of a
  run that cannot go on.
- **Only the clusters it reaches**: each command (`run`, `rollback`, `retire`, `discard`) checks the source's platform
  only when a step it has left reaches it: a backup step, an action that runs as a Pod there (`where: source`), or a
  step that binds the source's API binding (a rollback counts the steps whose undo it runs). A `confirm` step and its
  `goneWhen` reach nothing. A `run` holds the source's Lease all the same, so that only one switchover runs from a
  source at a time; `rollback`, `retire` and `discard` take it only when a step reaches the source. A discard whose
  steps reach only the target therefore goes on against a source whose Yoink! this program does not fit. The
  journal's `checks` record, per command, each cluster it checked, leased without a platform check, or skipped, with
  the reason, and the command prints the last two.
- **Confirmations**: a `confirm` step, a step's `confirm: before|after`, and the built-in points before the first step
  of `freeze`, `retire` and `discard` print their message and the outputs they name, and wait for the phrase (the
  run's ID unless the step sets one). Give each procedure step that lets restored objects act, such as a wave of the
  cluster-state recipe's `release`, `confirm: before`. A tool that
  drives the run gives it ahead with `--confirm <phase>.<step>=<phrase>`. The journal records who confirmed and when.
- **Builds**: the journal's `builds` record the Yoink! build (this program's version) of the run's commands, each from
  when it first ran, and a command of another build than the last says so. One entry means one build ran the whole
  run; a hosting that deploys the target's platform from a pin can hold the target on that build while the run lasts.

`switchover status --in <dir>` prints the run's journal. `switchover rollback --plan ... --in <dir>` takes back what
ran, newest first, through each action's `undo` (a step without one is left as it is and reported), then runs the
plan's `rollback` steps; a rolled-back run does not run again.

## API bindings

A binding of the format `kubernetes-api`, such as the plan's `source.apiBinding` and `target.apiBinding`, is a
directory you give with `--bind <binding>=<dir>`, in one of two forms:

```text
<dir>/server       https://api.<cluster>.example.com:6443
<dir>/token        a bearer token that lasts the whole run
<dir>/ca.crt       the API server's CA (PEM), optional

<dir>/kubeconfig   a kubeconfig whose current context's user is an exec credential plugin
```

The static form suits a service account token that outlives the run. The kubeconfig form suits your own sign-in,
whose tokens may last minutes while a run lasts hours: its user is a `client.authentication.k8s.io/v1` (or `v1beta1`)
exec plugin, such as an OIDC login, which runs on your workstation with its arguments and environment, but never on
the terminal: the run takes tokens while a step runs or a confirmation waits for you, so the plugin runs as not
interactive with no standard input, and its messages (a sign-in URL, a device code) appear marked as the plugin's.
Use a plugin that signs in through a browser or a device code; one whose `interactiveMode` is `Always` is refused. Name files of the kubeconfig (the CA, the plugin) by absolute path, or embed the CA as
`certificate-authority-data`; the plugin must hand out tokens, not client certificates. The run takes a token from
the plugin when it needs one, keeps it until shortly before it expires (a third of its lifetime, at most two
minutes), and takes the next one then, or at once after a 401; a plugin that hands out its cached token until it
expires is asked again every few seconds. One cache serves the whole run, so the plugin runs about once per token.

- **The program's own requests** (the lease, the probe of `when: sourceReachable`, backup and data steps, the
  record) sign in with the cached token; a request refused with 401 goes out once more with the next token.
- **A step in a container** cannot run your plugin. It finds the static form at `/bindings/<name>` instead: `server`,
  `ca.crt`, a token valid now and `expires` (when that token expires). The run rewrites `token` and `expires` in
  place before the token expires, for as long as the step runs, each file replaced whole. A step reads `token` again
  for every request and, refused with 401 while `expires` is there, waits up to three minutes for the renewed one;
  the procedures' scripts do. The binding's environment variables keep the values the step started with. A token
  file the run renews works for a step on any network, `none` included, needs no listener on the workstation and
  is how Kubernetes hands out its own expiring tokens; a local proxy would need the step to reach the workstation.
- **A step in a cluster** (`where: target` or `source`) gets the same keys in its Secret, and the run renews the token
  in the Secret while it waits for the Pod; the kubelet updates the Pod's files within about a minute, inside the
  three minutes a step waits. The Pod carries your short-lived token, never the kubeconfig: should the run stop, the
  token expires within minutes and the step's requests fail, as your sign-in would.

An action that stores the token elsewhere, such as `argo-register-cluster`'s `cluster` binding, needs the static form
with a lasting token, and refuses one that expires.

## Procedure steps

A `procedure` step runs an action of a point's frozen procedure (or the current declaration that replaces it, from
`--catalog`), as `yoink --offline replay --action` does: `restore`, `verify` or an extra action such as `compare`,
`freeze`, `release` or `reconcile`. Its point is fetched once per run with the offline restore from the plan's
repositories (`latest`, `final`, the point the run's final backup took, or a run's ID), with the escrowed key from
`--identity` or asked for, and the object storage key from `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, as for
`--offline restore`. `--point <namespace>/<data set>=<point>.tar` takes a point you restored before instead.

The step's `bind` maps the procedure's bindings (such as `targetWriter`) to the plan's, so its steps act on that
cluster. A step that binds a cluster joins the engine's default network unless it names another; one that binds
nothing reaches no network.

The program knows no procedure that restores objects: the plan's `objects` name one. The procedure of its `dataSet`
receives the plan's object settings through the parameters `objects.parameters` names: `policy` takes the policy
documents (each a path as the step sees it), `mode` the plan's mode, `unmatched` what happens to an object no class
takes (`fail` by default) and `run` the run's ID, and the step's `set` goes over them; a setting whose parameter is not
named reaches no step. `objects.check` names the procedure's extra action that classifies a point and the file of
`/work` it writes its report to, a JSON object whose `unmatched` lists the objects no class takes and whose `failed`
maps an object to why it does not restore. `switchover plan` runs that action on the data set's newest point, which it
fetches as a new run does (the plan's repositories, the object storage key from the environment or asked for, and the
escrowed key of `--identity` or asked for), or on the point `--point <point>.tar` gives, and adds the object classes, every unmatched object and every transform's changes to the review. A point it cannot fetch is a
problem; `--point none` classifies no point. Under `unmatched: fail` every unmatched object is a problem, and so is a
transform that failed in any case: the plan cannot run until the policy classes them. A new run checks the same before
it provisions anything: it fetches the newest point of the data set (or takes the one `--point` gives) and stops with
the problems before its first step, so a gap in the policy costs no target that is built and torn down. The object restore still takes the newest point when it
runs; a plan whose object restore takes another point (`final`, a run's) is not checked ahead.

A restore that wrote nothing of its point, as its procedure's `restoredCount` output reports it (the cluster-state
procedure's `restored`), is never a plain success: the step stays Succeeded with the reason `RestoredNothing`, which
its progress line, `switchover status` and the run's last lines name ("restore.objects: succeeded, restored nothing:
restore-1 reported 0 objects"). A fresh switchover's object restore often takes nothing, since its target is built
from its own definitions; where a restore must take objects, set `requireRestored: true` on the step, which fails it
instead.

## End a switchover

- `switchover retire --plan ... --in <dir>` runs the plan's `retire` steps, which remove the source, behind their own
  confirmation. It runs only after the run succeeded and was not rolled back, and in `adopt` mode only once the run
  froze the source, so the source cannot act on what the target took over on its way out. Delete a cluster as a
  whole, through its provisioning owner, never its objects one by one: their finalizers would delete external
  resources and records.
- `switchover discard --plan ... --in <dir>` runs a `fresh` plan's `discard` steps, which remove the target instead,
  behind their own confirmation; the source was never touched. A discarded run, like a retired one, does not run
  again. Mark the step that deletes the target cluster as a whole with `removesTarget: true`: once it is done, the
  run's Lease went with the cluster, so the discard does not try to give it back, and a resumed discard does not try
  to take it, through an API name that may still answer for a while after the cluster is gone.
  A target removed before that step ran, by a discard interrupted after its delete or by hand, no longer answers, and
  an unanswered API is no proof that the cluster is gone: by default the discard fails, as it does on a target that is
  only unreachable for a while. Give the step `goneWhen: {actionRef: <action>, with: {...}, bind: {...}}`, an action
  whose run command exits 0 only on your hosting's positive answer that the cluster does not exist, such as a lookup
  of the cluster by its ID that finds none, and otherwise not (an authorization error is no answer). When the target's
  API does not answer, the discard runs that check first: on 0 it records the check's output as the proof in the
  journal (`targetGone`), goes on without the target's platform check and Lease, and the step runs; on anything else it
  fails as before. A reachable target is checked and leased as always, and the check never runs. The check binds
  your hosting's credentials, and may bind the target's API binding to read what it records, such as an address that
  names the cluster by its ID; an answer of that API is never the proof.

- `switchover abandon --plan ... --in <dir>` gives up a run that cannot go on, such as one whose plan changed in a
  failed action with an undo, which neither `run` nor `rollback` nor `discard` takes. It gives back the Leases the run
  holds in every cluster, each only while this run holds it (a Lease another run holds stays), records the
  abandonment in the journal and closes the run: `switchover status` shows it as `Abandoned`, and `run`, `rollback`,
  `retire` and `discard` refuse it. It runs no step and takes the plan of the run's name as it is now; give `--bind`
  for each cluster whose binding came from a secret output. A Lease it cannot give back, in a cluster that refuses or
  whose keys are not given, keeps the run open: run `abandon` again once it can. It refuses a run with actions whose
  undo has not run (those that succeeded, failed or were interrupted, as a rollback would undo them) and names them:
  take their effects back with `rollback`, or remove a fresh run's target with `discard`, instead. `--leave-effects`
  abandons the run all the same; the journal records the actions whose effects it left, and `switchover status`
  shows them.

When a run succeeds, is rolled back or retires its source, it writes its record, a `Switchover` named after the run's
ID, into the target with the target's API binding, so the target's console lists it under
[**Switchovers**](reference/web-status-and-api.md). A target without the kind gets no record; the journal stays the
run's record.

## Backup steps and steps in a cluster

- A `backup` step asks the source, with the plan's source API binding, for a `Backup` of each of its data sets, as
  `yoink backup` does, and waits until each is sealed. It records the points; with `final: true` they are the run's
  final points, which later steps take as `point: final`. A resumed step finds its Backups again by the names the run
  gave them.
- An action step with `where: target` or `where: source` runs as a Pod in the namespace the step names, in that
  cluster, started with the person's binding: the runtime's image from its registry, its files from a ConfigMap and
  its bindings from a Secret of the run, the platform's security context, `/work` and `/tmp` empty. Use it for a step
  that needs the cluster's network, such as a smoke test of an internal name. Its output goes to the step's log; such
  an action declares no file outputs. The run removes the Pod, the ConfigMap and the Secret when the Pod ended.

## Data steps

A `data` step restores each pair of `spec.data.map` it selects (all by default) from the source's point into the
target's store, through the target's own platform:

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

- The step finds each pair's point in the plan's repositories on your workstation: the newest complete one, the
  run's final point (`final`, which a `backup` step with `final: true` took) or the point of a run. It reads them
  with the workstation's credential from `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, as the run's procedure
  steps fetch their points, and with the `reader` binding (keys `access_key` and `secret_key`) only when the
  environment carries no credential.
- With the target's API binding, the person's own, it creates a `ClusterBackupImport` that lists the pairs and lasts
  just under a day, with two Secrets in the platform's namespace: the reader credential, and the decryption keys of
  the source namespaces the pairs name, derived from the `master` binding (key `master`, the source's restore master).
  No other namespace's key leaves the workstation.
- It then creates a `Restore` with `mode: into` and `import` for each pair, which restore admission admits only for a
  person who may update the target store and use the import, and waits until each ended. The Restores stay as the
  run's records.
- When the step ends, whatever its outcome, it removes the import and its Secrets. A resumed step makes them again
  and finds its Restores by the names the run gave them: it keeps one that succeeded or still runs, and removes and
  makes anew one of the run's that failed or stopped, since a Restore never runs twice. A Restore of that name that
  another run or a person made fails the step and is never touched. A failed Restore fails the step after every pair
  ran; when its store is no longer empty, its owner empties it before the step runs again.

The reader credential should read the source's repositories only, and only for the switchover's duration: the target
holds it while the step runs. The `reader` binding serves the import in the target cluster, so its store policy may
admit it from the target's egress addresses alone; the workstation's own reads use the environment's credential. This program restores data via the cluster only (`via: cluster`).

## Hold a fresh target's writers

In a `fresh` switchover the target's own apps start with the cluster, before the data step: a migration Job creates
its schema, an app writes its bucket. The data step's `Restore` with `mode: into` then refuses, because the target
store is not empty. Hold the writers of the data map's target namespaces until the data step, then release them.

Set the target cluster's chart value `switchover.holdNamespaces` to those namespaces:

```yaml
switchover:
  holdNamespaces: [<namespace>, <namespace>]
```

The chart then ships the `ValidatingAdmissionPolicy` `yoink-restore-hold` (the static file
`deploy/charts/yoink/files/policies/restore-hold.yaml`), its `ValidatingAdmissionPolicyBinding` `yoink-restore-hold`,
and its parameter object, the `ConfigMap` `yoink-restore-hold` in the release's namespace. In exactly the held
namespaces:

- Creating or changing a `Deployment`, `StatefulSet`, `DaemonSet`, `ReplicaSet`, `Job` or `CronJob` is refused
  unless the requester is the coordinator's ServiceAccount (`system:serviceaccount:<release namespace>:yoink-coordinator`,
  which creates every Job of a Restore, an import's included). The job controller and the garbage collector may
  update the coordinator's Jobs too.
- Creating a `Pod` is refused unless it runs as one of the coordinator's accounts: `yoink-step`, `yoink-prepare`,
  `yoink-seal`, `yoink-fetch` or `yoink-target`. Pods come from the kube controllers, so the policy goes by the
  Pod's ServiceAccount; the chart's `yoink-coordinator-identities` already holds who creates a Pod of those accounts.
- Deletes stay allowed. The refusal names the hold and how to release it.
- The scheduler starts no scheduled Backup and no restore test there ([Held namespaces](reference/copier-and-age-reader.md#held-namespaces)), so
  no run's Pods meet the hold. A Restore's own Jobs, the data step's included, run as before.

The policy matches by the authenticated requester and the ServiceAccount, never by a label alone. An empty list, as a
cluster normally runs, renders none of the three objects, and the cluster takes every workload again.

### Let a store's own servers start

A `Restore` with `mode: into` writes into the target's store as the target's own deploy runs it, such as a database
server or a repository server in a held namespace. Declare those workloads on the data set, label them, and list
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

The hold then admits a store server only when both halves agree: the hold lists it under its data set, and its pod
template carries the label naming that data set. The same holds for its ReplicaSet (by the Deployment that owns it)
and its Pods (by their StatefulSet or their ReplicaSet's Deployment), which take the label from the template. Every other
workload of the namespace stays held: an app's writer, a new workload, one with the label that nothing lists, and a
listed one without the label. A refusal says which half is missing. Render `holdStoreServers` from the same
declaration as the data sets' `storeServers`, so that the two never differ.

A hosting that runs its own chart applies the static policy file unchanged and renders the binding and the parameter
object itself. Without the parameter object, or with an empty `namespaces`, the policy holds nothing:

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
```

The plan holds, restores, then releases. The release is a change of the target's chart values, so it goes through
whatever applies them. With Argo CD:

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

The release needs `argo-sync`. A held Application's sync failed fast on its refused workloads. Argo CD's retries may
run out while the hold lasts, and its automated sync does not try a revision again whose sync failed. So once the hold
is gone, `argo-sync` requests a sync of each held Application that is not synced and healthy, or whose last operation
failed, with the Application's own sync options and retry, as `argocd app sync` does. It then waits until each is synced
and healthy. See [the Argo CD actions](../procedures/switchover/argo-cd/README.md).

With Flux, the same steps take the [Flux actions](../procedures/switchover/flux/README.md): `git-commit-and-wait`
waits for the Kustomization that applies the values (`waitResource: kustomize.toolkit.fluxcd.io/kustomizations`, `revisionField: status.lastAppliedRevision`), and
`flux-await-ready` with the held namespaces' Kustomizations takes the place of `argo-await-synced` and `argo-sync`.
Flux needs no sync request: its controller applies a Kustomization again at its `retryInterval` (its `interval` when
unset) after a failed apply, whether or not the revision changed. Another tool that applies the cluster's
configuration takes an action of your own that waits for it, written like these
([Actions and policies for your tools](#actions-and-policies-for-your-tools)).

## Actions and policies for your tools

The [switchover recipes'](../procedures/switchover/README.md) actions drive Kubernetes, Git, Argo CD, Flux,
crossplane.io resources, OpenTofu and DNS; the cluster-state procedure's `policies/` classify the objects of the tools they are
named after. They are written the same way as your own: a tool the repository does not know takes a policy document
and a few `SwitchoverAction`s with their `ClusterBackupRuntime`, and no change to the program. An action that changes
something a configuration manager owns asks that manager, with a commit and a wait (`git-commit-and-wait`), its
documented pause, or a person's confirmation; it never patches a live object the manager would revert.

## Move names between clusters

In `fresh` mode both clusters run at once, so a name that moves needs one owner at every moment. Let each cluster
publish only names that carry its own label (`app.cluster-a.example.com`), each with its own DNS registry owner, and
make every name that moves an alias that your infrastructure code owns and points at one cluster's name. The switch
is then one reviewed change (`git-commit-and-wait`, or `dns-alias` where the zone takes signed updates), and its undo
is the revert. Where your DNS provider has weighted records, a weighted record set per cluster shifts traffic
gradually instead. Do not hand a record over between two DNS controllers or migrate a registry owner in a shared
zone: the records gap or flap during the handover. Certificates for an alias must exist in both clusters before the
switch.

## Limits

- A `fresh` switchover loses what the source wrote after the restored points. A `backup` step right before the
  `data` step shrinks that to the restore's duration; a write stop through the apps' owner, then a `backup` step
  with `final: true`, makes it zero at the cost of downtime for the backup and the restore. The switchover does not
  replicate; a store's own replication, set up and cut over by actions you write, is the way to shorter downtime.
- From the restored points on, the two clusters' data diverge; the switchover merges nothing.
- `adopt` is down from the freeze until the release wave that moves the traffic, and its rollback cannot undo what
  the target did to the external stores.
- A pause is cooperative: a controller that ignores it, or a person with credentials, can still act on an external
  resource. The freeze also scales controllers down; only revoking their credentials, a step you add, closes it.
- The classification is only as good as the policy. Review `switchover plan`'s classes and unmatched objects
  against a real point before the first run.
- Systems outside both clusters that know the source (allow lists, a peer's VPN, monitoring) and DNS caches are
  outside every restore: add a step for each one you know.
