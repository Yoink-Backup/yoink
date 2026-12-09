# The CRDs

This page describes how the platform's CustomResourceDefinitions reach a cluster, what the coordinator checks of them
at its start, and how the API's versions change. Platform admins consult it when they install or upgrade Yoink!
([install](../how-to/install.md), [upgrade](../how-to/upgrade.md)). [Resources](../resources.md) describes the kinds
themselves.

## Where the CRDs come from

| Source | What it is |
| --- | --- |
| The chart | Installs and upgrades the CRDs with the release, while `crds.install` is on |
| `crds.yaml` | The CRDs of one build as plain manifests: the `crds-<version>` artifact of the build's publish run. It is applied with `kubectl apply --server-side -f crds.yaml` where `crds.install` is off |
| `yoink crds` | Prints the CRDs the build was generated with, one YAML document each |

## Chart values

| Value | Default | What it does |
| --- | --- | --- |
| `crds.install` | `true` | Makes the CRDs objects of the release. Off, the CRDs are applied another way, for example in a step before the chart |
| `crds.keep` | `true` | Keeps the CRDs, and so every object of their kinds, when the release is uninstalled ([uninstall](../how-to/uninstall.md)) |
| `crds.annotations` | `argocd.argoproj.io/sync-options: Prune=false`, `argocd.argoproj.io/sync-wave: "-1"` | Sets annotations on each CRD. The default ones make Argo CD apply the CRDs before the release's other objects and never prune them |

## What the coordinator checks at start

The coordinator needs the CRDs of its build before or together with the program. At start it compares the CRDs the
cluster serves with its build's:

| The coordinator finds | The coordinator |
| --- | --- |
| A kind or a served version it needs is missing | Refuses to start |
| A schema that differs, which is normal while a rollout is halfway | Logs a warning, records a `CRDSchemaDiffers` Event on the CRD and sets the metric `yoink_crd_schema_differs` |

A difference that outlasts the rollout means that the CRDs and the program are of different builds.

## Versions

The API is `v1alpha2`. A compatible change adds fields to it. An incompatible change becomes a new version that is
served beside the old one, with exactly one storage version, until the stored objects are migrated and the old
version is dropped.
