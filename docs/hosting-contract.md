# Hosting contract

## Overview

Yoink! brings the program, its components and the chart. It brings no object storage, no network plugin, no identity
provider and no key escrow: those are your platform's, the **hosting**'s. This page lists what the hosting must provide
and why, so that you can check a platform before you install. Each requirement names what fails without it.

## Object storage

You need S3-compatible object storage with:

| Feature | Why |
| --- | --- |
| Versioning | Copies and objects are read by version; a lost current version stays readable as a retained one |
| Object lock in **compliance** mode, with a default retention per bucket | No key, not even an administrator's, can delete a backup before its retention ends. `BackupStore` refuses any other mode |
| `x-amz-checksum-sha256` and `If-None-Match: *` on PUT | Writers never overwrite and every part is checked on arrival |
| Presigned requests (SigV4) | The broker hands steps one-object grants instead of keys |
| HTTPS | A `BackupStore` endpoint must be an `https://` base URL |

Create one bucket per **site** and **retention class** (for example a 30-day and a 730-day class at each site), plus an
objects bucket per site for the objects that points reference (bucket data sets, object sets). Set each bucket's default
lock to the class's days. A tier's retention must not be longer than the locks of the stores its plan uses; the copier
refuses such a plan.

!!! warning
    Governance mode, a bucket without a default lock or a lock shorter than the retention is not enough: a key that can
    delete or shorten a lock defeats the boundary that no key in a cluster can delete a backup.

## Sites and failure domains

A **site** is a failure domain: a region, a zone or another provider. Declare each as a `BackupSite` with its stores.
A plan's `requiredIndependentDomains` says how many failure domains must hold a complete copy, and the reader alerts
when fewer do. Put at least one copy outside the cluster's own region if you need to survive its loss.

## Keys

Give every identity its own key per site, as narrow as your storage allows ([the S3 actions each needs](reference.md#storage-permissions)):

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

## Store kinds

The **store kinds** are the Kubernetes kinds whose objects hold data Yoink! protects: a PostgreSQL operator's cluster
resource, a bucket claim, a volume claim. You name them in the chart's values. The chart grants the components exactly
the verbs on those kinds that the components declare (`internal/permissions/declared`, the `subjects` of each role), and
nothing on other kinds. For each kind you also provide, or take from the shipped ones, a procedure that backs it up and
restores it, a grant that says which Secret holds its credential, and a binding format.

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
- [Reference](reference.md#restore-without-the-platform): the offline restore.
