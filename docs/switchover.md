# How a switchover works

This page explains what a cluster switchover is, how its parts fit together and where its limits lie. It is for the
person who decides on a switchover, writes its plan or runs it, and wants to understand the design before they act.
The steps are in the how-to guides ([write a plan](how-to/switchover/write-a-plan.md),
[review a plan](how-to/switchover/review-a-plan.md), [run a switchover](how-to/switchover/run.md),
[end a run](how-to/switchover/end-a-run.md), [hold a fresh target's writers](how-to/switchover/hold-writers.md),
[write an action](how-to/switchover/write-an-action.md)), and the exact facts in
[Switchover plans and runs](reference/switchover-plans.md).

## What a switchover is

A cluster switchover moves a cluster's state and data from a source cluster to a target cluster. You run it from a
workstation, outside both clusters, with your own identity and credentials: `yoink --offline switchover`.

A switchover's steps run in upstream images pinned by digest, as a replay's steps do, and are declared in custom
resources, so the program knows none of the tools the steps drive.

| Kind | What it is |
| --- | --- |
| `SwitchoverPlan` | One switchover: mode, source, target, repositories, bindings, object policy, data mapping and the steps of each phase |
| `SwitchoverAction` | One reusable step: a runtime, a command, its parameters, the bindings it needs, its outputs, and optionally `check` and `undo` |
| `Switchover` | The record of one run, which the run writes while it runs and when a command ends, into the target, the source or both: the run's phases and steps with their times, who confirmed what, and the outcome |

The program reads the plan and the actions from files (a rendered chart, the output of `kubectl get -o yaml`, a
directory of manifests); applying them to a cluster only has its API server validate them.

The chart's [switchover recipes](../procedures/switchover/README.md) declare actions for Kubernetes, Argo CD, Flux,
crossplane.io, Git, OpenTofu and DNS as a starting point. A hosting's own actions are written the same way: a tool for
which the repository ships no recipe needs a policy document and `SwitchoverAction`s with their
`ClusterBackupRuntime`, and no change to the program.

## The two modes

A plan is either `fresh` or `adopt`.

| | `fresh` | `adopt` |
| --- | --- | --- |
| The target | A cluster of its own, built by its own configuration management from its own definition | Takes the source's place: its objects come from the source's cluster-state point, paused and held |
| The target's cluster name | Its own | The source's |
| External resources | New ones | The target takes over the surviving ones by their names |
| What the switchover restores | The data and the few objects nothing else makes | The objects, before any manager runs, and the data |
| The source | Untouched; both clusters run in parallel | Frozen in the `freeze` phase |
| `freeze` phase | None | Yes |
| `discard` phase | Yes | None: roll back instead |

The table also says when each mode fits. `fresh` fits where the target can be built from its own definition and may
run beside the source: the source stays untouched, and a target that does not convince is discarded. Its price is that
the data of the two clusters diverge from the restored points on. `adopt` fits where the target must continue the
source's identity, its cluster name and its surviving external resources. Its price is downtime from the freeze on,
and a rollback that cannot undo what the target did to the external stores. [Limits](#limits) has both in detail.

!!! warning
    A switchover does not work against configuration management. In `fresh` mode it writes no object a manager
    declares or a controller derives, in `adopt` mode it restores before any manager runs, and it is built so that no
    two controllers act on one external resource ([Limits](#limits) says where a pause falls short).

The cluster-state procedure's [policy documents](../procedures/cluster-state/README.md#policy-documents) classify
each object; the procedure's `freeze`, `release`, `compare` and `reconcile` actions act on the clusters.

## The phases

A plan sorts its steps into phases. `switchover run` runs six of them in order; taking back, removing the source and
removing the target are commands of their own, so none of them happens as a side effect of a run. `switchover rerun`
runs `reset` and then the phases after `provision` again ([Why a drill can run again on its
target](#why-a-drill-can-run-again-on-its-target)).

![The command switchover run runs six phases in order; rollback, retire and discard are commands of their own](figures/switchover-phases.svg)

| Phase | What its steps do | Runs with |
| --- | --- | --- |
| `provision` | Build and ready the target | `switchover run` |
| `reset` | `fresh` only: put the target's held stores back for another attempt | `switchover rerun` |
| `restore` | Restore the objects and the data into the target | `switchover run` |
| `precheck` | Check the target before anything moves to it | `switchover run` |
| `freeze` | `adopt` only: freeze the source | `switchover run` |
| `activate` | Move the traffic and the names to the target | `switchover run` |
| `verify` | Check the target after it took over | `switchover run` |
| `rollback` | Further steps after the automatic undo of what ran | `switchover rollback` |
| `retire` | Remove the source | `switchover retire` |
| `discard` | `fresh` only: remove the target instead | `switchover discard` |

A step is of one of five [types](reference/switchover-plans.md#step-types): an action, an action of a point's frozen
procedure, a data restore, a backup, or a confirmation by a person.

## How an action step runs

An action step runs in its runtime's image as the platform runs a step: a read-only root, every capability dropped
but the runtime's, and no network unless the step names one (`network: default` or an engine network). The step sees
the runtime's files, a work directory and the keys of the bindings it declares, and nothing else of the workstation
([the paths](reference/switchover-plans.md#action-steps)). A binding the action declares as optional is absent when
the step that provides it has not succeeded, so that a step of a discard can still run after a run that failed before
that step ([Bindings](reference/switchover-plans.md#bindings)).

What an action reports, it writes as files. The run takes each output by its kind: a plain output goes into the
journal, an output marked as a binding becomes a binding of the plan for later steps, and a secret output never
reaches the journal.

A step that needs a cluster's network, such as a smoke test of an internal name, runs as a Pod in that cluster instead
(`where: target` or `where: source`), started with your binding.

An action may declare a `check`, which tells whether the action already took effect, and an `undo`, which takes its
effect back. The run uses the first to resume and the second to roll back.

## The object restore

The program knows no procedure that restores objects: the plan's `objects` name one, and that procedure's parameters
receive the plan's policy documents, mode and run ID
([The `objects` settings](reference/switchover-plans.md#the-objects-settings)). The object restore itself is a
procedure step like any other.

The program checks the policy against a real point twice before anything is built:

- **In the review.** `switchover plan` runs the procedure's classifying action on the data set's newest point and adds
  the object classes, every unmatched object and every transform's changes to the review. It fetches the point as a
  new run does: the plan's repositories, the object storage key from the environment or asked for, and the escrowed
  key of `--identity` or asked for. A point it cannot fetch is a problem. So is every unmatched object under
  `unmatched: fail`, and so is a failed transform under any `unmatched` setting: the plan cannot run until the policy
  is fixed.
- **Before a run.** A new run checks the same before it provisions anything: it fetches the newest point of the data
  set (or takes the one `--point` gives) and stops with the problems before its first step. A gap in the policy is
  then found before a target is built. The object restore still takes the newest point when it runs; a plan whose
  object restore takes another point (`final`, a run's) is not checked ahead.

A restore that wrote nothing of its point is never a plain success: the step succeeds with the reason
`RestoredNothing`. A fresh switchover's object restore often writes nothing, since its target is built from its own
definitions, so the reason is a note and not a failure unless the step requires restored objects
(`requireRestored: true`).

## The journal and resuming

`switchover.json` in the run's private directory, the journal, records every step, attempt, exit code, output and
confirmation. A run that stops, because a step failed or because Ctrl-C or SIGTERM interrupted it, resumes from the
journal in the same directory. A signal stops a run as `Interrupted`, not `Failed`.

A step that succeeded or was skipped never runs again. For a step the program stopped inside, the run has to know
whether the step took effect. An action's `check` answers that; an `idempotent` action may simply run again; where an
action has neither, only you can tell, and the run stops until you do
([What a resumed run does with a step](reference/switchover-plans.md#what-a-resumed-run-does-with-a-step)).

The journal pins the plan's digest, so one run executes one plan. The journal also pins each step's digest, so a
resumed run can take a plan that changed only in what the run has not done. You can then fix what made a step fail,
such as a policy that missed objects, and resume or roll back the same run. A change to what already took effect is
refused, because a resume and a rollback act on what the run recorded
([A changed plan](reference/switchover-plans.md#a-changed-plan)).

## The run's record

The journal lies on the workstation that runs the switchover, where nobody else sees it. So the run also writes its
record, a `Switchover` named after the run's ID, into the clusters, where the console shows it under
[**Switchovers**](reference/web-status-and-api.md#switchovers):

- **While it runs.** The run writes the record whenever a state changes: a step starts or ends, a phase ends, a person
  confirms, the run ends. While nothing changes, it writes the record again every 20 to 30 seconds. The record holds the phase and the step the run is at, each step's state, its start and end, the time an action step
  may take (its `timeout`) and the reason of a failure. A record that says `Running` but that the run has not written
  for minutes belongs to a command that ended without a word, such as a stopped program.
- **Into the source and the target.** The plan's `records` says where: `target`, `source` or `both`, the default.
  Each copy goes through that cluster's API binding, and a cluster whose binding the run does not have, or not yet,
  gets none: a target gets its copy once the step that provides its binding has run. The source's copy keeps the run's
  history after a `discard` removes the target, as after a drill. A console that shows both clusters lists the run
  once, from the copy written last.
- **Never in the way.** A copy that cannot be written, because the cluster does not answer, refuses the write or does
  not serve the kind, never fails or slows the run. The run says why once, and tries again with its next write. The
  journal stays the run's full record.

The record holds no output marked secret, as the journal holds none.

The journal also records each Yoink! build that ran the run's commands. A hosting that deploys the target's platform
from a pin can hold the target on that build while the run lasts.

## What a run checks on the clusters

**One release.** Before the run acts on a cluster whose API binding it has, it checks that the cluster's Yoink!
accepts what this program writes there: Backups, the import, Restores, DataSets and the run's record. Each of those
CRDs, as the cluster serves it, must keep every field of this program's CRD, accept every value this program's CRD
accepts and require no further field; the CRDs' status is not compared.

- A cluster whose Yoink! does not fit is refused. The refusal names the cluster's release (the annotation
  `backup.yoink-backup.org/version` that the chart stamps on its CRDs), this program's, and what differs.
- A target without Yoink! yet, as before its provision, is checked again before each step until Yoink! is installed.
  A data or backup step needs Yoink! in the cluster it acts on.
- `switchover plan --bind <binding>=<dir>` checks the clusters of the bindings you give the same way.

**One run per cluster.** The run holds a Lease `yoink-switchover` in each cluster whose API binding it has as a
directory. The Lease lies in the namespace `--lease-namespace` and carries the run's ID and the person's identity. A
second run is refused, and the refusal names the holder.

- The run takes the target's Lease only before the first step that reaches the target, since a target that a step
  provides may become reachable only after a later step.
- It takes the source's Lease only while the source answers.
- It gives the Leases back when it ends. `switchover abandon` gives back those of a run that cannot go on, and
  `switchover release-lease` those of a run that stops without ending.

**A Lease expires.** A run that stops without giving its Leases back, such as one whose program was killed or whose
`discard` failed, would otherwise hold its clusters until a person deletes the Leases. So each Lease carries a duration
(`--lease-duration`, 15 minutes by default), and a command renews the Leases it holds every minute while it runs,
whatever its steps do. A Lease whose last renewal is older than its duration belongs to a run none of whose commands
runs: the next run takes it over and names the run it took it from.

- A live run is never taken over. Its renewals run beside its steps, so a step that takes hours or waits for a
  confirmation keeps them going, and the duration spans at least five renewals, so a few failed requests to the
  cluster's API do not let the Lease expire.
- A command that finds its Lease taken over or deleted stops before its next step and says so. This happens only when
  the command could not reach the cluster's API for the whole duration while another run could.
- A run that stopped (`--until`, a failed step) keeps its Leases only for their duration. Its next command takes them
  again if no other run took them meanwhile, and is refused otherwise.
- A Lease without a duration, written by a release before Leases expired, never expires: give it back with
  `switchover release-lease --run <ID>` once its run has ended.

**Only the clusters it reaches.** Each command (`run`, `rollback`, `retire`, `discard`) checks the source's platform
only when one of the command's remaining steps reaches the source. A step reaches the source when it is a backup step,
an action that runs as a Pod there (`where: source`), or a step that binds the source's API binding. A rollback counts
the steps whose undo it runs. A `confirm` step and its `goneWhen` reach nothing.

- A `run` holds the source's Lease all the same, so that only one switchover runs from a source at a time.
- `rollback`, `retire` and `discard` take the source's Lease only when a step reaches the source. A discard whose
  steps reach only the target therefore goes on against a source whose Yoink! this program does not fit.
- The journal records what each command did with each cluster.

## How the run renews an API binding's token

Your own sign-in's tokens may last minutes while a run lasts hours. So an API binding may be a kubeconfig whose user
is an exec credential plugin, such as an OIDC login, instead of a lasting token
([Forms of a Kubernetes API binding](reference/switchover-plans.md#forms-of-a-kubernetes-api-binding)). The plugin
runs on your workstation, but never on the terminal: the run fetches tokens while a step runs or a confirmation waits
for you.

The run asks the plugin for a token when it needs one and keeps the token until shortly before the token expires (a
third of its lifetime, at most two minutes). The run then asks for the next token, or asks at once after a 401. A plugin
that hands out its cached token until it expires is asked again every few seconds. One cache serves the whole run, so
the plugin runs about once per token.

| Who signs in | How it gets the token |
| --- | --- |
| The program's own requests (the lease, the probe of `when: sourceReachable`, backup and data steps, the record) | The cached token; a request refused with 401 goes out once more with the next token |
| A step in a container | The static form at `/bindings/<name>`: `server`, `ca.crt`, a token valid now and `expires` (when that token expires). The run rewrites `token` and `expires` in place before the token expires, each file replaced whole, for as long as the step runs |
| A step in a cluster (`where: target` or `source`) | The same keys in its Secret. The run renews the token in the Secret while it waits for the Pod, and the kubelet updates the Pod's files within about a minute, inside the three minutes a step waits |

A step cannot run your plugin, so its command reads the token file again for every request and waits for the renewed
file after a 401, as the procedures' scripts do
([the two rules](how-to/switchover/write-an-action.md#sign-in-to-a-kubernetes-api)). The renewed token file works for a
step on any network, `none` included, and needs no listener on the workstation. A Pod carries your short-lived token,
never the kubeconfig: should the run stop, the token expires within minutes, as your sign-in's tokens do, and the
step's requests fail.

## Why a fresh target's writers are held

In a `fresh` switchover the target's own apps start with the cluster, before the data step: a migration Job creates
its schema, an app writes its bucket. The data step's `Restore` with `mode: into` then refuses, because the target
store is not empty. So the writers of the data map's target namespaces are held until the data step, and released
after it.

The hold is an admission policy of the target cluster, which the chart renders for the namespaces you list. In those
namespaces only Yoink! creates or changes workloads, so a Restore's own Jobs run while every other writer waits
([the admission rules](reference/switchover-plans.md#the-restore-hold)).

The policy matches by the authenticated requester and the ServiceAccount, never by a label alone. The kube controllers
create the Pods, so the policy matches a Pod by its ServiceAccount; the chart's `yoink-coordinator-identities` already
restricts who creates a Pod of those accounts.

A `Restore` with `mode: into` writes into the target's store, and the target's own deployment runs that store's
servers, such as a database server or a repository server, in a held namespace. Those servers must start while
everything else waits. The hold admits one only when two declarations agree, the hold's own list and a label on the
workload, so that neither a label nor a list entry alone opens the hold.

A store server can write into another pair's store, such as a web service that writes to the database whose pair
the data step restores too. Such a server must not run while that pair is restored and checked. The data map
declares that its pair comes after the database's pair (`after`), and the hold keeps the server's data set waiting:
its Pods start only once the data step restored the pairs before it and released the data set in an annotation of
the namespace, which the policy reads with the request.

The release is a change of the target's chart values, so it goes through the tool that applies them, as every change
to something a configuration manager owns does ([Hold a fresh target's writers](how-to/switchover/hold-writers.md)).

## Why a drill can run again on its target

Building a `fresh` target takes long compared with restoring into it, and a drill that finds a fault in its restore or
its checks needs another attempt once the fault is fixed. `switchover rerun` runs that attempt on the target the run
built: it takes back the last attempt's actions after `provision` through their `undo`, the release of the restore
hold among them, then runs the plan's `reset` phase and the phases after `provision` again. The scheduled drill still
builds a new target, which tests `provision` too.

A rerun empties stores, so it acts only where nobody can lose data:

- **On a declared drill target.** The target's own chart declares it (`switchover.drillTarget`), naming the cluster.
  A source, a production cluster or a target that took over carries no such declaration, and a rerun refuses a run
  whose `activate` acted.
- **In held namespaces.** A `reset` step changes a store only while the restore hold keeps its namespace, so no app
  writes into it, and it stops the writers that started after the earlier release.
- **Through the procedures.** The data step's Restores then replace what each store holds
  (`import.replace`), each procedure in its own way through its into steps; the coordinator takes such a Restore only
  in a drill target and a held namespace. A procedure whose into steps do not replace keeps refusing a store that is
  not empty: such a store is made anew through the configuration that manages it, with steps of the plan's `reset`
  phase.

[Reruns](reference/switchover-plans.md#reruns) lists the exact checks.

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
- **The policy.** The classification is only as good as the policy, which is why the
  [review](how-to/switchover/review-a-plan.md) shows the classes and the unmatched objects of a real point before
  the first run.
- **Outside both clusters.** No restore reaches the systems that refer to the source (allow lists, a peer's VPN,
  monitoring) or DNS caches: the plan needs a step for each one you know.
