<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# BackupStore

## Overview

One bucket of a site's object storage: the driver and endpoint that reach it, the compliance lock that every object gets from its write, and the disposal of what is older. A BackupSite maps a store class to it. The platform refuses a store weaker than a compliance lock with versioning.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `BackupStore`
- Plural: `backupstores`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

The bucket: the driver and endpoint that reach it, the keys that write, verify and restore it, the compliance lock every object gets and the disposal of what is older.

| Field | Type | Description |
| --- | --- | --- |
| `spec.access` | object | The bindings of the identities that write, verify and restore the store; the program reads each identity's keys from its key directory. Required. |
| `spec.access.restoreBindingRef` | string | The binding of the key that reads the store for a restore. Required. |
| `spec.access.verifierBindingRef` | string | The binding of the key that reads the store to verify it (the age reader's). Required. |
| `spec.access.writerBindingRef` | string | The binding of the key that writes the store (the broker's or the copier's). Required. |
| `spec.backend` | object | Which driver reaches the bucket and where. Required. |
| `spec.backend.addressing` | string | How the s3 driver addresses the bucket: by path or by host name. One of `path`, `virtualHosted`. |
| `spec.backend.credential` | string | The key the platform's identities hold for the store: a client identity scoped to the bucket (identity, the default: an Entra ID service principal or workload identity for azureBlob), or a key of the whole account (accountKey, azureBlob only), which controls every container and policy of the account and is the weaker option. One of `identity`, `accountKey`. |
| `spec.backend.driver` | string | The backend kind: s3 for S3-compatible object storage with Object Lock, azureBlob for Azure Blob Storage with version-level immutability, gcs for Google Cloud Storage with Object Retention Lock. Required. One of `s3`, `azureBlob`, `gcs`. |
| `spec.backend.endpoint` | string | HTTPS origin of the object storage: the S3 endpoint, the storage account's blob endpoint, or Google Cloud Storage's XML API endpoint. Bind and validate the endpoint when resolving the store. Required. |
| `spec.backend.provisionedBucketRef` | string | The bucket's (or Azure container's) name. Required. |
| `spec.backend.region` | string | The region the s3 driver signs requests for. |
| `spec.disposal` | object | Who disposes of objects once their lock has expired: the provider's lifecycle, never the platform. Required. |
| `spec.disposal.afterLockExpiry` | boolean | Objects are disposed of only after their lock has expired; always true. Required. One of `true`. |
| `spec.disposal.authority` | string | Who disposes of them: providerLifecycle, a lifecycle rule of the bucket. Required. One of `providerLifecycle`. |
| `spec.immutability` | object | The bucket's lock: versioning and a compliance-mode default retention, without legal holds. Required. |
| `spec.immutability.bucketDefault` | object | The bucket's default retention. Required. |
| `spec.immutability.bucketDefault.days` | integer | How many days each object stays locked from its write. Required. |
| `spec.immutability.legalHold` | string | OFF: no object is under a legal hold, which the age reader checks. Required. One of `OFF`. |
| `spec.immutability.mechanism` | string | The backend's lock of every new object for the bucket's days: S3 Object Lock's default retention, a container's locked default policy of Azure's version-level immutability, or Google Cloud Storage's object retention, which every write sets. Required. One of `s3ObjectLock`, `azureVersionImmutability`, `gcsObjectRetention`. |
| `spec.immutability.mode` | string | COMPLIANCE: no key, an administrator's included, may delete a locked object or shorten its lock. Required. One of `COMPLIANCE`. |
| `spec.immutability.verify` | string | EveryObjectVersion: the age reader checks the lock of every new object version. Required. One of `EveryObjectVersion`. |
| `spec.immutability.versioning` | string | Enabled: the bucket keeps every version of an object. Required. One of `Enabled`. |
