# Hosting contract

## Overview

Yoink! brings the program, its components and the chart. It brings no object storage, no network plugin, no identity
provider and no key escrow: those are your platform's, the **hosting**'s. This page lists what the hosting must provide
and why, so that you can check a platform before you install. Each requirement names what fails without it.

## Object storage

You need write-once object storage that one of the drivers reaches: `s3` (S3-compatible storage), `azureBlob` (Azure
Blob Storage) or `gcs` (Google Cloud Storage). Whichever it is, the backend must offer the five capabilities the
platform asks of every driver ([the capabilities of each driver](reference/store-backends.md)):

| Capability | Why |
| --- | --- |
| A compliance lock from each write | No key, not even an administrator's, can delete or shorten a backup before its retention ends |
| Grants of one operation on one object | The broker hands steps one-object grants instead of keys |
| A create that fails when the object exists, in a grant too | Writers never overwrite |
| A checksum the backend verifies on upload | Every part is checked on arrival |
| Versions | Copies and objects are read by version; a lost current version stays readable as a retained one |

A `BackupStore` endpoint must be an `https://` base URL. Each backend must have these enabled on its buckets or
containers:

| Driver | Lock | Versions |
| --- | --- | --- |
| `s3` | Object Lock in **compliance** mode, with a default retention per bucket | Bucket versioning |
| `azureBlob` | Version-level immutability with a **locked** default policy per container | Blob versioning |
| `gcs` | Object retention, enabled when the bucket is created | Object Versioning |

