# Procedures

## Overview

A procedure describes how to back up, restore and restore-test one kind of store. This page explains what a procedure
declares, lists the procedures this repository ships and shows how to write one for your own system. Read
[Concepts](concepts.md#how-a-backup-is-made) first.

No target is a second-class citizen: every procedure is data in custom resources, and the program knows no kind of
store. It holds no PostgreSQL, no object store and no special case for any target: a bucket's objects, a database's
dump and a cluster's objects are files a procedure's own steps write and read in its runtimes. The
[recipes](recipes.md) this repository ships are procedures written exactly like yours, which the chart installs as a
starting point, and nothing of Yoink! relies on them.

## What a procedure declares

| Part | Resource | Declares |
| --- | --- | --- |
| Steps | [BackupProcedure](resources/backupprocedure.v1alpha2.md), [ClusterBackupProcedure](resources/clusterbackupprocedure.v1alpha2.md) | The `capture`, `restore` and `verify` steps, optional `prepare` steps and extra actions, each a command in one runtime |
| Runtimes | [BackupRuntime](resources/backupruntime.v1alpha2.md), [ClusterBackupRuntime](resources/clusterbackupruntime.v1alpha2.md) | A container image pinned by digest, with the files a step needs declared inline |
| Credentials | [ClusterBackupGrant](resources/clusterbackupgrant.v1alpha2.md), [ClusterBindingFormat](resources/clusterbindingformat.v1alpha2.md) | Which Secret holds a subject's credential, which keys a step receives, and the variables and files they become |
| Restore targets | [RecoveryService](resources/recoveryservice.v1alpha2.md), [RecoveryTargetProfile](resources/recoverytargetprofile.v1alpha2.md) and their cluster-scoped kinds | What a restore runs against: the recovery services, each one isolated Pod |

A step runs in an image its target's own project publishes, unchanged: the upstream PostgreSQL image, an
interpreter's image, pinned by digest. Yoink! builds no image for any target. Whatever a step needs beyond the
upstream image, such as a script or a query, is a file the runtime declares.

## Recipes

The chart ships [recipes](recipes.md): procedures and switchover actions for common stores and tools, installed by
default and declared like your own. Take one as a starting point, change it in your values or copy it, or opt out of
it:

| Recipe | Backs up |
| --- | --- |
| [PostgreSQL](../procedures/postgres/README.md) | One PostgreSQL database with `pg_dump`, verified in an isolated server |
| [Object sets](../procedures/object-sets/README.md) | The exact current object versions of a versioned S3 bucket, as one archive |
| [Cluster state](../procedures/cluster-state/README.md) | Every Kubernetes object the API server stores, as one point |
| [OpenTofu states](../procedures/opentofu-states/README.md) | The OpenTofu states a GitLab project keeps |

The [switchover recipes](../procedures/switchover/README.md) declare actions the same way for the tools a
[switchover](switchover.md) drives.

## Write your own

The tutorial [Write a procedure](write-a-procedure.md) builds one piece by piece. In short:

1. Choose the upstream image that holds your store's own tools, and declare it as a runtime by its digest.
2. Declare the files your steps need in the runtime's `files`.
3. Write the `capture` steps. They write the point's files; steps hand each other files in `/work`.
4. Write the `restore` and `verify` steps. A restore test runs them against the target profile's recovery services,
   which reach nothing.
5. Declare the grant and the binding format through which the steps get the store's credential.
6. Test the procedure step by step in its runtimes' images, as `procedures/postgres/procedure_test.go` does.

!!! warning
    Write dumps and archives uncompressed. The platform compresses each chunk itself, and a compressed file shares no
    chunk with the next point ([Concepts](concepts.md#how-a-backup-is-made)).

When a procedure needs something the resources cannot express, extend the resources so that every procedure can use
it, and never the program for one target.

## Further reading

- [Concepts](concepts.md): the resources and how they fit
- [Resources](resources.md): every field of every kind
- [Coordinate procedure runs](reference/procedure-runs.md): how the coordinator runs a procedure's steps
