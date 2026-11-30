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

A plan's phases are `provision`, `restore`, `precheck`, `freeze` (adopt only), `activate` and `verify`, which a run
takes in order, and `retire` and `rollback`, which are commands of their own. A step is one of five types:

| Type | What runs |
| --- | --- |
| `action` | A `SwitchoverAction` in its runtime, with the step's parameters (`with`) and bindings (`bind`) |
| `procedure` | An action of a point's frozen procedure (`restore`, `verify` or an extra action such as `compare`), with parameters set for the step (`set`, each a list of arguments as the procedure declares it) |
| `data` | A restore of each mapped data set's point into the target's store |
| `backup` | Backups on request in the source, awaited until they are sealed and copied |
| `confirm` | Stops until a person confirms |

A plan's `objects.policy` lists the object restore's policy documents in order: a path inside the procedure's runtime
(beginning with `/`, such as `/procedure/policy-argo-cd.json`), a file beside the plan, or a document inline.

## Review a plan

`switchover plan` changes nothing. It checks the plan against its actions, runtimes and binding formats and prints the
review document: every step with what it runs and its undo, every confirmation point, the bindings to give with
`--bind`, and every problem that keeps the plan from running.

```shell
yoink --offline switchover plan --plan <plan>.yaml --plan <actions>.yaml [--json]
```

It exits 1 when the plan cannot run, naming each problem: an action, runtime or binding format the files do not
declare, a step that binds too little or a binding of another format, a parameter the action lacks or of the wrong
type, a binding used before the step that provides it, or a mode's rule broken (a `fresh` target takes a name of its
own and freezes nothing; an `adopt` target takes the source's).
