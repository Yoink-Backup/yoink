# Yoink!

## Overview

Yoink! is a backup platform for Kubernetes clusters. One program, `yoink`, backs up, copies, tests and restores a
cluster's data: databases, buckets, repositories, secrets and other stored artifacts. It writes encrypted, self-describing
backups into object storage locked in compliance mode, copies them to the sites a tier's plan names, proves them with
scheduled restore tests into isolated targets, and restores them on a person's request.

The same build runs in two places:

- **In the cluster**, where its components (coordinator, broker, enrollment, copier, reader, archive API and console) make
  the backups, copy them, test them and serve their status.
- **On your notebook**, where `yoink --offline` restores a backup from object storage and an escrowed key alone. A restore in
  a crisis needs nothing that might be down: not the cluster, its secrets store, its sign-in, its registry or its forge.
  `yoink --offline replay` then runs the point's own restore and verify steps there, in podman or docker, as a restore
  test runs them in the cluster.

Yoink! is built around a few rules:

- **No key in a cluster can delete a backup.** Writers only add objects, and every copy carries the lock its retention
  needs.
- **Backups are encrypted before they leave the data's namespace**, and a namespace reaches only its own backups.
- **Procedures never compress.** The platform cuts every captured file into content-defined chunks, stores each chunk
  once for the points of a data set that share it, and compresses and encrypts it. Write uncompressed backup data
  (`pg_dump --compress=0`, a plain tar): a compressed file changes throughout when a little of its data changes, so no
  chunk of it is shared with the previous point.
- **Restore tests run the same steps as a real restore**, into targets that can reach nothing, and leave a dated record.
- **Platform admins define tiers; app operators only choose one**, with the annotation `yoink-backup.org/tier`.
- **No call-home.** The program makes no network request beyond the stores and APIs it is given.

## Documentation

| Page | What it covers |
| --- | --- |
| [Quickstart](docs/quickstart.md) | Run Yoink! on a kind cluster, back up a PostgreSQL database and test a restore |
| [Concepts](docs/concepts.md) | The resources (DataSet, Backup, Restore, tiers, plans, sites, stores, procedures) and how they fit |
| [Hosting contract](docs/hosting-contract.md) | What your platform must provide: object storage, keys, network isolation, certificates, escrow |
| [Operations](docs/operations.md) | Install, upgrade, enroll, watch runs, stop runs, restore, recover from a notebook |
| [Security model](docs/security-model.md) | The boundaries Yoink! keeps and how it proves them |
| [Chart](deploy/charts/yoink/values.yaml) | The Helm chart's values, each documented where it is set |
| [Procedures](procedures/postgres/README.md) | The shipped PostgreSQL procedure and the [object-set definitions](procedures/object-sets/README.md) |
| [Cluster switchover](docs/switchover.md) | Move a cluster's state and data to a new cluster without fighting its configuration management |
| [Reference](docs/reference.md) | Every component, command and format in detail |
| [Recovery asset approvals](docs/recovery-asset-approval.md) | Verify retained boot and runtime assets offline |
| [Builds](docs/releasing.md) | How builds are made and published |

## Install

Yoink! has no releases yet. Every commit on `main` publishes a snapshot build: the image
`ghcr.io/yoink-backup/yoink:main-<commit>` (the tag `main` follows the newest), which every component runs, and the Helm
chart as version `0.0.0-main.g<commit>`. Pin a build by its image digest.

```shell
helm install yoink oci://ghcr.io/yoink-backup/charts/yoink --version 0.0.0-main.g<commit> \
  --namespace yoink-system --create-namespace --values <your-values.yaml>
```

The chart installs the resource definitions, the components, their roles (generated from the requests each component
declares, so they cannot drift from the code) and the network isolation of restore targets. Read the
[hosting contract](docs/hosting-contract.md) before you install: Yoink! uses your object storage and your CNI, and
brings neither.

The notebook program is the same binary. Build it from source (`python3 scripts/build_release.py --only <os>/<arch>`) or
copy `/yoink` out of the image.

## Version

```shell
yoink version
```

prints the version, the system it was built for and the newest backup format the program reads, and makes no network call.
A backup in a newer format than the program reads gets a warning (`release.FormatAdvice`), never a refusal.

## Restore a recovery point

A restore is one data set's recovery point at a time, and it is a `Restore` object: the request that the program creates
with your own sign-in, so the cluster's access rules decide whether you may and its audit log names you
([Procedure restore admission](docs/reference.md#procedure-restore-admission)).

```shell
yoink restore <namespace>/<data set> --cluster <cluster> --mode drill --request-name <name> [--point <id>]   # an isolated copy, verified and removed
yoink restore <namespace>/<data set> --cluster <cluster> --mode beside --request-name <name> --point <id> --reason <why>   # a copy beside the live data
yoink stop <namespace>/<run> --cluster <cluster> [--reason <why>]   # stop a running Backup or Restore
```

`--point` names the immutable recovery point; a drill without it tests the data set's newest sealed point. Reuse
`--request-name` when you retry, so a retry never starts a second restore. A restore beside needs your reason, which the
run shows to everyone who may read it; every other action takes one too. The program connects with your own kubeconfig:
`--kubeconfig`, else `$YOINK_KUBE_DIR/<cluster>.yaml` if that file exists, else `$KUBECONFIG` or `~/.kube/config` with
`--context`, else the context `$YOINK_KUBE_CONTEXT` names with `{cluster}` replaced by the cluster's name, else the
context `<cluster>`.

Without the cluster, restore from object storage with the escrowed key ([Restore without the
platform](docs/reference.md#restore-without-the-platform)).

## Why Go

The program has to run where nothing of the platform is available, so it is one static binary: no interpreter, no
runtime, no packages to install, and nothing to fetch when it starts. Go builds that for Linux, macOS and Windows on amd64
and arm64 from one machine without cgo, and a build is reproducible (`-trimpath`, no VCS stamp), which a notebook that
cannot reach the platform can check against the build's checksums.

## Contributing

Read [CONTRIBUTING.md](.github/CONTRIBUTING.md). Report security issues privately ([SECURITY.md](.github/SECURITY.md)). The project follows
the [code of conduct](.github/CODE_OF_CONDUCT.md) and its [governance](.github/GOVERNANCE.md).

## Licence

Yoink! is licensed under the [Apache License 2.0](LICENSE). See [NOTICE](NOTICE) for the third-party software in its builds.