Not every S3-compatible server honours the conditional create and the checksum; check yours against
[the S3-compatible backends](reference/store-backends.md#s3-compatible-backends) before you place copies on it.

Create one bucket (or container) per **site** and **store class**, and set each bucket's default lock to the class's
days. A store class is a name you choose; the chart's defaults are `points`, `objects` and `records`
(`storageCatalog.objectsClass`, `broker.pointsClass`, `broker.recordsClass`), and the reference names classes by their
locks (`r30`, `r60`, `r730`):

| Bucket | Class (chart default) | Lock | Why |
| --- | --- | --- | --- |
| Points, per site of a plan's copies | `points` | At least the longest retention of the copies it holds, for example 30 days | Holds each point's manifest and catalog |
| Objects, per site of a plan's copies | `objects` | At least the longest retention of those copies plus the reuse window of 30 days, for example 60 days | Holds the chunks of every point's files. A point references an object stored up to 30 days before it instead of storing it again, so the object must outlive the point by that much |
| Records, at the capture site and any record copy | `records` | As long as you keep restore evidence, for example 730 days | Holds the restore tests' and restores' records |
| The log bucket (`archive.bucket`), one at the capture site | none | None | The archive API keeps the step logs there and removes them itself |
| Recovery bundles (`recoveryBundle.stores`), one per failure domain, optional | none | At least the longest retention of the points, no lifecycle rule that expires current versions | Keeps the runtime images and the program that the points need to restore |

A tier's retention must not be longer than the locks of the stores its plan uses, and an objects store must lock 30
days longer than the retention of the copies at its site; the copier refuses such a plan and fails only the tiers that
name it.

!!! warning
    A lock that a key can lift is not enough: S3's governance mode, an unlocked Azure policy, a retention other than
    compliance, a bucket without a default lock or a lock shorter than the retention. A key that can delete or shorten a
    lock defeats the boundary that no key in a cluster can delete a backup.

## Sites and failure domains

A **site** is a failure domain: a region, a zone or another provider. Declare each as a `BackupSite` with its stores.
A plan's `requiredIndependentDomains` says how many failure domains must hold a complete copy, and the reader alerts
when fewer do. Put at least one copy outside the cluster's own region if you need to survive its loss.

## Keys

Give every identity its own key per site, as narrow as your storage allows ([the actions each needs](reference/storage-permissions.md)):

| Identity | Needs | Must not |
| --- | --- | --- |
| Broker (writer) | Put objects in the capture site's repositories | Delete objects or change locks |
| Copier | Read the sources of its copies, put objects at the copies' sites | Delete objects or change locks |
| Reader | List, read and HEAD objects and their locks | Write |
| Archive API catalog identity | List and read the repositories | Read the log bucket |
| Archive API log identity | Read and write the log bucket | Read a repository |
| Restore identity | Read the repositories, from anywhere | Hold a standing key: issue it short-lived when a person needs it |

Each key is a Secret of the chart's namespace, named in the chart's `keys` values. A site key Secret holds
`<site>_access_key` and `<site>_secret_key` for each site it reaches, by the site's name (the writer's only the capture
site's); the chart mounts them as one directory per site holding `access_key` and `secret_key`, which the components
read at every use, so a rotated key needs no restart. The restore master (`master`, at least 32 bytes), the archive
API's identity seed (`seed`) and its log bucket key (`access_key`, `secret_key`, or an Azure identity's `tenant_id`,
`client_id`, `client_secret`, as the capture site's driver needs) are Secrets of their own. How the
Secrets get there is yours: an external secrets operator, a sealed secret or your provisioning tool.

## Subject kinds

The **subject kinds** are the Kubernetes kinds whose objects hold data Yoink! protects: a database operator's cluster
resource, a bucket claim, a volume claim. The program knows none of them: your enrollment policies and procedures name
them, every kind alike. You grant the components exactly the verbs on those kinds that the components declare
(`internal/permissions/declared`, the `subjects` of each role), and nothing on other kinds; the chart's
`enrollment.clusterSubjectReads` lists the kinds the enrollment and the restore reviewer list cluster-wide. For each kind
you also provide, or take from the shipped ones, a procedure that backs it up and restores it, a grant that says which
Secret holds its credential, and a binding format.

## External points

To observe the points someone else makes of your stores, such as a provider's snapshots, set the chart's
`externalPoints.namespace`. The chart creates that namespace and the account `yoink-list` in it, and the coordinator
runs each ExternalPointPolicy's list Job there. You provide:

- **The credential.** A Secret in that namespace per policy (`spec.credentials.secretRef`), whose keys are the
  environment variables the provider's tool reads. A read-only key is enough for listing. No data namespace holds it.
- **The network policy.** Let the namespace's Pods reach the provider's API and nothing else. They need neither the
  cluster's API server nor any store.
- **The restore credential**, to restore and test the points. A second Secret in that namespace per policy
  (`spec.credentials.restoreSecretRef`), for the restore, release and close steps. It can create and delete what the provider
  holds, so mint it short-lived: for each run or every few hours, with an expiry at its issuer, such as by a secret
  generator of your secrets operator. Yoink! refuses to restore with a Secret that has not changed for longer than
  `restoreMaxAge` (2h unless set), and the policy's condition `RestoreCredentialFresh` and
  `yoink_external_restore_credential_age_seconds` say so. Without it the points are observed only.
- **The copies' way out of public reach.** In the procedure, declare a `close` action if a restore beside the store
  should keep a copy whose restore failed half-way, and `externalPoints.copies` if the provider's listing shows
  copies: only then does Yoink! find a copy whose restore steps ended without reporting it. Page on
  `YoinkExternalCopyPublicTooLong` ([reference](reference/external-points.md#copies-that-are-not-dealt-with)).
- **The verify steps' network path.** The verify Job runs in the same namespace and reads the copy over its private
  endpoint. Your network policy for the namespace decides whether it reaches the copy: allow the private network the
  restore steps attach the copy to, and nothing of your live stores.
- **The store's credential for verify.** A ClusterBackupGrant and a ClusterBindingFormat that the procedure's
  `externalPoints.verifyBinding` names. The coordinator copies the granted keys into the namespace for the verify Job
  alone.
- **The roles.** The coordinator's and the enrollment's roles gain the requests the listing makes
  (`internal/permissions/declared`); the enrollment reads the stores a policy selects whole, for the resource each
  names. For restores the coordinator and the restore admission also `get` the policies.

## Network isolation

Restore targets run restored data, so they must reach nothing: no DNS, no API server, no other workload, no egress. You
need a network plugin that enforces one of these, set with `networkPolicy.provider`:

| Provider | Kind | Notes |
| --- | --- | --- |
| `admin` (default) | `AdminNetworkPolicy` (`policy.networking.k8s.io/v1alpha1`) | Cluster-wide deny rules that namespace policies cannot override. Needs the CRDs and a plugin that enforces them |
| `cilium` | `CiliumClusterwideNetworkPolicy` | For clusters running Cilium |
| `kubernetes` | `NetworkPolicy` in each namespace | Works with any plugin that enforces NetworkPolicy |

!!! warning
    With `kubernetes`, a target's isolation holds only as long as no other policy in its namespace allows it more:
    NetworkPolicy allow rules add up, and a namespace policy that selects the target Pods widens what they reach. Use
    `admin` or `cilium` where the namespaces' own policies are not yours.

Whatever the provider, the program does not trust it: every target proves its isolation from inside before any data is
restored, and fails closed ([security model](security-model.md#restore-targets)). Name the endpoints a target must not
reach with the chart's `coordinator.isolationProbes`, `<name>=<host>:<port>` each (for example your object storage and
your cloud API). The `admin` and `kubernetes` providers know no host names, so they also take the API server's and the
object storage's addresses as CIDRs (`networkPolicy.apiServer`, `networkPolicy.objectStorage`).

## Certificates

The archive API (`yoink api`) is an aggregated API server behind an `APIService`, and restore admission is a validating
webhook. Both need a serving certificate whose CA the API server trusts. The chart issues them with cert-manager from a CA
of its own namespace, which cert-manager's CA injector writes into the APIService and the webhook configurations, so
install cert-manager first.

## Console sign-in

The web console (`web`) holds no identity of its own: every request acts with the person's Kubernetes token. Put your
sign-in proxy in front of it (`web.ingress` with your ingress's annotations, or your own route to the Service
`web.service.name`) and have it pass the person's token for the Kubernetes API as `Authorization: Bearer <token>`.
For a fleet console (`web.fleet`), every cluster's API server must accept those tokens. Without the proxy the console
answers every request with 401.

## Monitoring

The components serve Prometheus metrics, and the chart renders Prometheus Operator `PodMonitor`s
(`metrics.podMonitors`) and the platform's alerts as `PrometheusRule`s (`metrics.prometheusRules`). Both are off by
default; turn them on only where the Prometheus Operator's CRDs are installed, and otherwise scrape the Pods and load
the rules of `templates/alerts.yaml` your own way. Without the alerts, a failed or missing restore test, a copy that
does not arrive and a store whose lock is wrong go unnoticed.

## Install order

The chart orders its objects for Argo CD with `argocd.argoproj.io/sync-wave` annotations: the CRDs (`crds.annotations`)
and the platform's namespaces first, then the cert-manager issuers and certificates and the admission policies, then
the components. The CRDs are objects of the release (`crds.install`), kept when it is uninstalled (`crds.keep`). A tool
without sync waves must apply the CRDs, then cert-manager's objects, before the components; with `crds.install: false`,
apply the build's `crds.yaml` before the release.

## Escrow

Every point is encrypted to the escrow key of its trust zone. Generate an age key per zone, give the chart only its
public half (the recipient), and keep the private half outside every cluster: in your organisation's password manager,
a hardware token or a vault you can reach when the clusters are down. A disaster restore needs only that key, a
short-lived reading key for the buckets and the `yoink` binary.

!!! note
    The cluster derives the namespaces' keys for restore tests from a restore master secret. Keep that secret in the
    cluster's secret store; it never decrypts a point for a person outside a restore test.

## Further reading

- [Quickstart](quickstart.md): a hosting of all of this on one kind cluster.
- [Security model](security-model.md): what each requirement protects.
- [Reference](reference/restore-without-the-platform.md): the offline restore.
