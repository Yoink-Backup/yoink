# Cluster switchover

## Overview

A cluster switchover moves a cluster's state and data from a source cluster to a target cluster. You run it from a
workstation, outside both clusters, with your own identity and credentials: `yoink --offline switchover`. This page
is for the person who writes a switchover's plan and runs it.

A switchover's steps run in upstream images pinned by digest, as a replay's steps do, and are declared in custom
resources, so the program knows none of the tools the steps drive.

![The command switchover run runs six phases in order; rollback, retire and discard are commands of their own](figures/switchover-phases.svg)

## Modes

| | `fresh` | `adopt` |
| --- | --- | --- |
| The target | A cluster of its own, built by its own configuration management from its own definition | Takes the source's place: its objects come from the source's cluster-state point, paused and held |
| The target's cluster name | Its own | The source's |
| External resources | New ones | The target takes over the surviving ones by their names |
| What the switchover restores | The data and the few objects nothing else makes | The objects, before any manager runs, and the data |
| The source | Untouched; both clusters run in parallel | Frozen in the `freeze` phase |
| `freeze` phase | None | Yes |
| `discard` phase | Yes | None: roll back instead |

!!! warning
    A switchover does not work against configuration management. In `fresh` mode it writes no object a manager
    declares or a controller derives, in `adopt` mode it restores before any manager runs, and it is built so that no
    two controllers act on one external resource ([Limits](#limits) says where a pause falls short).

The cluster-state procedure's [policy documents](../procedures/cluster-state/README.md#policy-documents) classify
each object; the procedure's `freeze`, `release`, `compare` and `reconcile` actions act on the clusters.

## Resources

All three kinds are cluster-scoped, in `backup.yoink-backup.org/v1alpha2`. The program reads the plan and the actions
from files (a rendered chart, the output of `kubectl get -o yaml`, a directory of manifests); applying them to a
cluster only has its API server validate them.

| Kind | What it is |
| --- | --- |
| `SwitchoverPlan` | One switchover: mode, source, target, repositories, bindings, object policy, data mapping and the steps of each phase |
| `SwitchoverAction` | One reusable step: a runtime, a command, its parameters, the bindings it needs, its outputs, and optionally `check` and `undo` |
| `Switchover` | The record of one run, which the run writes into the target when it succeeds, is rolled back or retires its source: the run's phases and steps, who confirmed what, and the outcome |

The chart's [switchover recipes](../procedures/switchover/README.md) declare actions for Kubernetes, Argo CD, Flux,
crossplane.io, Git, OpenTofu and DNS as a starting point. A hosting's own actions are written the same way.

### Phases

| Phase | What its steps do | Runs with |
| --- | --- | --- |
| `provision` | Build and ready the target | `switchover run` |
| `restore` | Restore the objects and the data into the target | `switchover run` |
| `precheck` | Check the target before anything moves to it | `switchover run` |
| `freeze` | `adopt` only: freeze the source | `switchover run` |
| `activate` | Move the traffic and the names to the target | `switchover run` |
| `verify` | Check the target after it took over | `switchover run` |
| `rollback` | Further steps after the automatic undo of what ran | `switchover rollback` |
| `retire` | Remove the source | `switchover retire` |
| `discard` | `fresh` only: remove the target instead | `switchover discard` |

### Step types

| Type | What runs |
| --- | --- |
| `action` | A `SwitchoverAction` in its runtime, with the step's parameters (`with`) and bindings (`bind`) |
| `procedure` | An action of a point's frozen procedure (`restore`, `verify` or an extra action such as `compare`), with parameters set for the step (`set`, each a list of arguments as the procedure declares it) |
| `data` | A restore of each mapped data set's point into the target's store |
| `backup` | Backups on request in the source, awaited until they are sealed and copied |
| `confirm` | Nothing: the run waits until a person confirms |

### Policy documents of a plan

`objects.policy` lists the object restore's policy documents in merge order. The first matching class and identity
rule decides, so list a document whose rules must win before the shipped ones. An entry is one of:

- a path inside the procedure's runtime, beginning with `/`, such as `/procedure/policy-argo-cd.json`;
- a file beside the plan;
- a document inline.

The run hands a file beside the plan or an inline document to the step as `/work/policies/<n>.json` (n its place in
the list), so a point that froze an older procedure merges the documents in the plan's order too.

### A complete plan

A run of this `fresh` plan restores into a second cluster from the first cluster's points while the first keeps
running, checks the second cluster, and moves no traffic. The plan uses most fields a plan has. It is valid with the
recipes the chart ships ([`kubernetes-api`](../procedures/kubernetes-api/README.md),
[`switchover-kubernetes`](../procedures/switchover/kubernetes/README.md) and
[`switchover-crossplane`](../procedures/switchover/crossplane/README.md)) and the five declarations of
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

Beyond what the comments say:

- `required: false` only shows a binding as optional in the review. The run asks for a binding only when a step uses
  it, so the steps that need the source carry `when: sourceReachable`.
- `onFailure` is `stop` by default, and an action step's `timeout` one hour.

[SwitchoverPlan](resources/switchoverplan.v1alpha2.md) lists every field.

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
[policy documents](../procedures/cluster-state/README.md#policy-documents):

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

## Review a plan

`switchover plan` changes nothing. It checks the plan against the plan's actions, runtimes and binding formats and
prints the review document: every step with what it runs and its undo, every confirmation point, the bindings to give
with `--bind`, and every problem that keeps the plan from running.

```shell
yoink --offline switchover plan --plan <plan>.yaml --plan <actions>.yaml [--json]
```

`switchover plan` exits 1 when the plan cannot run, and names each problem:

- an action, runtime or binding format the files do not declare;
- a step that binds too little, or a binding of another format;
- a parameter the action lacks or of the wrong type, or a value the parameter's `enum` does not take (for a list,
  each item);
- a binding used before the step that provides it;
- a mode's rule broken: a `fresh` plan gives the target a cluster name of its own and has no `freeze` steps, an
  `adopt` plan gives the target the source's cluster name;
- a condition a waited-for kind never sets, a point the review cannot fetch, an object no policy class takes under
  `unmatched: fail`, or a transform that failed (**Waits** and **Objects** below).

**Waits.** An action that waits on a condition names the parameters of the resource and the condition in its `waits`
(as `wait-condition` does), and the review refuses a condition the resource's kind never sets.

| The review knows a kind from | The conditions it accepts for that kind |
| --- | --- |
| A CRD with the annotation `backup.yoink-backup.org/condition-types` (the platform's CRDs carry it) | Only the condition types the annotation lists |
| A CRD whose status has no `conditions` | No condition |
| No CRD | Any condition: the kind is not checked |

The review reads a `CustomResourceDefinition` among the `--plan` files, else the platform's own CRDs. Add the
annotation to your own tools' CRDs and give them with `--plan` to have their waits checked too.

!!! note
    A DataSet sets no `Ready` condition: wait with `field` on its `status.enrollment.state=Registered` instead, and
    for a Backup on its `status.phase`.

**Objects.** The review also classifies the cluster-state data set's newest point under the plan's policy, see
[The object restore](#the-object-restore).

## Run a switchover

`switchover run` runs the plan's phases in order, up to `--until` (`verify` by default), in the private directory
that you name with `--in`, on an encrypted disk:

```shell
yoink --offline switchover run --plan <plan>.yaml --plan <actions>.yaml --in <private dir> \
  --bind <binding>=<directory of key files>... [--until precheck]
```

`run`, `rollback`, `retire` and `discard` take the same options:

| Option | What it does |
| --- | --- |
| `--plan <file>` | A file of the plan, its actions, runtimes and binding formats (repeatable) |
| `--in <dir>` | The run's private directory on an encrypted disk: empty for a new run, the run's to resume |
| `--until <phase>` | The last phase `run` runs (default `verify`) |
| `--bind <binding>=<dir>` | A binding's directory of key files (repeatable) |
| `--confirm <phase>.<step>=<phrase>` | A confirmation given ahead, for a run another tool drives (repeatable) |
| `--resolve <phase>.<step>=done\|redo` | Tells the run whether an interrupted step took effect, when the run cannot find out itself |
| `--bundle <OCI layout>` | A recovery bundle's OCI layout, tried for the steps' images before any registry (repeatable, in order) |
| `--engine podman\|docker` | The container engine; by default podman when it is on the `PATH`, else docker |
| `--worker <file>` | The Linux `yoink` binary that the procedure steps run; on Linux, this program by default |
| `--catalog <file>` | The current declarations (JSON or YAML): the procedures' extra actions and replacements |
| `--identity <file>` | The escrowed key the points are fetched with; without the option the program asks for the key |
| `--point <namespace>/<data set>=<point>.tar` | A point restored before (`--offline restore`), taken instead of fetching it (repeatable) |
| `--lease-namespace <ns>` | The namespace of the run's Leases (default `kube-system`); with `""` the run takes no Lease |
| `--accept-plan-change` | Take a plan that changed in steps the run has not done ([A changed plan](#a-changed-plan)) |

### How an action step runs

An action step runs in its runtime's image as the platform runs a step: a read-only root, every capability dropped
but the runtime's, and no network unless the step names one (`network: default` or an engine network).

| Path in the step | What it holds |
| --- | --- |
| The runtime's mount path | The runtime's files, read-only |
| `/work` | The step's work directory |
| `/work/out` | Its outputs |
| `/work/record.json` | Its record for the undo |
| `/tmp` | A private directory |
| `/bindings/<name>` | Each binding's keys, with its format's environment variables |

| Output | Where it goes |
| --- | --- |
| Plain | Into the journal |
| Binding | It becomes the plan binding that names it as `from` |
| Secret | It stays in the program's memory only and is removed from the disk |

### The journal and resuming

`switchover.json` in the `--in` directory records every step, attempt, exit code, output and confirmation.
`switchover status --in <dir>` prints it.

```text
<private dir>/switchover.json                    the journal
<private dir>/logs/<phase>-<nn>-<step>.log       a step's output (<nn> its place in the phase, from 01)
<private dir>/logs/<phase>-<nn>-<step>-check.log its action's check
<private dir>/logs/<phase>-<nn>-<step>-undo.log  its action's undo
```

To resume, run again with the same `--in`. Ctrl-C or SIGTERM stops a run as `Interrupted`, not `Failed`.

| The step | On resume |
| --- | --- |
| Succeeded or was skipped | Never runs again |
| Waited for a confirmation | Asks again |
| Was interrupted, its action has a `check` | Runs the `check`: exit 0 means done |
| Was interrupted, no `check`, the action is `idempotent` | Runs again |
| Was interrupted, neither | The run stops until you say what happened: `--resolve <phase>.<step>=done` or `=redo` |

Bindings that came from a secret output are gone once the program exits: give them again with `--bind`.

| State | Of | Meaning |
| --- | --- | --- |
| `Pending`, `Running` | step, phase, run | Not started; at work |
| `Succeeded` | step, phase, run | Done. A restore that wrote nothing carries the reason `RestoredNothing` |
| `Failed` | step, phase, run | It failed. A failed step ends the run there unless its `onFailure` is `continue` |
| `Interrupted` | step, phase, run | A signal stopped it; resume with the same `--in` |
| `Skipped` | step | Its `when` did not hold |
| `Undone` | step | A rollback ran its action's `undo` |
| `Stopped` | run | It ended at `--until`, before `verify` |
| `RolledBack`, `Discarded`, `Abandoned` | run | Closed by that command; the run does not run again |
| `Retired` | record | The run retired its source |

### A changed plan

The journal pins the plan's digest, so one run executes one plan. The digest covers what the run executes:

- the plan;
- the actions its steps name (a `removesTarget` step's `goneWhen` included) with their runtimes (image and inline
  scripts);
- its bindings' formats;
- the content of its policy documents beside the plan or inline. A document named by a path inside the procedure's
  runtime belongs to the point, whose ID pins it. The run hands its steps the policy documents as it read them with
  the plan.

An action, runtime or format no step names is not part of the digest. The journal also pins each step's digest, so
`--accept-plan-change` takes a plan that changed only in what the run has not done. You can then fix what made a
step fail, such as a policy that missed objects, and resume or roll back the same run.

| What changed | With `--accept-plan-change` |
| --- | --- |
| A phase the run has not started | Taken |
| A pending, failed or interrupted step of a started phase | Taken; a failed or interrupted step may have acted in part and runs again |
| A failed or interrupted action with an undo, in a phase `run` takes | Refused: a rollback undoes it as it ran |
| A failed or interrupted step of `retire`, `rollback` or `discard` | Taken: no rollback undoes these steps |
| A step that is running, or a new order of the steps that ran | Refused |
| A step that succeeded or was skipped | Refused by `run` and `retire`; taken by `rollback` and `discard`, which run none of the run's steps again |
| A step whose undo a rollback would run | Refused by `rollback`, which would run the changed undo |
| Any step of a started phase, when an older program wrote the journal (no step digests) | Refused |

Where every command refuses a change, start a new run, or [abandon](#abandon-a-run) this one. A `discard` or
`rollback` that took a change of a finished step, such as a fix of an action's code that a discard step needs after
an earlier step used the action, records each such step with the digest of the plan it ran under (`earlierPlan`).
`switchover status` names each such step, and `run` refuses the run from then on.

### What a run checks on the clusters

**One release.** Before the run acts on a cluster whose API binding it has, it checks that the cluster's Yoink!
accepts what this program writes there: Backups, the import, Restores, DataSets and the run's record. Each of those
CRDs, as the cluster serves it, must keep every field of this program's CRD, accept every value this program's CRD
accepts and require no further field; the CRDs' status is not compared.

- A cluster whose Yoink! does not fit is refused. The refusal names the cluster's release (the annotation
  `backup.yoink-backup.org/version` that the chart stamps on its CRDs), this program's, and what differs. Run the
  switchover with the yoink of the cluster's release, or update the cluster first.
- A target without Yoink! yet, as before its provision, is checked again before each step until Yoink! is installed.
  A data or backup step needs Yoink! in the cluster it acts on.
- `switchover plan --bind <binding>=<dir>` checks the clusters of the bindings you give the same way.

**One run per cluster.** The run holds a Lease `yoink-switchover` in each cluster whose API binding it has as a
directory. The Lease lies in the namespace `--lease-namespace` (default `kube-system`; with an empty value the run
takes no Lease) and carries the person's identity. A second run is refused, and the refusal names the holder.

- The run takes the target's Lease only before the first step that reaches the target, since a target that a step
  provides may become reachable only after a later step.
- It takes the source's Lease only while the source answers.
- It gives the Leases back when it ends. `switchover abandon` gives back those of a run that cannot go on.

**Only the clusters it reaches.** Each command (`run`, `rollback`, `retire`, `discard`) checks the source's platform
only when one of the command's remaining steps reaches the source. A step reaches the source when it is a backup step,
an action that runs as a Pod there (`where: source`), or a step that binds the source's API binding. A rollback counts
the steps whose undo it runs. A `confirm` step and its `goneWhen` reach nothing.

- A `run` holds the source's Lease all the same, so that only one switchover runs from a source at a time.
- `rollback`, `retire` and `discard` take the source's Lease only when a step reaches the source. A discard whose
  steps reach only the target therefore goes on against a source whose Yoink! this program does not fit.
- The journal's `checks` record, per command, each cluster the command checked, leased without a platform check, or
  skipped, with the reason. The command prints the clusters it leased without a check and those it skipped.

### Confirmations

At a confirmation the run prints the message and the outputs the step names, and waits for the phrase: the run's ID
unless the step sets another. The journal records who confirmed and when. There are three kinds:

- a `confirm` step;
- a step's `confirm: before` or `confirm: after`;
- the built-in points before the first step of `freeze`, `retire` and `discard`.

Set `confirm: before` on each procedure step that lets restored objects act, such as a wave of the cluster-state
recipe's `release`. A tool that drives the run gives a confirmation ahead with `--confirm <phase>.<step>=<phrase>`.

### Builds

The journal's `builds` record each Yoink! build (the program's version) that ran the run's commands, with the time that
build first ran one, and a command of another build than the last recorded one says so. One entry means one build ran
the whole run. A hosting that deploys the target's platform from a pin can hold the target on that build while the run
lasts.

## API bindings

A binding of the format `kubernetes-api`, such as the plan's `source.apiBinding` and `target.apiBinding`, is a
directory you give with `--bind <binding>=<dir>`, in one of two forms:

```text
<dir>/server       https://api.<cluster>.example.com:6443
<dir>/token        a bearer token that lasts the whole run
<dir>/ca.crt       the API server's CA (PEM), optional

<dir>/kubeconfig   a kubeconfig whose current context's user is an exec credential plugin
```

| Form | Suits | Rules |
| --- | --- | --- |
| Static | A service account token that outlives the run | An action that stores the token elsewhere, such as `argo-register-cluster`'s `cluster` binding, needs this form with a lasting token and refuses one that expires |
| Kubeconfig | Your own sign-in, whose tokens may last minutes while a run lasts hours | See below |

The kubeconfig's user is a `client.authentication.k8s.io/v1` (or `v1beta1`) exec plugin, such as an OIDC login. It
runs on your workstation with its arguments and environment, but never on the terminal: the run fetches tokens while
a step runs or a confirmation waits for you.

- The plugin runs non-interactively, with no standard input. Its messages (a sign-in URL, a device code) appear
  marked as the plugin's.
- Use a plugin that signs in through a browser or a device code. A plugin whose `interactiveMode` is `Always` is
  refused.
- Name files of the kubeconfig (the CA, the plugin) by absolute path, or embed the CA as
  `certificate-authority-data`.
- The plugin must hand out tokens, not client certificates.

The run asks the plugin for a token when it needs one and keeps the token until shortly before the token expires (a
third of its lifetime, at most two minutes). The run then asks for the next token, or asks at once after a 401. A plugin
that hands out its cached token until it expires is asked again every few seconds. One cache serves the whole run, so
the plugin runs about once per token.

| Who signs in | How it gets the token |
| --- | --- |
| The program's own requests (the lease, the probe of `when: sourceReachable`, backup and data steps, the record) | The cached token; a request refused with 401 goes out once more with the next token |
| A step in a container | The static form at `/bindings/<name>`: `server`, `ca.crt`, a token valid now and `expires` (when that token expires). The run rewrites `token` and `expires` in place before the token expires, each file replaced whole, for as long as the step runs |
| A step in a cluster (`where: target` or `source`) | The same keys in its Secret. The run renews the token in the Secret while it waits for the Pod, and the kubelet updates the Pod's files within about a minute, inside the three minutes a step waits |

A step cannot run your plugin, so its command follows two rules, as the procedures' scripts do:

1. Read `token` again for every request. The binding's environment variables keep the values the step started with.
2. After a 401 while `expires` is present, wait up to three minutes for the renewed token.

The renewed token file works for a step on any network, `none` included, and needs no listener on the workstation.
A Pod carries your short-lived token, never the kubeconfig: should the run stop, the token expires within minutes, as
your sign-in's tokens do, and the step's requests fail.

## Procedure steps

A `procedure` step runs an action of a point's frozen procedure (or the current declaration that replaces it, from
`--catalog`), as `yoink --offline replay --action` does: `restore`, `verify` or an extra action such as `compare`,
`freeze`, `release` or `reconcile`.

| Part of the step | How it works |
| --- | --- |
| `point` | `latest`, `final` (the point the run's final backup took) or a run's ID |
| Fetching the point | Once per run, with the offline restore from the plan's repositories, as for `--offline restore`: the escrowed key from `--identity` or asked for, the object storage key from `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` |
| `--point <namespace>/<data set>=<point>.tar` | Takes a point you restored before instead |
| `bind` | Maps the procedure's bindings (such as `targetWriter`) to the plan's, so the procedure's steps act on the bound cluster |
| Network | A step that binds a cluster joins the engine's default network unless the step names another; a step that binds nothing reaches no network |

### The object restore

The program knows no procedure that restores objects: the plan's `objects` name one. The procedure of
`objects.dataSet` receives the plan's object settings through the parameters `objects.parameters` names. A step's `set`
overrides those settings, and a setting whose parameter is not named reaches no step.

| `objects.parameters` | The procedure's parameter receives |
| --- | --- |
| `policy` | The policy documents, each a path as the step sees it |
| `mode` | The plan's mode |
| `unmatched` | What happens to an object no class takes (`fail` by default) |
| `run` | The run's ID |

`objects.check` names the procedure's extra action that classifies a point, and the file in `/work` to which that action
writes its report: a JSON object whose `unmatched` lists the objects no class takes and whose `failed` maps an object to
why it does not restore.

**In the review.** `switchover plan` runs that action on the data set's newest point and adds the object classes,
every unmatched object and every transform's changes to the review.

- It fetches the point as a new run does: the plan's repositories, the object storage key from the environment or
  asked for, and the escrowed key of `--identity` or asked for.
- `--point <point>.tar` gives the point instead; with `--point none` it classifies no point.
- A point it cannot fetch is a problem. So is every unmatched object under `unmatched: fail`, and so is a failed
  transform under any `unmatched` setting: the plan cannot run until the policy is fixed.

**Before a run.** A new run checks the same before it provisions anything: it fetches the newest point of the data
set (or takes the one `--point` gives) and stops with the problems before its first step. A gap in the policy is then
found before a target is built. The object restore still takes the newest point when it runs; a plan
whose object restore takes another point (`final`, a run's) is not checked ahead.

**A restore that wrote nothing.** A restore that wrote nothing of its point, as its procedure's `restoredCount`
output reports it (the cluster-state procedure's `restored`), is never a plain success. The step stays `Succeeded`
with the reason `RestoredNothing`, which its progress line, `switchover status` and the run's last lines name:

```text
restore.objects: succeeded, restored nothing: restore-1 reported 0 objects
```

A fresh switchover's object restore often writes nothing, since its target is built from its own definitions. Where
a restore must write objects, set `requireRestored: true` on the step: the step then fails instead.

## Backup steps and steps in a cluster

A `backup` step creates a `Backup` in the source for each of the step's data sets, with the plan's source API binding,
as `yoink backup` does, and waits until each is sealed.

- The step records the points. With `final: true` they are the run's final points, which later steps take as
  `point: final`.
- A resumed step finds its Backups again by the names the run gave them.

An action step with `where: target` or `where: source` runs as a Pod in the namespace the step names, in that
cluster, started with the person's binding. Use it for a step that needs the cluster's network, such as a smoke test
of an internal name.

| Part of the Pod | Where it comes from |
| --- | --- |
| Image | The runtime's, from its registry |
| The runtime's files | A ConfigMap of the run |
| Bindings | A Secret of the run |
| Security context | The platform's |
| `/work`, `/tmp` | Empty |

The Pod's output goes to the step's log; such an action declares no file outputs. The run removes the Pod, the
ConfigMap and the Secret when the Pod has ended.

## Data steps

A `data` step restores each pair of `spec.data.map` it selects (all by default) from the source's point into the
target's store, through the target's own platform. This program restores data via the cluster only (`via: cluster`).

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

The step works in this order:

1. **Find the points.** From your workstation, it finds each pair's point in the plan's repositories: the newest
   complete one, the run's final point (`final`, which a `backup` step with `final: true` took) or the point of a
   run. It reads them with the workstation's credential from `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, as the
   run's procedure steps fetch their points, and with the `reader` binding (keys `access_key` and `secret_key`) only
   when the environment carries no credential.
2. **Create the import.** With the target's API binding, the person's own, it creates a `ClusterBackupImport` that
   lists the pairs and lasts just under a day, with two Secrets in the platform's namespace: the reader credential,
   and the decryption keys of the source namespaces the pairs name, derived from the `master` binding (key `master`,
   the source's restore master). No other namespace's key leaves the workstation.
3. **Restore.** It creates a `Restore` with `mode: into` and `import` for each pair and waits until each has ended.
   Restore admission admits such a Restore only for a person who may update the target store and use the import. The
   Restores stay as the run's records. A failed Restore fails the step after every pair ran.
4. **Clean up.** When the step ends, whatever its outcome, it removes the import and its Secrets.

A resumed step makes the import and its Secrets again and finds its Restores by the names the run gave them:

| A Restore of that name | The resumed step |
| --- | --- |
| The run's, succeeded or still running | Keeps it |
| The run's, failed or stopped | Removes it and makes it anew, since a Restore never runs twice |
| Made by another run or a person | Fails, and leaves the Restore untouched |

When a failed Restore's store is no longer empty, the store's owner must empty it before the step runs again.

!!! warning
    The target holds the reader credential while the step runs. The credential should permit reading the source's
    repositories only, and only for the switchover's duration. The `reader` binding serves the import in the target
    cluster, so the object store's policy may admit that credential from the target's egress addresses alone; the
    workstation's own reads use the environment's credential.

## Hold a fresh target's writers

In a `fresh` switchover the target's own apps start with the cluster, before the data step: a migration Job creates
its schema, an app writes its bucket. The data step's `Restore` with `mode: into` then refuses, because the target
store is not empty. Hold the writers of the data map's target namespaces until the data step, then release them.

Set the target cluster's chart value `switchover.holdNamespaces` to those namespaces:

```yaml
switchover:
  holdNamespaces: [<namespace>, <namespace>]
```

The chart then renders three objects named `yoink-restore-hold`: the `ValidatingAdmissionPolicy` (the static file
`deploy/charts/yoink/files/policies/restore-hold.yaml`), its `ValidatingAdmissionPolicyBinding`, and its parameter
object, a `ConfigMap` in the release's namespace. With an empty list, the normal setting, the chart renders none of
the three, and the cluster admits every workload again.

In exactly the held namespaces:

| Request | Outcome |
| --- | --- |
| Create or change a `Deployment`, `StatefulSet`, `DaemonSet`, `ReplicaSet`, `Job` or `CronJob` | Refused, unless the requester is the coordinator's ServiceAccount (`system:serviceaccount:<release namespace>:yoink-coordinator`), which creates every Job of a Restore, an import's included. The job controller and the garbage collector may update the coordinator's Jobs too |
| Create a `Pod` | Refused, unless it runs as one of the coordinator's accounts: `yoink-step`, `yoink-prepare`, `yoink-seal`, `yoink-fetch` or `yoink-target` |
| Delete | Allowed |
| A scheduled Backup or a restore test | The scheduler starts none there ([Held namespaces](reference/copier-and-age-reader.md#held-namespaces)), so no run's Pods meet the hold |
| A Restore's own Jobs, the data step's included | Run as before |

The policy matches by the authenticated requester and the ServiceAccount, never by a label alone. The kube controllers
create the Pods, so the policy matches a Pod by its ServiceAccount; the chart's `yoink-coordinator-identities` already
restricts who creates a Pod of those accounts. A refusal names the hold and how to release it.

### Let a store's own servers start

A `Restore` with `mode: into` writes into the target's store, and the target's own deployment runs that store's
servers, such as a database server or a repository server, in a held namespace. Declare those workloads on the data
set, label them, and list them in the hold:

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

The hold admits a store server only when both halves agree: the hold lists it under its data set, and its pod
template carries the label naming that data set.

- The same applies to its ReplicaSet (by the Deployment that owns it) and its Pods (by their StatefulSet or their
  ReplicaSet's Deployment), which take the label from the template.
- Every other workload of the namespace stays held: an app's writer, a new workload, one with the label that nothing
  lists, and a listed one without the label. A refusal says which half is missing.
- Render `holdStoreServers` from the same declaration as the data sets' `storeServers`, so that the two never differ.

### With a chart of your own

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

### Hold, restore, release

The release is a change of the target's chart values, so it goes through the tool that applies them. With Argo CD:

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
([why, and what `argo-sync` requests](../procedures/switchover/argo-cd/README.md#releasing-held-applications)).

With Flux, the same steps use the [Flux actions](../procedures/switchover/flux/README.md):

| Step | With Flux |
| --- | --- |
| The release | `git-commit-and-wait` waits for the Kustomization that applies the values: `waitResource: kustomize.toolkit.fluxcd.io/kustomizations`, `revisionField: status.lastAppliedRevision` |
| `argo-await-synced`, `argo-sync` | `flux-await-ready` with the held namespaces' Kustomizations |

Flux needs no sync request: its controller applies a Kustomization again at its `retryInterval` (its `interval` when
unset) after a failed apply, whether or not the revision changed. Another tool that applies the cluster's
configuration needs an action of your own that waits for that tool
([Actions and policies for your tools](#actions-and-policies-for-your-tools)).

## End a switchover

Each command takes `--plan ... --in <dir>`. A run that was retired, discarded, rolled back or abandoned does not run
again.

| Command | Runs | When |
| --- | --- | --- |
| `switchover rollback` | Each action's `undo`, newest first, then the plan's `rollback` steps. A step without an undo is left as it is and reported | Until the source is retired |
| `switchover retire` | The plan's `retire` steps, which remove the source, behind their own confirmation | After the run succeeded and was not rolled back; in `adopt` mode only once the run froze the source, so the source cannot act on what the target took over while the source is removed |
| `switchover discard` | A `fresh` plan's `discard` steps, which remove the target instead, behind their own confirmation; the source was never touched | `fresh` mode, until the source is retired |
| `switchover abandon` | No step: it gives back the run's Leases and closes the run | A run that cannot go on |

!!! warning
    Delete a cluster as a whole, through its provisioning owner, never its objects one by one: their finalizers would
    delete external resources and records.

When a run succeeds, is rolled back or retires its source, it writes its record, a `Switchover` named after the run's
ID, into the target with the target's API binding, so the target's console lists it under
[**Switchovers**](reference/web-status-and-api.md). A target without the kind gets no record; the journal stays the
run's record.

### Discard a target that is gone

Mark the discard step that deletes the target cluster as a whole with `removesTarget: true`. Once that step is done,
the run's Lease is gone with the cluster, so the discard does not try to give the Lease back, and a resumed discard
does not try to take one through an API name that may still answer for a while after the cluster is gone.

A target removed before that step ran, by a discard interrupted after its delete or by hand, no longer answers. An
unanswered API is no proof that the cluster is gone, so by default the discard fails, as it does on a target that is
only unreachable for a while. Give the step a check that proves the cluster is gone:

```yaml
goneWhen: {actionRef: <action>, with: {...}, bind: {...}}
```

The action's run command must exit 0 only on your hosting's positive answer that the cluster does not exist, such as
a lookup of the cluster by its ID that finds none. An authorization error is no such answer.

| The target's API | The check | The discard |
| --- | --- | --- |
| Answers | Never runs | Checks and leases the target as every command does |
| Does not answer | Exits 0 | Records the check's output as the proof in the journal (`targetGone`), goes on without the target's platform check and Lease, and runs the step |
| Does not answer | Exits otherwise | Fails, as it does without a check |

The check binds your hosting's credentials. It may bind the target's API binding to read what that binding records,
such as an address that names the cluster by its ID; an answer of the target's API is never the proof.

### Abandon a run

`switchover abandon --plan ... --in <dir>` closes a run that cannot go on, such as one whose plan changed in a
failed action with an undo, which neither `run` nor `rollback` nor `discard` takes.

- It gives back the Leases the run holds in every cluster, each only while this run holds it; a Lease another run
  holds stays.
- It records the abandonment in the journal and closes the run: `switchover status` shows it as `Abandoned`, and
  `run`, `rollback`, `retire` and `discard` refuse it.
- It runs no step and takes the plan of the run's name as it is now. Give `--bind` for each cluster whose binding
  came from a secret output.
- A Lease it cannot give back, in a cluster that refuses or whose keys are not given, keeps the run open: run
  `abandon` again once it can.
- It refuses a run with actions whose undo has not run (those that succeeded, failed or were interrupted, as a
  rollback would undo them) and names them. Take their effects back with `rollback`, or remove a fresh run's target
  with `discard`, instead.
- `--leave-effects` abandons the run all the same. The journal records the actions whose effects it left, and
  `switchover status` shows them.

## Actions and policies for your tools

A tool for which the repository ships no recipe needs a policy document and `SwitchoverAction`s with their
`ClusterBackupRuntime`, and no change to the program. The
[switchover recipes'](../procedures/switchover/README.md) actions and the cluster-state procedure's `policies/`,
which classify the objects of the tools they are named after, are written the same way as your own.

!!! note
    An action that changes something a configuration manager owns must ask that manager: with a commit and a wait
    (`git-commit-and-wait`), the manager's documented pause, or a person's confirmation. It must never patch a live
    object the manager would revert.

## Move names between clusters

In `fresh` mode both clusters run at once, so a name that moves needs one owner at every moment.

1. Let each cluster publish only names that carry its own label (`app.cluster-a.example.com`), each with its own DNS
   registry owner.
2. Make every name that moves an alias that your infrastructure code owns and points at one cluster's name.
3. Switch with one reviewed change: `git-commit-and-wait`, or `dns-alias` where the zone takes signed updates. The
   action's undo reverts the change.

Where your DNS provider has weighted records, a weighted record set per cluster shifts traffic gradually instead.
Certificates for an alias must exist in both clusters before the switch.

!!! warning
    Do not hand a record over between two DNS controllers or migrate a registry owner in a shared zone: the records
    disappear or alternate during the handover.

## Limits

- **Data loss in `fresh` mode.** A `fresh` switchover loses what the source wrote after the restored points. A `backup`
  step right before the `data` step shrinks the loss to what the source writes during the restore. A write stop through
  the apps' owner, then a `backup` step with `final: true`, makes the loss zero at the cost of downtime for the backup
  and the restore. The switchover does not replicate; a store's own replication, set up and cut over by actions you
  write, is the way to shorter downtime.
- **No merge.** From the restored points on, the two clusters' data diverge; the switchover merges nothing.
- **Downtime in `adopt` mode.** An `adopt` switchover means downtime from the freeze until the release wave that
  moves the traffic, and its rollback cannot undo what the target did to the external stores.
- **A pause is cooperative.** A controller that ignores the pause, or a person with credentials, can still act on an
  external resource. The freeze also scales controllers down; only revoking their credentials, a step you add, rules
  that out.
- **The policy.** The classification is only as good as the policy. Review `switchover plan`'s classes and unmatched
  objects against a real point before the first run.
- **Outside both clusters.** No restore reaches the systems that refer to the source (allow lists, a peer's VPN,
  monitoring) or DNS caches: add a step for each one you know.
