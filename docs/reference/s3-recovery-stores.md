# Generic S3 recovery stores

## Overview

This page is the reference of the inputs the offline commands take in a disaster recovery beyond plain buckets: the
signed site inventory, store profiles, point and set attestations, and the inputs of the plans and audits built on
them. It lists each input's format and what the command that reads it checks. It is for the person who issues these
inputs or prepares a recovery with them. [Offline status and restore](offline-restore.md) describes the plain restore.

| Command | Purpose | Signed input (DSSE payload type) | Guide |
| --- | --- | --- | --- |
| `--offline status`, `--offline restore` | Find and restore points at the sites of an inventory | `application/vnd.yoink.recovery-inventory.v1+json` | [Restore without the cluster](../how-to/restore-without-the-cluster.md) |
| `--offline restore --point` | Restore one exact, attested point | `application/vnd.yoink.repository-point.v1+json` | [Recover an attested point](../how-to/recover-an-attested-point.md) |
| `--offline restore-set` | Restore coordinated points together | `application/vnd.yoink.repository-point-set.v1+json` | [Restore a coordinated set](../how-to/restore-a-coordinated-set.md) |
| `--offline plan-retention` | Preview a tier's retention windows | None: operator-supplied files | [Preview retention windows](../how-to/preview-retention-windows.md) |
| `--offline plan-drill` | Plan a scheduled restore test | `application/vnd.yoink.drill-history.v1+json` | [Plan a restore test](../how-to/plan-a-restore-test.md) |
| `--offline audit-versions` | Audit retained object versions | `application/vnd.yoink.version-lock-audit.v1+json` | [Audit retained versions](../how-to/audit-retained-versions.md) |
| `--offline archive-recall` | Temporary access to archived versions | `application/vnd.yoink.archive-recall.v1+json` | [Recall archived versions](../how-to/recall-archived-versions.md) |

Every signed input is a DSSE v1 envelope with an Ed25519 signature, checked against the public keys (PEM) that the
command's key flag names.

## The signed site inventory

`--inventory <file> --inventory-key <PEM>` names the inventory. `status`, `restore`, `restore-set` and `fetch-bundle`
accept it in place of buckets and profiles; `audit-versions` and `archive-recall` require it. Its payload:

