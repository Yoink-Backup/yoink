# Hosting contract

## Overview

Yoink! brings the program, its components and the chart. It brings no object storage, no network plugin, no identity
provider and no key escrow: those are your platform's, the **hosting**'s. This page lists what the hosting must provide
and why, so that you can check a platform before you install. Each requirement names what fails without it.

## Object storage

You need write-once object storage that one of the drivers reaches, with these enabled on its buckets or containers:

| Driver | Backend | Lock | Versions |
| --- | --- | --- | --- |
| `s3` | S3-compatible storage | Object Lock in **compliance** mode, with a default retention per bucket | Bucket versioning |
| `azureBlob` | Azure Blob Storage | Version-level immutability with a **locked** default policy per container | Blob versioning |
| `gcs` | Google Cloud Storage | Object retention, enabled when the bucket is created | Object Versioning |

- The backend must offer the five capabilities the platform asks of every driver: a compliance lock from each write,
  grants of one operation on one object, a create that fails when the object exists, a checksum it verifies on
  upload, and versions ([what each is for, per driver](reference/store-backends.md)).
- Not every S3-compatible server honours the conditional create and the checksum; check yours against
  [the S3-compatible backends](reference/store-backends.md#s3-compatible-backends) before you place copies on it.
- A `BackupStore` endpoint must be an `https://` base URL.

!!! warning
    A lock that a key can lift is not enough: S3's governance mode, an unlocked Azure policy, a retention other than
    compliance, a bucket without a default lock or a lock shorter than the retention. A key that can delete or shorten a
    lock defeats the boundary that no key in a cluster can delete a backup.

### Buckets

Create one bucket (or container) per **site** and **store class**, and set each bucket's default lock to the class's
days.

![The buckets of the capture site and of a second site in another failure domain](figures/hosting-sites.svg)

| Bucket | Where | Class (chart default) | Lock | Holds |
| --- | --- | --- | --- | --- |
| Points | Each site of a plan's copies | `points` (`broker.pointsClass`) | At least the longest retention of the copies it holds, for example 30 days | Each point's manifest and catalog |
| Objects | Each site of a plan's copies | `objects` (`storageCatalog.objectsClass`) | At least the longest retention of those copies plus the reuse window of 30 days, for example 60 days | The chunks of every point's files |
| Records | The capture site and any record copy | `records` (`broker.recordsClass`) | As long as you keep restore evidence, for example 730 days | The restore tests' and restores' records |
| Log bucket (`archive.bucket`) | One at the capture site | none | None | The step logs, which the archive API keeps there and removes itself |
| Recovery bundles (`recoveryBundle.stores`), optional | One per failure domain | none | At least the longest retention of the points, no lifecycle rule that expires current versions | The runtime images and the program that the points need to restore |

A store class is a name you choose; the reference names classes by their locks (`r30`, `r60`, `r730`). In the chart's
values, two sites with the default classes look like this (`deploy/charts/yoink/ci/example-values.yaml`):

```yaml
storageCatalog:
  captureSite: site-a
  sites:
    - name: site-a
      failureDomain: region-a
      region: region-a
      endpoint: https://s3.region-a.example.com
      writerBindingRef: yoink-writer
      stores:
        - {class: points, days: 30, bucket: yoink-points-site-a}
        - {class: objects, days: 60, bucket: yoink-objects-site-a}
        - {class: records, days: 730, bucket: yoink-records-site-a}
    - name: site-b                      # alike in region-b, with its own three buckets
      writerBindingRef: yoink-copier
```

!!! note
    A point references an object stored up to 30 days before it instead of storing it again, so an object must outlive
    the point by that much. A tier's retention must not be longer than the locks of the stores its plan uses, and an
    objects store must lock 30 days longer than the retention of the copies at its site. The copier refuses a plan
    that breaks this and fails only the tiers that name it.

## Sites and failure domains

A **site** is a failure domain: a region, a zone or another provider. Declare each as a `BackupSite` with its stores.

- A plan's `requiredIndependentDomains` says how many failure domains must hold a complete copy. The reader alerts
  when fewer do.
- Put at least one copy outside the cluster's own region if you need to survive its loss.

## Keys

Give every identity its own key per site, as narrow as your storage allows
([the actions each needs](reference/storage-permissions.md)):

| Identity | Needs | Must not |
| --- | --- | --- |
| Broker (writer) | Put objects in the capture site's repositories | Delete objects or change locks |
| Copier | Read the sources of its copies, put objects at the copies' sites | Delete objects or change locks |
| Reader | List, read and HEAD objects and their locks | Write |
| Archive API catalog identity | List and read the repositories | Read the log bucket |
| Archive API log identity | Read and write the log bucket | Read a repository |
| Restore identity | Read the repositories, from anywhere | Hold a standing key: issue it short-lived when a person needs it |

Each key is a Secret of the chart's namespace, named in the chart's `keys` values. How the Secrets get there is yours:
an external secrets operator, a sealed secret or your provisioning tool.

| Value | Default Secret | Keys of the Secret |
| --- | --- | --- |
| `keys.writer` | `yoink-writer-key` | `<site>_access_key` and `<site>_secret_key`, for the capture site only |
| `keys.copier`, `keys.reader`, `keys.catalog` | `yoink-copier-key`, `yoink-reader-key`, `yoink-catalog-key` | `<site>_access_key` and `<site>_secret_key` for each site the identity reaches, by the site's name |
| `keys.master` | `yoink-restore-master` | `master`, the restore master, at least 32 bytes |
| `keys.archiveSeed` | `yoink-archive-seed` | `seed`, the seed of the archive API's identity |
| `keys.archive` | `yoink-archive-key` | The log bucket's key as the capture site's driver needs it: `access_key` and `secret_key`, or an Azure identity's `tenant_id`, `client_id` and `client_secret` |

The chart mounts a site key Secret as one directory per site holding `access_key` and `secret_key`. The components
read them at every use, so a rotated key needs no restart.

## Escrow

Every point is encrypted to the escrow key of its trust zone. Generate an age key per zone, give the chart only its
public half (the recipient, `escrow.recipients`), and keep the private half outside every cluster: in your
organisation's password manager, a hardware token or a vault you can reach when the clusters are down. A disaster
restore needs only that key, a short-lived reading key for the buckets and the `yoink` binary.

!!! note
    The cluster derives the namespaces' keys for restore tests from a restore master secret. Keep that secret in the
    cluster's secret store; it never decrypts a point for a person outside a restore test.

## Subject kinds

The **subject kinds** are the Kubernetes kinds whose objects hold data Yoink! protects: a database operator's cluster
resource, a bucket claim, a volume claim. The program knows none of them: your enrollment policies and procedures name
them, every kind alike. For each kind you provide:

| You provide | Where |
| --- | --- |
| Exactly the verbs on the kind that the components declare, and nothing on other kinds | `internal/permissions/declared`, the `subjects` of each role |
| The kinds the enrollment and the restore reviewer list cluster-wide | The chart's `enrollment.clusterSubjectReads` |
| A procedure that backs the kind up and restores it, yours or a shipped one | [Procedures](procedures.md) |
| A grant that says which Secret holds its credential, and a binding format | [Concepts](concepts.md) |

## External points

To observe the points someone else makes of your stores, such as a provider's snapshots, set the chart's
`externalPoints.namespace`. The chart creates that namespace and the account `yoink-list` in it, and the coordinator
runs each ExternalPointPolicy's list Job there ([reference](reference/external-points.md)). You provide:

| You provide | What it is |
| --- | --- |
| The credential | A Secret in that namespace per policy (`spec.credentials.secretRef`), whose keys are the environment variables the provider's tool reads. A read-only key is enough for listing. No data namespace holds it |
| The network policy | Let the namespace's Pods reach the provider's API and nothing else. They need neither the cluster's API server nor any store |
| The restore credential, to restore and test the points | A second Secret in that namespace per policy (`spec.credentials.restoreSecretRef`), for the restore, release and close steps. Without it the points are observed only |
| The copies' way out of public reach | In the procedure, a `close` action if a restore beside the store should keep a copy whose restore failed half-way, and `externalPoints.copies` if the provider's listing shows copies: only then does Yoink! find a copy whose restore steps ended without reporting it. Page on `YoinkExternalCopyPublicTooLong` ([reference](reference/external-points.md#copies-that-are-not-dealt-with)) |
| The verify steps' network path | The verify Job runs in the same namespace and reads the copy over its private endpoint. Allow the private network the restore steps attach the copy to, and nothing of your live stores |
| The store's credential for verify | A ClusterBackupGrant and a ClusterBindingFormat that the procedure's `externalPoints.verifyBinding` names. The coordinator copies the granted keys into the namespace for the verify Job alone |
| The roles | The coordinator's and the enrollment's roles gain the requests the listing makes (`internal/permissions/declared`); the enrollment reads the stores a policy selects whole, for the resource each names. For restores the coordinator and the restore admission also `get` the policies |

!!! warning
    The restore credential can create and delete what the provider holds, so mint it short-lived: for each run or
    every few hours, with an expiry at its issuer, such as by a secret generator of your secrets operator. Yoink!
    refuses to restore with a Secret that has not changed for longer than `restoreMaxAge` (2h unless set); the
    policy's condition `RestoreCredentialFresh` and `yoink_external_restore_credential_age_seconds` say so.

## Network isolation

A **restore target** is the throwaway copy a restore test restores into: the Pods of the procedure's
recovery services, such as an empty PostgreSQL server. It is not your app's store, and not the target cluster of a
[switchover](switchover.md).

| Question | Answer |
| --- | --- |
| Why isolate it? | A restore test starts real software on restored data, and that data holds whatever the app stored, its credentials included. A restored database that reached the network could send mail, call a payment API or write to the live systems as if it were production |
| What is cut off? | Everything: no DNS, no API server, no other workload, no egress. Only the restore's own step Pods reach the target, on its services' ports |
| For how long? | For the target's whole life, which is one restore test: it is created for the test and removed when the test ends |
| Which restores? | Restore tests only (mode `drill`): the scheduled ones, a person's, and the one a `recover` runs first. A restore `beside`, `into` or `recover` writes to a store your app is meant to reach, so nothing isolates that store |
| And a switchover? | Its data steps restore into the target cluster's own stores, in `fresh` and in `adopt` mode alike, so they are not isolated either. What keeps a fresh target's apps from writing early is a different mechanism, the [hold](switchover.md#hold-a-fresh-targets-writers) |
| Can I turn it off? | No. You can keep the chart from installing a policy (`networkPolicy.provider: none`), but every target still proves from inside that it reaches nothing, and a restore test whose target reaches anything fails as `TargetNotIsolated` |

You need a network plugin that enforces one of these, set with `networkPolicy.provider`:

| Provider | Kind | Notes |
| --- | --- | --- |
| `admin` (default) | `AdminNetworkPolicy` (`policy.networking.k8s.io/v1alpha1`) | Cluster-wide deny rules that namespace policies cannot override. Needs the CRDs and a plugin that enforces them |
| `cilium` | `CiliumClusterwideNetworkPolicy` | For clusters running Cilium |
| `kubernetes` | `NetworkPolicy` in each namespace | Works with any plugin that enforces NetworkPolicy |
| `none` | None | The chart installs no policy. The check below alone decides, and fails every restore test whose target reaches anything, so something of yours must isolate the targets |

!!! warning
    With `kubernetes`, a target's isolation holds only as long as no other policy in its namespace allows it more:
    NetworkPolicy allow rules add up, and a namespace policy that selects the target Pods widens what they reach. Use
    `admin` or `cilium` where the namespaces' own policies are not yours.

Whatever the provider, the program does not trust it: every target proves its isolation from inside before any data is
restored, and fails closed ([security model](security-model.md#restore-targets)). Tell the chart what to prove and
what to block:

```yaml
coordinator:
  isolationProbes: [object-storage=s3.region-a.example.com:443]   # <name>=<host>:<port>: what a target must not reach
networkPolicy:
  apiServer: {cidrs: [10.96.0.1/32], port: 443}                   # admin and kubernetes know no host names,
  objectStorage: {cidrs: [192.0.2.0/24]}                          # so they take these addresses as CIDRs
```

Name your object storage and your cloud API among the probes, for example.

## Certificates

The archive API (`yoink api`) is an aggregated API server behind an `APIService`, and restore admission is a validating
webhook. Both need a serving certificate whose CA the API server trusts. The chart issues them with cert-manager from a
CA of its own namespace, which cert-manager's CA injector writes into the APIService and the webhook configurations, so
install cert-manager first.

## Console sign-in

The web console (`web`) holds no identity of its own: every request acts with the person's Kubernetes token.

- Put your sign-in proxy in front of it: `web.ingress` with your ingress's annotations, or your own route to the
  Service `web.service.name`.
- Have the proxy pass the person's token for the Kubernetes API as `Authorization: Bearer <token>`.
- For a fleet console (`web.fleet`), every cluster's API server must accept those tokens.

Without the proxy the console answers every request with 401.

## Monitoring

The components serve Prometheus metrics. Both of the chart's monitoring objects are off by default:

| Value | Renders |
| --- | --- |
| `metrics.podMonitors` | Prometheus Operator `PodMonitor`s |
| `metrics.prometheusRules` | The platform's alerts as `PrometheusRule`s ([what they mean](operations.md#watch-runs)) |

Turn them on only where the Prometheus Operator's CRDs are installed; otherwise scrape the Pods and load the rules of
`templates/alerts.yaml` your own way. Without the alerts, a failed or missing restore test, a copy that does not
arrive and a store whose lock is wrong go unnoticed.

## Install order

The chart orders its objects for Argo CD with `argocd.argoproj.io/sync-wave` annotations. A tool without sync waves
must apply them in the same order:

1. The CRDs (`crds.annotations`) and the platform's namespaces. With `crds.install: false`, apply the build's
   `crds.yaml` before the release ([the custom resources](operations.md#the-custom-resources)).
2. The cert-manager issuers and certificates, and the admission policies.
3. The components.

## Further reading

- [Quickstart](quickstart.md): a hosting of all of this on one kind cluster.
- [Security model](security-model.md): what each requirement protects.
- [Reference](reference/restore-without-the-platform.md): the offline restore.
