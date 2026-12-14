# Switchover plans and runs

This page lists what a `SwitchoverPlan`'s steps do, the forms of its bindings, the states of a run and its steps, what
a resumed run does, and the exit codes of `yoink --offline switchover`. It is for the person who writes, reviews or
runs a plan and needs an exact fact. [How a switchover works](../switchover.md) explains the design, and the
[how-to guides](../how-to/switchover/write-a-plan.md) give the steps.

The schemas are generated: [SwitchoverPlan](../resources/switchoverplan.v1alpha2.md) lists every field of a plan,
[SwitchoverAction](../resources/switchoveraction.v1alpha2.md) every field of an action, and
[Switchover](../resources/switchover.v1alpha2.md) every field of a run's record. All three kinds are cluster-scoped,
in `backup.yoink-backup.org/v1alpha2`.

## Commands

[Commands](commands.md) has the synopsis of each command.

| Command | What it does |
| --- | --- |
| `switchover plan` | Checks the plan and prints the review document; changes nothing |
| `switchover run` | Runs the phases `provision`, `restore`, `precheck`, `freeze`, `activate` and `verify` in order, up to `--until` |
| `switchover rerun` | Starts another attempt of a `fresh` run on the target it provisioned: undoes the last attempt's actions after `provision`, then runs `reset` and the phases after `provision` again ([Reruns](#reruns)) |
| `switchover status` | Prints the journal of the run in `--in` |
| `switchover rollback` | Runs each action's `undo`, newest first, then the plan's `rollback` steps |
| `switchover retire` | Runs the plan's `retire` steps |
| `switchover discard` | Runs a `fresh` plan's `discard` steps |
| `switchover abandon` | Gives back the run's Leases and closes the run; runs no step |
| `switchover release-lease` | Gives back a run's Leases and leaves the run open; runs no step ([End a run](../how-to/switchover/end-a-run.md#give-back-a-runs-leases)) |

`run`, `rerun`, `rollback`, `retire` and `discard` take the same options:

