# Yoink!

## Overview

Yoink! is a backup platform for Kubernetes clusters: one program, `yoink`, backs up, copies, tests and restores a
cluster's databases, buckets, repositories, secrets and other stored data.
It is written in Go to ship as one static binary, because a restore has to run where nothing of the platform is
available ([concepts](docs/concepts.md)).

- **Proven by restore tests**: scheduled restore tests run each procedure's restore and verify steps against targets
  that can reach nothing, and leave a dated record.
- **Locked from the write**: Yoink! writes backups only into object storage that locks every object in compliance mode
  from its write, and refuses a store with a weaker lock. No key, not even an administrator's, can delete a backup or
  shorten its lock before its retention ends ([compliance](docs/compliance.md)).
- **Encrypted at the source**: backups are encrypted before they leave the data's namespace, and a namespace reaches
  only its own backups.
- **Copies across sites**: each point is copied to the independent failure domains its tier's plan names, on S3, Azure
  Blob Storage or Google Cloud Storage.
- **Restore without the cluster**: `yoink --offline` restores from object storage with an escrowed key.
- **Tiers, not knobs**: platform admins define tiers; app operators choose one with the annotation `yoink-backup.org/tier`.

## Get started

Try Yoink! on a kind cluster with the [quickstart](docs/quickstart.md). To install it, check your hosting against the
[hosting contract](docs/hosting-contract.md), then follow [Install the platform](docs/how-to/install.md).

## Documentation

The documentation is also published as a website: <https://yoink-backup.github.io/>.

- [Concepts](docs/concepts.md): the resources and how they fit
- [Hosting contract](docs/hosting-contract.md): what your hosting must provide
- [How-to guides](docs/operations.md): one page per task, from installing the chart to switching a cluster over
- [Security model](docs/security-model.md): the boundaries Yoink! keeps and how it proves them
- [Procedures](docs/procedures.md): what a procedure declares, the recipes this repository ships, and how to write
  your own ([tutorial](docs/write-a-procedure.md))
- [Reference](docs/reference.md): every component, command and format
- [Resources](docs/resources.md): every field of every kind

## Contributing, security and licence

Read [CONTRIBUTING.md](.github/CONTRIBUTING.md), report security issues privately ([SECURITY.md](.github/SECURITY.md)), and follow the
[code of conduct](.github/CODE_OF_CONDUCT.md) and the [governance](.github/GOVERNANCE.md). Yoink! is licensed under the
[Apache License 2.0](LICENSE); [NOTICE](NOTICE) lists the third-party software in its builds.