| Field | Value |
| --- | --- |
| `version` | 1 |
| `issuedAt` | An RFC 3339 time |
| `sites` | A nonempty array of at most 128 entries. Each entry has a unique `id`, a `state` of `active` or `retired`, and a `store` object in the [profile format](#store-profiles) |

- The program searches the sites of both states.
- The program authenticates and validates the complete inventory before it loads credentials or contacts any site.
- A signature on an inventory authorizes site discovery only. The store credentials and decryption identities travel
  separately.
- The program reports the signed issuance time, the number of sites and the payload's SHA-256.

**The digest pin.** `--inventory-digest sha256:<hex>` rejects an inventory whose payload has another SHA-256, such as
an older signed inventory that omits a site. The digest covers the decoded DSSE payload bytes and stays valid when the
same payload is re-signed. Freshness depends on an independent record of the digest that is kept current.

## Store profiles

`--store <file>` names a trusted local store profile, a JSON file of at most 16 KiB. `--bucket` arguments may stand
beside store profiles.

```json
{"version":1,"endpoint":"https://s3.example","region":"west-1","bucket":"recovery-data","addressing":"path","credentialProfile":"REMOTE"}
```

| Field | Selects |
| --- | --- |
| `version` | 1 |
| `endpoint` | An HTTPS origin |
| `region` | The SigV4 signing region |
| `bucket` | The bucket |
| `addressing` | `path` or `virtualHosted`, for an `s3` store |
| `credentialProfile` | The profile of the store's key in the environment of the person who restores: here `YOINK_STORE_REMOTE_ACCESS_KEY` and `YOINK_STORE_REMOTE_SECRET_KEY`, a two-part S3 access key |
| `driver` | For another backend: `azureBlob` or `gcs`, without `addressing`, with that driver's key ([keys](offline-restore.md#keys)) |
| `accountKey` | `true` for an `azureBlob` store that is read with its storage account's key |
| `objectBucket` | The objects repository beside `bucket`, on the same endpoint and with the same credentials ([the objects repository](offline-restore.md#the-objects-repository)) |

- Each site can use independent credentials.
- The program follows no redirect from a profile's site.
- A private certificate authority is trusted through the workstation's trust store.
- With an unavailable site, `restore` requires an explicit cluster and reports partial coverage.
- A profile determines where the program sends signed requests.

## Point attestations

`restore --point <file> --point-key <PEM>` recovers an exact historical repository manifest and its encrypted parts
from an independently held point attestation, even when the current object versions disappeared. The attestation's
payload:

| Field | Value |
| --- | --- |
| `version` | 1 |
| `cluster`, `namespace`, `name` | The repository DataSet's identity |
| `run` | The exact repository run |
| `manifestSize` | Bytes |
| `manifestSHA256` | Standard padded base64 |

The restore works in this order:

1. It checks the signature and the requested identity before it obtains credentials. An explicit `--run` or
   `--cluster` must agree with the attestation. `--at` is refused.
2. It searches every configured site's retained versions for the signed manifest.
3. It checks the encrypted parts by length and checksum. Different sites can supply different parts.

!!! note
    The attestation proves the content identity of this repository backup. Cross-DataSet consistency, eligibility for a
    particular retention tier, and authorization to cut over a live target require separate evidence.

### The point ID

`--point-id sha256:<hex>` names the SHA-256 ID of the signed point or coordinated set of a named Restore. The program
authenticates the supplied envelope and compares the digest of its payload before it opens the recovery stores. It can
assemble that exact point from any available site in the trusted inventory. The option applies to `restore` and to
`restore-set`.

### An exported Restore

`restore` and `restore-set` take the point directly from a retained Kubernetes Restore:
`--restore-request <Restore.json> --history <history.json> --receipt <signed history> --history-key <PEM>`. The
request supplies its own point ID. The console's **Download recovery request** checks the caller's Kubernetes read
permission on that exact Restore, and the download includes the Restore's source binding.

- The program checks the history receipt for the original cluster, namespace, DataSet name and UID.
- The signed history must contain the requested digest, and the point authority must attest the corresponding bytes.
- An explicit source on the command line must agree.
- For a coordinated set, `restore-set` takes the same request and history options beside its expected members, set
  ID, consistency receipt and trust keys.

The export supplies recovery intent only. Store access and decryption still use the operator's independent
credentials. The two offline commands write recovered files to the chosen directory. Application startup and live
cutover have their own authorization and execution paths.

### One site's copy

`--data-site <inventory site ID>` goes with a signed point or signed set and a signed recovery inventory.

- The program opens only the named site's credential profile.
- All manifests, encrypted payloads and referenced bucket parts must be readable there. A missing dependency fails the
  check even when a peer could supply it.
- Without the option a recovery searches all inventory sites.

## Set attestations

`restore-set` recovers coordinated repository points together. An independently trusted consistency authority vouches
for a compatible application cut. The signed JSON:

| Field | Value |
| --- | --- |
| `version` | 1 |
| `id` | The set's ID |
| `evidenceSHA256` | The literal coordinator receipt's SHA-256, prefixed with `sha256:` |
| `members` | An array of at most 128 repository-point payloads in recovery order |

| Flag | Value |
| --- | --- |
| `--set <file>`, `--set-key <PEM>` | The signed set envelope and the consistency authority's public key |
| `--set-id <id>` | The expected set ID |
| `--evidence <file>` | The coordinator receipt, a nonempty file of at most 16 MiB |
| `--member <cluster>/<namespace>/<name>` (repeatable) | Every expected member |
| `--identity <file>` (repeatable) | An escrow identity file for each required escrow scope; without it the program asks for one shared identity |
| `--to <dir>` | An existing private parent on encrypted recovery storage |

The command works in this order:

1. It matches the receipt bytes, the exact set ID and the complete requested membership before it reads stores.
2. It verifies and retrieves every member on private scratch beneath the named encrypted output parent.
3. On success it prints the new `ready` directory, with a member list (`members.json`) and numbered directories
   (`001`, `002` and so on) in signed order.

A failed restore removes the scratch it created. An interrupted process can leave a private `partial` directory, which
is ineligible for use. Publishing a set of files is distinct from applying an application's restore procedure and
verifying its target.

## Retention previews

`plan-retention` makes an offline policy calculation of a tier's retention windows from operator-supplied inputs.

```text
yoink --offline plan-retention <namespace>/<data set> --cluster <cluster> --dataset-uid <uid> --cutoff <RFC3339>
      --tier <tier> --catalog <Kubernetes List.json> --journal <sealed-points.json>
```

**The catalog** is a Kubernetes JSON List that holds the cluster-scoped BackupTier, its BackupPlan and its
RetentionStrategy. The command resolves the tier's two references and maps each selected copy to its site and store
class.

**The journal** is for one DataSet. Each row carries the immutable point or set digest, its seal time, all member
consistency cuts and the earliest applicable disposal ceiling when one exists. A complete journal holds every seal
through the cutoff, including points that subsequently disappeared from storage.

```json
{
  "version": 1,
  "dataSet": {"cluster": "staging", "namespace": "shop", "name": "orders"},
  "dataSetUID": "original-uid",
  "points": [{
    "id": "sha256:0000000000000000000000000000000000000000000000000000000000000001",
    "sourceCuts": ["2026-11-01T00:00:00Z"],
    "sealedAt": "2026-11-01T06:00:00Z",
    "disposeBy": "2026-12-01T00:00:00Z"
  }]
}
```

How the calendar/v1 engine counts:

- It picks the earliest seal in each UTC day, ISO week, month or year, with the digest breaking ties.
- Recovery duration starts at the earliest member cut.
- Overlapping windows on one named copy use the longest duration.
- Hours and days are elapsed UTC time. A year advances the UTC calendar year, so February 29 rolls to March 1 in a
  non-leap year.

The command reports a conflict with the ceiling, or a window that elapsed before sealing, in the JSON and exits with
1. The output identifies both input files by SHA-256.

!!! note
    The command authenticates neither input. An issuer must authenticate journal completeness and policy provenance,
    and a placement controller must verify each store's locks, replication lag and disposal bounds before writing.

## Restore test plans

`plan-drill` selects the points of a scheduled restore test from the signed expected placement history at the
scheduled cutoff. The planner runs without credentials or network access.

```text
yoink --offline plan-drill <namespace>/<data set> --cluster <cluster> --dataset-uid <uid> --cutoff <RFC3339>
      --receipt <signed.json> --history <json> --history-key <PEM> --select latest [--select oldest]
```

The receipt's version-1 JSON payload binds:

| Field | Value |
| --- | --- |
| `dataSet` | cluster, namespace, name |
| `dataSetUID` | The DataSet's UID |
| `cutoff`, `windowStart` | RFC 3339 times |
| `maxCaptureGap`, `restoreBudget` | Go duration syntax |
| `historySize` | The history's exact size in bytes |
| `historySHA256` | `sha256:<lowercase hex>` |

The separate history is a JSON array of at most 32 MiB. Each row has this shape:

```json
{"id":"sha256:<signed point or coordinated-set payload digest>","sourceTime":"2026-05-01T12:00:00Z",
 "copies":[{"site":"replica","class":"online","from":"2026-05-01T14:00:00Z","until":"2026-05-31T12:00:00Z"}]}
```

For each point and site the issuer supplies the effective window at this cutoff. The window accounts for every
dependency needed to recover there, including tools. `online` and `cold` are the allowed classes.

!!! warning
    A history issuer must derive the history from sealed points and their effective placement policies, including
    placements that have gone missing. Reconstructing it from the surviving objects would hide those losses.

What the planner does:

- It selects the oldest or latest expected online source time across sites, breaking ties by immutable payload digest.
- It emits a target for each selected point and applicable site. Identical selections share one target per site.
- Missing sites remain in the plan. Cold-only placements do not trigger a recall.
- The JSON includes gaps between expected online source times and the latest safe start for each selected site. On a
  gap or a missed start the planner still emits the plan and exits nonzero.

**A selected target.** The signed-point `restore` and the signed coordinated `restore-set` take a target's `pointID`
as `--selection-digest` and its `site` as `--data-site`. The program checks the pin before it requests store
credentials. The caller selects an eligible online site from the tier policy.

What the plan does not cover:

- The command plans work and provides no proof of a successful restore. A read of a selected target checks the
  selected site's point data.
- A scheduler must retain the original cutoff, output, inputs and failures, and separately record actual site access,
  native replay, application checks and cleanup.
- An application restore test also needs the approved execution kit, native restore, application verification and
  disposal evidence. Kit media supplied with `--kit-media` are separate from the data-site selection.

## Version audits

`audit-versions` checks the versions listed for a point at one site, for an independent party. It reads exact version
metadata, each version's legal hold and the version listing for the required keys.

```text
yoink --offline audit-versions --point-digest <sha256> --inventory <signed sites> --inventory-key <PEM> --data-site <id>
      --receipt <signed lock requirements> --audit-key <PEM> --objects <versions.json>
```

The receipt's version-1 payload:

| Field | Value |
| --- | --- |
| `pointDigest`, `site` | The point and the site |
| `bucketURL` | Absolute |
| `region` | The signing region |
| `recoverThrough` | The recovery deadline |
| `disposeBy` | Optional |
| `objectsSize`, `objectsSHA256` | Authenticate a detached array of exact `key` and `versionID` pairs |

A receipt covers one batch; versions whose deadlines differ go into separate batches. The issuer must account for
every data-bearing version, including dependencies shared with other points.

The audit needs an explicit OFF legal hold and a COMPLIANCE lock through the recovery deadline
([S3 version listing](https://docs.aws.amazon.com/AmazonS3/latest/API/API_ListObjectVersions.html),
[S3 version legal holds](https://docs.aws.amazon.com/AmazonS3/latest/API/API_GetObjectLegalHold.html)). It checks a
missing HEAD against the complete version listing.

| Observation | Result |
| --- | --- |
| A denial, a conflicting observation or unavailable metadata | The version stays unverified. An unavailable check identifies the failed lookup and its HTTP status when known |
| Missing data during its recovery window, a short lock, a lock extending beyond disposal, a legal hold, or presence at the disposal deadline | A finding and a nonzero exit |
| Absence first observed after the disposal deadline | A finding too, because the deletion time is unknown |

Each JSON line identifies the point, site, both input digests, object index and observation times from the clock of
the workstation.

!!! note
    A passing observation applies to its listed versions and observation time. It cannot establish catalog
    completeness, future provider sweep latency or physical erasure.

## Archive recalls

`archive-recall` reads a signed list of the exact object versions that a point or coordinated set needs at an
explicitly selected archive site of the `s3` driver, reports their state and, with `--request-days`, requests
temporary access. Ordinary restores and scheduled online restore tests do not request recall.

```text
yoink --offline archive-recall --point-digest <sha256> --inventory <signed sites> --inventory-key <PEM> --data-site <id>
      --receipt <signed recall policy> --recall-key <PEM> --objects <versions.json> [--request-days <days>]
```

| Invocation | What the command does |
| --- | --- |
| Without `--request-days` | It only checks the versions' state |
| With `--request-days <days>` | It requests temporary retrieval of versions reported as archived, through S3 RestoreObject ([protocol](https://docs.aws.amazon.com/AmazonS3/latest/API/API_RestoreObject.html)). A provider acknowledgement or an already-in-progress conflict results in `pending`. The command never requests permanent restoration |

A version counts as recalled when a later version-specific HEAD reports that the data are available. Partial failure
leaves any accepted recalls observable on retry.

The signed payload authorizes a version-1 batch:

| Field | Value |
| --- | --- |
| `pointDigest` | SHA-256 of the signed point or set payload |
| `site` | The inventory ID |
| `bucketURL` | The resolved HTTPS bucket URL with the configured addressing style |
| `region` | The signing region |
| `maxDays` | A positive temporary-access limit |
| `requestBefore` | An RFC 3339 request deadline |
| `objectsSize`, `objectsSHA256` | Authenticate the detached JSON file: an array of objects with `key` and `versionID`, up to 32 MiB per batch |

- A point needs every one of its batches. The batch and the site inventory must refer to the same store.
- The batch issuer must include retained dependencies such as shared payloads and tool layers.
- JSON lines identify the batch digest and zero-based index for each result.
- Any pending, archived, missing, denied, unreachable or unverified version yields a nonzero exit.

These records describe temporary availability. The signed-point restore verifies content after recall. Lock evidence
comes from the [version audit](#version-audits).
