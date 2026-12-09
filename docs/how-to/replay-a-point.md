# Replay a point on a workstation

This guide shows how to run a restored point's frozen restore and verify steps on a workstation, as a restore test
runs them in the cluster. You do this after a [restore without the cluster](restore-without-the-cluster.md), to get a
running target from the point's files or to prove that the point restores. A replay needs a container engine and
nothing else of the platform.

## Before you start

- podman (preferred) or docker on the workstation.
- The point's tar and the `.manifest.json` beside it, as `yoink --offline restore` wrote them.
- A private directory on an encrypted disk for the replay to work in.
- The recovery bundle, when the runtimes' registries are gone or the workstation does not run Linux
  ([fetch the recovery bundle](fetch-the-recovery-bundle.md)).
- A `yoink` that is a static Linux build, when the workstation runs Linux: a release binary, or one built with
  `scripts/build_release.py` or `CGO_ENABLED=0 go build ./cmd/yoink`. The containers run the program itself.

## Replay into the point's recovery services

1. Write the current declarations into a file. The point holds its frozen procedure, runtimes, target profile and
   recovery services, but not the binding formats. While a cluster with the platform exists, list them:

    ```shell
    kubectl get clusterbindingformats,clusterbackupprocedures,clusterbackupruntimes -o json > declarations.json
    ```

    If no cluster exists, render the chart with `helm template` and use the rendered documents as the file.

2. Run the replay. The point's tar is the first argument:

    ```shell
    yoink --offline replay <dir>/<cluster>-<namespace>-<data set>-<run>.tar --in <private dir on an encrypted disk> \
      --catalog declarations.json --bundle ./bundle
    ```

    The replay starts the recovery services that the point's target profile declares, runs the restore steps and
    then the verify steps, and prints the outcome with the path of its report:

    ```text
    <outcome>: <message>; the report: <private dir>/<run directory>/report.json
    ```

    The exit code is 0 when every step succeeded.

3. Read `report.json` and each step's standard error (`logs/<phase>-<n>.log`) in the run directory
   ([what the report records](../reference/replay.md#the-report)).

When the replay ends, it removes the point's plaintext and the target.

## Adapt the replay

- If you want to inspect or use the restored target, add `--keep`. The replay then keeps the run's files and leaves
  the target running.
- If a step needs more than an hour, such as a large dump, add `--step-timeout <duration>`, for example
  `--step-timeout 3h`.
- If a recovery service mounts a ConfigMap or a Secret, give its files as a directory with one file per key:
  `--config-map <name>=<dir>` or `--secret <name>=<dir>`.
- If the workstation does not run Linux, name a `--bundle` that carries the Linux binary, or name a Linux build with
  `--worker <file>` ([the program the steps run](../reference/replay.md#images-and-the-program)).

## Replay into an existing endpoint

To restore into a target you run yourself instead of the recovery services, name every binding of the point's target
profile. The replay then starts no service:

```shell
yoink --offline replay <dir>/<cluster>-<namespace>-<data set>-<run>.tar --in <private dir on an encrypted disk> \
  --catalog declarations.json --bundle ./bundle \
  --bind <binding>=<key file> --value <binding>=<value> --network <engine network>
```

- Give each connection binding with `--bind` as a file of `KEY=value` lines or a directory with one file per key.
- Give each scalar binding with `--value`.
- Name the engine network that reaches the endpoint with `--network`.

[The target](../reference/replay.md#the-target) lists the forms of each flag.

## Run one action

To run the restore alone, the verify alone or a named extra action of the procedure, add `--action <name>`. Replace a
declared parameter's value for this run with `--set`:

```shell
yoink --offline replay <point>.tar --in <private dir> --catalog declarations.json \
  --action <name> --set '<parameter>=["<value>","<value>"]'
```

[Actions](../reference/replay.md#one-action) lists what each action runs and when the replay starts a target for it.

## If it fails

| Message | Cause | Fix |
| --- | --- | --- |
| `exec container process ... /tools/yoink: No such file or directory`, at the first step | The program the steps run is a cgo build | Use a static Linux build: a release binary, or one built with `scripts/build_release.py` or `CGO_ENABLED=0 go build ./cmd/yoink`, or name one with `--worker` |
| `the steps run a Linux yoink program: name it with --worker, or a --bundle that carries one` | The workstation does not run Linux and no bundle supplies a Linux binary | Add `--bundle <recovery bundle>` or `--worker <Linux yoink>` |
| `no container engine found: install podman or docker` | Neither engine is on `PATH` | Install one, or name the one to use with `--engine podman` or `--engine docker` |
| `the binding format <name>: the point does not freeze binding formats, so name the current ones with --catalog` | The replay has no declaration of the binding format | Add `--catalog <declarations>` with the ClusterBindingFormats |
| `the image <digest> has only the recovery bundle as its source: name it with --bundle` | The command names no bundle, and the runtime declares no registry for the image | Add `--bundle <recovery bundle>` |
| `no source supplied the image <digest>` | Neither a bundle nor a declared registry supplied the image | Fetch the recovery bundle and name it with `--bundle`; the message lists what each source answered |
| `the service mounts <name>, whose contents a point never holds` | A recovery service mounts a ConfigMap or a Secret | Add `--config-map <name>=<dir>` or `--secret <name>=<dir>` |
| `the existing target needs the binding <name>` or `the value <name>` | You named some bindings of the profile, but not all | Add the missing `--bind` or `--value` |
| `run <run> holds <format>, not a procedure point: only a procedure point replays` | The file is no procedure point | None: only a procedure point replays |
| `exited with code <n> (its standard error: <file>)` | A step failed | Read the step's log, which the message names |
| `--in <dir> is no directory` | The directory does not exist | Create it on the encrypted disk |

## Related

- [Offline replay](../reference/replay.md): every flag, what a step runs in, the target, the images and the report.
- [Restore without the cluster](restore-without-the-cluster.md).
- [Fetch the recovery bundle](fetch-the-recovery-bundle.md).
