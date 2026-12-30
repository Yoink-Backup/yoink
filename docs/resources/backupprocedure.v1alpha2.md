<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# BackupProcedure

## Overview

How the data sets of a kind of store are backed up, restored and verified, for the DataSets of this namespace: the artifacts of a point, the steps of each action with their runtimes, and the bindings through which the steps reach the subject and the target. A ClusterBackupProcedure serves every namespace. Backups and Restores freeze the procedure as they find it, so a point restores with the declarations it was captured with.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `BackupProcedure`
- Plural: `backupprocedures`
- Scope: one namespace

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

The procedure: the kinds of subject it backs up, its runtime and target profile, the bindings its steps read through, the files of a point and the steps of each action.

| Field | Type | Description |
| --- | --- | --- |
| `spec.actions` | object | The steps of each action, by action: capture, prepare, restore, verify, into, recover and named extra actions for Sealed points; list, restore, verify, inspect, access, close and release for External points. Required. |
| `spec.actions.access` | list of object | Reads one copy a restore of an external point made, for a procedure of External points whose listing shows copies: the coordinator's own check of the copy's access between listings. Its steps run in the platform's namespace for external points with the policy's list credential, read the copy by $(copy.id), and may name $(copy.name) and the policy's $(source.&lt;name&gt;); they see no point, store or run secret. The coordinator runs it every 10 seconds while the listing or an earlier reading has shown the copy exposed or could not tell, and right after the restore step whose output first shows the copy restricted (restricts). externalPoints.copies.access reads its files. |
| `spec.actions.access[].env` | map of string | The step's environment beside the policy's list credential. A value may name $(source.&lt;name&gt;). |
| `spec.actions.access[].exec` | list of string | Argument vector; one argument of the action's first step names $(copy.id). Required. |
| `spec.actions.access[].resources` | object | The container's size: requests of cpu and memory and a limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply. |
| `spec.actions.access[].resources.limits` | object | The most memory, and optionally CPU, the container may use. Required. |
| `spec.actions.access[].resources.limits.cpu` | string | The CPU the container may use, a positive quantity such as 500m or 2, at least its request. Without it, the container uses whatever CPU its node has free beyond its request. |
| `spec.actions.access[].resources.limits.memory` | string | The memory the container may use, a positive quantity such as 512Mi, at least its request. Required. |
| `spec.actions.access[].resources.requests` | object | What the container requests: the scheduler places it where this much CPU and memory is free. Required. |
| `spec.actions.access[].resources.requests.cpu` | string | The CPU the container requests, a positive quantity such as 100m. Required. |
| `spec.actions.access[].resources.requests.memory` | string | The memory the container requests, a positive quantity such as 256Mi. Required. |
| `spec.actions.access[].runtimeRef` | object | The runtime whose image the step runs in; the procedure's when unset. |
| `spec.actions.access[].runtimeRef.kind` | string | BackupRuntime, a runtime of the DataSet's namespace, or ClusterBackupRuntime. Required. One of `BackupRuntime`, `ClusterBackupRuntime`. |
| `spec.actions.access[].runtimeRef.name` | string | The runtime's name. Required. |
| `spec.actions.access[].stdout` | object | The file of /work the standard output becomes. Required. |
| `spec.actions.access[].stdout.file` | string | The file of /work the standard output becomes, a path below /work. Required. |
| `spec.actions.access[].writablePaths` | list of string | Directories the tool writes besides /work and /tmp, each an empty directory of its own for the step's run. |
| `spec.actions.capture` | list of object | The steps that write a point's artifacts, in order: they read the subject through captureBindings and write the files of /point the seal stores. |
| `spec.actions.capture[].bind` | string | The binding of the phase's bindings whose granted credential the step receives, in its binding format. |
| `spec.actions.capture[].env` | map of string | Further environment variables of the step, by name. |
| `spec.actions.capture[].exec` | list of string | Argument vector. An entire $(parameters.name\[\*\]) argument expands a declared string list; $(env.NAME) becomes that variable of the step's own environment (its env or its binding's) when the program starts. Required. |
| `spec.actions.capture[].failures` | list of object | The lines of the tool's standard error that mean a class of yoink's failure catalog, matched in order. The class must be one the catalog lets a procedure declare, or the procedure registers nothing (InvalidProcedure). |
| `spec.actions.capture[].failures[].class` | string | The class of yoink's failure catalog the line means, one the catalog lets a procedure declare. Required. |
| `spec.actions.capture[].failures[].pattern` | string | An RE2 regular expression matched against each line of the tool's standard error (its first 4096 bytes); it must not match an empty line. The class of the first line a failure matches is the step's failure, else ToolFailed. Required. |
| `spec.actions.capture[].outputs` | map of object | The step's string outputs, files of /work it writes, by name, which later steps and the procedure's restoredCount may name. They are recorded with the step. |
| `spec.actions.capture[].outputs.*.file` | string | The file of /work the step writes the value to: one line of UTF-8 text, not empty, of at most 8192 bytes; a final line break is dropped. Required. |
| `spec.actions.capture[].outputs.*.type` | string | The value's type: string. Required. One of `string`. |
| `spec.actions.capture[].resources` | object | The container's size, as the coordinator runs it in the DataSet's namespace: requests of cpu and memory and a limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply. |
| `spec.actions.capture[].resources.limits` | object | The most memory, and optionally CPU, the container may use. Required. |
| `spec.actions.capture[].resources.limits.cpu` | string | The CPU the container may use, a positive quantity such as 500m or 2, at least its request. Without it, the container uses whatever CPU its node has free beyond its request. |
| `spec.actions.capture[].resources.limits.memory` | string | The memory the container may use, a positive quantity such as 512Mi, at least its request. Required. |
| `spec.actions.capture[].resources.requests` | object | What the container requests: the scheduler places it where this much CPU and memory is free. Required. |
| `spec.actions.capture[].resources.requests.cpu` | string | The CPU the container requests, a positive quantity such as 100m. Required. |
| `spec.actions.capture[].resources.requests.memory` | string | The memory the container requests, a positive quantity such as 256Mi. Required. |
| `spec.actions.capture[].runtimeRef` | object | The runtime whose image the step runs in; the procedure's runtimeRef when unset. |
| `spec.actions.capture[].runtimeRef.kind` | string | BackupRuntime, a runtime of the DataSet's namespace, or ClusterBackupRuntime. Required. One of `BackupRuntime`, `ClusterBackupRuntime`. |
| `spec.actions.capture[].runtimeRef.name` | string | The runtime's name. Required. |
| `spec.actions.capture[].seedFromImage` | list of string | Writable directories that start as a copy of what the step's own image holds there instead of empty (the configuration directory a tool renders into beside the files it ships, say), each one of writablePaths: before the step starts, the platform's program copies that directory of the step's image, files with their modes, directories and symbolic links, into the empty directory the step then mounts in its place. |
| `spec.actions.capture[].stdout` | object | Where the step's standard output goes: a file artifact of the point, a file of /work, or discard. A capture step reads no artifact: the restore, verify and into steps do. |
| `spec.actions.capture[].stdout.artifact` | string | The file artifact of the point the output becomes, which streams into the seal while the step writes it. |
| `spec.actions.capture[].stdout.discard` | boolean | Throws the standard output away. One of `true`. |
| `spec.actions.capture[].stdout.file` | string | A file of /work the standard output becomes, which the later steps of the run read, such as a listing another image compares: it appears whole only after the program succeeded, and never replaces an existing file. |
| `spec.actions.capture[].writablePaths` | list of string | Directories the tool writes besides /work and /tmp (its configuration it renders, its own temporary files): each is an empty directory of its own for the step's run, and the rest of its file system stays read-only. |
| `spec.actions.close` | list of object | Closes the public access of the copy a restore of an external point made, for a procedure of External points. The steps run when a restore that keeps its copy (beside) ended, in any outcome, while the copy is not shown reachable only privately. They run once, with the policy's restore credential, and read what a release step reads. One of them writes the file of externalPoints.copy.state again: the copy is kept only when that file then shows it not public, and released otherwise. Without a close action such a copy is always released. |
| `spec.actions.close[].env` | map of string | The step's environment beside the policy's restore credential. |
| `spec.actions.close[].exec` | list of string | Argument vector. Required. |
| `spec.actions.close[].forEach` | object | Runs the step once per item of a list an earlier step of the action wrote. |
| `spec.actions.close[].forEach.as` | string | The name the step reads an item by: $(each.&lt;as&gt;.&lt;path&gt;). Required. |
| `spec.actions.close[].forEach.from` | string | The file; its top level is the list unless items names where it stands. Required. |
| `spec.actions.close[].forEach.items` | string | ExternalPointsPath is where a field stands within one item of the tool's JSON: keys joined by dots. A key that is a number names the item at that position of a list, counted from 0. |
| `spec.actions.close[].forEach.key` | string | Where an item holds the key a list step's file keeps its output by, such as its ID. |
| `spec.actions.close[].forEach.where` | object | Leaves out the items whose value at path is not equals, is notEquals, or does not start with prefix. |
| `spec.actions.close[].forEach.where.equals` | string | The value the item's field at path must have. |
| `spec.actions.close[].forEach.where.notEquals` | string | A value the item's field at path must not have. |
| `spec.actions.close[].forEach.where.path` | string | ExternalPointsPath is where a field stands within one item of the tool's JSON: keys joined by dots. A key that is a number names the item at that position of a list, counted from 0. Required. |
| `spec.actions.close[].forEach.where.prefix` | string | What the item's field at path must start with. |
| `spec.actions.close[].forEach.whereAll` | list of object | Further conditions of where's form, each of which an item must meet as well, such as a boolean field's value ("true" or "false") and a name it must not have. |
| `spec.actions.close[].forEach.whereAll[].equals` | string | The value the item's field at path must have. |
| `spec.actions.close[].forEach.whereAll[].notEquals` | string | A value the item's field at path must not have. |
| `spec.actions.close[].forEach.whereAll[].path` | string | ExternalPointsPath is where a field stands within one item of the tool's JSON: keys joined by dots. A key that is a number names the item at that position of a list, counted from 0. Required. |
| `spec.actions.close[].forEach.whereAll[].prefix` | string | What the item's field at path must start with. |
| `spec.actions.close[].resources` | object | The container's size: requests of cpu and memory and a limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply. |
| `spec.actions.close[].resources.limits` | object | The most memory, and optionally CPU, the container may use. Required. |
| `spec.actions.close[].resources.limits.cpu` | string | The CPU the container may use, a positive quantity such as 500m or 2, at least its request. Without it, the container uses whatever CPU its node has free beyond its request. |
| `spec.actions.close[].resources.limits.memory` | string | The memory the container may use, a positive quantity such as 512Mi, at least its request. Required. |
| `spec.actions.close[].resources.requests` | object | What the container requests: the scheduler places it where this much CPU and memory is free. Required. |
| `spec.actions.close[].resources.requests.cpu` | string | The CPU the container requests, a positive quantity such as 100m. Required. |
| `spec.actions.close[].resources.requests.memory` | string | The memory the container requests, a positive quantity such as 256Mi. Required. |
| `spec.actions.close[].runtimeRef` | object | The runtime whose image the step runs in; the procedure's when unset. |
| `spec.actions.close[].runtimeRef.kind` | string | BackupRuntime, a runtime of the DataSet's namespace, or ClusterBackupRuntime. Required. One of `BackupRuntime`, `ClusterBackupRuntime`. |
| `spec.actions.close[].runtimeRef.name` | string | The runtime's name. Required. |
| `spec.actions.close[].stdout` | object | The file of /work the standard output becomes. |
| `spec.actions.close[].stdout.file` | string | The file of /work the standard output becomes, a path below /work. Required. |
| `spec.actions.close[].writablePaths` | list of string | Directories the tool writes besides /work and /tmp, each an empty directory of its own for the step's run. |
| `spec.actions.extra` | map of list of object | Named actions beside the phases, each a list of steps like a verify phase's: they work on a point's files at /point and bind the target profile's bindings. No platform component runs them on its own; a person runs one with the offline replay's --action &lt;name&gt;. |
| `spec.actions.extra.*[].bind` | string | The binding of the phase's bindings whose granted credential the step receives, in its binding format. |
| `spec.actions.extra.*[].env` | map of string | Further environment variables of the step, by name. |
| `spec.actions.extra.*[].exec` | list of string | Argument vector. An entire $(parameters.name\[\*\]) argument expands a declared string list; $(env.NAME) becomes that variable of the step's own environment (its env or its binding's) when the program starts. Required. |
| `spec.actions.extra.*[].failures` | list of object | The lines of the tool's standard error that mean a class of yoink's failure catalog, matched in order. The class must be one the catalog lets a procedure declare, or the procedure registers nothing (InvalidProcedure). |
| `spec.actions.extra.*[].failures[].class` | string | The class of yoink's failure catalog the line means, one the catalog lets a procedure declare. Required. |
| `spec.actions.extra.*[].failures[].pattern` | string | An RE2 regular expression matched against each line of the tool's standard error (its first 4096 bytes); it must not match an empty line. The class of the first line a failure matches is the step's failure, else ToolFailed. Required. |
| `spec.actions.extra.*[].files` | map of string | Files the step's program writes before the tool starts, for a procedure of External points: by path under /tmp or /work, their content, which may name $(copy.outputs.&lt;name&gt;), such as the copy's certificate for a tool that reads it from a file. |
| `spec.actions.extra.*[].outputs` | map of object | The step's string outputs, files of /work it writes, by name: what it reports, such as the number of objects it verified, which the procedure's restoredCount may name. They are recorded with the step. |
| `spec.actions.extra.*[].outputs.*.file` | string | The file of /work the step writes the value to: one line of UTF-8 text, not empty, of at most 8192 bytes; a final line break is dropped. Required. |
| `spec.actions.extra.*[].outputs.*.type` | string | The value's type: string. Required. One of `string`. |
| `spec.actions.extra.*[].resources` | object | The container's size, as the coordinator runs it in the DataSet's namespace: requests of cpu and memory and a limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply. |
| `spec.actions.extra.*[].resources.limits` | object | The most memory, and optionally CPU, the container may use. Required. |
| `spec.actions.extra.*[].resources.limits.cpu` | string | The CPU the container may use, a positive quantity such as 500m or 2, at least its request. Without it, the container uses whatever CPU its node has free beyond its request. |
| `spec.actions.extra.*[].resources.limits.memory` | string | The memory the container may use, a positive quantity such as 512Mi, at least its request. Required. |
| `spec.actions.extra.*[].resources.requests` | object | What the container requests: the scheduler places it where this much CPU and memory is free. Required. |
| `spec.actions.extra.*[].resources.requests.cpu` | string | The CPU the container requests, a positive quantity such as 100m. Required. |
| `spec.actions.extra.*[].resources.requests.memory` | string | The memory the container requests, a positive quantity such as 256Mi. Required. |
| `spec.actions.extra.*[].runtimeRef` | object | The runtime whose image the step runs in; the procedure's runtimeRef when unset. |
| `spec.actions.extra.*[].runtimeRef.kind` | string | BackupRuntime, a runtime of the DataSet's namespace, or ClusterBackupRuntime. Required. One of `BackupRuntime`, `ClusterBackupRuntime`. |
| `spec.actions.extra.*[].runtimeRef.name` | string | The runtime's name. Required. |
| `spec.actions.extra.*[].seedFromImage` | list of string | Writable directories that start as a copy of what the step's own image holds there instead of empty (the configuration directory a tool renders into beside the files it ships, say), each one of writablePaths: before the step starts, the platform's program copies that directory of the step's image, files with their modes, directories and symbolic links, into the empty directory the step then mounts in its place. |
| `spec.actions.extra.*[].stdin` | object | The file artifact of the point the step reads as its standard input. |
| `spec.actions.extra.*[].stdin.artifact` | string | The name of the artifact (spec.artifacts) whose file the step reads, as it streams from the repository; the runner checks its length and SHA-256 against the point's records while it feeds it, and ends the step's program before it sees the end of an input that differs. Required. |
| `spec.actions.extra.*[].stdin.partial` | boolean | The step may end before it has read the whole artifact, as a tool that reads an archive's table of contents does. Without it, a step that exits without reading all of its input fails. |
| `spec.actions.extra.*[].stdout` | object | Where the step's standard output goes: a file artifact of the point, a file of /work, or discard. |
| `spec.actions.extra.*[].stdout.artifact` | string | The file artifact of the point the output becomes, which streams into the seal while the step writes it. |
| `spec.actions.extra.*[].stdout.discard` | boolean | Throws the standard output away. One of `true`. |
| `spec.actions.extra.*[].stdout.file` | string | A file of /work the standard output becomes, which the later steps of the run read, such as a listing another image compares: it appears whole only after the program succeeded, and never replaces an existing file. |
| `spec.actions.extra.*[].writablePaths` | list of string | Directories the tool writes besides /work and /tmp (its configuration it renders, its own temporary files): each is an empty directory of its own for the step's run, and the rest of its file system stays read-only. |
| `spec.actions.inspect` | list of object | Reads, for a procedure of External points that restores, the object the copy's ID names at the points' maker, right before every step that acts on the copy: each release and close step, and each restore step that names $(copy.id) or $(copy.outputs.&lt;name&gt;). Its one step reads the copy by $(copy.id) with the policy's restore credential and writes the file externalPoints.copy.inspect reads. The step after it starts its tool only when that file shows the copy's ID under this run's $(copy.name); otherwise it fails without calling the tool, so a step never acts on an object the run did not make. It reads $(copy.id), $(copy.name), $(point.location) and the policy's $(source.&lt;name&gt;). |
| `spec.actions.inspect[].env` | map of string | The step's environment beside the policy's restore credential. |
| `spec.actions.inspect[].exec` | list of string | Argument vector; one argument names $(copy.id). Required. |
| `spec.actions.inspect[].resources` | object | The container's size: requests of cpu and memory and a limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply. |
| `spec.actions.inspect[].resources.limits` | object | The most memory, and optionally CPU, the container may use. Required. |
| `spec.actions.inspect[].resources.limits.cpu` | string | The CPU the container may use, a positive quantity such as 500m or 2, at least its request. Without it, the container uses whatever CPU its node has free beyond its request. |
| `spec.actions.inspect[].resources.limits.memory` | string | The memory the container may use, a positive quantity such as 512Mi, at least its request. Required. |
| `spec.actions.inspect[].resources.requests` | object | What the container requests: the scheduler places it where this much CPU and memory is free. Required. |
| `spec.actions.inspect[].resources.requests.cpu` | string | The CPU the container requests, a positive quantity such as 100m. Required. |
| `spec.actions.inspect[].resources.requests.memory` | string | The memory the container requests, a positive quantity such as 256Mi. Required. |
| `spec.actions.inspect[].runtimeRef` | object | The runtime whose image the step runs in; the procedure's when unset. |
| `spec.actions.inspect[].runtimeRef.kind` | string | BackupRuntime, a runtime of the DataSet's namespace, or ClusterBackupRuntime. Required. One of `BackupRuntime`, `ClusterBackupRuntime`. |
| `spec.actions.inspect[].runtimeRef.name` | string | The runtime's name. Required. |
| `spec.actions.inspect[].stdout` | object | The file of /work the standard output becomes: the file externalPoints.copy.inspect reads. Required. |
| `spec.actions.inspect[].stdout.file` | string | The file of /work the standard output becomes, a path below /work. Required. |
| `spec.actions.inspect[].writablePaths` | list of string | Directories the tool writes besides /work and /tmp, each an empty directory of its own for the step's run. |
| `spec.actions.into` | list of object | The steps of a Restore in mode into or beside (spec.into, spec.beside): they write a fetched point into the target store through intoBindings. They read the Restore's $(restore.namespace) and $(restore.name), which a Restore made anew after a failed attempt keeps, so a step can tell what an earlier attempt of the same Restore wrote. |
| `spec.actions.into[].bind` | string | The binding of the phase's bindings whose granted credential the step receives, in its binding format. |
| `spec.actions.into[].env` | map of string | Further environment variables of the step, by name. |
| `spec.actions.into[].exec` | list of string | Argument vector. An entire $(parameters.name\[\*\]) argument expands a declared string list; $(env.NAME) becomes that variable of the step's own environment (its env or its binding's) when the program starts. Required. |
| `spec.actions.into[].failures` | list of object | The lines of the tool's standard error that mean a class of yoink's failure catalog, matched in order. The class must be one the catalog lets a procedure declare, or the procedure registers nothing (InvalidProcedure). |
| `spec.actions.into[].failures[].class` | string | The class of yoink's failure catalog the line means, one the catalog lets a procedure declare. Required. |
| `spec.actions.into[].failures[].pattern` | string | An RE2 regular expression matched against each line of the tool's standard error (its first 4096 bytes); it must not match an empty line. The class of the first line a failure matches is the step's failure, else ToolFailed. Required. |
| `spec.actions.into[].outputs` | map of object | The step's string outputs, files of /work it writes, by name, which later steps and the procedure's restoredCount may name. They are recorded with the step. |
| `spec.actions.into[].outputs.*.file` | string | The file of /work the step writes the value to: one line of UTF-8 text, not empty, of at most 8192 bytes; a final line break is dropped. Required. |
| `spec.actions.into[].outputs.*.type` | string | The value's type: string. Required. One of `string`. |
| `spec.actions.into[].resources` | object | The container's size, as the coordinator runs it in the DataSet's namespace: requests of cpu and memory and a limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply. |
| `spec.actions.into[].resources.limits` | object | The most memory, and optionally CPU, the container may use. Required. |
| `spec.actions.into[].resources.limits.cpu` | string | The CPU the container may use, a positive quantity such as 500m or 2, at least its request. Without it, the container uses whatever CPU its node has free beyond its request. |
| `spec.actions.into[].resources.limits.memory` | string | The memory the container may use, a positive quantity such as 512Mi, at least its request. Required. |
| `spec.actions.into[].resources.requests` | object | What the container requests: the scheduler places it where this much CPU and memory is free. Required. |
| `spec.actions.into[].resources.requests.cpu` | string | The CPU the container requests, a positive quantity such as 100m. Required. |
| `spec.actions.into[].resources.requests.memory` | string | The memory the container requests, a positive quantity such as 256Mi. Required. |
| `spec.actions.into[].runtimeRef` | object | The runtime whose image the step runs in; the procedure's runtimeRef when unset. |
| `spec.actions.into[].runtimeRef.kind` | string | BackupRuntime, a runtime of the DataSet's namespace, or ClusterBackupRuntime. Required. One of `BackupRuntime`, `ClusterBackupRuntime`. |
| `spec.actions.into[].runtimeRef.name` | string | The runtime's name. Required. |
| `spec.actions.into[].seedFromImage` | list of string | Writable directories that start as a copy of what the step's own image holds there instead of empty (the configuration directory a tool renders into beside the files it ships, say), each one of writablePaths: before the step starts, the platform's program copies that directory of the step's image, files with their modes, directories and symbolic links, into the empty directory the step then mounts in its place. |
| `spec.actions.into[].stdin` | object | The file artifact of the point the step reads as its standard input. |
| `spec.actions.into[].stdin.artifact` | string | The name of the artifact (spec.artifacts) whose file the step reads, as it streams from the repository; the runner checks its length and SHA-256 against the point's records while it feeds it, and ends the step's program before it sees the end of an input that differs. Required. |
| `spec.actions.into[].stdin.partial` | boolean | The step may end before it has read the whole artifact, as a tool that reads an archive's table of contents does. Without it, a step that exits without reading all of its input fails. |
| `spec.actions.into[].stdout` | object | Where the step's standard output goes: a file artifact of the point, a file of /work, or discard. |
| `spec.actions.into[].stdout.artifact` | string | The file artifact of the point the output becomes, which streams into the seal while the step writes it. |
| `spec.actions.into[].stdout.discard` | boolean | Throws the standard output away. One of `true`. |
| `spec.actions.into[].stdout.file` | string | A file of /work the standard output becomes, which the later steps of the run read, such as a listing another image compares: it appears whole only after the program succeeded, and never replaces an existing file. |
| `spec.actions.into[].writablePaths` | list of string | Directories the tool writes besides /work and /tmp (its configuration it renders, its own temporary files): each is an empty directory of its own for the step's run, and the rest of its file system stays read-only. |
| `spec.actions.list` | list of object | Lists the points someone else makes, for a procedure of External points: each step's standard output becomes a file of /work, which externalPoints reads. The platform runs the steps for every ExternalPointPolicy that names the procedure, once per poll for all of the policy's stores together, in the platform's own namespace with the policy's credential; they see no store and no data. |
| `spec.actions.list[].env` | map of string | The step's environment beside the policy's credential. A value may name $(source.&lt;name&gt;), a parameter of the ExternalPointPolicy's source. |
| `spec.actions.list[].exec` | list of string | Argument vector. An argument may name $(source.&lt;name&gt;), a parameter of the ExternalPointPolicy's source, such as the project to list. Required. |
| `spec.actions.list[].failures` | list of object | The lines of the tool's standard error that mean a class of yoink's failure catalog, matched in order. The class must be one the catalog lets a procedure declare, or the procedure registers nothing (InvalidProcedure). A run that fails with a transient class, such as SourceBusy, runs again after growing pauses (10, 30, 60 and 90 seconds), for a step with forEach the failed item's run only; the step's failure carries the class. |
| `spec.actions.list[].failures[].class` | string | The class of yoink's failure catalog the line means, one the catalog lets a procedure declare. Required. |
| `spec.actions.list[].failures[].pattern` | string | An RE2 regular expression matched against each line of the tool's standard error (its first 4096 bytes); it must not match an empty line. The class of the first line a failure matches is the step's failure, else ToolFailed. Required. |
| `spec.actions.list[].forEach` | object | Runs the step once per item of a list an earlier list step wrote; its file maps each item's key to what the tool printed for it, an empty object for no item. |
| `spec.actions.list[].forEach.as` | string | The name the step reads an item by: $(each.&lt;as&gt;.&lt;path&gt;). Required. |
| `spec.actions.list[].forEach.from` | string | The file; its top level is the list unless items names where it stands. Required. |
| `spec.actions.list[].forEach.items` | string | ExternalPointsPath is where a field stands within one item of the tool's JSON: keys joined by dots. A key that is a number names the item at that position of a list, counted from 0. |
| `spec.actions.list[].forEach.key` | string | Where an item holds the key a list step's file keeps its output by, such as its ID. |
| `spec.actions.list[].forEach.where` | object | Leaves out the items whose value at path is not equals, is notEquals, or does not start with prefix. |
| `spec.actions.list[].forEach.where.equals` | string | The value the item's field at path must have. |
| `spec.actions.list[].forEach.where.notEquals` | string | A value the item's field at path must not have. |
| `spec.actions.list[].forEach.where.path` | string | ExternalPointsPath is where a field stands within one item of the tool's JSON: keys joined by dots. A key that is a number names the item at that position of a list, counted from 0. Required. |
| `spec.actions.list[].forEach.where.prefix` | string | What the item's field at path must start with. |
| `spec.actions.list[].forEach.whereAll` | list of object | Further conditions of where's form, each of which an item must meet as well, such as a boolean field's value ("true" or "false") and a name it must not have. |
| `spec.actions.list[].forEach.whereAll[].equals` | string | The value the item's field at path must have. |
| `spec.actions.list[].forEach.whereAll[].notEquals` | string | A value the item's field at path must not have. |
| `spec.actions.list[].forEach.whereAll[].path` | string | ExternalPointsPath is where a field stands within one item of the tool's JSON: keys joined by dots. A key that is a number names the item at that position of a list, counted from 0. Required. |
| `spec.actions.list[].forEach.whereAll[].prefix` | string | What the item's field at path must start with. |
| `spec.actions.list[].resources` | object | The container's size: requests of cpu and memory and a limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply. |
| `spec.actions.list[].resources.limits` | object | The most memory, and optionally CPU, the container may use. Required. |
| `spec.actions.list[].resources.limits.cpu` | string | The CPU the container may use, a positive quantity such as 500m or 2, at least its request. Without it, the container uses whatever CPU its node has free beyond its request. |
| `spec.actions.list[].resources.limits.memory` | string | The memory the container may use, a positive quantity such as 512Mi, at least its request. Required. |
| `spec.actions.list[].resources.requests` | object | What the container requests: the scheduler places it where this much CPU and memory is free. Required. |
| `spec.actions.list[].resources.requests.cpu` | string | The CPU the container requests, a positive quantity such as 100m. Required. |
| `spec.actions.list[].resources.requests.memory` | string | The memory the container requests, a positive quantity such as 256Mi. Required. |
| `spec.actions.list[].runtimeRef` | object | The runtime whose image the step runs in; the procedure's when unset. |
| `spec.actions.list[].runtimeRef.kind` | string | BackupRuntime, a runtime of the DataSet's namespace, or ClusterBackupRuntime. Required. One of `BackupRuntime`, `ClusterBackupRuntime`. |
| `spec.actions.list[].runtimeRef.name` | string | The runtime's name. Required. |
| `spec.actions.list[].stdout` | object | The file of /work the standard output becomes. Required. |
| `spec.actions.list[].stdout.file` | string | The file of /work the standard output becomes, a path below /work. Required. |
| `spec.actions.list[].writablePaths` | list of string | Directories the tool writes besides /work and /tmp, each an empty directory of its own for the step's run. |
| `spec.actions.prepare` | list of object | Steps of a restore that run beside the fetch, before the target and without the point: each may read the live store's credential through prepareBindings, and its secret outputs reach the target's services (files\[\].prepared). |
| `spec.actions.prepare[].bind` | string | The binding of the phase's bindings whose granted credential the step receives, in its binding format. |
| `spec.actions.prepare[].env` | map of string | Further environment variables of the step, by name. |
| `spec.actions.prepare[].exec` | list of string | Argument vector. An entire $(parameters.name\[\*\]) argument expands a declared string list; $(env.NAME) becomes that variable of the step's own environment (its env or its binding's) when the program starts. Required. |
| `spec.actions.prepare[].failures` | list of object | The lines of the tool's standard error that mean a class of yoink's failure catalog, matched in order. The class must be one the catalog lets a procedure declare, or the procedure registers nothing (InvalidProcedure). |
| `spec.actions.prepare[].failures[].class` | string | The class of yoink's failure catalog the line means, one the catalog lets a procedure declare. Required. |
| `spec.actions.prepare[].failures[].pattern` | string | An RE2 regular expression matched against each line of the tool's standard error (its first 4096 bytes); it must not match an empty line. The class of the first line a failure matches is the step's failure, else ToolFailed. Required. |
| `spec.actions.prepare[].outputs` | map of object | Key material the step writes into a file of /work or prints to its standard output, which the step's runner encrypts to the coordinator alone; the coordinator puts it into the Restore's own Secret, which its recovery services mount (files\[\].prepared) and which ends with the Restore's target. |
| `spec.actions.prepare[].outputs.*.file` | string | The file of /work the step writes the key material to. |
| `spec.actions.prepare[].outputs.*.stdout` | boolean | The key material is the step's standard output, exactly as the program prints it (1 to 1024 bytes), for a tool that writes no file, such as a command-line client in an image without a shell; at most one output of a step. One of `true`. |
| `spec.actions.prepare[].outputs.*.type` | string | The output's type: secret. Required. One of `secret`. |
| `spec.actions.prepare[].resources` | object | The container's size, as the coordinator runs it in the DataSet's namespace: requests of cpu and memory and a limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply. |
| `spec.actions.prepare[].resources.limits` | object | The most memory, and optionally CPU, the container may use. Required. |
| `spec.actions.prepare[].resources.limits.cpu` | string | The CPU the container may use, a positive quantity such as 500m or 2, at least its request. Without it, the container uses whatever CPU its node has free beyond its request. |
| `spec.actions.prepare[].resources.limits.memory` | string | The memory the container may use, a positive quantity such as 512Mi, at least its request. Required. |
| `spec.actions.prepare[].resources.requests` | object | What the container requests: the scheduler places it where this much CPU and memory is free. Required. |
| `spec.actions.prepare[].resources.requests.cpu` | string | The CPU the container requests, a positive quantity such as 100m. Required. |
| `spec.actions.prepare[].resources.requests.memory` | string | The memory the container requests, a positive quantity such as 256Mi. Required. |
| `spec.actions.prepare[].runtimeRef` | object | The runtime whose image the step runs in; the procedure's runtimeRef when unset. |
| `spec.actions.prepare[].runtimeRef.kind` | string | BackupRuntime, a runtime of the DataSet's namespace, or ClusterBackupRuntime. Required. One of `BackupRuntime`, `ClusterBackupRuntime`. |
| `spec.actions.prepare[].runtimeRef.name` | string | The runtime's name. Required. |
| `spec.actions.prepare[].seedFromImage` | list of string | Writable directories that start as a copy of what the step's own image holds there instead of empty (the configuration directory a tool renders into beside the files it ships, say), each one of writablePaths: before the step starts, the platform's program copies that directory of the step's image, files with their modes, directories and symbolic links, into the empty directory the step then mounts in its place. |
| `spec.actions.prepare[].writablePaths` | list of string | Directories the tool writes besides /work and /tmp (its configuration it renders, its own temporary files): each is an empty directory of its own for the step's run, and the rest of its file system stays read-only. |
| `spec.actions.recover` | list of object | A recover's steps (spec.recover): they write a fetched point into the data set's own live subject through recoverBindings, and check it there, after the point passed its restore test. Each is a command. |
| `spec.actions.recover[].bind` | string | The binding of the phase's bindings whose granted credential the step receives, in its binding format. |
| `spec.actions.recover[].env` | map of string | Further environment variables of the step, by name. |
| `spec.actions.recover[].exec` | list of string | Argument vector. An entire $(parameters.name\[\*\]) argument expands a declared string list; $(env.NAME) becomes that variable of the step's own environment (its env or its binding's) when the program starts. Required. |
| `spec.actions.recover[].failures` | list of object | The lines of the tool's standard error that mean a class of yoink's failure catalog, matched in order. The class must be one the catalog lets a procedure declare, or the procedure registers nothing (InvalidProcedure). |
| `spec.actions.recover[].failures[].class` | string | The class of yoink's failure catalog the line means, one the catalog lets a procedure declare. Required. |
| `spec.actions.recover[].failures[].pattern` | string | An RE2 regular expression matched against each line of the tool's standard error (its first 4096 bytes); it must not match an empty line. The class of the first line a failure matches is the step's failure, else ToolFailed. Required. |
| `spec.actions.recover[].outputs` | map of object | The step's string outputs, files of /work it writes, by name, which later steps and the procedure's restoredCount may name. They are recorded with the step. |
| `spec.actions.recover[].outputs.*.file` | string | The file of /work the step writes the value to: one line of UTF-8 text, not empty, of at most 8192 bytes; a final line break is dropped. Required. |
| `spec.actions.recover[].outputs.*.type` | string | The value's type: string. Required. One of `string`. |
| `spec.actions.recover[].resources` | object | The container's size, as the coordinator runs it in the DataSet's namespace: requests of cpu and memory and a limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply. |
| `spec.actions.recover[].resources.limits` | object | The most memory, and optionally CPU, the container may use. Required. |
| `spec.actions.recover[].resources.limits.cpu` | string | The CPU the container may use, a positive quantity such as 500m or 2, at least its request. Without it, the container uses whatever CPU its node has free beyond its request. |
| `spec.actions.recover[].resources.limits.memory` | string | The memory the container may use, a positive quantity such as 512Mi, at least its request. Required. |
| `spec.actions.recover[].resources.requests` | object | What the container requests: the scheduler places it where this much CPU and memory is free. Required. |
| `spec.actions.recover[].resources.requests.cpu` | string | The CPU the container requests, a positive quantity such as 100m. Required. |
| `spec.actions.recover[].resources.requests.memory` | string | The memory the container requests, a positive quantity such as 256Mi. Required. |
| `spec.actions.recover[].runtimeRef` | object | The runtime whose image the step runs in; the procedure's runtimeRef when unset. |
| `spec.actions.recover[].runtimeRef.kind` | string | BackupRuntime, a runtime of the DataSet's namespace, or ClusterBackupRuntime. Required. One of `BackupRuntime`, `ClusterBackupRuntime`. |
| `spec.actions.recover[].runtimeRef.name` | string | The runtime's name. Required. |
| `spec.actions.recover[].seedFromImage` | list of string | Writable directories that start as a copy of what the step's own image holds there instead of empty (the configuration directory a tool renders into beside the files it ships, say), each one of writablePaths: before the step starts, the platform's program copies that directory of the step's image, files with their modes, directories and symbolic links, into the empty directory the step then mounts in its place. |
| `spec.actions.recover[].stdin` | object | The file artifact of the point the step reads as its standard input. |
| `spec.actions.recover[].stdin.artifact` | string | The name of the artifact (spec.artifacts) whose file the step reads, as it streams from the repository; the runner checks its length and SHA-256 against the point's records while it feeds it, and ends the step's program before it sees the end of an input that differs. Required. |
| `spec.actions.recover[].stdin.partial` | boolean | The step may end before it has read the whole artifact, as a tool that reads an archive's table of contents does. Without it, a step that exits without reading all of its input fails. |
| `spec.actions.recover[].stdout` | object | Where the step's standard output goes: a file artifact of the point, a file of /work, or discard. |
| `spec.actions.recover[].stdout.artifact` | string | The file artifact of the point the output becomes, which streams into the seal while the step writes it. |
| `spec.actions.recover[].stdout.discard` | boolean | Throws the standard output away. One of `true`. |
| `spec.actions.recover[].stdout.file` | string | A file of /work the standard output becomes, which the later steps of the run read, such as a listing another image compares: it appears whole only after the program succeeded, and never replaces an existing file. |
| `spec.actions.recover[].writablePaths` | list of string | Directories the tool writes besides /work and /tmp (its configuration it renders, its own temporary files): each is an empty directory of its own for the step's run, and the rest of its file system stays read-only. |
| `spec.actions.release` | list of object | Removes the copy a restore of an external point made, for a procedure of External points. The steps run after every restore test, also a failed one, in the platform's namespace for external points with the policy's restore credential, and after a restore that keeps its copy when the copy is not shown reachable only privately and no close action closed it. They read only the copy the same run's restore steps reported, as $(copy.id), $(copy.name) and $(copy.outputs.&lt;name&gt;), the policy's $(source.&lt;name&gt;) and $(point.location): never the point's or the store's own ID. A step may run again after it succeeded, so its command must not fail for a copy that is already gone. |
| `spec.actions.release[].env` | map of string | The step's environment beside the policy's restore credential. |
| `spec.actions.release[].exec` | list of string | Argument vector. Required. |
| `spec.actions.release[].resources` | object | The container's size: requests of cpu and memory and a limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply. |
| `spec.actions.release[].resources.limits` | object | The most memory, and optionally CPU, the container may use. Required. |
| `spec.actions.release[].resources.limits.cpu` | string | The CPU the container may use, a positive quantity such as 500m or 2, at least its request. Without it, the container uses whatever CPU its node has free beyond its request. |
| `spec.actions.release[].resources.limits.memory` | string | The memory the container may use, a positive quantity such as 512Mi, at least its request. Required. |
| `spec.actions.release[].resources.requests` | object | What the container requests: the scheduler places it where this much CPU and memory is free. Required. |
| `spec.actions.release[].resources.requests.cpu` | string | The CPU the container requests, a positive quantity such as 100m. Required. |
| `spec.actions.release[].resources.requests.memory` | string | The memory the container requests, a positive quantity such as 256Mi. Required. |
| `spec.actions.release[].runtimeRef` | object | The runtime whose image the step runs in; the procedure's when unset. |
| `spec.actions.release[].runtimeRef.kind` | string | BackupRuntime, a runtime of the DataSet's namespace, or ClusterBackupRuntime. Required. One of `BackupRuntime`, `ClusterBackupRuntime`. |
| `spec.actions.release[].runtimeRef.name` | string | The runtime's name. Required. |
| `spec.actions.release[].writablePaths` | list of string | Directories the tool writes besides /work and /tmp, each an empty directory of its own for the step's run. |
| `spec.actions.restore` | list of object | For a procedure of External points, the steps make a copy of the point at its maker's, under the name the platform gives it as $(copy.name), in the platform's namespace for external points with the policy's restore credential. They read $(point.id), $(point.location), $(point.outputs.&lt;name&gt;), $(resource.id), the policy's $(source.&lt;name&gt;) and, after the step that writes externalPoints.copy's file, $(copy.id). |
| `spec.actions.restore[].bind` | string | The binding of the phase's bindings whose granted credential the step receives, in its binding format. |
| `spec.actions.restore[].env` | map of string | Further environment variables of the step, by name. |
| `spec.actions.restore[].exec` | list of string | Argument vector. An entire $(parameters.name\[\*\]) argument expands a declared string list; $(env.NAME) becomes that variable of the step's own environment (its env or its binding's) when the program starts. Required. |
| `spec.actions.restore[].failures` | list of object | The lines of the tool's standard error that mean a class of yoink's failure catalog, matched in order. The class must be one the catalog lets a procedure declare, or the procedure registers nothing (InvalidProcedure). |
| `spec.actions.restore[].failures[].class` | string | The class of yoink's failure catalog the line means, one the catalog lets a procedure declare. Required. |
| `spec.actions.restore[].failures[].pattern` | string | An RE2 regular expression matched against each line of the tool's standard error (its first 4096 bytes); it must not match an empty line. The class of the first line a failure matches is the step's failure, else ToolFailed. Required. |
| `spec.actions.restore[].files` | map of string | Files the step's program writes before the tool starts, for a procedure of External points: by path under /tmp or /work, their content, which may name $(copy.outputs.&lt;name&gt;), such as the copy's certificate for a client of the copy that reads it from a file. A step that names the copy in a file runs right after an inspect, as one that names it in its arguments does. |
| `spec.actions.restore[].forEach` | object | For a procedure of External points, runs the step once per item of a list an earlier restore step wrote, with the item's fields as $(each.&lt;as&gt;.&lt;path&gt;): none for an empty list, and the first failure ends the step, within the step's own time. |
| `spec.actions.restore[].forEach.as` | string | The name the step reads an item by: $(each.&lt;as&gt;.&lt;path&gt;). Required. |
| `spec.actions.restore[].forEach.from` | string | The file; its top level is the list unless items names where it stands. Required. |
| `spec.actions.restore[].forEach.items` | string | ExternalPointsPath is where a field stands within one item of the tool's JSON: keys joined by dots. A key that is a number names the item at that position of a list, counted from 0. |
| `spec.actions.restore[].forEach.key` | string | Where an item holds the key a list step's file keeps its output by, such as its ID. |
| `spec.actions.restore[].forEach.where` | object | Leaves out the items whose value at path is not equals, is notEquals, or does not start with prefix. |
| `spec.actions.restore[].forEach.where.equals` | string | The value the item's field at path must have. |
| `spec.actions.restore[].forEach.where.notEquals` | string | A value the item's field at path must not have. |
| `spec.actions.restore[].forEach.where.path` | string | ExternalPointsPath is where a field stands within one item of the tool's JSON: keys joined by dots. A key that is a number names the item at that position of a list, counted from 0. Required. |
| `spec.actions.restore[].forEach.where.prefix` | string | What the item's field at path must start with. |
| `spec.actions.restore[].forEach.whereAll` | list of object | Further conditions of where's form, each of which an item must meet as well, such as a boolean field's value ("true" or "false") and a name it must not have. |
| `spec.actions.restore[].forEach.whereAll[].equals` | string | The value the item's field at path must have. |
| `spec.actions.restore[].forEach.whereAll[].notEquals` | string | A value the item's field at path must not have. |
| `spec.actions.restore[].forEach.whereAll[].path` | string | ExternalPointsPath is where a field stands within one item of the tool's JSON: keys joined by dots. A key that is a number names the item at that position of a list, counted from 0. Required. |
| `spec.actions.restore[].forEach.whereAll[].prefix` | string | What the item's field at path must start with. |
| `spec.actions.restore[].outputs` | map of object | The step's string outputs, files of /work it writes, by name: what it reports, such as the number of objects it restored, which the procedure's restoredCount may name. They are recorded with the step. |
| `spec.actions.restore[].outputs.*.file` | string | The file of /work the step writes the value to: one line of UTF-8 text, not empty, of at most 8192 bytes; a final line break is dropped. Required. |
| `spec.actions.restore[].outputs.*.type` | string | The value's type: string. Required. One of `string`. |
| `spec.actions.restore[].resources` | object | The container's size, as the coordinator runs it in the DataSet's namespace: requests of cpu and memory and a limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply. |
| `spec.actions.restore[].resources.limits` | object | The most memory, and optionally CPU, the container may use. Required. |
| `spec.actions.restore[].resources.limits.cpu` | string | The CPU the container may use, a positive quantity such as 500m or 2, at least its request. Without it, the container uses whatever CPU its node has free beyond its request. |
| `spec.actions.restore[].resources.limits.memory` | string | The memory the container may use, a positive quantity such as 512Mi, at least its request. Required. |
| `spec.actions.restore[].resources.requests` | object | What the container requests: the scheduler places it where this much CPU and memory is free. Required. |
| `spec.actions.restore[].resources.requests.cpu` | string | The CPU the container requests, a positive quantity such as 100m. Required. |
| `spec.actions.restore[].resources.requests.memory` | string | The memory the container requests, a positive quantity such as 256Mi. Required. |
| `spec.actions.restore[].restricts` | boolean | For a procedure of External points with an access action: the step whose output first shows the copy restricted, its access list within the policy's allowed addresses: it writes the file externalPoints.copy.state.restricted reads, such as the read of the access list right after the step that sets it. Once it succeeded, the restore holds for 30 seconds before its next step, and the coordinator reads the copy with the access action meanwhile, while the copy is still stable at its maker's; the restore goes on after the hold whatever that reading shows. The steps count the copy exposed until a step's file shows it restricted, so a hold before that step would count too. |
| `spec.actions.restore[].runtimeRef` | object | The runtime whose image the step runs in; the procedure's runtimeRef when unset. |
| `spec.actions.restore[].runtimeRef.kind` | string | BackupRuntime, a runtime of the DataSet's namespace, or ClusterBackupRuntime. Required. One of `BackupRuntime`, `ClusterBackupRuntime`. |
| `spec.actions.restore[].runtimeRef.name` | string | The runtime's name. Required. |
| `spec.actions.restore[].seedFromImage` | list of string | Writable directories that start as a copy of what the step's own image holds there instead of empty (the configuration directory a tool renders into beside the files it ships, say), each one of writablePaths: before the step starts, the platform's program copies that directory of the step's image, files with their modes, directories and symbolic links, into the empty directory the step then mounts in its place. |
| `spec.actions.restore[].stdin` | object | The file artifact of the point the step reads as its standard input. |
| `spec.actions.restore[].stdin.artifact` | string | The name of the artifact (spec.artifacts) whose file the step reads, as it streams from the repository; the runner checks its length and SHA-256 against the point's records while it feeds it, and ends the step's program before it sees the end of an input that differs. Required. |
| `spec.actions.restore[].stdin.partial` | boolean | The step may end before it has read the whole artifact, as a tool that reads an archive's table of contents does. Without it, a step that exits without reading all of its input fails. |
| `spec.actions.restore[].stdout` | object | Where the step's standard output goes: a file artifact of the point, a file of /work, or discard. |
| `spec.actions.restore[].stdout.artifact` | string | The file artifact of the point the output becomes, which streams into the seal while the step writes it. |
| `spec.actions.restore[].stdout.discard` | boolean | Throws the standard output away. One of `true`. |
| `spec.actions.restore[].stdout.file` | string | A file of /work the standard output becomes, which the later steps of the run read, such as a listing another image compares: it appears whole only after the program succeeded, and never replaces an existing file. |
| `spec.actions.restore[].writablePaths` | list of string | Directories the tool writes besides /work and /tmp (its configuration it renders, its own temporary files): each is an empty directory of its own for the step's run, and the rest of its file system stays read-only. |
| `spec.actions.verify` | list of object | For a procedure of External points, the steps read the copy a restore made, in the platform's namespace for external points without any credential of the points' maker: a step that binds the store gets the store's own credential, copied for the run (externalPoints.verifyBinding). They read $(copy.id), $(copy.name), $(copy.outputs.&lt;name&gt;) and the policy's $(source.&lt;name&gt;). |
| `spec.actions.verify[].bind` | string | The binding of the phase's bindings whose granted credential the step receives, in its binding format. |
| `spec.actions.verify[].env` | map of string | Further environment variables of the step, by name. |
| `spec.actions.verify[].exec` | list of string | Argument vector. An entire $(parameters.name\[\*\]) argument expands a declared string list; $(env.NAME) becomes that variable of the step's own environment (its env or its binding's) when the program starts. Required. |
| `spec.actions.verify[].failures` | list of object | The lines of the tool's standard error that mean a class of yoink's failure catalog, matched in order. The class must be one the catalog lets a procedure declare, or the procedure registers nothing (InvalidProcedure). |
| `spec.actions.verify[].failures[].class` | string | The class of yoink's failure catalog the line means, one the catalog lets a procedure declare. Required. |
| `spec.actions.verify[].failures[].pattern` | string | An RE2 regular expression matched against each line of the tool's standard error (its first 4096 bytes); it must not match an empty line. The class of the first line a failure matches is the step's failure, else ToolFailed. Required. |
| `spec.actions.verify[].files` | map of string | Files the step's program writes before the tool starts, for a procedure of External points: by path under /tmp or /work, their content, which may name $(copy.outputs.&lt;name&gt;), such as the copy's certificate for a tool that reads it from a file. |
| `spec.actions.verify[].outputs` | map of object | The step's string outputs, files of /work it writes, by name: what it reports, such as the number of objects it verified, which the procedure's restoredCount may name. They are recorded with the step. |
| `spec.actions.verify[].outputs.*.file` | string | The file of /work the step writes the value to: one line of UTF-8 text, not empty, of at most 8192 bytes; a final line break is dropped. Required. |
| `spec.actions.verify[].outputs.*.type` | string | The value's type: string. Required. One of `string`. |
| `spec.actions.verify[].resources` | object | The container's size, as the coordinator runs it in the DataSet's namespace: requests of cpu and memory and a limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply. |
| `spec.actions.verify[].resources.limits` | object | The most memory, and optionally CPU, the container may use. Required. |
| `spec.actions.verify[].resources.limits.cpu` | string | The CPU the container may use, a positive quantity such as 500m or 2, at least its request. Without it, the container uses whatever CPU its node has free beyond its request. |
| `spec.actions.verify[].resources.limits.memory` | string | The memory the container may use, a positive quantity such as 512Mi, at least its request. Required. |
| `spec.actions.verify[].resources.requests` | object | What the container requests: the scheduler places it where this much CPU and memory is free. Required. |
| `spec.actions.verify[].resources.requests.cpu` | string | The CPU the container requests, a positive quantity such as 100m. Required. |
| `spec.actions.verify[].resources.requests.memory` | string | The memory the container requests, a positive quantity such as 256Mi. Required. |
| `spec.actions.verify[].runtimeRef` | object | The runtime whose image the step runs in; the procedure's runtimeRef when unset. |
| `spec.actions.verify[].runtimeRef.kind` | string | BackupRuntime, a runtime of the DataSet's namespace, or ClusterBackupRuntime. Required. One of `BackupRuntime`, `ClusterBackupRuntime`. |
| `spec.actions.verify[].runtimeRef.name` | string | The runtime's name. Required. |
| `spec.actions.verify[].seedFromImage` | list of string | Writable directories that start as a copy of what the step's own image holds there instead of empty (the configuration directory a tool renders into beside the files it ships, say), each one of writablePaths: before the step starts, the platform's program copies that directory of the step's image, files with their modes, directories and symbolic links, into the empty directory the step then mounts in its place. |
| `spec.actions.verify[].stdin` | object | The file artifact of the point the step reads as its standard input. |
| `spec.actions.verify[].stdin.artifact` | string | The name of the artifact (spec.artifacts) whose file the step reads, as it streams from the repository; the runner checks its length and SHA-256 against the point's records while it feeds it, and ends the step's program before it sees the end of an input that differs. Required. |
| `spec.actions.verify[].stdin.partial` | boolean | The step may end before it has read the whole artifact, as a tool that reads an archive's table of contents does. Without it, a step that exits without reading all of its input fails. |
| `spec.actions.verify[].stdout` | object | Where the step's standard output goes: a file artifact of the point, a file of /work, or discard. |
| `spec.actions.verify[].stdout.artifact` | string | The file artifact of the point the output becomes, which streams into the seal while the step writes it. |
| `spec.actions.verify[].stdout.discard` | boolean | Throws the standard output away. One of `true`. |
| `spec.actions.verify[].stdout.file` | string | A file of /work the standard output becomes, which the later steps of the run read, such as a listing another image compares: it appears whole only after the program succeeded, and never replaces an existing file. |
| `spec.actions.verify[].writablePaths` | list of string | Directories the tool writes besides /work and /tmp (its configuration it renders, its own temporary files): each is an empty directory of its own for the step's run, and the rest of its file system stays read-only. |
| `spec.artifacts` | map of object | The files of a point, by name: what the capture steps write and the restore, verify, into and recover steps read. |
| `spec.artifacts.*.allowEmpty` | boolean | Permit zero bytes for this file artifact. |
| `spec.artifacts.*.directory` | boolean | The artifact is a directory of files below path instead of one file. A capture step's standard output for it is a tar whose regular members become the directory's files, and a step that reads it on standard input gets a tar of them in path order. A capture step may carry a file of the data set's newest point that the platform lists for it (the file YOINK\_CARRYABLE names) into the new point without its bytes, so an unchanged file costs a later point neither a read nor an upload. |
| `spec.artifacts.*.path` | string | The file of the point, which a capture step writes (its stdout) and a restore, verify or into step reads (its stdin), or with directory the directory of its files. It streams into the seal while its step writes it and out of the repository while a step reads it, so no volume holds it. Required. |
| `spec.beside` | object | How a Restore in mode beside restores this kind next to the live data, where the namespace's apps reach it: the coordinator creates a new store of the subject's kind beside the subject and restores the point into it with the into steps (actions.into, through intoBindings from the target, which is the new store). Only data that is inert without its app, such as a database, a bucket or a state file, is safe there; absent means refused, and a kind whose restore needs its own service to run is restored as a restore test or a switch. |
| `spec.beside.store` | object | BackupProcedureBesideStore is the new store a Restore in mode beside creates and restores into: an object of the subject's own API version and kind in the subject's namespace, named &lt;subject&gt;-restore-&lt;the first 8 characters of the Restore's UID&gt; (the subject's name shortened so the name stays within 63 characters), labelled with the Restore's UID, whose spec holds the subject's fields that copy names and nothing else. The coordinator never deletes it: it stays until a person removes it, also when the restore fails. Required. |
| `spec.beside.store.copy` | list of string | The fields of the subject's spec the new store takes over, such as the instance or class that places it next to the subject and its size, as dot-separated paths below spec; a field the subject does not set stays unset. |
| `spec.captureBindings` | map of object | What a capture step binds: the subject (subjectRef) or one of the DataSet's inputs (inputs.&lt;name&gt;), through a grant and a binding format. |
| `spec.captureBindings.*.configRef` | string | The ClusterBindingFormat that places the granted credential in the step's environment and files. Required. |
| `spec.captureBindings.*.from` | string | What the grant resolves against: the subject (subjectRef), or the DataSet's input of that name (inputs.&lt;name&gt;). Required. |
| `spec.captureBindings.*.grantRef` | string | The ClusterBackupGrant that says which credential of the bound object the step receives. Required. |
| `spec.chain` | object | Makes each point a delta that continues the one before it, such as the objects an append-only store added since: the capture steps read the previous point's end as $(chain.previousTo) and report where this point starts and ends as two of their outputs. Every point's manifest records both, the capture fails unless it starts where the previous point ends (the first point starts where its capture says), and every Restore of a point fails unless the point before it in the repository ends where it starts, so a gap or an overlap in the chain is never silent. |
| `spec.chain.from` | string | The capture output that holds where the point starts. Required. |
| `spec.chain.to` | string | The capture output that holds where the point ends, which the next point starts at. Required. |
| `spec.compression` | object | How the seal compresses the points of this procedure's DataSets, within their tier's range, unless a DataSet chooses; the tier's default when unset. Choose none for data that is compressed by nature, such as media. |
| `spec.compression.algorithm` | string | none, or zstd. Required. One of `none`, `zstd`. |
| `spec.compression.level` | integer (int32) | zstd's level, 1 to 22; 3 when unset. none takes none. |
| `spec.externalPoints` | object | How the list action's output maps to external points, for a procedure of External points: where each of a point's fields stands in the tool's own JSON. No script lies between the tool and the platform. |
| `spec.externalPoints.allowPublicVerify` | boolean | Lets the verify steps start while the copy is still reachable publicly, or while no restore step showed that it is not. Without it, a restore whose copy is not shown reachable only privately fails before verify and releases the copy. |
| `spec.externalPoints.copies` | object | Where the list action's output holds the copies restores made, so that the platform finds a copy whose restore ended without reporting it: it looks for the name it gave the copy. Without it such a copy cannot be found, and the data set warns until a person confirms that it is gone. |
| `spec.externalPoints.copies.access` | object | Where the access action's files show one copy: the object it read by the copy's ID, whether that object is public and its access list. Required with the access action and only with it. |
| `spec.externalPoints.copies.access.from` | string | The file an access step writes, which holds the object read by the copy's ID. Required. |
| `spec.externalPoints.copies.access.id` | string | The object's ID at its maker's, which must be the copy's ID. Required. |
| `spec.externalPoints.copies.access.name` | string | The name the object was made under, which must be the copy's name. Required. |
| `spec.externalPoints.copies.access.public` | object | Holds while the copy is reachable from outside its private network. Without it the copy counts as public. |
| `spec.externalPoints.copies.access.public.absent` | boolean | Holds for an item that has no value at path instead, such as an endpoint without a private network: an item a tool shows otherwise than expected then counts, for a public condition, as public. |
| `spec.externalPoints.copies.access.public.equals` | string | The value at path for which the condition holds. |
| `spec.externalPoints.copies.access.public.items` | string | The list whose items are looked at; the document itself when unset. |
| `spec.externalPoints.copies.access.public.path` | string | ExternalPointsPath is where a field stands within one item of the tool's JSON: keys joined by dots. A key that is a number names the item at that position of a list, counted from 0. Required. |
| `spec.externalPoints.copies.access.restricted` | object | Where an access step's file holds the copy's access list: a public copy whose every rule admits only the policy's copyAccess.allowedAddresses is restricted; one with a missing, empty or unreadable list is not. |
| `spec.externalPoints.copies.access.restricted.address` | string | Where a rule holds the address or CIDR it admits. Required. |
| `spec.externalPoints.copies.access.restricted.from` | string | The file; the state's when unset. |
| `spec.externalPoints.copies.access.restricted.items` | string | The list of rules within the file's document; the document itself, a list, when unset. |
| `spec.externalPoints.copies.from` | string | The file a list step writes. Required. |
| `spec.externalPoints.copies.id` | string | The copy's name at its maker's, which a release or close reads as $(copy.id). Required. |
| `spec.externalPoints.copies.items` | string | The list of the items within the file's document; the document itself when unset. |
| `spec.externalPoints.copies.name` | string | The name the item was made under. Required. |
| `spec.externalPoints.copies.public` | object | Holds while the copy is reachable from outside its private network. Without it every listed copy counts as public. |
| `spec.externalPoints.copies.public.absent` | boolean | Holds for an item that has no value at path instead, such as an endpoint without a private network: an item a tool shows otherwise than expected then counts, for a public condition, as public. |
| `spec.externalPoints.copies.public.equals` | string | The value at path for which the condition holds. |
| `spec.externalPoints.copies.public.items` | string | The list whose items are looked at; the document itself when unset. |
| `spec.externalPoints.copies.public.path` | string | ExternalPointsPath is where a field stands within one item of the tool's JSON: keys joined by dots. A key that is a number names the item at that position of a list, counted from 0. Required. |
| `spec.externalPoints.copies.restricted` | object | Where a list step's file maps each copy's ID to its access list, as a list step for each listed copy writes it (forEach.key): a public copy whose list admits only the policy's copyAccess.allowedAddresses is restricted, one without a list there is not. The coordinator lists the copies every 30 seconds while one is not dealt with. |
| `spec.externalPoints.copies.restricted.address` | string | Where a rule holds the address or CIDR it admits. Required. |
| `spec.externalPoints.copies.restricted.from` | string | The file: an object of each copy's ID to its access list document. Required. |
| `spec.externalPoints.copies.restricted.items` | string | The list of rules within a copy's document; the document itself, a list, when unset. |
| `spec.externalPoints.copy` | object | Where a restore step's output names the copy it made, for a procedure that restores. |
| `spec.externalPoints.copy.from` | string | The file the restore step that makes the copy writes. Required. |
| `spec.externalPoints.copy.id` | string | The copy's name at its maker's, which the later steps read as $(copy.id). Required. |
| `spec.externalPoints.copy.inspect` | object | Where the inspect step's output names the object it read by the copy's ID: required for a procedure that restores. The platform compares that object's ID and name with this run's copy right before every step that acts on the copy. |
| `spec.externalPoints.copy.inspect.from` | string | The file the inspect step writes; no other step writes it. Required. |
| `spec.externalPoints.copy.inspect.id` | string | The object's ID at its maker's, which must be the copy's ID. Required. |
| `spec.externalPoints.copy.inspect.name` | string | The name the object was made under, which must be this run's $(copy.name). Required. |
| `spec.externalPoints.copy.name` | string | The name the copy was made under, which must be the one the platform gave it. Required. |
| `spec.externalPoints.copy.state` | object | Where a later restore step's output holds the finished copy. |
| `spec.externalPoints.copy.state.fileOutputs` | map of object | Values of the copy by name that files other than from hold, such as its certificate, read like outputs. |
| `spec.externalPoints.copy.state.fileOutputs.*.from` | string | ExternalPointsFile is the name of a file under /work that a list step's standard output becomes. Required. |
| `spec.externalPoints.copy.state.fileOutputs.*.path` | string | Where the value stands in the file's object; unset when the file is the value itself, one JSON string. |
| `spec.externalPoints.copy.state.from` | string | The file that holds the finished copy, which a restore step after the one that makes the copy writes. Later restore steps may write it again, so the steps after them read the copy anew; when it is the file of the copy itself (from), it is written once. Required. |
| `spec.externalPoints.copy.state.outputs` | map of string | Values of the copy by name, such as its host and port, which the verify, release and close steps read as $(copy.outputs.&lt;name&gt;), and the restore steps after one that wrote the file, as the file stands right before each of them. |
| `spec.externalPoints.copy.state.public` | object | Holds while the copy is reachable from outside its private network. The copy counts as public until a restore step's output shows that this does not hold; the time from the start of the step that made the copy until then is recorded as the seconds it was exposed. |
| `spec.externalPoints.copy.state.public.absent` | boolean | Holds for an item that has no value at path instead, such as an endpoint without a private network: an item a tool shows otherwise than expected then counts, for a public condition, as public. |
| `spec.externalPoints.copy.state.public.equals` | string | The value at path for which the condition holds. |
| `spec.externalPoints.copy.state.public.items` | string | The list whose items are looked at; the document itself when unset. |
| `spec.externalPoints.copy.state.public.path` | string | ExternalPointsPath is where a field stands within one item of the tool's JSON: keys joined by dots. A key that is a number names the item at that position of a list, counted from 0. Required. |
| `spec.externalPoints.copy.state.restricted` | object | Where the copy's access list stands: a copy that public holds for is restricted, reachable but not exposed, while every rule of its access list admits only addresses within the policy's copyAccess.allowedAddresses. An access list that is missing, empty or unreadable, or one rule beyond them, leaves it public. A restricted copy passes to verify; a copy that is kept must still be private. |
| `spec.externalPoints.copy.state.restricted.address` | string | Where a rule holds the address or CIDR it admits. Required. |
| `spec.externalPoints.copy.state.restricted.from` | string | The file; the state's when unset. |
| `spec.externalPoints.copy.state.restricted.items` | string | The list of rules within the file's document; the document itself, a list, when unset. |
| `spec.externalPoints.points` | object | Where the points stand in a file a list step writes. Required. |
| `spec.externalPoints.points.createdAt` | string | When the point was made, a time as RFC 3339. Required. |
| `spec.externalPoints.points.expiresAt` | string | When the point's maker removes it, a time as RFC 3339. A point that two listings in a row lack earlier was removed early. |
| `spec.externalPoints.points.from` | string | The file that holds the points. Required. |
| `spec.externalPoints.points.id` | string | The point's name at its maker's. Required. |
| `spec.externalPoints.points.items` | string | Where the list of points stands in the file's document; the document itself is the list when unset. |
| `spec.externalPoints.points.location` | string | Where the point lies, as its maker says, such as its region. |
| `spec.externalPoints.points.outputs` | map of string | Further values of a point by name, such as the size of the store it was taken of, which a restore step reads as $(point.outputs.&lt;name&gt;). |
| `spec.externalPoints.points.ready` | object | Tells a point that can be restored from one still being made; without it every listed point counts. |
| `spec.externalPoints.points.ready.equals` | string | The value the field at path must have. Required. |
| `spec.externalPoints.points.ready.path` | string | ExternalPointsPath is where a field stands within one item of the tool's JSON: keys joined by dots. A key that is a number names the item at that position of a list, counted from 0. Required. |
| `spec.externalPoints.points.resource` | string | What the point is a point of at its maker's: the value an ExternalPointPolicy reads from the store. Required. |
| `spec.externalPoints.points.sizeBytes` | string | The bytes the point's maker reports for it. |
| `spec.externalPoints.runSecrets` | list of string | Secrets of each run, for a procedure that restores: for every Restore the platform mints, before the restore steps, one fresh random value per name (32 characters of letters, digits and -\_.~, with at least one of each) in a Secret of its namespace for external points, and deletes it when the Restore ends. The restore, verify and close steps read a value as $(run.&lt;name&gt;) in their arguments and environment; list, inspect and release steps never get one. Such as a one-off password a restore step sets on the copy's admin user and the verify step connects with, so verifying needs no credential of the live store. The values stand nowhere else: not in the Jobs, the Restore, its records or the steps' kept logs, from which the steps' program redacts them. |
| `spec.externalPoints.schedule` | object | Where the schedule each resource's points are made on stands, as their maker reports it. The platform reads it and never sets it. |
| `spec.externalPoints.schedule.disabled` | string | Whether the schedule is switched off: true or false. |
| `spec.externalPoints.schedule.everyHours` | string | The hours between two points. |
| `spec.externalPoints.schedule.from` | string | The file that holds the schedules. Required. |
| `spec.externalPoints.schedule.items` | string | Where the list of resources stands in the file's document; the document itself is the list when unset. |
| `spec.externalPoints.schedule.resource` | string | The resource the schedule belongs to, as a point's resource names it. Required. |
| `spec.externalPoints.schedule.retentionDays` | string | The days the maker keeps a point. |
| `spec.externalPoints.verifyBinding` | object | The grant and format that give a verify step with bind: store the store's own credential: the grant resolves against the DataSet's store in the DataSet's namespace, and the platform copies exactly the granted keys into its namespace for external points for the verify Job, which owns the copy. |
| `spec.externalPoints.verifyBinding.configRef` | string | The ClusterBindingFormat that places the granted keys in the step's environment. Required. |
| `spec.externalPoints.verifyBinding.grantRef` | string | The ClusterBackupGrant that names the store's Secret and its keys. Required. |
| `spec.inputTypes` | map of object | The kinds of the further objects a DataSet of this procedure names in its inputs, by input name. |
| `spec.inputTypes.*.apiVersion` | string | The kind's API group and version, such as apps/v1. Required. |
| `spec.inputTypes.*.kind` | string | The kind. Required. |
| `spec.into` | object | The kinds of existing store a Restore in mode into may restore this kind's final point into, the move of an app's data into a new store of its own; absent means none. Its steps are actions.into, which write into the target through intoBindings. |
| `spec.into.targetTypes` | list of object | The kinds of store a Restore in mode into may name as its target. Required. |
| `spec.into.targetTypes[].apiVersion` | string | The kind's API group and version, such as apps/v1. Required. |
| `spec.into.targetTypes[].kind` | string | The kind. Required. |
| `spec.intoBindings` | map of object | What an into step binds: the target store of a Restore in mode into or beside, through a grant and a binding format. |
| `spec.intoBindings.*.configRef` | string | The ClusterBindingFormat that places the granted credential in the step's environment and files. Required. |
| `spec.intoBindings.*.from` | string | What the grant resolves against: target, the store the Restore writes into. Required. One of `target`. |
| `spec.intoBindings.*.grantRef` | string | The ClusterBackupGrant that says which credential of the bound object the step receives. Required. |
| `spec.parameters` | map of list of string | Lists of arguments, by name, that a step's exec expands as $(parameters.&lt;name&gt;\[\*\]); a replay's --set sets one for its run. |
| `spec.points` | string | Whose the points of the procedure's data sets are. Sealed: the platform's own, which the capture action makes. External: someone else's, such as the snapshots a store's provider takes on its own schedule, which the list action only lists; such a procedure has no capture, and its DataSets' points are External too. One of `Sealed`, `External`. Default: `"Sealed"`. |
| `spec.prepareBindings` | map of object | What a prepare step binds: the subject (subjectRef), through a grant and a binding format. |
| `spec.prepareBindings.*.configRef` | string | The ClusterBindingFormat that places the granted credential in the step's environment and files. Required. |
| `spec.prepareBindings.*.from` | string | What the grant resolves against: subjectRef, the live subject. Required. One of `subjectRef`. |
| `spec.prepareBindings.*.grantRef` | string | The ClusterBackupGrant that says which credential of the bound object the step receives. Required. |
| `spec.recover` | object | How a Restore in mode recover restores a chosen point into the data set's own subject, overwriting what it holds: the recovery of a store whose data was lost or damaged. A recover first takes a final point of the subject, so the overwrite can be undone, then restores the chosen point into a throwaway target as a restore test does, and only when that passed runs the recover steps (actions.recover) against the live subject through recoverBindings. Absent means refused. |
| `spec.recover.description` | string | What a recover overwrites and loses, in plain words: the person reads it before they confirm the recover, and the Restore's status says it while the recover runs. $(point.time) becomes the time of the chosen point's run. Required. |
| `spec.recover.stopped` | list of object | The workloads of the subject's namespace that must run no Pod while the recover writes, such as the app's writers: the command line refuses a recover while one runs, and the coordinator fails the Restore before its first recover step. Stopping them before and starting them after is the person's change; the platform never stops an app. |
| `spec.recover.stopped[].kind` | string | Deployment or StatefulSet. Required. One of `Deployment`, `StatefulSet`. |
| `spec.recover.stopped[].name` | string | The workload's name. Required. |
| `spec.recoverBindings` | map of object | What a recover step binds: the live subject (subjectRef), as the Restore's admission found it, through a grant and a binding format. |
| `spec.recoverBindings.*.configRef` | string | The ClusterBindingFormat that places the granted credential in the step's environment and files. Required. |
| `spec.recoverBindings.*.from` | string | What the grant resolves against: the subject (subjectRef), or the DataSet's input of that name (inputs.&lt;name&gt;). Required. |
| `spec.recoverBindings.*.grantRef` | string | The ClusterBackupGrant that says which credential of the bound object the step receives. Required. |
| `spec.replaces` | list of object | Earlier generations of this procedure, as points froze them, that this one replaces: a point frozen with one restores, verifies and moves into a store with this procedure's actions, artifacts and runtimes instead of its frozen ones, and each step and the Restore record it. Name a frozen generation by its object's uid and generation, every generation of the object before this one by its uid alone, a generation of an object since deleted by the digest of its frozen spec, or every frozen generation of this name with allEarlier. A replacement applies only when declared, and only when every artifact this procedure declares is one the point holds, of the same type and path, and it names the same target profile; otherwise the Restore fails and says why. |
| `spec.replaces[].allEarlier` | boolean | Every older generation of a procedure of this kind, namespace and name that a point froze: of this object, or of one deleted before this one was created (such as with a reinstall of the CRDs), which a point whose run started before this object's creation shows. Another procedure, or a generation not older, is never replaced. One of `true`. |
| `spec.replaces[].digest` | string | The SHA-256 of the frozen procedure's spec as JSON with sorted keys, which a Restore that replaced it records. |
| `spec.replaces[].generation` | integer (int64) | The frozen procedure's generation, with its uid; absent, every generation of the uid before the declaring one. |
| `spec.replaces[].reason` | string | Why this generation replaces the frozen one, in plain words; the Restore and each step that runs with the replacement record it. Required. |
| `spec.replaces[].uid` | string | The frozen procedure object's uid. |
| `spec.restoredCount` | object | The output of a restore or verify step that says how many objects the restore wrote. When a restore of this procedure ends with it at "0", the platform says so instead of a plain success: an in-cluster Restore's outcome reason is RestoredNothing, and so is a replay's outcome, so a restore that took nothing of its point is never mistaken for a full one. |
| `spec.restoredCount.output` | string | The name of a restore or verify step's output (outputs) whose value is that count. Required. |
| `spec.runtimeRef` | object | The runtime whose image the steps run in, unless a step names its own runtimeRef. Required. |
| `spec.runtimeRef.kind` | string | BackupRuntime, a runtime of the DataSet's namespace, or ClusterBackupRuntime. Required. One of `BackupRuntime`, `ClusterBackupRuntime`. |
| `spec.runtimeRef.name` | string | The runtime's name. Required. |
| `spec.subjectTypes` | list of object | The kinds of object a DataSet of this procedure may name as its subject (spec.subjectRef). Required. |
| `spec.subjectTypes[].apiVersion` | string | The kind's API group and version, such as apps/v1. Required. |
| `spec.subjectTypes[].kind` | string | The kind. Required. |
| `spec.targetProfileRef` | string | The target profile a restore runs against: a RecoveryTargetProfile of the procedure's namespace for a BackupProcedure, a ClusterRecoveryTargetProfile for a ClusterBackupProcedure. |

