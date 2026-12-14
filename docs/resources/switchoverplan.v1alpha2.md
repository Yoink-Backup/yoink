<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# SwitchoverPlan

## Overview

SwitchoverPlan is one cluster switchover: its mode, its source and target clusters, the bindings it needs, the object restore's policy, the data it moves and the steps of each phase (docs/switchover.md). The offline program reads it from files (yoink --offline switchover); applying it to a cluster only validates it.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `SwitchoverPlan`
- Plural: `switchoverplans`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

The switchover: its mode, its source and target clusters, the repositories of the source's points, the bindings, the object restore's policy, the data it moves and the steps of each phase.

| Field | Type | Description |
| --- | --- | --- |
| `spec.bindings` | list of object | The bindings the steps use, by name: their values come from --bind at run time or from a step's output. |
| `spec.bindings[].formatRef` | string | The ClusterBindingFormat of its keys. Required. |
| `spec.bindings[].from` | object | The step output it comes from, instead of --bind. |
| `spec.bindings[].from.output` | string | The output, one its action declares as a binding. Required. |
| `spec.bindings[].from.phase` | string | The phase of the step. Required. One of `provision`, `reset`, `restore`, `precheck`, `freeze`, `activate`, `verify`, `retire`, `rollback`, `discard`. |
| `spec.bindings[].from.step` | string | The action step whose output it is. Required. |
| `spec.bindings[].name` | string | The binding's name, which the steps' bind and the clusters' apiBinding name. Required. |
| `spec.bindings[].required` | boolean | Whether the run may go on without it (a step that needs it is skipped with when sourceReachable). |
| `spec.data` | object | The data sets the run moves: each pair of map restores a source data set's point into a target data set. |
| `spec.data.defaults` | object | What every pair takes unless a step says otherwise. |
| `spec.data.defaults.point` | string | latest, final (taken after a write stop or the freeze) or a point's ID. |
| `spec.data.map` | list of object | The pairs of source and target data sets, &lt;namespace&gt;/&lt;data set&gt; each; a data set the map does not name is not restored. |
| `spec.data.map[].after` | list of string | The pairs, each named by its from, whose restores must have succeeded before this pair's restore starts: a data step restores a pair only after them, and only then releases the store servers of its target data set that the restore hold keeps waiting (switchover.holdWaitingDataSets). Pairs that come after no unrestored pair restore at the same time. |
| `spec.data.map[].from` | string | The source's data set whose point is restored, &lt;namespace&gt;/&lt;data set&gt;. Required. |
| `spec.data.map[].to` | string | The target's data set it is restored into, &lt;namespace&gt;/&lt;data set&gt;. Required. |
| `spec.data.namespace` | string | The platform's namespace in the target, whose broker serves imports: where a data step keeps its import's Secrets for the step's duration. Required with a data step. |
| `spec.data.via` | string | cluster: an import in the target serves the target's restores; workstation: offline restores and replays. One of `cluster`, `workstation`. |
| `spec.mode` | string | fresh: the target is a cluster of its own, built by its own configuration management; adopt: the target takes over the source's objects and external resources. Required. One of `fresh`, `adopt`. |
| `spec.objects` | object | How the run restores the source's Kubernetes objects: the policy documents that classify them and what an unmatched object does. |
| `spec.objects.check` | object | The extra action of the data set's procedure that classifies a point under the object settings, and the report it writes. |
| `spec.objects.check.action` | string | The procedure's extra action, replayed on the point without a target, with the object settings' parameters. Required. |
| `spec.objects.check.report` | string | The file of the work directory the action writes its report to: a JSON object whose unmatched lists the objects no class takes (a problem under unmatched fail) and whose failed maps an object to why it does not restore. Required. |
| `spec.objects.dataSet` | string | The data set whose point the object restore takes, &lt;namespace&gt;/&lt;data set&gt;: the procedure steps on it receive the object settings through the parameters named below, and its check classifies its newest point. Required. |
| `spec.objects.parameters` | object | The parameters of the data set's procedure that receive the plan's object settings. |
| `spec.objects.parameters.mode` | string | Receives the plan's mode. |
| `spec.objects.parameters.policy` | string | Receives the policy documents, one value per document: its path as the step sees it (a path inside the runtime as the plan gives it, a document of the plan as a file below the step's /work). |
| `spec.objects.parameters.run` | string | Receives the run's ID. |
| `spec.objects.parameters.unmatched` | string | Receives what happens to an object no class takes (unmatched; fail when the plan gives none). |
| `spec.objects.policy` | list of any | The policy documents of the object restore, merged in order: a path inside the procedure's runtime (beginning with /), a file beside the plan, or a document inline. |
| `spec.objects.unmatched` | string | What happens to an object no class of the policy takes. One of `fail`, `skip`, `carry`. |
| `spec.phases` | object | The steps of each phase. A run takes provision, restore, precheck, freeze, activate and verify in order; retire, rollback and discard are commands of their own, and a rerun takes reset before restore. Required. |
| `spec.phases.activate` | object | Moves the traffic and the names to the target. |
| `spec.phases.activate.steps` | list of object | The phase's steps, which run in order. Required. |
| `spec.phases.activate.steps[].action` | string | The procedure's action: restore, verify or an extra action's name. |
| `spec.phases.activate.steps[].actionRef` | string | The SwitchoverAction an action step runs. |
| `spec.phases.activate.steps[].bind` | map of string | The step's bindings: the action's or the procedure's binding names to the plan's. |
| `spec.phases.activate.steps[].confirm` | string | A confirmation before or after the step. One of `before`, `after`. |
| `spec.phases.activate.steps[].dataSet` | string | A procedure step's data set, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.activate.steps[].dataSets` | list of string | A backup step's data sets, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.activate.steps[].final` | boolean | A backup taken after a write stop or the freeze: the final points. |
| `spec.phases.activate.steps[].goneWhen` | object | A removesTarget step's: how the run proves the target gone when its API no longer answers, an action whose run command exits 0 only on the hosting's positive answer that the target does not exist (a lookup of the cluster by its ID that finds none) and otherwise not. Only then does the discard go on without the target's platform check and lease, and the journal keeps the check's output as the evidence; a target that merely does not answer, or one whose check exits otherwise, fails the discard. A reachable target is checked and leased as always. |
| `spec.phases.activate.steps[].goneWhen.actionRef` | string | The SwitchoverAction whose run command exits 0 only on a positive answer that the target does not exist. Required. |
| `spec.phases.activate.steps[].goneWhen.bind` | map of string | The action's bindings: its binding names to the plan's. |
| `spec.phases.activate.steps[].goneWhen.network` | string | The engine network the check joins: none (default), default or a named network. |
| `spec.phases.activate.steps[].goneWhen.with` | map of any | The action's parameters. |
| `spec.phases.activate.steps[].kind` | string | Whether the step only checks (check) or may change something (change). A run with --keep-going goes on past a failed check with the checks after it and stops before the next step that may change something. Unset: check for an action step whose action is readOnly and for a procedure step of the action verify, change for every other step. An action with an undo, a procedure step of the action restore, and a data, backup, confirm or reset step are never a check. One of `check`, `change`. |
| `spec.phases.activate.steps[].message` | string | What a confirm step asks. |
| `spec.phases.activate.steps[].name` | string | The step's name, its own within the phase. Required. |
| `spec.phases.activate.steps[].namespace` | string | The namespace of the Pod an action step runs as in the target or source cluster (where target or source). |
| `spec.phases.activate.steps[].network` | string | The engine network the step joins: none (default), default or a named network. |
| `spec.phases.activate.steps[].onFailure` | string | What a failure of the step does: stop (the default) ends the run there; continue records it and goes on with the next step. One of `stop`, `continue`. |
| `spec.phases.activate.steps[].phrase` | string | What the person types to confirm; the run's ID by default. |
| `spec.phases.activate.steps[].point` | string | latest, final or a point's ID. |
| `spec.phases.activate.steps[].removesTarget` | boolean | A discard step only: once it is done the target cluster no longer exists, and the run's lease there went with it, so the discard neither releases that lease nor takes it again when it resumes. |
| `spec.phases.activate.steps[].requireRestored` | boolean | A procedure step's: fail when the restore it runs restored nothing (its procedure's restoredCount at "0"), instead of succeeding with the reason RestoredNothing, for runs whose restore must take objects. |
| `spec.phases.activate.steps[].select` | list of string | The data or reset step's pairs of spec.data.map, by source data set; all by default. |
| `spec.phases.activate.steps[].set` | map of list of string | The procedure's parameters set for this step, each a list of arguments as the procedure declares it. |
| `spec.phases.activate.steps[].show` | list of string | The outputs and reports a confirmation shows, as &lt;step&gt;.&lt;output&gt;. |
| `spec.phases.activate.steps[].timeout` | string | How long an action step may run; one hour when unset. |
| `spec.phases.activate.steps[].type` | string | What the step runs. action: a SwitchoverAction (actionRef). procedure: an action of a data set's procedure on one of its points. data: a restore of each selected pair of spec.data.map. backup: Backups in the source, awaited until sealed. confirm: a stop until a person confirms. reset: in the phase reset only, each selected pair's target store put back for the next data step, which then replaces what it holds. Required. One of `action`, `procedure`, `data`, `backup`, `confirm`, `reset`. |
| `spec.phases.activate.steps[].when` | string | Runs the step only while the source's API answers (sourceReachable) or only while it does not (sourceUnreachable), and skips it otherwise; always when unset. One of `sourceReachable`, `sourceUnreachable`. |
| `spec.phases.activate.steps[].where` | string | Where an action step runs: on this workstation (default), or as a Pod in the target or source cluster. One of `workstation`, `target`, `source`. |
| `spec.phases.activate.steps[].with` | map of any | The action's parameters. |
| `spec.phases.discard` | object | fresh only: removes the target instead of moving on; never part of run, its own command. |
| `spec.phases.discard.steps` | list of object | The phase's steps, which run in order. Required. |
| `spec.phases.discard.steps[].action` | string | The procedure's action: restore, verify or an extra action's name. |
| `spec.phases.discard.steps[].actionRef` | string | The SwitchoverAction an action step runs. |
| `spec.phases.discard.steps[].bind` | map of string | The step's bindings: the action's or the procedure's binding names to the plan's. |
| `spec.phases.discard.steps[].confirm` | string | A confirmation before or after the step. One of `before`, `after`. |
| `spec.phases.discard.steps[].dataSet` | string | A procedure step's data set, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.discard.steps[].dataSets` | list of string | A backup step's data sets, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.discard.steps[].final` | boolean | A backup taken after a write stop or the freeze: the final points. |
| `spec.phases.discard.steps[].goneWhen` | object | A removesTarget step's: how the run proves the target gone when its API no longer answers, an action whose run command exits 0 only on the hosting's positive answer that the target does not exist (a lookup of the cluster by its ID that finds none) and otherwise not. Only then does the discard go on without the target's platform check and lease, and the journal keeps the check's output as the evidence; a target that merely does not answer, or one whose check exits otherwise, fails the discard. A reachable target is checked and leased as always. |
| `spec.phases.discard.steps[].goneWhen.actionRef` | string | The SwitchoverAction whose run command exits 0 only on a positive answer that the target does not exist. Required. |
| `spec.phases.discard.steps[].goneWhen.bind` | map of string | The action's bindings: its binding names to the plan's. |
| `spec.phases.discard.steps[].goneWhen.network` | string | The engine network the check joins: none (default), default or a named network. |
| `spec.phases.discard.steps[].goneWhen.with` | map of any | The action's parameters. |
| `spec.phases.discard.steps[].kind` | string | Whether the step only checks (check) or may change something (change). A run with --keep-going goes on past a failed check with the checks after it and stops before the next step that may change something. Unset: check for an action step whose action is readOnly and for a procedure step of the action verify, change for every other step. An action with an undo, a procedure step of the action restore, and a data, backup, confirm or reset step are never a check. One of `check`, `change`. |
| `spec.phases.discard.steps[].message` | string | What a confirm step asks. |
| `spec.phases.discard.steps[].name` | string | The step's name, its own within the phase. Required. |
| `spec.phases.discard.steps[].namespace` | string | The namespace of the Pod an action step runs as in the target or source cluster (where target or source). |
| `spec.phases.discard.steps[].network` | string | The engine network the step joins: none (default), default or a named network. |
| `spec.phases.discard.steps[].onFailure` | string | What a failure of the step does: stop (the default) ends the run there; continue records it and goes on with the next step. One of `stop`, `continue`. |
| `spec.phases.discard.steps[].phrase` | string | What the person types to confirm; the run's ID by default. |
| `spec.phases.discard.steps[].point` | string | latest, final or a point's ID. |
| `spec.phases.discard.steps[].removesTarget` | boolean | A discard step only: once it is done the target cluster no longer exists, and the run's lease there went with it, so the discard neither releases that lease nor takes it again when it resumes. |
| `spec.phases.discard.steps[].requireRestored` | boolean | A procedure step's: fail when the restore it runs restored nothing (its procedure's restoredCount at "0"), instead of succeeding with the reason RestoredNothing, for runs whose restore must take objects. |
| `spec.phases.discard.steps[].select` | list of string | The data or reset step's pairs of spec.data.map, by source data set; all by default. |
| `spec.phases.discard.steps[].set` | map of list of string | The procedure's parameters set for this step, each a list of arguments as the procedure declares it. |
| `spec.phases.discard.steps[].show` | list of string | The outputs and reports a confirmation shows, as &lt;step&gt;.&lt;output&gt;. |
| `spec.phases.discard.steps[].timeout` | string | How long an action step may run; one hour when unset. |
| `spec.phases.discard.steps[].type` | string | What the step runs. action: a SwitchoverAction (actionRef). procedure: an action of a data set's procedure on one of its points. data: a restore of each selected pair of spec.data.map. backup: Backups in the source, awaited until sealed. confirm: a stop until a person confirms. reset: in the phase reset only, each selected pair's target store put back for the next data step, which then replaces what it holds. Required. One of `action`, `procedure`, `data`, `backup`, `confirm`, `reset`. |
| `spec.phases.discard.steps[].when` | string | Runs the step only while the source's API answers (sourceReachable) or only while it does not (sourceUnreachable), and skips it otherwise; always when unset. One of `sourceReachable`, `sourceUnreachable`. |
| `spec.phases.discard.steps[].where` | string | Where an action step runs: on this workstation (default), or as a Pod in the target or source cluster. One of `workstation`, `target`, `source`. |
| `spec.phases.discard.steps[].with` | map of any | The action's parameters. |
| `spec.phases.freeze` | object | adopt only. |
| `spec.phases.freeze.steps` | list of object | The phase's steps, which run in order. Required. |
| `spec.phases.freeze.steps[].action` | string | The procedure's action: restore, verify or an extra action's name. |
| `spec.phases.freeze.steps[].actionRef` | string | The SwitchoverAction an action step runs. |
| `spec.phases.freeze.steps[].bind` | map of string | The step's bindings: the action's or the procedure's binding names to the plan's. |
| `spec.phases.freeze.steps[].confirm` | string | A confirmation before or after the step. One of `before`, `after`. |
| `spec.phases.freeze.steps[].dataSet` | string | A procedure step's data set, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.freeze.steps[].dataSets` | list of string | A backup step's data sets, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.freeze.steps[].final` | boolean | A backup taken after a write stop or the freeze: the final points. |
| `spec.phases.freeze.steps[].goneWhen` | object | A removesTarget step's: how the run proves the target gone when its API no longer answers, an action whose run command exits 0 only on the hosting's positive answer that the target does not exist (a lookup of the cluster by its ID that finds none) and otherwise not. Only then does the discard go on without the target's platform check and lease, and the journal keeps the check's output as the evidence; a target that merely does not answer, or one whose check exits otherwise, fails the discard. A reachable target is checked and leased as always. |
| `spec.phases.freeze.steps[].goneWhen.actionRef` | string | The SwitchoverAction whose run command exits 0 only on a positive answer that the target does not exist. Required. |
| `spec.phases.freeze.steps[].goneWhen.bind` | map of string | The action's bindings: its binding names to the plan's. |
| `spec.phases.freeze.steps[].goneWhen.network` | string | The engine network the check joins: none (default), default or a named network. |
| `spec.phases.freeze.steps[].goneWhen.with` | map of any | The action's parameters. |
| `spec.phases.freeze.steps[].kind` | string | Whether the step only checks (check) or may change something (change). A run with --keep-going goes on past a failed check with the checks after it and stops before the next step that may change something. Unset: check for an action step whose action is readOnly and for a procedure step of the action verify, change for every other step. An action with an undo, a procedure step of the action restore, and a data, backup, confirm or reset step are never a check. One of `check`, `change`. |
| `spec.phases.freeze.steps[].message` | string | What a confirm step asks. |
| `spec.phases.freeze.steps[].name` | string | The step's name, its own within the phase. Required. |
| `spec.phases.freeze.steps[].namespace` | string | The namespace of the Pod an action step runs as in the target or source cluster (where target or source). |
| `spec.phases.freeze.steps[].network` | string | The engine network the step joins: none (default), default or a named network. |
| `spec.phases.freeze.steps[].onFailure` | string | What a failure of the step does: stop (the default) ends the run there; continue records it and goes on with the next step. One of `stop`, `continue`. |
| `spec.phases.freeze.steps[].phrase` | string | What the person types to confirm; the run's ID by default. |
| `spec.phases.freeze.steps[].point` | string | latest, final or a point's ID. |
| `spec.phases.freeze.steps[].removesTarget` | boolean | A discard step only: once it is done the target cluster no longer exists, and the run's lease there went with it, so the discard neither releases that lease nor takes it again when it resumes. |
| `spec.phases.freeze.steps[].requireRestored` | boolean | A procedure step's: fail when the restore it runs restored nothing (its procedure's restoredCount at "0"), instead of succeeding with the reason RestoredNothing, for runs whose restore must take objects. |
| `spec.phases.freeze.steps[].select` | list of string | The data or reset step's pairs of spec.data.map, by source data set; all by default. |
| `spec.phases.freeze.steps[].set` | map of list of string | The procedure's parameters set for this step, each a list of arguments as the procedure declares it. |
| `spec.phases.freeze.steps[].show` | list of string | The outputs and reports a confirmation shows, as &lt;step&gt;.&lt;output&gt;. |
| `spec.phases.freeze.steps[].timeout` | string | How long an action step may run; one hour when unset. |
| `spec.phases.freeze.steps[].type` | string | What the step runs. action: a SwitchoverAction (actionRef). procedure: an action of a data set's procedure on one of its points. data: a restore of each selected pair of spec.data.map. backup: Backups in the source, awaited until sealed. confirm: a stop until a person confirms. reset: in the phase reset only, each selected pair's target store put back for the next data step, which then replaces what it holds. Required. One of `action`, `procedure`, `data`, `backup`, `confirm`, `reset`. |
| `spec.phases.freeze.steps[].when` | string | Runs the step only while the source's API answers (sourceReachable) or only while it does not (sourceUnreachable), and skips it otherwise; always when unset. One of `sourceReachable`, `sourceUnreachable`. |
| `spec.phases.freeze.steps[].where` | string | Where an action step runs: on this workstation (default), or as a Pod in the target or source cluster. One of `workstation`, `target`, `source`. |
| `spec.phases.freeze.steps[].with` | map of any | The action's parameters. |
| `spec.phases.precheck` | object | Checks the target before anything moves to it. |
| `spec.phases.precheck.steps` | list of object | The phase's steps, which run in order. Required. |
| `spec.phases.precheck.steps[].action` | string | The procedure's action: restore, verify or an extra action's name. |
| `spec.phases.precheck.steps[].actionRef` | string | The SwitchoverAction an action step runs. |
| `spec.phases.precheck.steps[].bind` | map of string | The step's bindings: the action's or the procedure's binding names to the plan's. |
| `spec.phases.precheck.steps[].confirm` | string | A confirmation before or after the step. One of `before`, `after`. |
| `spec.phases.precheck.steps[].dataSet` | string | A procedure step's data set, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.precheck.steps[].dataSets` | list of string | A backup step's data sets, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.precheck.steps[].final` | boolean | A backup taken after a write stop or the freeze: the final points. |
| `spec.phases.precheck.steps[].goneWhen` | object | A removesTarget step's: how the run proves the target gone when its API no longer answers, an action whose run command exits 0 only on the hosting's positive answer that the target does not exist (a lookup of the cluster by its ID that finds none) and otherwise not. Only then does the discard go on without the target's platform check and lease, and the journal keeps the check's output as the evidence; a target that merely does not answer, or one whose check exits otherwise, fails the discard. A reachable target is checked and leased as always. |
| `spec.phases.precheck.steps[].goneWhen.actionRef` | string | The SwitchoverAction whose run command exits 0 only on a positive answer that the target does not exist. Required. |
| `spec.phases.precheck.steps[].goneWhen.bind` | map of string | The action's bindings: its binding names to the plan's. |
| `spec.phases.precheck.steps[].goneWhen.network` | string | The engine network the check joins: none (default), default or a named network. |
| `spec.phases.precheck.steps[].goneWhen.with` | map of any | The action's parameters. |
| `spec.phases.precheck.steps[].kind` | string | Whether the step only checks (check) or may change something (change). A run with --keep-going goes on past a failed check with the checks after it and stops before the next step that may change something. Unset: check for an action step whose action is readOnly and for a procedure step of the action verify, change for every other step. An action with an undo, a procedure step of the action restore, and a data, backup, confirm or reset step are never a check. One of `check`, `change`. |
| `spec.phases.precheck.steps[].message` | string | What a confirm step asks. |
| `spec.phases.precheck.steps[].name` | string | The step's name, its own within the phase. Required. |
| `spec.phases.precheck.steps[].namespace` | string | The namespace of the Pod an action step runs as in the target or source cluster (where target or source). |
| `spec.phases.precheck.steps[].network` | string | The engine network the step joins: none (default), default or a named network. |
| `spec.phases.precheck.steps[].onFailure` | string | What a failure of the step does: stop (the default) ends the run there; continue records it and goes on with the next step. One of `stop`, `continue`. |
| `spec.phases.precheck.steps[].phrase` | string | What the person types to confirm; the run's ID by default. |
| `spec.phases.precheck.steps[].point` | string | latest, final or a point's ID. |
| `spec.phases.precheck.steps[].removesTarget` | boolean | A discard step only: once it is done the target cluster no longer exists, and the run's lease there went with it, so the discard neither releases that lease nor takes it again when it resumes. |
| `spec.phases.precheck.steps[].requireRestored` | boolean | A procedure step's: fail when the restore it runs restored nothing (its procedure's restoredCount at "0"), instead of succeeding with the reason RestoredNothing, for runs whose restore must take objects. |
| `spec.phases.precheck.steps[].select` | list of string | The data or reset step's pairs of spec.data.map, by source data set; all by default. |
| `spec.phases.precheck.steps[].set` | map of list of string | The procedure's parameters set for this step, each a list of arguments as the procedure declares it. |
| `spec.phases.precheck.steps[].show` | list of string | The outputs and reports a confirmation shows, as &lt;step&gt;.&lt;output&gt;. |
| `spec.phases.precheck.steps[].timeout` | string | How long an action step may run; one hour when unset. |
| `spec.phases.precheck.steps[].type` | string | What the step runs. action: a SwitchoverAction (actionRef). procedure: an action of a data set's procedure on one of its points. data: a restore of each selected pair of spec.data.map. backup: Backups in the source, awaited until sealed. confirm: a stop until a person confirms. reset: in the phase reset only, each selected pair's target store put back for the next data step, which then replaces what it holds. Required. One of `action`, `procedure`, `data`, `backup`, `confirm`, `reset`. |
| `spec.phases.precheck.steps[].when` | string | Runs the step only while the source's API answers (sourceReachable) or only while it does not (sourceUnreachable), and skips it otherwise; always when unset. One of `sourceReachable`, `sourceUnreachable`. |
| `spec.phases.precheck.steps[].where` | string | Where an action step runs: on this workstation (default), or as a Pod in the target or source cluster. One of `workstation`, `target`, `source`. |
| `spec.phases.precheck.steps[].with` | map of any | The action's parameters. |
| `spec.phases.provision` | object | Builds and readies the target. |
| `spec.phases.provision.steps` | list of object | The phase's steps, which run in order. Required. |
| `spec.phases.provision.steps[].action` | string | The procedure's action: restore, verify or an extra action's name. |
| `spec.phases.provision.steps[].actionRef` | string | The SwitchoverAction an action step runs. |
| `spec.phases.provision.steps[].bind` | map of string | The step's bindings: the action's or the procedure's binding names to the plan's. |
| `spec.phases.provision.steps[].confirm` | string | A confirmation before or after the step. One of `before`, `after`. |
| `spec.phases.provision.steps[].dataSet` | string | A procedure step's data set, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.provision.steps[].dataSets` | list of string | A backup step's data sets, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.provision.steps[].final` | boolean | A backup taken after a write stop or the freeze: the final points. |
| `spec.phases.provision.steps[].goneWhen` | object | A removesTarget step's: how the run proves the target gone when its API no longer answers, an action whose run command exits 0 only on the hosting's positive answer that the target does not exist (a lookup of the cluster by its ID that finds none) and otherwise not. Only then does the discard go on without the target's platform check and lease, and the journal keeps the check's output as the evidence; a target that merely does not answer, or one whose check exits otherwise, fails the discard. A reachable target is checked and leased as always. |
| `spec.phases.provision.steps[].goneWhen.actionRef` | string | The SwitchoverAction whose run command exits 0 only on a positive answer that the target does not exist. Required. |
| `spec.phases.provision.steps[].goneWhen.bind` | map of string | The action's bindings: its binding names to the plan's. |
| `spec.phases.provision.steps[].goneWhen.network` | string | The engine network the check joins: none (default), default or a named network. |
| `spec.phases.provision.steps[].goneWhen.with` | map of any | The action's parameters. |
| `spec.phases.provision.steps[].kind` | string | Whether the step only checks (check) or may change something (change). A run with --keep-going goes on past a failed check with the checks after it and stops before the next step that may change something. Unset: check for an action step whose action is readOnly and for a procedure step of the action verify, change for every other step. An action with an undo, a procedure step of the action restore, and a data, backup, confirm or reset step are never a check. One of `check`, `change`. |
| `spec.phases.provision.steps[].message` | string | What a confirm step asks. |
| `spec.phases.provision.steps[].name` | string | The step's name, its own within the phase. Required. |
| `spec.phases.provision.steps[].namespace` | string | The namespace of the Pod an action step runs as in the target or source cluster (where target or source). |
| `spec.phases.provision.steps[].network` | string | The engine network the step joins: none (default), default or a named network. |
| `spec.phases.provision.steps[].onFailure` | string | What a failure of the step does: stop (the default) ends the run there; continue records it and goes on with the next step. One of `stop`, `continue`. |
| `spec.phases.provision.steps[].phrase` | string | What the person types to confirm; the run's ID by default. |
| `spec.phases.provision.steps[].point` | string | latest, final or a point's ID. |
| `spec.phases.provision.steps[].removesTarget` | boolean | A discard step only: once it is done the target cluster no longer exists, and the run's lease there went with it, so the discard neither releases that lease nor takes it again when it resumes. |
| `spec.phases.provision.steps[].requireRestored` | boolean | A procedure step's: fail when the restore it runs restored nothing (its procedure's restoredCount at "0"), instead of succeeding with the reason RestoredNothing, for runs whose restore must take objects. |
| `spec.phases.provision.steps[].select` | list of string | The data or reset step's pairs of spec.data.map, by source data set; all by default. |
| `spec.phases.provision.steps[].set` | map of list of string | The procedure's parameters set for this step, each a list of arguments as the procedure declares it. |
| `spec.phases.provision.steps[].show` | list of string | The outputs and reports a confirmation shows, as &lt;step&gt;.&lt;output&gt;. |
| `spec.phases.provision.steps[].timeout` | string | How long an action step may run; one hour when unset. |
| `spec.phases.provision.steps[].type` | string | What the step runs. action: a SwitchoverAction (actionRef). procedure: an action of a data set's procedure on one of its points. data: a restore of each selected pair of spec.data.map. backup: Backups in the source, awaited until sealed. confirm: a stop until a person confirms. reset: in the phase reset only, each selected pair's target store put back for the next data step, which then replaces what it holds. Required. One of `action`, `procedure`, `data`, `backup`, `confirm`, `reset`. |
| `spec.phases.provision.steps[].when` | string | Runs the step only while the source's API answers (sourceReachable) or only while it does not (sourceUnreachable), and skips it otherwise; always when unset. One of `sourceReachable`, `sourceUnreachable`. |
| `spec.phases.provision.steps[].where` | string | Where an action step runs: on this workstation (default), or as a Pod in the target or source cluster. One of `workstation`, `target`, `source`. |
| `spec.phases.provision.steps[].with` | map of any | The action's parameters. |
| `spec.phases.reset` | object | fresh only: puts the provisioned target's held stores back for another attempt of the phases after provision; never part of run, a rerun takes it before restore. |
| `spec.phases.reset.steps` | list of object | The phase's steps, which run in order. Required. |
| `spec.phases.reset.steps[].action` | string | The procedure's action: restore, verify or an extra action's name. |
| `spec.phases.reset.steps[].actionRef` | string | The SwitchoverAction an action step runs. |
| `spec.phases.reset.steps[].bind` | map of string | The step's bindings: the action's or the procedure's binding names to the plan's. |
| `spec.phases.reset.steps[].confirm` | string | A confirmation before or after the step. One of `before`, `after`. |
| `spec.phases.reset.steps[].dataSet` | string | A procedure step's data set, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.reset.steps[].dataSets` | list of string | A backup step's data sets, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.reset.steps[].final` | boolean | A backup taken after a write stop or the freeze: the final points. |
| `spec.phases.reset.steps[].goneWhen` | object | A removesTarget step's: how the run proves the target gone when its API no longer answers, an action whose run command exits 0 only on the hosting's positive answer that the target does not exist (a lookup of the cluster by its ID that finds none) and otherwise not. Only then does the discard go on without the target's platform check and lease, and the journal keeps the check's output as the evidence; a target that merely does not answer, or one whose check exits otherwise, fails the discard. A reachable target is checked and leased as always. |
| `spec.phases.reset.steps[].goneWhen.actionRef` | string | The SwitchoverAction whose run command exits 0 only on a positive answer that the target does not exist. Required. |
| `spec.phases.reset.steps[].goneWhen.bind` | map of string | The action's bindings: its binding names to the plan's. |
| `spec.phases.reset.steps[].goneWhen.network` | string | The engine network the check joins: none (default), default or a named network. |
| `spec.phases.reset.steps[].goneWhen.with` | map of any | The action's parameters. |
| `spec.phases.reset.steps[].kind` | string | Whether the step only checks (check) or may change something (change). A run with --keep-going goes on past a failed check with the checks after it and stops before the next step that may change something. Unset: check for an action step whose action is readOnly and for a procedure step of the action verify, change for every other step. An action with an undo, a procedure step of the action restore, and a data, backup, confirm or reset step are never a check. One of `check`, `change`. |
| `spec.phases.reset.steps[].message` | string | What a confirm step asks. |
| `spec.phases.reset.steps[].name` | string | The step's name, its own within the phase. Required. |
| `spec.phases.reset.steps[].namespace` | string | The namespace of the Pod an action step runs as in the target or source cluster (where target or source). |
| `spec.phases.reset.steps[].network` | string | The engine network the step joins: none (default), default or a named network. |
| `spec.phases.reset.steps[].onFailure` | string | What a failure of the step does: stop (the default) ends the run there; continue records it and goes on with the next step. One of `stop`, `continue`. |
| `spec.phases.reset.steps[].phrase` | string | What the person types to confirm; the run's ID by default. |
| `spec.phases.reset.steps[].point` | string | latest, final or a point's ID. |
| `spec.phases.reset.steps[].removesTarget` | boolean | A discard step only: once it is done the target cluster no longer exists, and the run's lease there went with it, so the discard neither releases that lease nor takes it again when it resumes. |
| `spec.phases.reset.steps[].requireRestored` | boolean | A procedure step's: fail when the restore it runs restored nothing (its procedure's restoredCount at "0"), instead of succeeding with the reason RestoredNothing, for runs whose restore must take objects. |
| `spec.phases.reset.steps[].select` | list of string | The data or reset step's pairs of spec.data.map, by source data set; all by default. |
| `spec.phases.reset.steps[].set` | map of list of string | The procedure's parameters set for this step, each a list of arguments as the procedure declares it. |
| `spec.phases.reset.steps[].show` | list of string | The outputs and reports a confirmation shows, as &lt;step&gt;.&lt;output&gt;. |
| `spec.phases.reset.steps[].timeout` | string | How long an action step may run; one hour when unset. |
| `spec.phases.reset.steps[].type` | string | What the step runs. action: a SwitchoverAction (actionRef). procedure: an action of a data set's procedure on one of its points. data: a restore of each selected pair of spec.data.map. backup: Backups in the source, awaited until sealed. confirm: a stop until a person confirms. reset: in the phase reset only, each selected pair's target store put back for the next data step, which then replaces what it holds. Required. One of `action`, `procedure`, `data`, `backup`, `confirm`, `reset`. |
| `spec.phases.reset.steps[].when` | string | Runs the step only while the source's API answers (sourceReachable) or only while it does not (sourceUnreachable), and skips it otherwise; always when unset. One of `sourceReachable`, `sourceUnreachable`. |
| `spec.phases.reset.steps[].where` | string | Where an action step runs: on this workstation (default), or as a Pod in the target or source cluster. One of `workstation`, `target`, `source`. |
| `spec.phases.reset.steps[].with` | map of any | The action's parameters. |
| `spec.phases.restore` | object | Restores the objects and the data into the target. |
| `spec.phases.restore.steps` | list of object | The phase's steps, which run in order. Required. |
| `spec.phases.restore.steps[].action` | string | The procedure's action: restore, verify or an extra action's name. |
| `spec.phases.restore.steps[].actionRef` | string | The SwitchoverAction an action step runs. |
| `spec.phases.restore.steps[].bind` | map of string | The step's bindings: the action's or the procedure's binding names to the plan's. |
| `spec.phases.restore.steps[].confirm` | string | A confirmation before or after the step. One of `before`, `after`. |
| `spec.phases.restore.steps[].dataSet` | string | A procedure step's data set, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.restore.steps[].dataSets` | list of string | A backup step's data sets, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.restore.steps[].final` | boolean | A backup taken after a write stop or the freeze: the final points. |
| `spec.phases.restore.steps[].goneWhen` | object | A removesTarget step's: how the run proves the target gone when its API no longer answers, an action whose run command exits 0 only on the hosting's positive answer that the target does not exist (a lookup of the cluster by its ID that finds none) and otherwise not. Only then does the discard go on without the target's platform check and lease, and the journal keeps the check's output as the evidence; a target that merely does not answer, or one whose check exits otherwise, fails the discard. A reachable target is checked and leased as always. |
| `spec.phases.restore.steps[].goneWhen.actionRef` | string | The SwitchoverAction whose run command exits 0 only on a positive answer that the target does not exist. Required. |
| `spec.phases.restore.steps[].goneWhen.bind` | map of string | The action's bindings: its binding names to the plan's. |
| `spec.phases.restore.steps[].goneWhen.network` | string | The engine network the check joins: none (default), default or a named network. |
| `spec.phases.restore.steps[].goneWhen.with` | map of any | The action's parameters. |
| `spec.phases.restore.steps[].kind` | string | Whether the step only checks (check) or may change something (change). A run with --keep-going goes on past a failed check with the checks after it and stops before the next step that may change something. Unset: check for an action step whose action is readOnly and for a procedure step of the action verify, change for every other step. An action with an undo, a procedure step of the action restore, and a data, backup, confirm or reset step are never a check. One of `check`, `change`. |
| `spec.phases.restore.steps[].message` | string | What a confirm step asks. |
| `spec.phases.restore.steps[].name` | string | The step's name, its own within the phase. Required. |
| `spec.phases.restore.steps[].namespace` | string | The namespace of the Pod an action step runs as in the target or source cluster (where target or source). |
| `spec.phases.restore.steps[].network` | string | The engine network the step joins: none (default), default or a named network. |
| `spec.phases.restore.steps[].onFailure` | string | What a failure of the step does: stop (the default) ends the run there; continue records it and goes on with the next step. One of `stop`, `continue`. |
| `spec.phases.restore.steps[].phrase` | string | What the person types to confirm; the run's ID by default. |
| `spec.phases.restore.steps[].point` | string | latest, final or a point's ID. |
| `spec.phases.restore.steps[].removesTarget` | boolean | A discard step only: once it is done the target cluster no longer exists, and the run's lease there went with it, so the discard neither releases that lease nor takes it again when it resumes. |
| `spec.phases.restore.steps[].requireRestored` | boolean | A procedure step's: fail when the restore it runs restored nothing (its procedure's restoredCount at "0"), instead of succeeding with the reason RestoredNothing, for runs whose restore must take objects. |
| `spec.phases.restore.steps[].select` | list of string | The data or reset step's pairs of spec.data.map, by source data set; all by default. |
| `spec.phases.restore.steps[].set` | map of list of string | The procedure's parameters set for this step, each a list of arguments as the procedure declares it. |
| `spec.phases.restore.steps[].show` | list of string | The outputs and reports a confirmation shows, as &lt;step&gt;.&lt;output&gt;. |
| `spec.phases.restore.steps[].timeout` | string | How long an action step may run; one hour when unset. |
| `spec.phases.restore.steps[].type` | string | What the step runs. action: a SwitchoverAction (actionRef). procedure: an action of a data set's procedure on one of its points. data: a restore of each selected pair of spec.data.map. backup: Backups in the source, awaited until sealed. confirm: a stop until a person confirms. reset: in the phase reset only, each selected pair's target store put back for the next data step, which then replaces what it holds. Required. One of `action`, `procedure`, `data`, `backup`, `confirm`, `reset`. |
| `spec.phases.restore.steps[].when` | string | Runs the step only while the source's API answers (sourceReachable) or only while it does not (sourceUnreachable), and skips it otherwise; always when unset. One of `sourceReachable`, `sourceUnreachable`. |
| `spec.phases.restore.steps[].where` | string | Where an action step runs: on this workstation (default), or as a Pod in the target or source cluster. One of `workstation`, `target`, `source`. |
| `spec.phases.restore.steps[].with` | map of any | The action's parameters. |
| `spec.phases.retire` | object | Never part of run: its own command. |
| `spec.phases.retire.steps` | list of object | The phase's steps, which run in order. Required. |
| `spec.phases.retire.steps[].action` | string | The procedure's action: restore, verify or an extra action's name. |
| `spec.phases.retire.steps[].actionRef` | string | The SwitchoverAction an action step runs. |
| `spec.phases.retire.steps[].bind` | map of string | The step's bindings: the action's or the procedure's binding names to the plan's. |
| `spec.phases.retire.steps[].confirm` | string | A confirmation before or after the step. One of `before`, `after`. |
| `spec.phases.retire.steps[].dataSet` | string | A procedure step's data set, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.retire.steps[].dataSets` | list of string | A backup step's data sets, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.retire.steps[].final` | boolean | A backup taken after a write stop or the freeze: the final points. |
| `spec.phases.retire.steps[].goneWhen` | object | A removesTarget step's: how the run proves the target gone when its API no longer answers, an action whose run command exits 0 only on the hosting's positive answer that the target does not exist (a lookup of the cluster by its ID that finds none) and otherwise not. Only then does the discard go on without the target's platform check and lease, and the journal keeps the check's output as the evidence; a target that merely does not answer, or one whose check exits otherwise, fails the discard. A reachable target is checked and leased as always. |
| `spec.phases.retire.steps[].goneWhen.actionRef` | string | The SwitchoverAction whose run command exits 0 only on a positive answer that the target does not exist. Required. |
| `spec.phases.retire.steps[].goneWhen.bind` | map of string | The action's bindings: its binding names to the plan's. |
| `spec.phases.retire.steps[].goneWhen.network` | string | The engine network the check joins: none (default), default or a named network. |
| `spec.phases.retire.steps[].goneWhen.with` | map of any | The action's parameters. |
| `spec.phases.retire.steps[].kind` | string | Whether the step only checks (check) or may change something (change). A run with --keep-going goes on past a failed check with the checks after it and stops before the next step that may change something. Unset: check for an action step whose action is readOnly and for a procedure step of the action verify, change for every other step. An action with an undo, a procedure step of the action restore, and a data, backup, confirm or reset step are never a check. One of `check`, `change`. |
| `spec.phases.retire.steps[].message` | string | What a confirm step asks. |
| `spec.phases.retire.steps[].name` | string | The step's name, its own within the phase. Required. |
| `spec.phases.retire.steps[].namespace` | string | The namespace of the Pod an action step runs as in the target or source cluster (where target or source). |
| `spec.phases.retire.steps[].network` | string | The engine network the step joins: none (default), default or a named network. |
| `spec.phases.retire.steps[].onFailure` | string | What a failure of the step does: stop (the default) ends the run there; continue records it and goes on with the next step. One of `stop`, `continue`. |
| `spec.phases.retire.steps[].phrase` | string | What the person types to confirm; the run's ID by default. |
| `spec.phases.retire.steps[].point` | string | latest, final or a point's ID. |
| `spec.phases.retire.steps[].removesTarget` | boolean | A discard step only: once it is done the target cluster no longer exists, and the run's lease there went with it, so the discard neither releases that lease nor takes it again when it resumes. |
| `spec.phases.retire.steps[].requireRestored` | boolean | A procedure step's: fail when the restore it runs restored nothing (its procedure's restoredCount at "0"), instead of succeeding with the reason RestoredNothing, for runs whose restore must take objects. |
| `spec.phases.retire.steps[].select` | list of string | The data or reset step's pairs of spec.data.map, by source data set; all by default. |
| `spec.phases.retire.steps[].set` | map of list of string | The procedure's parameters set for this step, each a list of arguments as the procedure declares it. |
| `spec.phases.retire.steps[].show` | list of string | The outputs and reports a confirmation shows, as &lt;step&gt;.&lt;output&gt;. |
| `spec.phases.retire.steps[].timeout` | string | How long an action step may run; one hour when unset. |
| `spec.phases.retire.steps[].type` | string | What the step runs. action: a SwitchoverAction (actionRef). procedure: an action of a data set's procedure on one of its points. data: a restore of each selected pair of spec.data.map. backup: Backups in the source, awaited until sealed. confirm: a stop until a person confirms. reset: in the phase reset only, each selected pair's target store put back for the next data step, which then replaces what it holds. Required. One of `action`, `procedure`, `data`, `backup`, `confirm`, `reset`. |
| `spec.phases.retire.steps[].when` | string | Runs the step only while the source's API answers (sourceReachable) or only while it does not (sourceUnreachable), and skips it otherwise; always when unset. One of `sourceReachable`, `sourceUnreachable`. |
| `spec.phases.retire.steps[].where` | string | Where an action step runs: on this workstation (default), or as a Pod in the target or source cluster. One of `workstation`, `target`, `source`. |
| `spec.phases.retire.steps[].with` | map of any | The action's parameters. |
| `spec.phases.rollback` | object | Further steps after the automatic undo of what ran. |
| `spec.phases.rollback.steps` | list of object | The phase's steps, which run in order. Required. |
| `spec.phases.rollback.steps[].action` | string | The procedure's action: restore, verify or an extra action's name. |
| `spec.phases.rollback.steps[].actionRef` | string | The SwitchoverAction an action step runs. |
| `spec.phases.rollback.steps[].bind` | map of string | The step's bindings: the action's or the procedure's binding names to the plan's. |
| `spec.phases.rollback.steps[].confirm` | string | A confirmation before or after the step. One of `before`, `after`. |
| `spec.phases.rollback.steps[].dataSet` | string | A procedure step's data set, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.rollback.steps[].dataSets` | list of string | A backup step's data sets, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.rollback.steps[].final` | boolean | A backup taken after a write stop or the freeze: the final points. |
| `spec.phases.rollback.steps[].goneWhen` | object | A removesTarget step's: how the run proves the target gone when its API no longer answers, an action whose run command exits 0 only on the hosting's positive answer that the target does not exist (a lookup of the cluster by its ID that finds none) and otherwise not. Only then does the discard go on without the target's platform check and lease, and the journal keeps the check's output as the evidence; a target that merely does not answer, or one whose check exits otherwise, fails the discard. A reachable target is checked and leased as always. |
| `spec.phases.rollback.steps[].goneWhen.actionRef` | string | The SwitchoverAction whose run command exits 0 only on a positive answer that the target does not exist. Required. |
| `spec.phases.rollback.steps[].goneWhen.bind` | map of string | The action's bindings: its binding names to the plan's. |
| `spec.phases.rollback.steps[].goneWhen.network` | string | The engine network the check joins: none (default), default or a named network. |
| `spec.phases.rollback.steps[].goneWhen.with` | map of any | The action's parameters. |
| `spec.phases.rollback.steps[].kind` | string | Whether the step only checks (check) or may change something (change). A run with --keep-going goes on past a failed check with the checks after it and stops before the next step that may change something. Unset: check for an action step whose action is readOnly and for a procedure step of the action verify, change for every other step. An action with an undo, a procedure step of the action restore, and a data, backup, confirm or reset step are never a check. One of `check`, `change`. |
| `spec.phases.rollback.steps[].message` | string | What a confirm step asks. |
| `spec.phases.rollback.steps[].name` | string | The step's name, its own within the phase. Required. |
| `spec.phases.rollback.steps[].namespace` | string | The namespace of the Pod an action step runs as in the target or source cluster (where target or source). |
| `spec.phases.rollback.steps[].network` | string | The engine network the step joins: none (default), default or a named network. |
| `spec.phases.rollback.steps[].onFailure` | string | What a failure of the step does: stop (the default) ends the run there; continue records it and goes on with the next step. One of `stop`, `continue`. |
| `spec.phases.rollback.steps[].phrase` | string | What the person types to confirm; the run's ID by default. |
| `spec.phases.rollback.steps[].point` | string | latest, final or a point's ID. |
| `spec.phases.rollback.steps[].removesTarget` | boolean | A discard step only: once it is done the target cluster no longer exists, and the run's lease there went with it, so the discard neither releases that lease nor takes it again when it resumes. |
| `spec.phases.rollback.steps[].requireRestored` | boolean | A procedure step's: fail when the restore it runs restored nothing (its procedure's restoredCount at "0"), instead of succeeding with the reason RestoredNothing, for runs whose restore must take objects. |
| `spec.phases.rollback.steps[].select` | list of string | The data or reset step's pairs of spec.data.map, by source data set; all by default. |
| `spec.phases.rollback.steps[].set` | map of list of string | The procedure's parameters set for this step, each a list of arguments as the procedure declares it. |
| `spec.phases.rollback.steps[].show` | list of string | The outputs and reports a confirmation shows, as &lt;step&gt;.&lt;output&gt;. |
| `spec.phases.rollback.steps[].timeout` | string | How long an action step may run; one hour when unset. |
| `spec.phases.rollback.steps[].type` | string | What the step runs. action: a SwitchoverAction (actionRef). procedure: an action of a data set's procedure on one of its points. data: a restore of each selected pair of spec.data.map. backup: Backups in the source, awaited until sealed. confirm: a stop until a person confirms. reset: in the phase reset only, each selected pair's target store put back for the next data step, which then replaces what it holds. Required. One of `action`, `procedure`, `data`, `backup`, `confirm`, `reset`. |
| `spec.phases.rollback.steps[].when` | string | Runs the step only while the source's API answers (sourceReachable) or only while it does not (sourceUnreachable), and skips it otherwise; always when unset. One of `sourceReachable`, `sourceUnreachable`. |
| `spec.phases.rollback.steps[].where` | string | Where an action step runs: on this workstation (default), or as a Pod in the target or source cluster. One of `workstation`, `target`, `source`. |
| `spec.phases.rollback.steps[].with` | map of any | The action's parameters. |
| `spec.phases.verify` | object | Checks the target after it took over. |
| `spec.phases.verify.steps` | list of object | The phase's steps, which run in order. Required. |
| `spec.phases.verify.steps[].action` | string | The procedure's action: restore, verify or an extra action's name. |
| `spec.phases.verify.steps[].actionRef` | string | The SwitchoverAction an action step runs. |
| `spec.phases.verify.steps[].bind` | map of string | The step's bindings: the action's or the procedure's binding names to the plan's. |
| `spec.phases.verify.steps[].confirm` | string | A confirmation before or after the step. One of `before`, `after`. |
| `spec.phases.verify.steps[].dataSet` | string | A procedure step's data set, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.verify.steps[].dataSets` | list of string | A backup step's data sets, &lt;namespace&gt;/&lt;data set&gt;. |
| `spec.phases.verify.steps[].final` | boolean | A backup taken after a write stop or the freeze: the final points. |
| `spec.phases.verify.steps[].goneWhen` | object | A removesTarget step's: how the run proves the target gone when its API no longer answers, an action whose run command exits 0 only on the hosting's positive answer that the target does not exist (a lookup of the cluster by its ID that finds none) and otherwise not. Only then does the discard go on without the target's platform check and lease, and the journal keeps the check's output as the evidence; a target that merely does not answer, or one whose check exits otherwise, fails the discard. A reachable target is checked and leased as always. |
| `spec.phases.verify.steps[].goneWhen.actionRef` | string | The SwitchoverAction whose run command exits 0 only on a positive answer that the target does not exist. Required. |
| `spec.phases.verify.steps[].goneWhen.bind` | map of string | The action's bindings: its binding names to the plan's. |
| `spec.phases.verify.steps[].goneWhen.network` | string | The engine network the check joins: none (default), default or a named network. |
| `spec.phases.verify.steps[].goneWhen.with` | map of any | The action's parameters. |
| `spec.phases.verify.steps[].kind` | string | Whether the step only checks (check) or may change something (change). A run with --keep-going goes on past a failed check with the checks after it and stops before the next step that may change something. Unset: check for an action step whose action is readOnly and for a procedure step of the action verify, change for every other step. An action with an undo, a procedure step of the action restore, and a data, backup, confirm or reset step are never a check. One of `check`, `change`. |
| `spec.phases.verify.steps[].message` | string | What a confirm step asks. |
| `spec.phases.verify.steps[].name` | string | The step's name, its own within the phase. Required. |
| `spec.phases.verify.steps[].namespace` | string | The namespace of the Pod an action step runs as in the target or source cluster (where target or source). |
| `spec.phases.verify.steps[].network` | string | The engine network the step joins: none (default), default or a named network. |
| `spec.phases.verify.steps[].onFailure` | string | What a failure of the step does: stop (the default) ends the run there; continue records it and goes on with the next step. One of `stop`, `continue`. |
| `spec.phases.verify.steps[].phrase` | string | What the person types to confirm; the run's ID by default. |
| `spec.phases.verify.steps[].point` | string | latest, final or a point's ID. |
| `spec.phases.verify.steps[].removesTarget` | boolean | A discard step only: once it is done the target cluster no longer exists, and the run's lease there went with it, so the discard neither releases that lease nor takes it again when it resumes. |
| `spec.phases.verify.steps[].requireRestored` | boolean | A procedure step's: fail when the restore it runs restored nothing (its procedure's restoredCount at "0"), instead of succeeding with the reason RestoredNothing, for runs whose restore must take objects. |
| `spec.phases.verify.steps[].select` | list of string | The data or reset step's pairs of spec.data.map, by source data set; all by default. |
| `spec.phases.verify.steps[].set` | map of list of string | The procedure's parameters set for this step, each a list of arguments as the procedure declares it. |
| `spec.phases.verify.steps[].show` | list of string | The outputs and reports a confirmation shows, as &lt;step&gt;.&lt;output&gt;. |
| `spec.phases.verify.steps[].timeout` | string | How long an action step may run; one hour when unset. |
| `spec.phases.verify.steps[].type` | string | What the step runs. action: a SwitchoverAction (actionRef). procedure: an action of a data set's procedure on one of its points. data: a restore of each selected pair of spec.data.map. backup: Backups in the source, awaited until sealed. confirm: a stop until a person confirms. reset: in the phase reset only, each selected pair's target store put back for the next data step, which then replaces what it holds. Required. One of `action`, `procedure`, `data`, `backup`, `confirm`, `reset`. |
| `spec.phases.verify.steps[].when` | string | Runs the step only while the source's API answers (sourceReachable) or only while it does not (sourceUnreachable), and skips it otherwise; always when unset. One of `sourceReachable`, `sourceUnreachable`. |
| `spec.phases.verify.steps[].where` | string | Where an action step runs: on this workstation (default), or as a Pod in the target or source cluster. One of `workstation`, `target`, `source`. |
| `spec.phases.verify.steps[].with` | map of any | The action's parameters. |
| `spec.records` | string | Where the run writes its Switchover record while it runs and when it ends: into the target, into the source, or into both (the default). Each copy goes through that cluster's API binding; a cluster whose binding the run does not have, or not yet, gets none. A copy in the source keeps the run's history after its target is removed. One of `target`, `source`, `both`. |
| `spec.repositories` | list of object | Where the source's points lie, as an offline restore takes them. Required. |
| `spec.repositories[].bucket` | string | &lt;region&gt;/&lt;bucket&gt; of the points. Required. |
| `spec.repositories[].endpoint` | string | The store's base URL. |
| `spec.repositories[].objectBucket` | string | &lt;region&gt;/&lt;bucket&gt; of the objects the points reference. |
| `spec.repositories[].site` | string | The site the repository belongs to, a name the plan's review and a data step's import show. Required. |
| `spec.source` | object | The cluster the switchover moves away from. Required. |
| `spec.source.apiBinding` | string | The binding of the source's API server, absent or unreachable in a disaster. |
| `spec.source.cluster` | string | The source cluster as the repositories name it. Required. |
| `spec.target` | object | The cluster the switchover moves to. Required. |
| `spec.target.apiBinding` | string | The binding of the target's API server. |
| `spec.target.cluster` | string | The target cluster as the repositories will name it. Required. |
