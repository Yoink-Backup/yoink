# Commands

## Overview

This page lists every command of `yoink` with its arguments, as `yoink help` prints them; run a command with `-h`
for its options. Exit codes: 0 done (a warning included), 1 a step failed, 2 usage error. What the commands do is
explained in the how-to guides: [the guides' index](../operations.md) for the commands against a cluster,
[restore without the cluster](../how-to/restore-without-the-cluster.md) and
[how a switchover works](../switchover.md) for the offline ones, and the other reference pages for the platform's own.

<!-- Generated from the program's usage text by cmd/yoink/commands_test.go: YOINK_UPDATE_COMMANDS=1 go test -run TestTheCommandReferenceIsTheHelp ./cmd/yoink -->

## Against a cluster

With your kubeconfig and your sign-in:

```text
  preview-enrollment --cluster <cluster> [--policy <file>]   evaluate registration against live resource metadata
  status --cluster <cluster> [--namespace <namespace>]  registered DataSets and retained Restores as JSON, including procedure enrollment
  backup <namespace>/<data set> --cluster <cluster> [--reason <why>]
                                                   start the data set's backup now: a Backup of the procedure-bound data set
  test   <namespace>/<data set> --cluster <cluster> [--reason <why>]
                                                   start the data set's restore test now, of its newest sealed point
  restore <namespace>/<data set> --cluster <cluster> --mode drill|beside|recover [--point <sealed-id>] --request-name <name> [--reason <why>]
                                                   submit a named procedure restore at the exact recovery point; mode drill
                                                   without --point tests the newest sealed point, beside needs --reason;
                                                   recover overwrites the live store with the point: it prints what it
                                                   overwrites and loses, and runs only with --confirm <namespace>/<data set>
                                                   (--skip-final-point takes no final point of the store first)
  stop   <namespace>/<run> --cluster <cluster> [--reason <why>]
                                                   stop a running Backup or procedure Restore: the platform ends its
                                                   running step, removes what it made and records you as its stopper

  <why> is your reason in your words, which the run shows to everyone who may read it; a restore beside or a recover
  needs one. Run a
  command with -h for its options.
```

## Offline

With nothing but the backups' buckets, a provider key and the escrowed key (`yoink --offline <command>`):

```text
  --offline stage-runtime --layout <dir> [--layout <fallback>] --digest sha256:<manifest> --platform linux/<arch> --stage-in <private-parent> [--format layout|oci-archive]
                                                       print the path of the first complete verified local copy
  --offline verify-runtime --layout <dir> --digest sha256:<manifest> --platform linux/<arch>
                                                             verify the bytes of a recovered procedure image
  --offline fetch-bundle (--cluster <cluster> | --bundle bundles/<cluster>/<time>/) --to <empty dir> [--digest sha256:<bundle.json>] <recovery stores>
                                                             fetch a recovery bundle (the program and every runtime image) and verify it
  --offline verify-bundle --bundle <dir> [--digest sha256:<bundle.json>]
                                                             verify a recovery bundle's binary and images
  --offline status  --bucket <region>/<bucket> ...           what the buckets hold: every data set's newest backup
  --offline restore <namespace>/<data set> --bucket <region>/<bucket> ... (--to <dir> | --verify-only) [--at <time> | --run <run>] [--since <time>] [--cluster <cluster>]
                                                             fetch a backup, check it against its manifest, decrypt it
                                                             with the escrowed key, then write it into <dir> or discard the verified plaintext
  --offline replay <point>.tar --in <private dir> [--catalog <declarations>] [--bundle <OCI layout>] ...
                   [--bind <binding>=<file>] [--value <binding>=<value>] [--config-map|--secret <name>=<dir>] [--keep]
                   [--action restore|verify|<extra action>] [--set <parameter>=<JSON list>]...
                                                             run a restored point's restore and verify steps (or --action) here, each in
                                                             its runtime's image (podman or docker), into the target
                                                             profile's services or an existing target; report.json records it
  --offline switchover plan --plan <file>... [--json] [--bind <binding>=<dir>]... [--point <cluster-state point>.tar]
                   [--identity <file>] [--catalog <declarations>] [--worker <Linux yoink>] [--engine podman|docker]
                                                             the review document of a cluster switchover: its steps, confirmations,
                                                             bindings and every problem that keeps it from running
  --offline switchover run|rollback|retire|discard --plan <file>... --in <private dir> [--until <phase>] [--bind <binding>=<dir>]...
                   [--confirm <phase>.<step>=<phrase>]... [--resolve <phase>.<step>=done|redo] [--bundle <OCI layout>]...
                   [--engine podman|docker] [--worker <Linux yoink>] [--catalog <declarations>] [--identity <file>]
                   [--point <namespace>/<data set>=<point>.tar]... [--lease-namespace <ns>] [--lease-duration <duration>]
                   [--accept-plan-change] [--keep-going]
                                                             run the plan's phases (resuming the run in --in), take back what ran, remove the source or discard the target
  --offline switchover abandon --plan <file>... --in <run dir> [--bind <binding>=<dir>]... [--lease-namespace <ns>] [--leave-effects]
                                                             give up a run that cannot go on: give back its leases and close it
  --offline switchover release-lease --plan <file>... --in <run dir> [--bind <binding>=<dir>]... [--lease-namespace <ns>]
  --offline switchover release-lease --run <run ID> --bind <binding>=<dir>... [--lease-namespace <ns>]
                                                             give back a run's leases and leave the run open; --run for a run
                                                             whose directory is gone, in the clusters of the API bindings given
  --offline switchover rerun --plan <file>... --in <run dir> [--until <phase>] [--bind <binding>=<dir>]... [--confirm rerun=<phrase>]...
                   [--engine podman|docker] [--worker <Linux yoink>] [--catalog <declarations>] [--identity <file>]
                   [--lease-namespace <ns>] [--lease-duration <duration>] [--accept-plan-change] [--keep-going]
                                                             repeat a fresh run's phases after provision on the drill target it built: undo
                                                             the last attempt's actions, reset the held stores, restore them again
  --offline switchover status --in <run dir> [--json]        the run's journal

  --offline plan-retention <namespace>/<data set> --cluster <cluster> --dataset-uid <uid> --cutoff <RFC3339>
                           --tier <tier> --catalog <Kubernetes List.json> --journal <sealed-points.json>
  --offline plan-drill <namespace>/<data set> --cluster <cluster> --dataset-uid <uid> --cutoff <RFC3339>
                       --receipt <signed.json> --history <json> --history-key <PEM> --select latest [--select oldest]
  --offline audit-versions --point-digest <sha256> --inventory <signed sites> --inventory-key <PEM> --data-site <id>
                           --receipt <signed lock requirements> --audit-key <PEM> --objects <versions.json>
  --offline archive-recall --point-digest <sha256> --inventory <signed sites> --inventory-key <PEM> --data-site <id>
                           --receipt <signed recall policy> --recall-key <PEM> --objects <versions.json> [--request-days <days>]

  --offline restore-set --set <envelope> --set-id <id> --set-key <PEM> --evidence <cut receipt>
                        --member <cluster/namespace/name> ... --to <private-parent> <recovery stores> [--kit-archives]

  --offline verify-asset --asset <file> --approval <envelope> --role <role> --platform <os/arch> --trusted-key <PEM>

  Use --point <signed.json> --point-key <PEM> to recover an exact authenticated run from retained site-local versions.
  Use --inventory <signed.json> --inventory-key <PEM> to search every active and retired store in a recovery inventory.
  Use --restore-request <stored Restore.json> --history <history.json> --receipt <signed history> --history-key <PEM>
  to select the point of the original registered DataSet in restore or restore-set.
  Use --point-id <sha256:digest> to match the requested signed point or set while searching available sites.
  With a signed point or set, --data-site <inventory ID> qualifies a single repository without peer fallback.
  A trusted --store <profile.json> names a store of any driver and its reader profile in place of --bucket.
  A --bucket <region>/<bucket> is read at the region's --region-endpoint <region>=<base URL> through its --driver
  <region>=<driver> (s3, the default, azureBlob or gcs; add --s3-path-style for an s3 store that addresses buckets by
  path, --account-key <region> for an azureBlob store read with its storage account's key).
  A point's files (its chunks) and a bucket data set's objects lie in its region's objects repository, named with
  --object-bucket <region>/<bucket> beside that region's --bucket.

  The object storage key comes from AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or an Azure client identity from
  AZURE_TENANT_ID, AZURE_CLIENT_ID and AZURE_CLIENT_SECRET or AZURE_FEDERATED_TOKEN_FILE, else it is asked for; the escrowed key
  from --identity <file>, else it is asked for without echo. Neither is printed or written anywhere. The program uses the
  key as it is; buckets that need different keys are named with a --store profile each.
```

## In a cluster

The platform's own components, which the chart runs:

```text
  broker     [options]                      the broker: grants for the coordinator's seal and fetch Jobs
  worker     seal|fetch|stream|serve [options] a seal or fetch Job of the coordinator in the data's namespace, or its
                                               stream server beside a capture's or a restore's steps
  freeze-capture [options]                  save the registered source and capture and recovery declarations
  prepare-step [options]                    prepare a native step from a pinned catalog and request
  coordinator --cluster <name> --journal <ns> --image <ref> --isolation-probe <name>=<host>:<port>   schedule and run registered capture procedures
  procedure-dispatch [options]              issue one ticket and release its approved suspended native Job
  procedure-claim [options]                 claim one authorized Kubernetes step from its trusted init container
  materialize-runtime [options]             stage the approved runtime from its ordered registry and retained sources
  bundle --cluster <name> --bucket <region>/<bucket> ... --stage-in <dir>   publish the cluster's recovery bundle: every
             runtime image its procedures declare and this program, for a restore without registry, forge or cluster
  procedure-step --digest <sha256>          run a frozen native step inside its isolated tool container
  procedure-done                            end a step Pod whose init containers ran its steps
  isolation-check --endpoint <name>=<host:port> [options]   prove from inside a restore test's target that it reaches nothing
  install    <path>                         copy this program to <path>, for an engine's image
  seed-path  <from> <to>                    copy a directory of a step's image into its writable directory of that path
  restore-admission [options]               validate isolated procedure restore requests as the API caller
  enrollment --cluster <name>               register subjects selected by backup enrollment policies
  copier     --config <file>                write every copy of each point that its tier's plan names
  reader     --config <file>                serve each data set's newest backup per site and each object's lock check
  web        --cluster <name> --region <r> --remote-region <r>   show this cluster's backup status
  api        --bucket <log bucket> --cluster <name> --points <region>=<bucket> [options]   serve the kept step logs and the
             recovery points as the aggregated API archive.yoink-backup.org
```

## The program itself

```text
  version      print the version, the system and the newest backup format it reads
  crds         print the CustomResourceDefinitions this build was generated with, one YAML document each
  permissions  print the Kubernetes API requests of each component, as RBAC rules by role, with this version
  check-deployment --image <ref> [<file>]   check a deployment's rendered manifests (a file, or standard input)
               against this build: every container of the image runs one of its commands with flags it takes, and
               every file a command reads at start is in the render and fits
  engine-exec  in a container of the kubernetes engine: connect the standard streams to its named pipes and run the
               container's entrypoint (--stdin, --stdout, --stderr <pipe> -- <program> [<argument>...])
  engine-isolated  in the init container of a kubernetes engine Pod of a restricted network: end once none of the
               addresses answers (--address <host>:<port>, --kubernetes-service, --node-port <port>, --timeout)
  help         print this text
```
