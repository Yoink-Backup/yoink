# Hosting contract

The hosting contract is the list of what the environment Yoink! runs in, the **hosting**, must provide. Yoink! brings
the program, its components and the chart. It brings no object storage, no network plugin, no identity provider and
no key escrow. Platform admins consult this page to check a hosting before an installation, and each section names
the chart values that take what the hosting provides. The [security model](security-model.md) explains what each
requirement protects.

## Checklist

| Requirement | You provide | Chart value that takes it |
| --- | --- | --- |
| [Object storage](#object-storage) | Write-once object storage with a compliance lock and versions, behind an `https://` endpoint | `storageCatalog.sites[].endpoint`, `storageCatalog.sites[].driver` |
| [Buckets](#buckets) | One bucket per site and store class with the class's default lock, one log bucket, optionally one recovery bundle bucket per failure domain | `storageCatalog.sites[].stores`, `archive.bucket`, `recoveryBundle.stores` |
| [Sites and failure domains](#sites-and-failure-domains) | As many independent failure domains as the plans require | `storageCatalog.sites`, `storageCatalog.plans.<plan>.requiredIndependentDomains` |
| [Keys](#keys) | One narrow storage key per identity and site, the restore master and the archive seed, each as a Secret | `keys.*` |
| [Escrow](#escrow) | An age key per trust zone whose private half stays outside every cluster | `escrow.recipients` |
| [Subject kinds](#subject-kinds) | The kinds that hold data, with a procedure, a grant and a binding format for each | `enrollment.clusterSubjectReads`, `procedureCatalog` |
| [External points](#external-points), optional | Credentials, a network policy and a procedure for the points a provider makes | `externalPoints.namespace` |
| [Network isolation](#network-isolation) | A network plugin that enforces the isolation of restore targets | `networkPolicy.provider`, `networkPolicy.apiServer`, `networkPolicy.objectStorage`, `coordinator.isolationProbes` |
| [Certificates](#certificates) | cert-manager, installed before the chart | None |
| [Console sign-in](#console-sign-in) | A sign-in proxy that passes each person's Kubernetes token | `web.ingress`, `web.service.name`, `web.fleet` |
| [Monitoring](#monitoring) | Prometheus that scrapes the components and evaluates the alerts | `metrics.podMonitors`, `metrics.prometheusRules` |
| [Log shipping](#log-shipping) | Log shipping that leaves out the step and target containers | None |
| [Install order](#install-order) | A deployment tool that applies the chart's objects in the chart's order | `crds.install`, `crds.annotations` |

## Object storage

**You provide** write-once object storage that one of the drivers reaches, with a lock and versions enabled on its
buckets or containers:

| Driver | Backend | Lock | Versions |
| --- | --- | --- | --- |
| `s3` | S3-compatible storage | Object Lock in **compliance** mode, with a default retention per bucket | Bucket versioning |
| `azureBlob` | Azure Blob Storage | Version-level immutability with a **locked** default policy per container | Blob versioning |
| `gcs` | Google Cloud Storage | Object retention, enabled when the bucket is created | Object Versioning |

| Requirement | Detail |
| --- | --- |
| The five capabilities the platform asks of every driver | A compliance lock from each write, grants of one operation on one object, a create that fails when the object exists, a checksum the backend verifies on upload, and versions ([what each is for, per driver](reference/store-backends.md)) |
| An S3-compatible server that honours the conditional create and the checksum | Not every server does: [the S3-compatible backends](reference/store-backends.md#s3-compatible-backends) lists the backends with what each honours |
| The endpoint | A `BackupStore` endpoint is an `https://` base URL |

**Chart values:** each site's `endpoint` and `driver` under `storageCatalog.sites`.

!!! warning
    Not enough are a lock that a key can lift (S3's governance mode, an unlocked Azure policy, a retention other than
    compliance), a bucket without a default lock and a lock shorter than the retention. A key that can delete or
    shorten a lock defeats the boundary that no key in a cluster can delete a backup.

### Buckets

**You provide** one bucket (or container) per **site** and **store class**, each with the class's days as its default
lock.

![The buckets of the capture site and of a second site in another failure domain](figures/hosting-sites.svg)

| Bucket | Where | Class (chart default) | Lock | Holds |
| --- | --- | --- | --- | --- |
| Points | Each site of a plan's copies | `points` (`broker.pointsClass`) | At least the longest retention of the copies it holds, for example 30 days | Each point's manifest and catalog |
| Objects | Each site of a plan's copies | `objects` (`storageCatalog.objectsClass`) | At least the longest retention of those copies plus the reuse window of 30 days, for example 60 days | The chunks of every point's files |
| Records | The capture site and any record copy | `records` (`broker.recordsClass`) | As long as you keep restore evidence, for example 730 days | The restore tests' and restores' records |
| [Preservation classes](#preservation-classes), optional | A site of a plan's preservation class | your choice | Longer than the longest retention of the plan's copies | Preserved points and the objects they reference |
| Log bucket (`archive.bucket`) | One at the capture site | none | None | The step logs, which the archive API keeps there and removes itself |
| Recovery bundles (`recoveryBundle.stores`), optional | One per failure domain | none | At least the longest retention of the points, no lifecycle rule that expires current versions | The runtime images and the program that the points need to restore |

A store class is a name you choose; the reference names classes by their locks (`r30`, `r60`, `r730`).

**Chart values:** `storageCatalog.sites[].stores`. Two sites with the default classes look like this
(`deploy/charts/yoink/ci/example-values.yaml`):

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
    - name: site-b
      failureDomain: region-b
      region: region-b
      endpoint: https://s3.region-b.example.com
      writerBindingRef: yoink-copier
      stores:
        - {class: points, days: 30, bucket: yoink-points-site-b}
        - {class: objects, days: 60, bucket: yoink-objects-site-b}
        - {class: records, days: 730, bucket: yoink-records-site-b}
```

!!! note
    A point references an object stored up to 30 days before it instead of storing it again, so an object must outlive
    the point by that much. A tier's retention must not be longer than the locks of the stores its plan uses, and an
    objects store must lock 30 days longer than the retention of the copies at its site. The copier refuses a plan
    that breaks this and fails only the tiers that name it.

### Preservation classes

A plan may declare where a person preserves single recovery points beyond their retention
([preserve a recovery point](how-to/preserve-a-point.md)).

**You provide** per class a bucket of its own, with the class's days as its default lock, and whatever a restore of a
preserved point needs for at least that long:

| What a restore needs | Keep it as long as the longest preservation lasts |
| --- | --- |
| The escrowed private key, or the restore master of the cluster that captured the point | Also after you rotate either: a preserved point stays encrypted to the keys of its capture |
| The runtime images and the program that the point's restore and verify steps run with | In a [recovery bundle](how-to/keep-a-recovery-bundle.md) whose bucket locks as long, or in a registry that keeps the digests of the Backup's `status.runtimeImages` |
| The record of where the bucket is | With the hosting's other recovery inventory |

A preservation copies neither keys nor images.

## Sites and failure domains

A **site** is a failure domain: a region, a zone or another provider.

| You provide | Chart value | Detail |
| --- | --- | --- |
| Each site with its stores | `storageCatalog.sites`, rendered as one `BackupSite` per site | |
| As many failure domains as each plan requires | The plan's `requiredIndependentDomains` | How many failure domains must hold a complete copy. The reader's metrics show when fewer do |
| A copy outside the cluster's own region, if the backups must survive that region's loss | A copy of the plan whose `siteRef` names a site there | |

## Keys

**You provide** every identity with its own key per site, as narrow as your storage allows
([the actions each needs](reference/storage-permissions.md)):

| Identity | Needs | Must not |
| --- | --- | --- |
| Broker (writer) | Put objects in the capture site's repositories | Delete objects or change locks, reach another site |
| Broker (test reader), only for restore tests of the copies at another site | List and read the points and objects repositories of that site | Write |
| Copier | Read the sources of its copies, put objects at the copies' sites; on preservation buckets also read objects and their locks | Delete objects or change locks |
| Reader | List, read and HEAD objects and their locks, on preservation buckets too | Write |
| Archive API catalog identity | List and read the repositories | Read the log bucket |
| Archive API log identity | Read and write the log bucket | Read a repository |
| Restore identity | Read the repositories, from anywhere | Hold a standing key: the hosting issues it short-lived when a person needs it |

**Chart values:** each key is a Secret of the chart's namespace, named in the chart's `keys` values. How the Secrets
get there is the hosting's choice: an external secrets operator, a sealed secret or a provisioning tool.

| Value | Default Secret | Keys of the Secret |
| --- | --- | --- |
| `keys.writer` | `yoink-writer-key` | `<site>_access_key` and `<site>_secret_key`, for the capture site only |
| `keys.copier`, `keys.reader`, `keys.catalog` | `yoink-copier-key`, `yoink-reader-key`, `yoink-catalog-key` | `<site>_access_key` and `<site>_secret_key` for each site the identity reaches, by the site's name |
| `keys.testReader` | None; set it together with `broker.testSites` | `<site>_access_key` and `<site>_secret_key` for each site of `broker.testSites`, an identity of its own and not the writer's |
| `keys.master` | `yoink-restore-master` | `master`, the restore master, at least 32 bytes |
| `keys.archiveSeed` | `yoink-archive-seed` | `seed`, the seed of the archive API's identity |
| `keys.archive` | `yoink-archive-key` | The log bucket's key as the capture site's driver needs it: `access_key` and `secret_key`, or an Azure identity's `tenant_id`, `client_id` and `client_secret` |

The chart mounts a site key Secret as one directory per site holding `access_key` and `secret_key`. The components
read the keys at every use, so a rotated key needs no restart.

## Escrow

Every point is encrypted to the escrow key of its trust zone.

| You provide | Where it goes |
| --- | --- |
| An age key per trust zone | Its public half, the recipient, in `escrow.recipients` |
| A place for the private half outside every cluster, reachable when the clusters are down | The organisation's password manager, a hardware token or a vault. The chart never takes it |
| The restore master secret, from which the broker derives the namespaces' keys that the cluster's restores and restore tests decrypt with | The cluster's secret store, and the Secret of `keys.master` |

A disaster restore needs only the escrow key, a short-lived reading key for the buckets and the `yoink` binary.

## Subject kinds

The **subject kinds** are the Kubernetes kinds whose objects hold data Yoink! protects: a database operator's cluster
resource, a bucket claim, a volume claim. The program knows none of them: the enrollment policies and procedures name
them, every kind alike. For each kind:

| You provide | Where |
| --- | --- |
| Exactly the verbs on the kind that the components declare, and nothing on other kinds | `internal/permissions/declared`, the `subjects` of each role |
| The kinds the enrollment and restore admission list cluster-wide | The chart's `enrollment.clusterSubjectReads` |
| A procedure that backs the kind up and restores it, yours or a shipped one | `procedureCatalog` ([Procedures](procedures.md)) |
| A grant that says which Secret holds its credential, and a binding format | `procedureCatalog.sharedGrants` and `procedureCatalog.sharedBindingFormats` ([Procedures](procedures.md#what-a-procedure-declares)) |

## External points

This requirement applies only to a hosting that has Yoink! observe the points someone else makes of its stores, such
as a provider's snapshots.

**Chart value:** `externalPoints.namespace`. The chart creates that namespace and the account `yoink-list` in it, and
the coordinator runs each ExternalPointPolicy's list Job there ([reference](reference/external-points.md)).

| You provide | What it is |
| --- | --- |
| The credential | A Secret in that namespace per policy (`spec.credentials.secretRef`), whose keys are the environment variables the provider's tool reads. A read-only key is enough for listing. No data namespace holds it |
| The network policy | Let the namespace's Pods reach the provider's API and nothing else. They need neither the cluster's API server nor any store |
| The restore credential, to restore and test the points | A second Secret in that namespace per policy (`spec.credentials.restoreSecretRef`), for the restore, release and close steps. Without it the points are observed only |
| The copies' way out of public reach | In the procedure, a `close` action if a restore beside the store should keep a copy whose restore failed half-way, and `externalPoints.copies` if the provider's listing shows copies: only then does Yoink! find a copy whose restore steps ended without reporting it. The alert `YoinkExternalCopyPublicTooLong` reports such a copy ([reference](reference/external-points.md#copies-that-are-not-dealt-with)) |
| The verify steps' network path | The verify Job runs in the same namespace and reads the copy over its private endpoint. Allow the private network the restore steps attach the copy to, and nothing of your live stores |
| The store's credential for verify | A ClusterBackupGrant and a ClusterBindingFormat that the procedure's `externalPoints.verifyBinding` names. The coordinator copies the granted keys into the namespace for the verify Job alone |
| The roles | The coordinator's and the enrollment's roles gain the requests the listing makes (`internal/permissions/declared`); the enrollment reads the stores a policy selects whole, for the resource each names. For restores the coordinator and the restore admission also `get` the policies |

!!! warning
    The restore credential can create and delete what the provider holds, so the hosting mints it short-lived: for
    each run or every few hours, with an expiry at its issuer, such as by a secret generator of a secrets operator.
    Yoink! refuses to restore with a Secret that has not changed for longer than `restoreMaxAge` (2h unless set); the
    policy's condition `RestoreCredentialFresh` and `yoink_external_restore_credential_age_seconds` say so.

## Network isolation

A restore test restores into a throwaway target: the Pods of the procedure's recovery services, such as an empty
PostgreSQL server. The target runs restored data, credentials included, so it must reach nothing for as long as it
exists. Restores into a store your app uses (`beside`, `into`, `recover`) are not isolated.
The [security model](security-model.md#restore-targets) has the detail.

You need a network plugin that enforces one of these, set with `networkPolicy.provider`:

| Provider | Kind | Notes |
| --- | --- | --- |
| `admin` (default) | `AdminNetworkPolicy` (`policy.networking.k8s.io/v1alpha1`) | Cluster-wide deny rules that namespace policies cannot override. Needs the CRDs and a plugin that enforces them |
| `cilium` | `CiliumClusterwideNetworkPolicy` | For clusters running Cilium |
| `kubernetes` | `NetworkPolicy` in each namespace | Holds only while no other policy of the namespace selects the target Pods: allow rules add up. Use it where the namespaces' policies are yours |
| `none` | None | The chart installs no policy; something of yours must isolate the targets |

The isolation cannot be turned off: whatever the provider, every target proves from inside that it reaches nothing
before any data is restored, and a restore test whose target reaches anything fails as `TargetNotIsolated`. Tell the
chart what to prove and what to block:

```yaml
coordinator:
  isolationProbes: [object-storage=s3.region-a.example.com:443]   # <name>=<host>:<port>: what a target must not reach
networkPolicy:
  apiServer: {cidrs: [10.96.0.1/32], port: 443}                   # admin and kubernetes know no host names,
  objectStorage: {cidrs: [192.0.2.0/24]}                          # so they take these addresses as CIDRs
```

Name your object storage and your cloud API among the probes.

## Certificates

The archive API (`yoink api`) is an aggregated API server behind an `APIService`, and restore admission is a validating
webhook. Both need a serving certificate whose CA the API server trusts.

| You provide | Chart value | What the chart does with it |
| --- | --- | --- |
| cert-manager with its CA injector, installed before the chart | None | The chart has cert-manager issue the certificates from a CA in the chart's namespace, and cert-manager's CA injector writes that CA into the APIService and the webhook configurations |

## Console sign-in

The console (`yoink web`) holds no identity of its own: it makes every request with the person's Kubernetes token.
Without a sign-in proxy the console answers every request with 401.

| You provide | Chart value |
| --- | --- |
| A sign-in proxy in front of the console | `web.ingress` with your ingress's annotations, or your own route to the Service `web.service.name` |
| The person's token for the Kubernetes API, which the proxy passes as `Authorization: Bearer <token>` | None |
| For a fleet console, API servers of every cluster that accept those tokens | `web.fleet` |

## Monitoring

The components serve Prometheus metrics. Both kinds of the chart's monitoring objects are off by default.

| You provide | Chart value | Renders |
| --- | --- | --- |
| The Prometheus Operator's CRDs, or your own scrape configuration of the Pods | `metrics.podMonitors` | Prometheus Operator `PodMonitor`s |
| The Prometheus Operator's CRDs, or your own way to load the rules of `templates/alerts.yaml` | `metrics.prometheusRules` | The platform's alerts as `PrometheusRule`s ([what they mean](reference/alerts.md)) |

The two values work only where the Prometheus Operator's CRDs are installed. Without the alerts, a failed or missing
restore test, a copy that does not arrive and a store whose lock is wrong go unnoticed.

## Log shipping

| You provide | Chart value | Why |
| --- | --- | --- |
| Log shipping that leaves out the step and target containers | None | Their output may quote data ([security model](security-model.md#logs)) |

## Install order

The chart orders its objects for Argo CD with `argocd.argoproj.io/sync-wave` annotations. A tool without sync waves
must apply the objects in the same order, lowest wave first.

| Wave | Objects |
| --- | --- |
| -6 | The platform's namespaces |
| -3 | The cert-manager `Issuer`s and `Certificate`s of the restore admission and the archive API |
| -2 | The restore admission's webhook configurations, and the `ValidatingAdmissionPolicy` objects and bindings that guard the coordinator's identities and the restore API |
| -1 | The CRDs, by the default of `crds.annotations` |
| 0 | Every other object, among them the admission policies for run requests and run stops |

With `crds.install: false` the chart renders no CRDs, and you apply the build's `crds.yaml` before the release
([Install Yoink!](how-to/install.md)).

## Further reading

- [Quickstart](quickstart.md): a hosting of all of this on one kind cluster.
- [Security model](security-model.md): what each requirement protects.
- [Install Yoink!](how-to/install.md): the installation once the hosting meets the contract.
- [Restore without the cluster](how-to/restore-without-the-cluster.md): the offline restore.