| Option | What it does |
| --- | --- |
| `--plan <file>` | A file of the plan, its actions, runtimes and binding formats (repeatable) |
| `--in <dir>` | The run's private directory on an encrypted disk: empty for a new run, the run's to resume |
| `--until <phase>` | The last phase `run` or `rerun` runs (default `verify`); `reset` too in an attempt after the first |
| `--bind <binding>=<dir>` | A binding's directory of key files (repeatable) |
| `--confirm <phase>.<step>=<phrase>` | A confirmation given ahead, for a run another tool drives (repeatable); `rerun=<phrase>` gives a rerun's |
| `--resolve <phase>.<step>=done\|redo` | Tells the run whether an interrupted step took effect, when the run cannot find out itself |
| `--bundle <OCI layout>` | A recovery bundle's OCI layout, tried for the steps' images before any registry (repeatable, in order) |
| `--engine podman\|docker\|kubernetes` | The container engine; by default podman when it is on the `PATH`, else docker. `kubernetes` runs each container as a Pod ([The Kubernetes engine](#the-kubernetes-engine)) |
| `--worker <file>` | The Linux `yoink` binary that the procedure steps run; on Linux, this program by default |
| `--catalog <file>` | The current declarations (JSON or YAML): the procedures' extra actions and replacements |
| `--identity <file>` | The escrowed key the points are fetched with; without it and `--master` the program asks for the key |
| `--master <file>` | The source's restore master the points are fetched with, instead of `--identity` ([The restore master](offline-restore.md)) |
| `--point <namespace>/<data set>=<point>.tar` | A point restored before (`--offline restore`), taken instead of fetching it (repeatable) |
| `--lease-namespace <ns>` | The namespace of the run's Leases (default `kube-system`); with `""` the run takes no Lease |
| `--lease-duration <duration>` | How long a Lease holds a cluster after the run renewed it last (default `15m`, at least `5m`); a command renews its Leases every minute while it runs |
| `--accept-plan-change` | Takes a plan that changed in steps the run has not done; for `rollback` and `discard` also in steps that ran, for `rerun` also in the phases it repeats ([A changed plan](#a-changed-plan)) |

`run` and `rerun` also take `--keep-going` ([Keep going past failed checks](#keep-going-past-failed-checks)), and `abandon`
takes `--leave-effects`. `plan` takes `--plan`, `--bind`, `--identity`, `--master`, `--catalog`, `--worker` and
`--engine` as above, and two options of its own:

| Option of `plan` | What it does |
| --- | --- |
| `--json` | Prints the review document as JSON |
| `--point <point>.tar` | The point of the objects' data set that the review classifies, instead of the newest one; `--point none` classifies no point |

### The Kubernetes engine

`--engine kubernetes` runs each container as a Pod of a namespace, for a program that runs in a Pod itself and has no
container engine, such as a scheduled run. The program and its Pods share one PersistentVolumeClaim: the run's
directory (`--in`) and `TMPDIR` lie on it, and every directory a container mounts becomes a `subPath` of the claim.

| Environment variable | What it names |
| --- | --- |
| `YOINK_ENGINE_CLAIM` | The PersistentVolumeClaim |
| `YOINK_ENGINE_ROOT` | Where the program mounts the claim |
| `YOINK_ENGINE_NODE` | The node of the program's Pod, from the downward API (`spec.nodeName`); the Pods run there, beside the claim's volume |
| `YOINK_ENGINE_NAMESPACE` | The Pods' namespace; by default the program's own |

| Of a container | As a Pod |
| --- | --- |
| Security | Pod Security `restricted`: a non-root user (the program's own user and group, the owner of the claim's files), RuntimeDefault seccomp, no privilege escalation, every capability dropped but those the runtime adds |
| Image | Pulled by the kubelet from the runtime's registry by digest; a recovery bundle (`--bundle`) is refused |
| Standard streams | Through named pipes in the claim, which `yoink engine-exec` connects in front of the entrypoint; the program's own build is copied into the claim for that |
| A file outside the claim | Copied into the claim when it is mounted read-only, such as `--worker`; any other mount outside the claim is refused |
| Network `none` | A NetworkPolicy that lets nothing in or out |
| Network `default`, `host` | The namespace's Pod network |
| An engine network | A NetworkPolicy over the Pods that joined it, which reach each other and DNS, and anything else unless the network is internal; an alias is a headless Service of its name |
| A container that joins another | A further container of that container's Pod |
| Secrets in the environment | From a Secret of the Pod, never in the Pod's spec |

The program's service account needs, in that namespace: `create`, `get` and `delete` on `pods`, `secrets` and `services`,
`update` on `secrets`, `create` and `get` on `pods/exec`, `get` on `pods/log`, and `create` and `delete` on
`networkpolicies` of `networking.k8s.io`. A container that does not start within five minutes, such as one whose image
cannot be pulled, fails with the kubelet's reason.

### Exit codes

| Code | Meaning |
| --- | --- |
| 0 | The command did what it was asked to: `plan` found no problem; `run` or `rerun` succeeded or stopped at `--until`; `rollback`, `retire`, `discard` or `abandon` closed their part of the run; `release-lease` gave back what the run held; `status` printed the journal |
| 1 | `plan` found a problem that keeps the plan from running. A step failed (with `--keep-going`, any check), a signal interrupted the run, a confirmation was not given, or the command refused the plan, the run or a cluster. `status` found no journal |
| 2 | The command line is wrong: an unknown command or option, or a missing `--plan` or `--in` |

## Phases

A plan's `spec.phases` holds the steps of `provision`, `reset`, `restore`, `precheck`, `freeze`, `activate`, `verify`,
`rollback`, `retire` and `discard`. [Phases](../switchover.md#the-phases) says what each is for and which command runs
it. Only a `fresh` plan has `reset`, which takes `action`, `confirm` and `reset` steps; a `reset` step belongs to no
other phase.

## Step types

| Type | What runs |
| --- | --- |
| `action` | A `SwitchoverAction` in its runtime, with the step's parameters (`with`) and bindings (`bind`) |
| `procedure` | An action of a point's frozen procedure (`restore`, `verify` or an extra action such as `compare`), with parameters set for the step (`set`, each a list of arguments as the procedure declares it) |
| `data` | A restore of each mapped data set's point into the target's store |
| `backup` | Backups on request in the source, awaited until they are sealed and copied |
| `confirm` | Nothing: the run waits until a person confirms |
| `reset` | In `reset` only: each mapped data set's target store put back for the attempt's `data` step ([Reset steps](#reset-steps)) |

### Action steps

An action step runs in its runtime's image with a read-only root, every capability dropped but the runtime's, and no
network unless the step names one.

| Path in the step | What it holds |
| --- | --- |
| The runtime's mount path | The runtime's files, read-only |
| `/work` | The step's work directory |
| `/work/out` | Its outputs |
| `/work/record.json` | Its record for the undo |
| `/tmp` | A private directory |
| `/bindings/<name>` | Each binding's keys, with its format's environment variables; absent for an optional binding whose source step has not succeeded ([Bindings](#bindings)) |

| Output | Where it goes |
| --- | --- |
| Plain | Into the journal |
| Binding | It becomes the plan binding that names it as `from` |
| Secret | It stays in the program's memory only and is removed from the disk |

An action step with `where: target` or `where: source` runs as a Pod in the namespace the step names, in that cluster,
started with the person's binding.

| Part of the Pod | Where it comes from |
| --- | --- |
| Image | The runtime's, from its registry |
| The runtime's files | A ConfigMap of the run |
| Bindings | A Secret of the run |
| Security context | The platform's |
| `/work`, `/tmp` | Empty |

The Pod's output goes to the step's log; such an action declares no file outputs. The run removes the Pod, the
ConfigMap and the Secret when the Pod has ended.

### Procedure steps

A `procedure` step runs an action of a point's frozen procedure (or the current declaration that replaces it, from
`--catalog`), as `yoink --offline replay --action` does: `restore`, `verify` or an extra action such as `compare`,
`freeze`, `release` or `reconcile`.

| Part of the step | How it works |
| --- | --- |
| `point` | `latest`, `final` (the point the run's final backup took) or a run's ID |
| Fetching the point | Once per run, with the offline restore from the plan's repositories, as for `--offline restore`: the escrowed key from `--identity` or asked for, or the key `--master` derives, the object storage key from `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` |
| `--point <namespace>/<data set>=<point>.tar` | Takes a point restored before instead |
| `bind` | Maps the procedure's bindings (such as `targetWriter`) to the plan's, so the procedure's steps act on the bound cluster |
| Network | A step that binds a cluster joins the engine's default network unless the step names another; a step that binds nothing reaches no network |

A restore that wrote nothing of its point, as its procedure's `restoredCount` output reports it (the cluster-state
procedure's `restored`), leaves the step `Succeeded` with the reason `RestoredNothing`. The step's progress line,
`switchover status` and the run's last lines name the reason:

```text
restore.objects: succeeded, restored nothing: restore-1 reported 0 objects
```

With `requireRestored: true` the step fails instead.

### Data steps

A `data` step restores each pair of `spec.data.map` it selects (all by default) from the source's point into the
target's store, through the target's own platform. This program restores data via the cluster only (`via: cluster`).
The step binds `reader` and `master`. It works in this order:

1. **Find the points.** From the workstation, it finds each pair's point in the plan's repositories: the newest
   complete one, the run's final point (`final`, which a `backup` step with `final: true` took), the point of a run,
   or a point by its ID. It reads them with the workstation's credential from `AWS_ACCESS_KEY_ID` and
   `AWS_SECRET_ACCESS_KEY`, as the run's procedure steps fetch their points, and with the `reader` binding (keys
   `access_key` and `secret_key`) only when the environment carries no credential.
2. **Create the import.** With the target's API binding, the person's own, it creates a `ClusterBackupImport` that
   lists the pairs and lasts just under a day, with two Secrets in the platform's namespace: the reader credential,
   and the decryption keys of the source namespaces the pairs name, derived from the `master` binding (key `master`,
   the source's restore master). No other namespace's key leaves the workstation.
3. **Restore.** It creates a `Restore` with `mode: into` and `import` for each pair and waits until each has ended.
   Restore admission admits such a Restore only for a person who may update the target store and use the import. The
   Restores stay as the run's records. A failed Restore fails the step after every pair ran. The pairs restore in
   the order their `after` gives ([The order of the pairs](#the-order-of-the-pairs)).
4. **Clean up.** When the step ends, whatever its outcome, it removes the import and its Secrets.

In an attempt after the first ([Reruns](#reruns)), each Restore carries `import.replace: true`, and the step refuses,
before it creates anything, a pair that no `reset` step of the attempt reset.

The target holds the reader credential while the step runs. The `reader` binding serves the import in the target
cluster; the workstation's own reads use the environment's credential.

### The order of the pairs

A pair's `after` lists other pairs of the map, each by its `from`, whose restores must have succeeded before its own
starts:

```yaml
spec:
  data:
    map:
      - {from: shop/database, to: shop/database}
      # the web service that serves the states' store writes to the database
      - {from: shop/states, to: shop/states, after: [shop/database]}
```

| Pair | What the step does |
| --- | --- |
| Without `after`, or every pair before it restored | Starts at once: such pairs restore at the same time |
| With `after`, once every pair before it succeeded | Adds the target data set's name to the annotation `yoink-backup.org/store-servers-released` of its target namespace, waits until the store servers its DataSet declares (`spec.storeServers`) are ready, then creates its Restore |
| A pair before it did not succeed | Starts nothing and fails the step, after every other pair ran: `<from> into <to> (not started: <pair> did not succeed)` |
| A pair before it that the step does not select | Counts as restored when a Restore of the run, labelled `yoink-backup.org/switchover`, restored it, as an earlier data step's do |

The annotation releases the data set's store servers if the restore hold keeps them waiting
([The restore hold](#the-restore-hold)), and it stays on the namespace. At its start, the step warns about a store
server of a pair with `after` that already runs before the pairs before it are restored.

A resumed step makes the import and its Secrets again and finds its Restores by the names the run gave them:

| A Restore of that name | The resumed step |
| --- | --- |
| The run's, succeeded or still running | Keeps it |
| The run's, failed or stopped | Removes it and makes it anew, since a Restore never runs twice |
| Made by another run or a person | Fails, and leaves the Restore untouched |

### Reset steps

A `reset` step puts the target store of each pair of `spec.data.map` it selects (all by default) back for the data step
of a rerun's attempt. It binds nothing: it acts with the target's API binding. It refuses, before it changes anything:

- in the first attempt of a run;
- a target that does not declare itself the plan's drill target ([Reruns](#reruns));
- a target whose restore hold is not in place for every selected pair's namespace: the
  `ValidatingAdmissionPolicyBinding` `yoink-restore-hold` must deny through the policy `yoink-restore-hold` with the
  parameter object `yoink-restore-hold` in `spec.data.namespace`, and that `ConfigMap`'s `namespaces` must list the
  namespace ([The restore hold](#the-restore-hold)).

Then it works in this order:

1. **Hold the waiting store servers again.** It takes each pair's target data set out of its namespace's annotation
   `yoink-backup.org/store-servers-released`.
2. **Remove the earlier Restores.** It deletes the run's Restores of each pair, labelled
   `yoink-backup.org/switchover: <run ID>`, and waits until they are gone, so that the data step creates them again.
3. **Stop the writers.** It deletes every Pod of the pairs' namespaces that the hold would not admit now, and waits
   until they are gone; the hold keeps their controllers from starting them again. The Pods of the coordinator's
   accounts and of the store servers that the hold admits keep running.
4. **Record the pairs.** Its record lists each pair with the output `Reset`.

The step empties no store itself: the data step's Restores replace what each store holds, through their procedures'
into steps ([`$(restore.replace)`](frozen-procedure-steps.md)).

### Backup steps

A `backup` step creates a `Backup` in the source for each of the step's data sets, with the plan's source API binding,
as `yoink backup` does, and waits until each is sealed.

- The step records the points. With `final: true` they are the run's final points, which later steps take as
  `point: final`.
- A resumed step finds its Backups again by the names the run gave them.

### Confirm steps

A `confirm` step runs nothing and waits for a [confirmation](#confirmations).

## Step fields

[SwitchoverPlan](../resources/switchoverplan.v1alpha2.md) lists every field of a step. These fields change how the run
treats a step:

| Field | Values | What it does |
| --- | --- | --- |
| `when` | `sourceReachable`, `sourceUnreachable`; unset: always | Runs the step only while the source's API answers, or only while it does not, and skips it otherwise |
| `confirm` | `before`, `after` | Adds a confirmation before or after the step |
| `onFailure` | `stop` (default), `continue` | `stop` ends the run at the failed step; `continue` records the failure and goes on with the next step |
| `kind` | `check`, `change`; unset: derived from the step | Whether the step only checks or may change something ([Keep going past failed checks](#keep-going-past-failed-checks)) |
| `timeout` | A duration | The step's deadline. Unset: one hour for an action step and for each step of a procedure step's procedure, two hours for a backup step, six hours for each Restore of a data step |
| `where` | `workstation` (default), `target`, `source` | Where an action step runs: on the workstation, or as a Pod in that cluster, in the step's `namespace` |
| `network` | `none` (default for an action step), `default`, an engine network's name | The engine network the step joins |
| `requireRestored` | `true` | A procedure step fails when its restore wrote nothing |
| `removesTarget` | `true` | A discard step only: marks the step that deletes the target cluster as a whole ([The check that a target is gone](#the-check-that-a-target-is-gone)) |
| `goneWhen` | An action with `with` and `bind` | A `removesTarget` step only: the check that proves the target gone |

### Keep going past failed checks

A run stops at its first failed step, so a failed check hides every failure of the checks after it. With
`--keep-going`, `switchover run` goes on past a failed check and runs the checks after it, so that one run shows every
check that fails. A check changes nothing, so no later step depends on what it did; only on what it outputs. A step that
may change something depends on every step before it.

A step's `kind` says which it is. Without one, the step's type decides:

| Step | Kind without `kind` | `kind: check` |
| --- | --- | --- |
| An action step whose action is `readOnly` | `check` | Taken |
| Any other action step | `change` | Taken, unless the action has an `undo` |
| A procedure step of the action `verify` | `check` | Taken |
| A procedure step of an extra action, such as `compare` | `change` | Taken |
| A procedure step of the action `restore` | `change` | Refused |
| A `data`, `backup` or `confirm` step | `change` | Refused |

`kind: change` is taken for every step. The actions the recipes ship that only read, wait or report declare
`readOnly: true`, such as `smoke-http`, `wait-condition`, `wait-rollouts`, `argo-await-synced` and `tofu-plan`. The
review document marks each check (`a check`).

Once a check failed, a run with `--keep-going` treats each later step as follows:

| The later step | What the run does |
| --- | --- |
| A check that takes nothing from a failed step | Runs it |
| A check that binds a binding which comes from the output of a step that failed or did not run, unless `--bind` gives the binding or the action's binding is `optional` | Leaves it out, and prints `<phase>.<step>: not run:` and the reason |
| A step that may change something | Stops the run before it; the step stays `Pending` |

A step that may change something still ends the run when it fails, with or without `--keep-going`. A run that went on
past a failed check ends `Failed` and exits 1, with an error that names every failed check, every check it left out
and the step before which it stopped. The journal records each failed check as `Failed` and its phase as `Failed`; a
resumed run runs the failed checks and the checks it left out again, as it runs any failed or pending step, and
`--resolve` works as for any interrupted step. The last lines of `run`, `rollback`, `retire`, `discard` and `abandon`
name each step the journal records as failed, with its error and its log:

```text
run sw-20270114t091500z-1a2b: Failed
  verify.shop-answers: failed: run exited with code 1 (its output: <private dir>/logs/verify-01-shop-answers.log)
    log: <private dir>/logs/verify-01-shop-answers.log
```

An action step's log is `<private dir>/logs/<phase>-<nn>-<step>.log`; for any other step the line names its directory,
`<private dir>/steps/<phase>-<nn>-<step>`, which holds a procedure step's replay with its logs.

## Bindings

A plan's `spec.bindings` declare each binding with the `ClusterBindingFormat` of its keys. A binding's keys come
from a directory given with `--bind <binding>=<dir>`, or from the output of an earlier action step that the binding
names as `from`.

- `required: false` only shows a binding as optional in the review. The run asks for a binding only when a step uses
  it.
- A binding that came from a secret output is gone once the program exits; a resumed run takes it from `--bind`.
- An action's binding marked `optional: true` is absent from a step when the plan binding it names comes from a step's
  output (`from`), no `--bind` gives it, and that step has not succeeded in the run (it never ran, failed or was
  skipped). The step then runs without `/bindings/<name>` and its format's environment variables, and its log says so
  in one line. The review document lists such a binding under its step. A binding that is not optional fails the step
  in that case, and a secret output of a step that succeeded still needs `--bind`, optional or not, because its value
  exists.

### Forms of a Kubernetes API binding

A binding of the format `kubernetes-api`, such as the plan's `source.apiBinding` and `target.apiBinding`, is a
directory in one of two forms:

```text
<dir>/server       https://api.<cluster>.example.com:6443
<dir>/token        a bearer token that lasts the whole run
<dir>/ca.crt       the API server's CA (PEM), optional

<dir>/kubeconfig   a kubeconfig whose current context's user is an exec credential plugin
```

| Form | Suits | Rules |
| --- | --- | --- |
| Static | A service account token that outlives the run | An action that stores the token elsewhere, such as `argo-register-cluster`'s `cluster` binding, needs this form with a lasting token and refuses one that expires |
| Kubeconfig | A person's own sign-in, whose tokens may last minutes while a run lasts hours | See below |

The kubeconfig's user is a `client.authentication.k8s.io/v1` (or `v1beta1`) exec plugin, such as an OIDC login.

- The plugin runs on the workstation with its arguments and environment, non-interactively and with no standard
  input. Its messages (a sign-in URL, a device code) appear marked as the plugin's.
- A plugin that signs in through a browser or a device code works. The run refuses a plugin whose `interactiveMode`
  is `Always`.
- The kubeconfig names its files (the CA, the plugin) by absolute path, or embeds the CA as
  `certificate-authority-data`.
- The plugin hands out tokens, not client certificates.

[How the run renews an API binding's token](../switchover.md#how-the-run-renews-an-api-bindings-token) says how the
run and its steps get the plugin's tokens.

## The `objects` settings

The plan's `objects` name the data set whose procedure restores the objects. That procedure receives the plan's object
settings through the parameters that `objects.parameters` names. A step's `set` overrides those settings, and a
setting whose parameter is not named reaches no step.

| `objects.parameters` | The procedure's parameter receives |
| --- | --- |
| `policy` | The policy documents, each a path as the step sees it |
| `mode` | The plan's mode |
| `unmatched` | What happens to an object no class takes (`fail` by default) |
| `run` | The run's ID |

`objects.check` names the procedure's extra action that classifies a point, and the file in `/work` to which that
action writes its report: a JSON object whose `unmatched` lists the objects no class takes and whose `failed` maps an
object to why it does not restore.

`objects.policy` lists the object restore's policy documents in merge order. The first matching class and identity
rule decides. An entry is one of:

- a path inside the procedure's runtime, beginning with `/`, such as `/procedure/policy-argo-cd.json`;
- a file beside the plan;
- a document inline.

The run hands a file beside the plan or an inline document to the step as `/work/policies/<n>.json` (n its place in
the list), so a point that froze an older procedure merges the documents in the plan's order too.

## Problems the review reports

`switchover plan` names each problem that keeps the plan from running:

- an action, runtime or binding format the files do not declare;
- a step that binds too little, or a binding of another format;
- a parameter the action lacks or of the wrong type, or a value the parameter's `enum` does not take (for a list,
  each item);
- a binding used before the step that provides it;
- a mode's rule broken: a `fresh` plan gives the target a cluster name of its own and has no `freeze` steps, an
  `adopt` plan gives the target the source's cluster name;
- a condition a waited-for kind never sets;
- a pair that comes after itself, after a pair the map does not map, or after pairs that come after it in a cycle;
- a data step that selects a pair without a pair it comes after, when no earlier data step selects that pair;
- a point the review cannot fetch;
- an object no policy class takes under `unmatched: fail`;
- a transform that failed, under any `unmatched` setting;
- with `--bind`, a cluster whose Yoink! does not accept what this program writes there.

An action that waits on a condition names the parameters of the resource and the condition in its `waits` (as
`wait-condition` does), and the review refuses a condition the resource's kind never sets.

| The review knows a kind from | The conditions it accepts for that kind |
| --- | --- |
| A CRD with the annotation `backup.yoink-backup.org/condition-types` (the platform's CRDs carry it) | Only the condition types the annotation lists |
| A CRD without the annotation whose status has `conditions` | Any condition |
| A CRD whose status has no `conditions` | No condition |
| No CRD | Any condition: the kind is not checked |

The review reads a `CustomResourceDefinition` among the `--plan` files, else the platform's own CRDs.

!!! note
    A DataSet sets no `Ready` condition: a wait on a DataSet uses `field` on its
    `status.enrollment.state=Registered`, and a wait on a Backup its `status.phase`.

## The journal

`switchover.json` in the `--in` directory records every step, attempt, exit code, output and confirmation.

```text
<private dir>/switchover.json                    the journal
<private dir>/logs/<phase>-<nn>-<step>.log       a step's output (<nn> its place in the phase, from 01)
<private dir>/logs/<phase>-<nn>-<step>-check.log its action's check
<private dir>/logs/<phase>-<nn>-<step>-undo.log  its action's undo
<private dir>/attempts/<n>/steps/<phase>-<nn>-<step>  a step of attempt <n> after provision, as a rerun closed it
```

| Entry of the journal | What it records |
| --- | --- |
| `checks` | Per command, each cluster the command checked, leased without a platform check, or skipped, with the reason. The command prints the clusters it leased without a check and those it skipped |
| `builds` | Each Yoink! build (the program's version) that ran the run's commands, with the time that build first ran one. One entry means one build ran the whole run. A command of another build than the last recorded one says so |
| `targetGone` | The output of a `goneWhen` check that proved the target gone |
| `earlierPlan`, of a step | The digest of the plan a finished step ran under, when a `discard` or `rollback` took a change of that step |
| `attempt` | The number of the run's current attempt at the phases after `provision`: absent for the first, one more for each `rerun` |
| `attempts` | The earlier attempts, oldest first: each one's number, outcome, the confirmation of the rerun that closed it, its phases with their steps (each action the rerun took back as `Undone`) and `undone` once every undo ran |

### States

| State | Of | Meaning |
| --- | --- | --- |
| `Pending`, `Running` | step, phase, run | Not started; at work |
| `Succeeded` | step, phase, run | Done. A restore that wrote nothing carries the reason `RestoredNothing` |
| `Failed` | step, phase, run | It failed. A failed step ends the run there unless its `onFailure` is `continue`, or it is a check and the run keeps going ([Keep going past failed checks](#keep-going-past-failed-checks)) |
| `Interrupted` | step, phase, run | A signal (Ctrl-C or SIGTERM) stopped it; the run resumes with the same `--in` |
| `Skipped` | step | Its `when` did not hold |
| `Undone` | step | A rollback or a rerun ran its action's `undo` |
| `Stopped` | run | It ended at `--until`, before `verify` |
| `RolledBack`, `Discarded`, `Abandoned` | run | Closed by that command; the run does not run again |
| `Retired` | record | The run retired its source |

### The run's record

The run writes its journal, without what only the workstation needs, as a `Switchover` into the clusters the plan's
`records` names ([The run's record](../switchover.md#the-runs-record)):

| `records` | Where the record goes |
| --- | --- |
| `both` (default) | The target and the source, each once the run has its API binding |
| `target` | The target only; the plan needs `target.apiBinding` |
| `source` | The source only; the plan needs `source.apiBinding` |

| Field of the record | What it holds |
| --- | --- |
| `phase`, `step` | The phase and the step (`<phase>.<step>`) the run is at, or reached last |
| `updated` | When the run wrote this copy: on every change of a state, and every 20 to 30 seconds while a command goes on and nothing changes |
| `recordedIn` | `source` or `target`: the cluster this copy lies in |
| `started`, `ended`, of a step | The start and end of the step's latest attempt |
| `timeout`, of a step | How long an action step may run |


### What a resumed run does with a step

| The step | On resume |
| --- | --- |
| Succeeded or was skipped | Never runs again |
| Failed | Runs again |
| Waited for a confirmation | Asks again |
| Was interrupted, its action has a `check` | Runs the `check`: exit 0 means done, any other exit runs the step again |
| Was interrupted, no `check`, the action is `idempotent` | Runs again |
| Was interrupted, neither | The run stops until `--resolve <phase>.<step>=done` or `=redo` says what happened |
| A procedure, data or backup step that was interrupted | Runs again: the object restore skips what exists, and a data or backup step finds its Restores or Backups by the names the run gave them |

### A changed plan

The journal pins the plan's digest. The digest covers what the run executes:

- the plan;
- the actions its steps name (a `removesTarget` step's `goneWhen` included) with their runtimes (image and inline
  scripts);
- its bindings' formats;
- the content of its policy documents beside the plan or inline. A document named by a path inside the procedure's
  runtime belongs to the point, whose ID pins it. The run hands its steps the policy documents as it read them with
  the plan.

An action, runtime or format no step names is not part of the digest. The journal also pins each step's digest, and
`--accept-plan-change` takes a plan that changed only in what the run has not done, and for `rollback` and `discard`
also in some steps that ran:

| What changed | With `--accept-plan-change` |
| --- | --- |
| A phase the run has not started | Taken |
| A pending, failed or interrupted step of a started phase | Taken; a failed or interrupted step may have acted in part and runs again |
| A failed or interrupted action with an undo, in a phase `run` takes | Refused by `run`, which would run it again and leave a later rollback to undo with the changed undo what the earlier definition may have done in part; taken by `rollback`, which undoes it as the plan now defines it, and by `discard`, which runs it no more |
| A failed or interrupted step of `retire`, `rollback` or `discard` | Taken: no rollback undoes these steps |
| A step that is running, or a new order of the steps that ran | Refused |
| A step that succeeded or was skipped | Refused by `run` and `retire`; taken by `rollback` and `discard`, which run none of the run's steps again |
| A step that succeeded and whose undo a rollback would run | Refused by `rollback`, which would run the changed undo |
| Any step of a started phase, when an older program wrote the journal (no step digests) | Refused |

A `rerun` takes a change of the phases it repeats on `--accept-plan-change`, as a `rollback` does: it refuses a step
that succeeded and whose undo it runs. It refuses a change of a step of `provision` that took effect, as `run` does.
It records the plan only once the person confirmed it.

A `discard` or `rollback` that took a change of a step that ran, such as a fix of an action's code that a discard step
needs after an earlier step used the action, records each such step with the digest of the plan it ran under
(`earlierPlan`). `switchover status` names each such step, and `run` refuses the run from then on. A rollback that
undoes a failed or interrupted action as the plan now defines it prints
`<phase>.<step>: undo, as the plan now defines it: the step failed under the earlier plan <digest>` (`interrupted` for an
interrupted action). `abandon` takes the plan of the run's name as it is now.

## Confirmations

At a confirmation the run prints the message and the outputs the step names in `show`, and waits for the phrase: the
run's ID unless the step sets another in `phrase`. The journal records who confirmed and when. There are three kinds:

- a `confirm` step;
- a step's `confirm: before` or `confirm: after`;
- the built-in points before the first step of `freeze`, `retire` and `discard`, and before a `rerun` changes
  anything (`--confirm rerun=<phrase>`).

`--confirm <phase>.<step>=<phrase>` gives a confirmation ahead; the run refuses a phrase that is not the step's.

## Reruns

`switchover rerun` starts another attempt of a run at the phases after `provision`, on the target the run provisioned.
It refuses, before it changes anything:

| What it refuses | Why |
| --- | --- |
| An `adopt` run or plan | An adopt target is the source's successor |
| A run that `rollback`, `retire`, `discard` or `abandon` ended, or one whose `discard` started | Its target is gone or all there is |
| A run whose `provision` has not succeeded | A rerun repeats only what comes after it: `run` goes on instead |
| A run with an action of `activate` that ran | Its target took over |
| A plan without `spec.data.namespace` | The target declares itself a drill target in that namespace |
| A plan with a pair that a `data` step restores and no `reset` step selects | That store holds what an earlier attempt wrote |
| A target whose API binding signs in to the source's API server | It is the source |
| A target that does not declare itself the plan's drill target | It may serve someone |

A cluster declares itself a drill target with the chart value `switchover.drillTarget: true`. The chart then renders
the `ConfigMap` `yoink-drill-target` in its namespace, whose key `cluster` holds the chart's `cluster.name`, and starts
the coordinator with `--drill-target`. The rerun reads the `ConfigMap` in `spec.data.namespace` and refuses one that
is absent or names another cluster than `spec.target.cluster`. A `reset` step checks it again.

Once the person confirms, the rerun works in this order:

1. **Close the attempt.** It moves the phases after `provision` into the journal's `attempts`, with who confirmed, and
   their step directories below `attempts/<n>/steps`. It records the plan as it is now.
2. **Undo the closed attempt.** It runs the `undo` of each of the attempt's actions that succeeded, failed, ran or was
   interrupted, newest first, in the directory the action ran in, and records it `Undone`. An action without an undo
   is left as it is. A failed undo stops the rerun; `switchover run` with the same `--in` takes the undo up again
   before any step.
3. **Run the attempt.** It runs `reset`, then `restore`, `precheck`, `freeze`, `activate` and `verify`, up to
   `--until`. `switchover run` with the same `--in` resumes an interrupted attempt as it resumes a run.

`switchover rollback` of a run with earlier attempts undoes the current attempt and `provision`; `switchover discard`
removes the target as after a single attempt.

A Restore with `import.replace: true` restores only in a cluster whose coordinator runs with `--drill-target` and only
in a namespace that the restore hold's parameter object lists; any other fails before it fetches. Its into steps read
`$(restore.replace)` as `true`.

## The check that a target is gone

A discard step with `removesTarget: true` deletes the target cluster as a whole. Once that step is done, the discard
does not give the target's Lease back, and a resumed discard does not take one. The step's `goneWhen` names an action
whose run command exits 0 only on the hosting's positive answer that the cluster does not exist:

| The target's API | The check | The discard |
| --- | --- | --- |
| Answers | Never runs | Checks and leases the target as every command does |
| Does not answer | Exits 0 | Records the check's output as the proof in the journal (`targetGone`), goes on without the target's platform check and Lease, and runs the step |
| Does not answer | Exits otherwise | Fails, as it does without a check |

## The restore hold

The chart value `switchover.holdNamespaces` of the target cluster lists the held namespaces. A rerun's `reset` step
changes the stores of held namespaces only ([Reset steps](#reset-steps)). With a list that is not
empty, the chart renders three objects named `yoink-restore-hold`: the `ValidatingAdmissionPolicy` (the static file
`deploy/charts/yoink/files/policies/restore-hold.yaml`), its `ValidatingAdmissionPolicyBinding`, and its parameter
object, a `ConfigMap` in the release's namespace. With an empty list, the normal setting, the chart renders none of
the three, and the cluster admits every workload. Without the parameter object, or with an empty `namespaces` in it,
the policy holds nothing.

In exactly the held namespaces:

| Request | Outcome |
| --- | --- |
| Create or change a `Deployment`, `StatefulSet`, `DaemonSet`, `ReplicaSet`, `Job` or `CronJob` | Refused, unless the requester is the coordinator's ServiceAccount (`system:serviceaccount:<release namespace>:yoink-coordinator`), which creates every Job of a Restore, an import's included. The job controller and the garbage collector may update the coordinator's Jobs too |
| Create a `Pod` | Refused, unless it runs as one of the coordinator's accounts: `yoink-step`, `yoink-prepare`, `yoink-seal`, `yoink-fetch` or `yoink-target` |
| Delete | Allowed |
| A scheduled Backup or a restore test | The scheduler starts none there ([Held namespaces](copier-and-age-reader.md#held-namespaces)), so no run's Pods meet the hold |
| A Restore's own Jobs, the data step's included | Run as before |

A refusal names the hold and how to release it.

The hold admits a store server, a workload that a DataSet's `storeServers` declares, only when both halves agree: the
hold lists it under its data set (`switchover.holdStoreServers`, each entry
`<namespace>/<data set>/<kind>/<name>`), and its pod template carries the label
`yoink-backup.org/store-server: <data set>`.

- The same applies to its ReplicaSet (by the Deployment that owns it) and its Pods (by their StatefulSet or their
  ReplicaSet's Deployment), which take the label from the template.
- Every other workload of the namespace stays held: an app's writer, a new workload, one with the label that nothing
  lists, and a listed one without the label. A refusal says which half is missing.

The chart value `switchover.holdWaitingDataSets` lists data sets, each `<namespace>/<data set>`, whose store servers
wait for the data step. Such a store server and its ReplicaSet are admitted, so that their controllers keep trying to
create the Pods, but its Pods are refused until the annotation `yoink-backup.org/store-servers-released` of their
namespace names the data set. A data step adds the name once the pairs that the data set's pair comes after are
restored ([The order of the pairs](#the-order-of-the-pairs)). After a refusal, the controller tries again with its own
backoff, so a Pod can start some minutes after the release.

[Why a fresh target's writers are held](../switchover.md#why-a-fresh-targets-writers-are-held) explains the design, and
[Hold a fresh target's writers](../how-to/switchover/hold-writers.md) gives the steps.