## status

What the coordinator found of its replacements (spec.replaces).

| Field | Type | Description |
| --- | --- | --- |
| `status.conditions` | list of object | ReplacementsVerified: True once a restore test of the oldest stored and the newest retained point of each replaced generation or image of each data set passed, False naming the failed ones, Unknown while they run or while the stored points cannot be read. |
| `status.conditions[].lastTransitionTime` | string (date-time) | When the condition's status last changed. Required. |
| `status.conditions[].message` | string | What the condition says, in words for people. Required. |
| `status.conditions[].observedGeneration` | integer (int64) | The generation the status is of. |
| `status.conditions[].reason` | string | Why the condition has its status, in a form for programs to match. Required. |
| `status.conditions[].status` | string | Whether the condition holds: True, False or Unknown. Required. One of `True`, `False`, `Unknown`. |
| `status.conditions[].type` | string | What the condition is about, such as Ready. Required. |
| `status.observedGeneration` | integer (int64) | The replacement declaration the checks are of: the object's generation. |
| `status.replacementChecks` | list of object | One restore test per replaced generation or image, data set and point. |
| `status.replacementChecks[].dataSet` | string | The data set, &lt;namespace&gt;/&lt;name&gt;. Required. |
| `status.replacementChecks[].message` | string | Why it failed or was skipped. |
| `status.replacementChecks[].point` | string | The point, by its ID. Required. |
| `status.replacementChecks[].replaced` | string | What is replaced: "generation &lt;n&gt;" of a procedure (of its UID), or a runtime's image digest. Required. |
| `status.replacementChecks[].restore` | string | The Restore that tests it, in the data set's namespace. |
| `status.replacementChecks[].result` | string | How the restore test went; Skipped when the point could not be tested. Required. One of `Pending`, `Running`, `Succeeded`, `Failed`, `Skipped`. |
| `status.replacementChecks[].which` | string | oldest of the replaced generation's or image's stored points, or newest of its retained ones. Required. One of `oldest`, `newest`. |
