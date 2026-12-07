<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# BackupStore

## Overview

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `BackupStore`
- Plural: `backupstores`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

| Field | Type | Description |
| --- | --- | --- |
| `spec.access` | object | Required. |
| `spec.access.restoreBindingRef` | string | Required. |
| `spec.access.verifierBindingRef` | string | Required. |
| `spec.access.writerBindingRef` | string | Required. |
| `spec.backend` | object | Required. |
| `spec.backend.addressing` | string | How the s3 driver addresses the bucket: by path or by host name. One of `path`, `virtualHosted`. |
| `spec.backend.credential` | string | The key the platform's identities hold for the store: a client identity scoped to the bucket (identity, the default: an Entra ID service principal or workload identity for azureBlob), or a key of the whole account (accountKey, azureBlob only), which controls every container and policy of the account and is the weaker option. One of `identity`, `accountKey`. |
| `spec.backend.driver` | string | The backend kind: s3 for S3-compatible object storage with Object Lock, azureBlob for Azure Blob Storage with version-level immutability, gcs for Google Cloud Storage with Object Retention Lock. Required. One of `s3`, `azureBlob`, `gcs`. |
| `spec.backend.endpoint` | string | HTTPS origin of the object storage: the S3 endpoint, the storage account's blob endpoint, or Google Cloud Storage's XML API endpoint. Bind and validate the endpoint when resolving the store. Required. |
| `spec.backend.provisionedBucketRef` | string | Required. |
| `spec.backend.region` | string | The region the s3 driver signs requests for. |
| `spec.disposal` | object | Required. |
| `spec.disposal.afterLockExpiry` | boolean | Required. One of `true`. |
| `spec.disposal.authority` | string | Required. One of `providerLifecycle`. |
| `spec.immutability` | object | Required. |
| `spec.immutability.bucketDefault` | object | Required. |
| `spec.immutability.bucketDefault.days` | integer | Required. |
| `spec.immutability.legalHold` | string | Required. One of `OFF`. |
| `spec.immutability.mechanism` | string | The backend's lock of every new object for the bucket's days: S3 Object Lock's default retention, a container's locked default policy of Azure's version-level immutability, or Google Cloud Storage's object retention, which every write sets. Required. One of `s3ObjectLock`, `azureVersionImmutability`, `gcsObjectRetention`. |
| `spec.immutability.mode` | string | Required. One of `COMPLIANCE`. |
| `spec.immutability.verify` | string | Required. One of `EveryObjectVersion`. |
| `spec.immutability.versioning` | string | Required. One of `Enabled`. |
