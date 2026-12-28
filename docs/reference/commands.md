# Commands

## Overview

This page lists every command of `yoink` with its arguments, from the same source as `yoink help`; run `yoink help <command>`
for a command's options. Exit codes: 0 done (a warning included), 1 a step failed, 2 usage error; [`yoink report`](report.md) adds
3 and 4 for its verdict. What the commands do is explained in the how-to guides: [the guides' index](../operations.md) for the commands against a cluster,
[restore without the cluster](../how-to/restore-without-the-cluster.md) for the offline ones, and the other reference
pages for the platform's own.

A terminal gets colors, unless `NO_COLOR` is set or `TERM` is `dumb`; a pipe or a file gets plain text.

<!-- Generated from the program's help by cmd/yoink/commands_test.go: YOINK_UPDATE_COMMANDS=1 go test -run TestTheCommandReferenceIsTheHelp ./cmd/yoink -->

## Against a cluster

the commands that use your kubeconfig and your sign-in

### yoink status

```text
yoink status --cluster <cluster> [--namespace <namespace>] [--format text|json]
```

Show the registered data sets and the retained restores.

It prints text on a terminal and JSON otherwise. The JSON holds everything the command read, including the procedure
enrollment.

### yoink report

```text
yoink report --cluster <cluster> [--namespace <namespace>] [--format text|json|markdown]
```

Audit every registered data set's protection, control by control.

It exits 0 when all controls hold, 3 when one does not, and 4 when data is insufficient.

It prints text on a terminal and JSON otherwise. The JSON and the Markdown carry the evidence of every control.

### yoink preview-enrollment

```text
yoink preview-enrollment --cluster <cluster> [--policy <file>] [--format text|json]
```

Show what the enrollment policies would register, without a change.

It evaluates the registration against live resource metadata. `--policy` adds a proposed BackupEnrollmentPolicy to the
evaluation. It prints text on a terminal and JSON otherwise.

### yoink backup

```text
yoink backup <namespace>/<data set> --cluster <cluster> [--reason <why>]
```

Start a data set's backup now.

It creates a Backup of the procedure-bound data set.

`<why>` is your reason in your words, which the run shows to everyone who may read it.

### yoink test

```text
yoink test <namespace>/<data set> --cluster <cluster> [--reason <why>]
```

Start a data set's restore test now, of its newest sealed point.

`<why>` is your reason in your words, which the run shows to everyone who may read it.

### yoink restore

```text
yoink restore <namespace>/<data set> --cluster <cluster> --mode drill|beside|recover
    [--point <sealed-id>] --request-name <name> [--reason <why>]
```

Restore a data set at an exact recovery point.

`--mode drill` restores into a throwaway target; without `--point` it tests the newest sealed point.

`--mode beside` restores into a new store beside the live one. It needs `--reason`.

`--mode recover` overwrites the live store with the point. It needs `--reason`. It prints what it overwrites and
loses, and runs only with `--confirm <namespace>/<data set>`. With `--skip-final-point` it takes no final point of the
store first.

`<why>` is your reason in your words, which the run shows to everyone who may read it.

### yoink preserve

```text
yoink preserve <namespace>/<data set> --cluster <cluster> --point <sealed-id> --reason <why>
    [--class <name>]
```

Keep one recovery point beyond its retention.

The platform writes a second, complete copy of the point, locked for the preservation class's days. The command prints
the size and the end date and runs only with `--confirm <namespace>/<data set>`, since it cannot be undone.

Put no personal data or secrets in the reason.

`--another` makes one more copy of a point preserved in the class already.

### yoink stop

```text
yoink stop <namespace>/<run> --cluster <cluster> [--reason <why>]
```

Stop a running Backup or procedure Restore.

The platform ends the running step, removes what it made and records you as its stopper.

`<why>` is your reason in your words, which the run shows to everyone who may read it.

### How the program finds the cluster

With `--kubeconfig` it reads that file. Otherwise it reads `$YOINK_KUBE_DIR/<cluster>.yaml` if that file exists, and
else `$KUBECONFIG` or ~/.kube/config.

In the last case the context is that of `--context`, else the one `$YOINK_KUBE_CONTEXT` names with {cluster} replaced,
else the one named like the cluster.

## Offline

restore with nothing but the backups' buckets, a provider key and the escrowed key

### yoink --offline status

```text
yoink --offline status [--preservations] <stores>
```

List what the buckets hold: every data set's newest backup.

With `--preservations` it lists what preservation buckets hold.

### yoink --offline restore

```text
yoink --offline restore <namespace>/<data set> <stores> (--to <dir> | --verify-only)
    [--at <time> | --run <run>] [--since <time>] [--cluster <cluster>] [--preserved <uid>]
```

Fetch a backup, check it, decrypt it and write it into a directory.

It checks the backup against its manifest and decrypts it with the escrowed key. It then writes it into the directory
of `--to`, or discards the verified plaintext with `--verify-only`.

`--point <signed.json> --point-key <PEM>` recovers an exact authenticated run from retained site-local versions.
`--restore-request <stored Restore.json> --history <history.json> --receipt <signed history> --history-key <PEM>`
selects the point of the original registered DataSet.

### yoink --offline replay

```text
yoink --offline replay <point>.tar --in <private dir> [--catalog <declarations>]
    [--bundle <OCI layout>] ... [--bind <binding>=<file>] [--value <binding>=<value>]
    [--config-map|--secret <name>=<dir>] [--keep] [--action restore|verify|<extra action>]
    [--set <parameter>=<JSON list>] ...
```

Run a restored point's restore and verify steps on this machine.

Each step, or the action of `--action`, runs in its runtime's image (podman or docker), into the target profile's
services or an existing target. The file report.json records the replay.

### yoink --offline restore-set

```text
yoink --offline restore-set --set <envelope> --set-id <id> --set-key <PEM> --evidence <cut receipt>
    --member <cluster/namespace/name> ... --to <private-parent> <stores> [--kit-archives]
```

Restore the points of a coordinated set together or not at all.

`--restore-request`, `--history`, `--receipt` and `--history-key` select the set of the original registered DataSet,
as in `--offline restore`.

### yoink --offline fetch-bundle

```text
yoink --offline fetch-bundle (--cluster <cluster> | --bundle bundles/<cluster>/<time>/)
    --to <empty dir> [--digest sha256:<bundle.json>] <stores>
```

Fetch a recovery bundle (the program and every runtime image) and verify it.

### yoink --offline verify-bundle

```text
yoink --offline verify-bundle --bundle <dir> [--digest sha256:<bundle.json>]
```

Verify a recovery bundle's program and images.

### yoink --offline stage-runtime

```text
yoink --offline stage-runtime --layout <dir> [--layout <fallback>] ... --digest sha256:<manifest>
    --platform linux/<arch> --stage-in <private-parent> [--format layout|oci-archive]
```

Print the path of the first complete verified local copy of an image.

### yoink --offline verify-runtime

```text
yoink --offline verify-runtime --layout <dir> --digest sha256:<manifest> --platform linux/<arch>
```

Verify the bytes of a recovered procedure image.

### yoink --offline verify-asset

```text
yoink --offline verify-asset --asset <file> --approval <envelope> --role <role> --platform <os/arch>
    --trusted-key <PEM>
```

Verify a retained recovery asset against its signed approval.

### yoink --offline plan-retention

```text
yoink --offline plan-retention <namespace>/<data set> --cluster <cluster> --dataset-uid <uid>
    --cutoff <RFC3339> --tier <tier> --catalog <Kubernetes List.json> --journal <sealed-points.json>
```

Print where a tier's retention keeps the sealed points at a cutoff, as JSON.

### yoink --offline plan-drill

```text
yoink --offline plan-drill <namespace>/<data set> --cluster <cluster> --dataset-uid <uid>
    --cutoff <RFC3339> --receipt <signed.json> --history <json> --history-key <PEM> --select latest
    [--select oldest]
```

Print which points a restore test selects from a signed history, as JSON.

### yoink --offline audit-versions

```text
yoink --offline audit-versions --point-digest <sha256> --inventory <signed sites>
    --inventory-key <PEM> --data-site <id> --receipt <signed lock requirements> --audit-key <PEM>
    --objects <versions.json>
```

Check the locks of exact object versions at one site, as JSON.

### yoink --offline archive-recall

```text
yoink --offline archive-recall --point-digest <sha256> --inventory <signed sites>
    --inventory-key <PEM> --data-site <id> --receipt <signed recall policy> --recall-key <PEM>
    --objects <versions.json> [--request-days <days>]
```

Observe archived object versions, or request temporary access to them, as JSON.

### The stores

`<stores>` is any number of `--bucket <region>/<bucket>` and `--store <profile.json>`, or a signed inventory on its
own.

A `--bucket` is read at its region's `--region-endpoint <region>=<base URL>` through its `--driver <region>=<driver>`:
s3 (the default), azureBlob or gcs. Add `--s3-path-style` for an s3 store that addresses buckets by path, and
`--account-key <region>` for an azureBlob store read with its storage account's key.

A point's files (its chunks) and a bucket data set's objects lie in its region's objects repository, named with
`--object-bucket <region>/<bucket>` beside that region's `--bucket`.

A trusted `--store <profile.json>` names a store of any driver and its reader profile in place of `--bucket`.

`--inventory <signed.json> --inventory-key <PEM>` searches every active and retired store in a recovery inventory.

### Signed points and sets

`--point-id <sha256:digest>` matches the requested signed point or set while the command searches the available sites.
With a signed point or set, `--data-site <inventory ID>` qualifies a single repository without peer fallback.

### The keys

The object storage key comes from `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, or an Azure client identity from
`AZURE_TENANT_ID`, `AZURE_CLIENT_ID` and `AZURE_CLIENT_SECRET` or `AZURE_FEDERATED_TOKEN_FILE`. Without them the
program asks for the key. The program uses the key as it is; buckets that need different keys are named with a
`--store` profile each.

The escrowed key comes from `--identity <file>`. Without it the program asks for the key without echo.

Neither key is printed or written anywhere.

## In a cluster

the platform's own components, which the chart and the platform's Jobs run

### yoink coordinator

```text
yoink coordinator --cluster <name> --journal <ns> --image <ref>
    --isolation-probe <name>=<host>:<port> [options]
```

Schedule and run the registered capture procedures.

### yoink broker

```text
yoink broker [options]
```

Grant the coordinator's seal and fetch Jobs their object storage requests.

### yoink copier

```text
yoink copier --config <file> [options]
```

Write every copy of each point that its tier's plan names.

### yoink reader

```text
yoink reader --config <file> [options]
```

Serve each data set's newest backup per site and each object's lock check.

### yoink enrollment

```text
yoink enrollment --cluster <name> [options]
```

Register the subjects that the backup enrollment policies select.

### yoink restore-admission

```text
yoink restore-admission [options]
```

Validate isolated procedure restore requests as the API caller.

### yoink web

```text
yoink web --cluster <name> --region <r> --remote-region <r> [options]
```

Serve the console with this cluster's backup status.

### yoink api

```text
yoink api --bucket <log bucket> --cluster <name> --points <region>=<bucket> [options]
```

Serve the kept step logs and the recovery points as an aggregated API.

The API group is `archive.yoink-backup.org`.

### yoink worker

```text
yoink worker seal|fetch|stream|serve [options]
```

Run a seal or fetch Job of the coordinator, or a stream server beside its steps.

It runs in the data's namespace. The stream server runs beside a capture's or a restore's steps. `yoink worker seal
-h` prints the options.

### yoink bundle

```text
yoink bundle --cluster <name> --bucket <region>/<bucket> ... --stage-in <dir> [options]
```

Publish the cluster's recovery bundle.

The bundle holds every runtime image the cluster's procedures declare and this program, for a restore without
registry, forge or cluster.

### yoink materialize-runtime

```text
yoink materialize-runtime [options]
```

Stage the approved runtime from its ordered registry and retained sources.

### yoink isolation-check

```text
yoink isolation-check --endpoint <name>=<host:port> [options]
```

Prove from inside a restore test's target that it reaches nothing.

### yoink freeze-capture

```text
yoink freeze-capture [options]
```

Save the registered source and the capture and recovery declarations.

### yoink prepare-step

```text
yoink prepare-step [options]
```

Prepare a native step from a pinned catalog and request.

### yoink procedure-dispatch

```text
yoink procedure-dispatch [options]
```

Issue one ticket and release its approved suspended native Job.

### yoink procedure-claim

```text
yoink procedure-claim [options]
```

Claim one authorized Kubernetes step from its trusted init container.

### yoink procedure-step

```text
yoink procedure-step --digest <sha256> [options]
```

Run a frozen native step inside its isolated tool container.

### yoink procedure-done

```text
yoink procedure-done
```

End a step Pod whose init containers ran its steps.

### yoink install

```text
yoink install <path>
```

Copy this program to a path, for an engine's image.

### yoink seed-path

```text
yoink seed-path <from> <to>
```

Copy a directory of a step's image into its writable directory of that path.

### yoink engine-exec

```text
yoink engine-exec [--stdin <pipe>] --stdout <pipe> --stderr <pipe> -- <program> [<argument>...]
```

Connect the standard streams to named pipes and run the container's entrypoint.

### yoink engine-isolated

```text
yoink engine-isolated [--address <host>:<port>] ... [--kubernetes-service] [--node-port <port>]
    [--timeout <duration>]
```

End once none of the addresses answers, in the init container of a restricted network.

## The program itself

the commands about this build and the deployments of it

### yoink version

```text
yoink version
```

Print the version, the system and the newest backup format it reads.

### yoink crds

```text
yoink crds
```

Print the CustomResourceDefinitions this build was generated with, as YAML.

### yoink permissions

```text
yoink permissions
```

Print the Kubernetes API requests of each component, as RBAC rules by role.

### yoink check-deployment

```text
yoink check-deployment --image <ref> [<file>]
```

Check a deployment's rendered manifests against this build.

The manifests come from the file, or from standard input. Every container of the image must run one of the build's
commands with flags it takes, and every file a command reads at start must be in the render and fit.
