# Procedures

## Overview

A procedure declares how to back up, restore and restore-test one kind of store. This page explains what a procedure
declares, names the recipes this repository ships and outlines how to write a procedure for your own system. Read
[Concepts](concepts.md#how-a-backup-is-made) first.

No target is a second-class citizen: every procedure is data in custom resources, and the program knows no kind of
store. The [recipes](recipes.md) this repository ships are declarations written exactly like yours, and nothing of
Yoink! relies on them.

## What a procedure declares

| Part | Resource | Declares |
| --- | --- | --- |
| Steps | [BackupProcedure](resources/backupprocedure.v1alpha2.md), [ClusterBackupProcedure](resources/clusterbackupprocedure.v1alpha2.md) | The `capture`, `restore` and `verify` steps, optional `prepare` steps and extra actions, each a command in one runtime |
| Runtimes | [BackupRuntime](resources/backupruntime.v1alpha2.md), [ClusterBackupRuntime](resources/clusterbackupruntime.v1alpha2.md) | A container image pinned by digest, with the files a step needs declared inline |
| Credentials | [ClusterBackupGrant](resources/clusterbackupgrant.v1alpha2.md), [ClusterBindingFormat](resources/clusterbindingformat.v1alpha2.md) | Which Secret holds a subject's credential, which keys a step receives, and the variables and files they become |
| Restore targets | [RecoveryService](resources/recoveryservice.v1alpha2.md), [RecoveryTargetProfile](resources/recoverytargetprofile.v1alpha2.md) and their cluster-scoped kinds | What a restore runs against: the recovery services, each one isolated Pod |

A step runs in an upstream image, unchanged and pinned by digest: the image the store's own project publishes, such as
the PostgreSQL image, or an interpreter's image. Yoink! builds no image for any store. Whatever a step needs beyond
the upstream image, such as a script or a query, is a file the runtime declares.

## Recipes

The chart installs the [recipes](recipes.md#recipes-in-this-repository) by default: procedures for PostgreSQL, object
sets, cluster state and OpenTofu states, and the actions of the tools a [switchover](switchover.md) drives. Take a
recipe as a starting point: change it in your values, copy it or opt out of it.

## Write your own

The tutorial [Write a procedure](write-a-procedure.md) shows one piece by piece. In short:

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
it; never extend the program for one kind of store.

## Further reading

- [Concepts](concepts.md): the resources and how they fit
- [Resources](resources.md): every field of every kind
- [Coordinate procedure runs](reference/procedure-runs.md): how the coordinator runs a procedure's steps
