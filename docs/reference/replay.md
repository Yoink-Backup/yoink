# Offline replay

## Overview

`yoink --offline replay` runs a restored procedure point's frozen restore and verify steps on a workstation, each step
in a container of its runtime's image, as a restore test runs them in the cluster. `--offline restore` writes the
point's files; the replay runs the steps on them. This page lists the command's flags, what a step runs in, the target,
the images and the report. It is for the person who replays a point or writes a procedure that must replay;
[replay a point on a workstation](../how-to/replay-a-point.md) has the steps.

## Synopsis

```text
yoink --offline replay <point>.tar --in <private dir> [--catalog <declarations>] [--bundle <OCI layout>]...
      [--bind <binding>=<file>]... [--value <binding>=<value>]... [--config-map|--secret <name>=<dir>]...
      [--action restore|verify|<extra action>] [--set <parameter>=<JSON list>]... [--keep]
```

`<point>.tar` is the first argument. The replay needs podman (preferred) or docker and nothing else of the platform.

| Flag | Value | Default |
| --- | --- | --- |
| `--in <dir>` | An existing private directory on an encrypted disk, which the replay works in | Required |
| `--manifest <file>` | The point's manifest | The `.manifest.json` the offline restore wrote beside the point |
| `--catalog <file>` | The [current declarations](#current-declarations) | None |
| `--bundle <OCI layout>` (repeatable, in order) | A layout of the retained recovery bundle, tried before any registry | None |
| `--engine podman\|docker` | The container engine | podman, else docker, on `PATH` |
| `--worker <file>` | The Linux `yoink` the steps run | The workstation's own, on Linux |
| `--bind <binding>=<file>` (repeatable) | A binding's keys, for an existing target or a prepare step ([the target](#the-target)) | None |
| `--value <binding>=<value>` (repeatable) | A scalar binding of an existing target | None |
| `--config-map <name>=<dir>`, `--secret <name>=<dir>` (repeatable) | The files of a ConfigMap or a Secret that a recovery service mounts | None |
| `--network <name>` | The engine network the steps join when they reach an existing target | None |
| `--step-timeout <duration>` | Each step's deadline, such as `3h` for a large dump | `1h` |
| `--keep` | The replay keeps the target running and the run's files | Off |
| `--action <name>` | What runs instead of the restore and its verify ([one action](#one-action)) | The restore and its verify |
| `--set <parameter>=<JSON list of strings>` (repeatable) | A declared parameter's value for this run | The declared value |

## What a step runs in

Each step runs in its own container of its runtime's upstream image, by digest, through the program's
`procedure-step`:

| The step gets | Where |
| --- | --- |
| The step's plan, the runtime's files and its environment | In the container |
| The artifact it reads (`stdin`) | Its standard input, read from the point's tar as it runs |
| The files the capture steps wrote into `/point` themselves | `/point` |
| A work directory shared by every step | `/work` |
| Its binding's files | `/bindings/<name>/` |

Steps that share a Pod in the cluster share their `/tmp`. Each step runs on a read-only root file system, as the
user its runtime names or else the cluster's step user (65532), with no capability but `NET_BIND_SERVICE` where its
runtime adds that one.

## What a replay does

1. It reads the `.manifest.json` the restore wrote beside the point, or the manifest `--manifest <file>` names. A
   point that is no procedure point does not replay.
2. It checks the point's catalog and every file against the manifest and the point's evidence before any step runs.
   It writes the files the capture steps wrote into `/point` themselves to its directory; the artifacts stay in the
   tar, from which each step reads its own on its standard input, so the workstation holds no second copy of an
   artifact.
3. It works in a new directory below the one `--in` names. Each step has an hour, or the deadline
   `--step-timeout <duration>` gives.
4. When it ends, it leaves `report.json` and each step's standard error (`logs/<phase>-<n>.log`) in the directory and
   removes the point's plaintext and the target. With `--keep` it keeps both, the target running.

## The report

`report.json` records, as a Restore's status does, the procedure that ran (and the generation it replaced), the
target, each step with its state, exit code, digest, image, runtime replacement and outputs, and the outcome. The exit
code is 0 when every step succeeded, 1 otherwise.

## The target

The target is either the recovery services the point's target profile declares, or an existing endpoint that the
command names.

**Recovery services.** The replay starts each service from the runtime the point froze, or the current runtime that
declares it replaced:

- with its own entrypoint, its environment and generated credentials, its data on a private directory and its writable
  paths empty;
- on an engine network created with `--internal`, which has no way out, like the cluster's target isolation. The
  restore and verify steps join that network, and the service's outputs fill the profile's bindings;
- a RecoveryService's further containers run in the server's network namespace with the same data and file
  directories;
- its certificates are generated for the service's host on that network (`target-<service>`), `localhost` and
  `127.0.0.1`, and its credential files are rendered from the generated credentials, as a Restore's target Pod has
  them;
- a service that mounts a ConfigMap or Secret needs its files: `--config-map <name>=<dir>` or `--secret <name>=<dir>`,
  a directory with one file per key.

**An existing endpoint.** When the command names a binding or a value of the profile, the replay starts no service,
and the command must name every binding of the profile.

| Flag | For | Value |
| --- | --- | --- |
| `--bind <binding>=<file>` | A connection binding | A file of the binding's keys as `KEY=value` lines, with `KEY=@<file>` for a value of several lines such as a certificate, or a directory with one file per key: the forms `switchover run --bind` takes. The keys are those its binding format maps to variables, never the variables themselves |
| `--bind <binding>=<file>` | A Kubernetes API binding (`kubernetes-api`) | The file may be a kubeconfig with an exec plugin, which the steps receive as a token valid now and renewed while they run ([cluster switchover](../switchover.md), "API bindings") |
| `--value <binding>=<value>` | A scalar binding | The value |
| `--network <name>` | | The engine network that reaches the endpoint |

**Prepare steps** run before the target starts, on the engine's default network (or `--network`), with the binding
that `--bind` names. They hand their secret outputs to the target encrypted to an identity that exists only in the
replay's memory.

## One action

With `--action <name>` the replay runs that action alone instead of the restore and its verify:

| Action | What runs |
| --- | --- |
| `restore`, `verify` | That phase alone |
| A named extra action of the procedure (`spec.actions.extra.<name>`) | What its procedure declares with the point at `/point`, such as a dry run of a restore or a change to a live system it binds. A procedure has at most 16 extra actions of at most 16 steps each, each step like a verify step. The platform never runs an extra action on its own |

- An extra action's steps bind the target profile's bindings like the restore's. When none of them binds one, the
  replay starts no target and the steps run without a network; otherwise the target comes from the services or the
  bindings the command names, as for a restore.
- For a point whose frozen procedure lacks the action, the replay runs it only from a current declaration
  (`--catalog`) that declares the frozen generation replaced.
- `--set <parameter>=<JSON list of strings>` replaces a declared parameter's value for this run, such as
  `--set 'mode=["fresh"]'` for the parameter `mode` of the procedure `cluster-state-v1`. A parameter the procedure
  does not declare is refused. `report.json` records the action and each value set.

## Current declarations

A point holds its frozen procedure, runtimes, target profile and recovery services, but not the binding formats, which
name the variables a binding's keys become. `--catalog` names the declarations as they are now: JSON or YAML
documents, objects or Lists, as the chart renders them (`helm template`) or as this command lists them:

```shell
kubectl get clusterbindingformats,clusterbackupprocedures,clusterbackupruntimes -o json
```

Objects of other API groups are left out. From the declarations the replay also applies what a restore test applies:

- a procedure that declares the point's frozen generation replaced (`spec.replaces`) runs in its place;
- a runtime that declares the frozen image replaced supplies the image instead.

!!! note
    A rendered declaration has no live identity: it counts as created now, so `allEarlier` replaces every older frozen
    generation, and a declaration of the frozen spec replaces nothing.

## Images and the program

Images come from these sources, in order:

1. The retained recovery bundle: each `--bundle <OCI layout>` in order, copied and verified against the pinned manifest
   digest as `--offline stage-runtime --format oci-archive` does, then loaded into the engine
   ([recovery bundles](recovery-assets.md#recovery-bundles)).
2. Each registry the runtime declares, by digest, which the engine checks.

The steps run a Linux `yoink`, mounted read-only at `/tools/yoink`:

| Workstation | Program the steps run |
| --- | --- |
| Linux | The workstation's own `yoink` |
| Elsewhere | The Linux binary of the first `--bundle` that carries one, checked against the SHA-256 and size its `bundle.json` records |
| Any, with `--worker <file>` | The Linux build the file names |

The containers run that program, so it is a static Linux build: a release binary, or one built with
`scripts/build_release.py` or `CGO_ENABLED=0 go build ./cmd/yoink`. A replay with a cgo build fails at its first step
with `exec container process ... /tools/yoink: No such file or directory`.
