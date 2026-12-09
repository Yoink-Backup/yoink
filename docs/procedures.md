# Procedures

This page explains what a procedure is and why Yoink! keeps every procedure as data in custom resources instead of
code in the program. It is for platform admins who decide how a kind of store is backed up, and for anyone who wants
to know what the program does and does not know about a database or an object store.
[Concepts](concepts.md#how-a-backup-is-made) shows where a procedure sits in a backup.

## Why a procedure is data

A procedure declares how to back up, restore and restore-test one kind of store. No target is a second-class citizen:
every procedure is data in custom resources, and the program knows no kind of store. It has no PostgreSQL, no object
store and no search engine built in, and no special case for any of them.

Two things follow:

- **A shipped procedure and yours work exactly alike.** The [recipes](recipes.md) this repository ships are
  declarations written exactly like yours, and nothing of Yoink! relies on them. No kind of store is easier to back
  up, restore or restore-test because it is built in.
- **Yoink! builds no image for any store.** A step runs in an upstream image, unchanged and pinned by digest: the
  image the store's own project publishes, such as the PostgreSQL image, or an interpreter's image. Building an image
  for one kind of store would make that kind special, and keeping a custom image per store and version current is not
  sustainable. Whatever a step needs beyond the upstream image, such as a script or a query, is a file the runtime
  declares.

The same rule governs how the mechanism grows. When a procedure needs something the resources cannot express, the
resources are extended so that every procedure can use it; the program is never extended for one kind of store.

## What a procedure declares

| Part | Resource | Declares |
| --- | --- | --- |
| Steps | [BackupProcedure](resources/backupprocedure.v1alpha2.md), [ClusterBackupProcedure](resources/clusterbackupprocedure.v1alpha2.md) | The `capture`, `restore` and `verify` steps, optional `prepare` steps and optional extra actions on a point (`actions.extra.<name>`, run by a person's replay), each step a command in one runtime; whether a restore `beside` the live data is safe; and which failures its tool's error output reveals |
| Runtimes | [BackupRuntime](resources/backupruntime.v1alpha2.md), [ClusterBackupRuntime](resources/clusterbackupruntime.v1alpha2.md) | The image a step runs in: a container image pinned by digest, with the files a step needs declared inline (`files`) |
| Credentials | [ClusterBackupGrant](resources/clusterbackupgrant.v1alpha2.md), [ClusterBindingFormat](resources/clusterbindingformat.v1alpha2.md) | Per subject kind, which Secret of the namespace holds the credential and which keys a step receives; and the environment variables and files those keys become |
| Restore targets | [RecoveryService](resources/recoveryservice.v1alpha2.md), [RecoveryTargetProfile](resources/recoverytargetprofile.v1alpha2.md) and their cluster-scoped kinds | What a restore runs against: the recovery services, each one isolated Pod |

The division keeps each concern in one place. A step is only a command, so the same step runs in a cluster's Job and
in a replay on a workstation. A step never names a Secret: the grant and the binding format do, so a procedure
carries no credential. A restore test never touches the live store: it runs the `restore` and `verify` steps against
the target profile's recovery services, which reach nothing.

## Recipes

The chart installs the [recipes](recipes.md#recipes-in-this-repository) by default: procedures for PostgreSQL, object
sets, cluster state and OpenTofu states, and the actions of the tools a [switchover](switchover.md) drives. A recipe
is a starting point, not a part of the program: [Change a recipe](how-to/change-a-recipe.md) describes how to change
one in your values, copy it or opt out of it.

## Your own procedure

The tutorial [Write a procedure](write-a-procedure.md) builds one piece by piece, from the runtime to a test of each
step in its image.

## Further reading

- [Concepts](concepts.md): the resources and how they fit.
- [Resources](resources.md): every field of every kind.
- [Coordinate procedure runs](reference/procedure-runs.md): how the coordinator runs a procedure's steps.
