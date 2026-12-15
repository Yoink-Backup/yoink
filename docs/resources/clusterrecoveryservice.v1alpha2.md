<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# ClusterRecoveryService

## Overview

A service a restore's target runs, such as a database server, that every namespace's target profiles may name: its runtime, port, data volume, readiness check, generated credentials and the outputs the profile's bindings take from it. A RecoveryService is the same for one namespace.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `ClusterRecoveryService`
- Plural: `clusterrecoveryservices`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

The service: its runtime and arguments, port, data volume, readiness check, files, further containers, generated credentials and certificates, and the outputs the profile's bindings take from it.

| Field | Type | Description |
| --- | --- | --- |
| `spec.args` | list of string | The arguments of the runtime image's own entrypoint, the server's command line. |
| `spec.certificates` | list of string | Certificates generated per Restore: for each name an ECDSA P-256 key and a self-signed certificate of the service's host, its own trust anchor, referenced as $(credentials.&lt;name&gt;.crt) and $(credentials.&lt;name&gt;.key). |
| `spec.containers` | list of object | Further containers of the service's Pod, each in its own runtime's image, such as the store an API server keeps its data in: they reach the server and one another on localhost alone, and they mount the data volume and the file directories as the server does. The Pod is ready when the server is. |
| `spec.containers[].args` | list of string | The arguments of the runtime image's own entrypoint. |
| `spec.containers[].env` | map of string | The container's environment; a value may reference $(credentials.&lt;name&gt;). |
| `spec.containers[].name` | string | The container's name; service is the server's own. Required. |
| `spec.containers[].resources` | object | The container's size: requests of cpu and memory and a limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply. |
| `spec.containers[].resources.limits` | object | The most memory, and optionally CPU, the container may use. Required. |
| `spec.containers[].resources.limits.cpu` | string | The CPU the container may use, a positive quantity such as 500m or 2, at least its request. Without it, the container uses whatever CPU its node has free beyond its request. |
| `spec.containers[].resources.limits.memory` | string | The memory the container may use, a positive quantity such as 512Mi, at least its request. Required. |
| `spec.containers[].resources.requests` | object | What the container requests: the scheduler places it where this much CPU and memory is free. Required. |
| `spec.containers[].resources.requests.cpu` | string | The CPU the container requests, a positive quantity such as 100m. Required. |
| `spec.containers[].resources.requests.memory` | string | The memory the container requests, a positive quantity such as 256Mi. Required. |
| `spec.containers[].runtimeRef` | object | The runtime whose pinned image the container runs, with the image's own entrypoint. Required. |
| `spec.containers[].runtimeRef.kind` | string | ClusterBackupRuntime, the one kind a ClusterRecoveryService runs. Required. One of `ClusterBackupRuntime`. |
| `spec.containers[].runtimeRef.name` | string | The runtime's name. Required. |
| `spec.containers[].writablePaths` | list of string | Directories besides dataPath that the container writes, each an empty directory of its own. |
| `spec.credentials` | list of string | Credentials generated at random per Restore, referenced as $(credentials.&lt;name&gt;). |
| `spec.dataPath` | string | The absolute mount path of the request-scoped volume. Required. |
| `spec.env` | map of string | The service's environment; a value may reference $(credentials.&lt;name&gt;). |
| `spec.files` | list of object | Directories of read-only files rendered from the service's generated credentials and certificates and its host, which the kubelet mounts into the Pod. The files of a ConfigMap, a Secret or the prepared secrets belong to one namespace, and only a RecoveryService of that namespace declares them. |
| `spec.files[].credentials` | object | Files made from the service's generated credentials: each item a file of path, its text a template that may reference $(credentials.&lt;name&gt;), a certificate's $(credentials.&lt;name&gt;.crt) and $(credentials.&lt;name&gt;.key), and $(service.host). Required. |
| `spec.files[].credentials.items` | map of string | Each file's name and its template. Required. |
| `spec.files[].path` | string | The absolute directory the files appear in. Required. |
| `spec.outputs` | map of object | What the profile's bindings take from the service: a value, the scalar $(target.&lt;binding&gt;), or a binding, the keys a step receives through its ClusterBindingFormat. Either may reference $(service.host) and $(credentials.&lt;name&gt;). |
| `spec.outputs.*.binding` | map of string | A binding output: each key a step receives and its value. |
| `spec.outputs.*.value` | string | A value output, the scalar $(target.&lt;binding&gt;). |
| `spec.port` | integer | The port the service listens on and its Service exposes. Required. |
| `spec.readiness` | object | How the coordinator knows the service serves. Required. |
| `spec.readiness.exec` | list of string | The command, run in the service's container, that succeeds once it serves. Required. |
| `spec.readiness.timeout` | string | How long the service may take to become ready. Required. |
| `spec.resources` | object | The container's size, as the coordinator runs it in the DataSet's namespace: requests of cpu and memory and a limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply. |
| `spec.resources.limits` | object | The most memory, and optionally CPU, the container may use. Required. |
| `spec.resources.limits.cpu` | string | The CPU the container may use, a positive quantity such as 500m or 2, at least its request. Without it, the container uses whatever CPU its node has free beyond its request. |
| `spec.resources.limits.memory` | string | The memory the container may use, a positive quantity such as 512Mi, at least its request. Required. |
| `spec.resources.requests` | object | What the container requests: the scheduler places it where this much CPU and memory is free. Required. |
| `spec.resources.requests.cpu` | string | The CPU the container requests, a positive quantity such as 100m. Required. |
| `spec.resources.requests.memory` | string | The memory the container requests, a positive quantity such as 256Mi. Required. |
| `spec.runtimeRef` | object | The runtime whose pinned image the service runs, with the image's own entrypoint. Required. |
| `spec.runtimeRef.kind` | string | ClusterBackupRuntime, the one kind a ClusterRecoveryService runs. Required. One of `ClusterBackupRuntime`. |
| `spec.runtimeRef.name` | string | The runtime's name. Required. |
| `spec.storage` | string | The size of the service's request-scoped volume, such as 120Gi; without it, the coordinator's run volume size applies. |
| `spec.writablePaths` | list of string | Directories besides dataPath that the server writes, such as its socket directory and temporary files: each is an empty directory of its own, and the rest of the server's file system is read-only. |
