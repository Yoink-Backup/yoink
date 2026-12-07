# Replay a point on a notebook

## Overview

`--offline restore` writes a procedure point's files; `--offline replay` runs the point's frozen restore and verify
steps on them, on the notebook, as a restore test runs them in the cluster. Each step runs in its own container of its
runtime's upstream image, by digest, through the program's `procedure-step`, with the step's plan, the point's files at
`/point`, a work directory at `/work` shared by every step, the runtime's files, its binding's files under
`/bindings/<name>/` and its environment, as the cluster's step user (65532) on a read-only root file system without
capabilities. Steps that share a Pod in the cluster share their `/tmp`. It needs podman (preferred) or docker; nothing
else of the platform.
The containers run the program itself (or `--worker`), so it must be a static Linux build: a release binary,
`scripts/build_release.py`, or `CGO_ENABLED=0 go build ./cmd/yoink`. A cgo build fails its first step with `exec container process
... /tools/yoink: No such file or directory`.

```shell
yoink --offline restore <namespace>/<data set> $stores --bucket region-a/<bucket> --to <dir on an encrypted disk>
yoink --offline replay <dir>/<cluster>-<namespace>-<data set>-<run>.tar --in <private dir on an encrypted disk> \
  --catalog <declarations> [--bundle <recovery bundle layout>]...
```

The replay reads the `.manifest.json` the restore wrote beside the point and checks the point's catalog and every file
against it and the point's evidence before any step runs. It works in a new directory of `--in`, which keeps
`report.json` and each step's standard error (`logs/<phase>-<n>.log`) and loses the point's plaintext and the target when
it ends, unless `--keep` keeps both running for you to inspect or use. `report.json` records, as a Restore's status
does, the procedure that ran (and the generation it replaced), the target, each step with its state, exit code, digest,
image, runtime replacement and outputs, and the outcome. The exit code is 0 when every step succeeded, 1 otherwise.

**The target.** When the point's target profile runs recovery services, the replay starts each one from the runtime the
point froze (or the current runtime that declares it replaced), with its own entrypoint, its environment and generated
credentials, its data on a private directory and its writable paths empty, on an engine network created with
`--internal`, which has no way out, like the cluster's target isolation; the restore and verify steps join that network,
and the service's outputs fill the profile's bindings. A RecoveryService's further containers run in the server's
network namespace with the same data and file directories, its certificates are generated for the service's host on
that network (`target-<service>`), `localhost` and `127.0.0.1`, and its credential files are rendered from the
generated credentials, as a Restore's target Pod has them. A service that mounts a ConfigMap or Secret needs its files:
`--config-map <name>=<dir>` or `--secret <name>=<dir>`, a directory with one file per key. To restore into an existing
endpoint instead, name every binding of the profile: `--bind <binding>=<file>` for a connection binding, a file of the
binding's keys as `KEY=value` lines, or `KEY=@<file>` for a value of several lines such as a certificate (the keys its
binding format maps to variables, never the variables themselves), or a directory with one file per key, the forms
`switchover run --bind` takes; a Kubernetes API binding (`kubernetes-api`) may be a kubeconfig with an exec plugin, which
the steps receive as a token valid now and renewed while they run ([API bindings](../switchover.md#api-bindings)),
and `--value <binding>=<value>` for a scalar one; `--network <name>` names the engine network that reaches it. The
replay then starts no service.

**One action.** `--action <name>` runs that alone instead of the restore and its verify: `restore` or `verify`, or a
named extra action of the procedure (`spec.actions.extra.<name>`, at most 16 of up to 16 steps each, each step like a
verify step). An extra action does what its procedure declares with the point at `/point`, such as a dry run of a
restore or a change to a live system it binds; the platform never runs one on its own. Its steps bind the target
profile's bindings like the restore's: when none of them binds one, the replay starts no target and the steps run
without a network; otherwise the target comes from the services or the bindings you name, as for a restore. A point
whose frozen procedure lacks the action runs it only from a current declaration that declares the frozen generation
replaced (`--catalog`). `--set <parameter>=<JSON list of strings>` replaces a declared parameter's value for this run,
such as `--set 'scope=["--namespace","shop"]'`; a parameter the procedure does not declare is refused, and `report.json`
records the action and each value set.

**Prepare steps** run before the target, on the engine's default network (or `--network`), with the binding the person
names with `--bind`, and hand their secret outputs to the target encrypted to an identity that exists only in the
replay's memory.

**Current declarations.** A point freezes its procedure, runtimes, target profile and recovery services, but not the
binding formats, which name the variables a binding's keys become. `--catalog` names the declarations as they are now:
JSON or YAML documents, objects or Lists, as `kubectl get clusterbindingformats,clusterbackupprocedures,clusterbackupruntimes -o json`
lists them or as the chart renders them (`helm template`); objects of other API groups are left out. They also apply
what a restore test applies: a procedure that declares the point's frozen generation replaced (`spec.replaces`) runs in
its place, and a runtime that declares the frozen image replaced runs its image. A rendered declaration has no live
identity: it counts as created now, so `allEarlier` replaces every older frozen generation, and a declaration of the
frozen spec replaces nothing.

**Images** come first from the retained recovery bundle: each `--bundle <OCI layout>` in order, copied and verified
against the pinned manifest digest as `--offline stage-runtime --format oci-archive` does, then loaded into the engine;
then from each registry the runtime declares, by digest, which the engine checks. The steps run the notebook's own
`yoink` on Linux; elsewhere the Linux binary of the first `--bundle` that carries one, checked against the SHA-256 and
size its `bundle.json` records (`--worker <file>` names another Linux build); it is mounted read-only at
`/tools/yoink`.

A `materialize` step reads the files beside the point in `<point>.objectsets/<artifact>/`. Their sizes and SHA-256
digests must match the point's index and the index must cover the capture's inventory. A `work/<name>` destination
puts the files under their keys in the shared work directory. A `target.<binding>` destination writes the restore-test sample (or the keys selected by `keysFrom`) and
its metadata into the bucket of the replay-created recovery service and reads them back. The bucket writer runs on
the service's private network. The step writes the inventory of selected objects to its declared `writtenInventory`.
