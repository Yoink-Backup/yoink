<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# ClusterBindingFormat

## Overview

How a procedure step receives a binding's granted credential: the environment variables each granted key becomes and where its files, token and volume appear. A procedure's binding names a format (configRef) beside its grant.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `ClusterBindingFormat`
- Plural: `clusterbindingformats`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

Where a step receives the granted credential: the environment variable of each granted key and the paths of its files, token and volume.

| Field | Type | Description |
| --- | --- | --- |
| `spec.description` | string | What the format gives a step, for people. |
| `spec.env` | map of string | Each environment variable of the step and the granted key it reads. |
| `spec.filePaths` | map of string | Where each granted file group appears; by default /bindings/&lt;binding&gt;.files/&lt;group&gt;. |
| `spec.tokenPath` | string | The directory of the granted token, the file token; by default /bindings/&lt;binding&gt;.token. |
| `spec.volumePath` | string | Where the frozen copy of the granted claim appears, read-only; by default /bindings/&lt;binding&gt;.volume. |
