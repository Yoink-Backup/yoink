<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# ClusterRecoveryService

## Overview

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `ClusterRecoveryService`
- Plural: `clusterrecoveryservices`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

| Field | Type | Description |
| --- | --- | --- |
| `spec.credentials` | list of string | Credentials generated at random per Restore, referenced as $(credentials.&lt;name&gt;). |
| `spec.dataPath` | string | The absolute mount path of the request-scoped volume. Required. |
| `spec.env` | map of string | The service's environment; a value may reference $(credentials.&lt;name&gt;). |
| `spec.outputs` | map of object | What the profile's bindings take from the service: a value, the scalar $(target.&lt;binding&gt;), or a binding, the keys a step receives through its ClusterBindingFormat. Either may reference $(service.host) and $(credentials.&lt;name&gt;). |
| `spec.outputs.*.binding` | map of string |  |
| `spec.outputs.*.value` | string |  |
| `spec.port` | integer | The port the service listens on and its Service exposes. Required. |
| `spec.readiness` | object | Required. |
| `spec.readiness.exec` | list of string | The command, run in the service's container, that succeeds once it serves. Required. |
| `spec.readiness.timeout` | string | How long the service may take to become ready. Required. |
| `spec.resources` | object | The container's size, as the coordinator runs it in the DataSet's namespace: limits of cpu and memory, both required, and optional requests within them. Without it, the coordinator's defaults apply. |
| `spec.resources.limits` | object | Required. |
| `spec.resources.limits.cpu` | string | Required. |
| `spec.resources.limits.memory` | string | Required. |
| `spec.resources.requests` | object |  |
| `spec.resources.requests.cpu` | string |  |
| `spec.resources.requests.memory` | string |  |
| `spec.runtimeRef` | object | The runtime whose pinned image the service runs, with the image's own entrypoint. Required. |
| `spec.runtimeRef.kind` | string | Required. One of `ClusterBackupRuntime`. |
| `spec.runtimeRef.name` | string | Required. |
| `spec.storage` | string | The size of the service's request-scoped volume, such as 120Gi; without it, the coordinator's run volume size applies. |
| `spec.writablePaths` | list of string | Directories besides dataPath that the server writes, such as its socket directory and temporary files: each is an empty directory of its own, and the rest of the server's file system is read-only. |
