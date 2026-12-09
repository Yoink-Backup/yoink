# Generic S3 recovery stores

## Overview

This page is the reference of the signed inputs the offline commands take in a disaster recovery: the site inventory,
store profiles, point and set attestations, and the plans and audits built on them.
[Restore without the platform](restore-without-the-platform.md) shows the plain restore.

| Command | Purpose | Signed input (DSSE payload type) |
| --- | --- | --- |
| `--offline status`, `--offline restore` | Find and restore points at the sites of an inventory | `application/vnd.yoink.recovery-inventory.v1+json` |
| `--offline restore --point` | Restore one exact, attested point | `application/vnd.yoink.repository-point.v1+json` |
| `--offline restore-set` | Restore coordinated points together | `application/vnd.yoink.repository-point-set.v1+json` |
| `--offline plan-retention` | Preview a tier's retention windows | None: operator-supplied files |
| `--offline plan-drill` | Plan a scheduled restore test | `application/vnd.yoink.drill-history.v1+json` |
| `--offline audit-versions` | Audit retained object versions | `application/vnd.yoink.version-lock-audit.v1+json` |
| `--offline archive-recall` | Temporary access to archived versions | `application/vnd.yoink.archive-recall.v1+json` |

## The signed site inventory

Escrow a signed site inventory and keep the inventory signing public key in an independent recovery kit. Both status
and restore accept the same inventory:

```shell
yoink --offline status --inventory sites.dsse.json --inventory-key recovery-root.pem
yoink --offline restore shop/orders --inventory sites.dsse.json --inventory-key recovery-root.pem --cluster staging --run 20261126t120000z --to /recovery/orders
```

The inventory is a DSSE v1 envelope with an Ed25519 signature. Its payload:

| Field | Value |
| --- | --- |
| `version` | 1 |
| `issuedAt` | An RFC 3339 time |
| `sites` | A nonempty array. Each entry has a unique `id`, a `state` of `active` or `retired`, and a `store` object in the [profile format](#store-profiles) |

- Retain former locations while they can hold recovery points. The reader searches the sites of both states.
- The reader authenticates and validates the complete inventory before it loads credentials or contacts any site.
- Signing an inventory authorizes site discovery only. The store reader credentials and decryption identities travel
  separately.

**Pin the inventory.** The reader reports the signed issuance time and the payload's SHA-256. Record this digest with
the independently maintained recovery instructions when you approve a site inventory, and pass it during recovery as
`--inventory-digest sha256:<hex>` to reject an older signed inventory that omits a site. The digest covers the decoded
DSSE payload bytes and stays valid when the same payload is re-signed. Freshness depends on keeping the independent
record current.

## Store profiles

Pass a trusted local store profile with `--store /path/to/remote.json` to `--offline status` or `--offline restore`.
Supply a profile for each site that may hold the point. Existing provider bucket arguments may be used alongside store
profiles.

```json
{"version":1,"endpoint":"https://s3.example","region":"west-1","bucket":"recovery-data","addressing":"path","credentialProfile":"REMOTE"}
```

| Field | Selects |
| --- | --- |
| `endpoint` | An HTTPS origin |
| `region` | The SigV4 signing region |
| `bucket` | The bucket |
| `addressing` | `path` or `virtualHosted` |
| `credentialProfile` | The reader's credential profile: here `YOINK_STORE_REMOTE_ACCESS_KEY` and `YOINK_STORE_REMOTE_SECRET_KEY` in the recovery operator's environment, a two-part S3 access key |
| `driver` | For another backend: `azureBlob` or `gcs`, without `addressing`, with that driver's key ([keys](restore-without-the-platform.md#keys)) |

- Each site can use independent credentials.
- For a private CA, provision it in the workstation trust store.
- With an unavailable site, restore requires an explicit cluster and reports partial coverage.

!!! warning
    Distribute endpoint profiles through a trusted recovery channel: they determine where the program sends signed
    requests.

## Recover an attested repository point

An operator with an independently held point attestation can recover an exact historical repository manifest and its
encrypted parts, even when the current object versions disappeared. Supply the requested DataSet, the point
attestation, its independently trusted public key, the recovery locations and an encrypted output directory:

```console
yoink --offline restore shop/orders --point point.dsse.json --point-key capture-authority.pem --inventory sites.dsse.json --inventory-key placement-authority.pem --to /recovery
```

The attestation's payload:

| Field | Value |
| --- | --- |
| `version` | 1 |
| `cluster`, `namespace`, `name` | The repository DataSet's identity |
| `run` | The exact repository run |
| `manifestSize` | Bytes |
| `manifestSHA256` | Standard padded base64 |

The restore works in this order:

1. It checks the signature and the requested identity before it obtains credentials. An explicit `--run` or
   `--cluster` must agree with the attestation.
2. It searches every configured site's retained versions for the signed manifest.
3. It checks the encrypted parts by length and checksum. Different sites can supply different parts.

The recovery authority must attest the verified manifest at capture or import. Distribute its verification key
independently of the repositories.

!!! note
    The attestation proves the content identity of this repository backup. Cross-DataSet consistency, eligibility for a
    particular retention tier, and authorization to cut over a live target require separate evidence.

### Pin the point of a named Restore

When you recover a named Restore, add `--point-id` with the SHA-256 ID of its signed point or coordinated set. The
reader authenticates the supplied envelope and compares the digest of its payload before it opens the recovery stores.
It can assemble that exact point from any available site in the trusted inventory. The same option applies to
`--offline restore-set`.

### Recover from an exported Restore

Either offline command can take the point directly from a retained Kubernetes Restore. Choose **Download recovery
request** on its console record, or export it with kubectl while the API is available. The console checks your
Kubernetes read permission on that exact Restore, and the download includes the Restore's source binding. Keep the
export with the recovery material.

```sh
kubectl -n shop get restore orders-drill -o json > restore.json
yoink --offline restore --restore-request restore.json \
    --history history.json --receipt history.dsse --history-key history-authority.pem \
    --point point.dsse --point-key point-authority.pem \
    --inventory sites.dsse --inventory-key inventory-authority.pem --to /recovery
```

- The reader checks the history receipt for the original cluster, namespace, DataSet name and UID.
- The signed history must contain the requested digest, and the point authority must attest the corresponding bytes.
- An explicit source on the command line must agree.
- For a coordinated set, use the same request and history options with `restore-set` and its expected members, set ID,
  consistency receipt and trust keys.

The export supplies recovery intent only. Store access and decryption still use the operator's independent
credentials. The two offline commands write recovered files to the chosen directory. Application startup and live
cutover have their own authorization and execution paths.

### Test one site's copy

Add `--data-site <inventory site ID>` to a restore with a signed point or signed set and a signed recovery inventory.
Use the immutable point selected by the restore test.

- The reader opens only the named site's credential profile.
- All manifests, encrypted payloads and referenced bucket parts must be readable there. A missing dependency fails the
  check even when a peer could supply it.
- Ordinary recovery searches all inventory sites.

## Recover coordinated repository points together

```console
yoink --offline restore-set --set paired.dsse.json --set-id release-cut-7 \
  --set-key consistency-authority.pem --evidence coordinator-receipt.json \
  --member example/shop/orders --member example/shop/files \
  --inventory sites.dsse.json --inventory-key placement-authority.pem --to /recovery
```

Use an independently trusted consistency authority and the member list the recovery procedure requires. The authority
vouches for a compatible application cut. The signed JSON:

| Field | Value |
| --- | --- |
| `version` | 1 |
| `id` | The set's ID |
| `evidenceSHA256` | The literal coordinator receipt's SHA-256, prefixed with `sha256:` |
| `members` | An array of repository-point payloads in recovery order |

1. The program matches the receipt bytes, the exact set ID and the complete requested membership before it reads
   stores.
2. It verifies and retrieves every member on private scratch beneath the named encrypted output parent.
3. On success it prints the new `ready` directory, with a member list and numbered directories in signed order.

Supply a separate `--identity` file for each required escrow scope, or allow the interactive prompt for a shared
identity. A failed restore removes the scratch it created. An interrupted process can leave a private `partial`
directory, which is ineligible for use. Publishing a set of files is distinct from applying an application's restore
procedure and verifying its target.

## Preview a tier's retention windows

Export the cluster-scoped BackupTier, its BackupPlan and its RetentionStrategy together as a Kubernetes JSON List.
The command resolves the tier's two references and maps each selected copy to its site and store class.

```sh
yoink --offline plan-retention shop/orders --cluster staging --dataset-uid "$dataset_uid" \
  --tier daily --catalog policies.json --journal seals.json --cutoff 2026-11-30T23:59:59Z
```

The journal is for one DataSet. Each row carries the immutable point or set digest, its seal time, all member
consistency cuts and the earliest applicable disposal ceiling when one exists. Supply the complete seal journal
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
    The command makes an offline policy calculation from operator-supplied inputs. An issuer must authenticate journal
    completeness and policy provenance, and a placement controller must verify each store's locks, replication lag
    and disposal bounds before writing.

## Plan a scheduled restore test

For a scheduled restore test, select from the signed expected placement history at the scheduled cutoff. The planner
runs without credentials or network access.

```sh
yoink --offline plan-drill shop/orders --cluster lab --dataset-uid "$dataset_uid" \
  --cutoff "$scheduled_cutoff" --history history.json --receipt history.dsse \
  --history-key history-authority.pem --select latest --select oldest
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

**Read a selected target.** Pass its `pointID` as `--selection-digest` and its `site` as `--data-site` to the existing
signed-point `restore` or signed coordinated `restore-set` command. The reader checks the pin before it requests store
credentials. The caller selects an eligible online site from the tier policy.

What the plan does not cover:

- The command plans work and provides no proof of a successful restore. It checks the selected site's point data.
- A scheduler must retain the original cutoff, output, inputs and failures, and separately record actual site access,
  native replay, application checks and cleanup.
- An application restore test also needs the approved execution kit, native restore, application verification and
  disposal evidence. Kit media supplied with `--kit-media` are separate from the data-site selection.

## Audit retained object versions

An independent reader can check the versions listed for a point at one site. Give it reads of exact version metadata,
version legal hold and the version listing for the required keys.

```sh
yoink --offline audit-versions --point-digest "$point" \
  --inventory sites.dsse --inventory-key sites.pub --data-site site-b \
  --receipt audit.dsse --audit-key verifier-policy.pub --objects versions.json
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

Use separate batches where version deadlines differ. The issuer must account for every data-bearing version, including
dependencies shared with other points.

The audit needs an explicit OFF legal hold and a COMPLIANCE lock through the recovery deadline
([S3 version listing](https://docs.aws.amazon.com/AmazonS3/latest/API/API_ListObjectVersions.html),
[S3 version legal holds](https://docs.aws.amazon.com/AmazonS3/latest/API/API_GetObjectLegalHold.html)). It checks a
missing HEAD against the complete version listing.

| Observation | Result |
| --- | --- |
| A denial, a conflicting observation or unavailable metadata | The version stays unverified. An unavailable check identifies the failed lookup and its HTTP status when known |
| Missing data during its recovery window, a short lock, a lock extending beyond disposal, a legal hold, or presence at the disposal deadline | A finding and a nonzero exit |
| Absence first observed after the disposal deadline | A finding too, because the deletion time is unknown |

Each JSON line identifies the point, site, both input digests, object index and observation times from the reader's
clock. Retain dated results from each required site independently.

!!! note
    A passing observation applies to its listed versions and observation time. It cannot establish catalog
    completeness, future provider sweep latency or physical erasure.

## Temporary access to archived versions

Use the generic S3 `archive-recall` command for an explicitly selected archive site. It reads a signed list of the
exact object versions needed by a point or coordinated set. Ordinary restores and scheduled online restore tests do not
request recall. Leave an archive site unassigned until its region and a locked-version recall have been qualified.

```sh
yoink --offline archive-recall --inventory sites.dsse --inventory-key sites.pem \
  --data-site archive --point-digest "$selected_point_digest" --objects versions.json \
  --receipt recall.dsse --recall-key recall-authority.pem
```

1. Without `--request-days` the command only checks the versions' state.
2. Add `--request-days 2` to request temporary retrieval of versions reported as archived, with credentials authorized
   for S3 RestoreObject ([protocol](https://docs.aws.amazon.com/AmazonS3/latest/API/API_RestoreObject.html)). A
   provider acknowledgement or an already-in-progress conflict results in `pending`. The reader never requests
   permanent restoration.
3. Run the command without `--request-days` again to check progress. A later version-specific HEAD must report that
   the data are available. Partial failure leaves any accepted recalls observable on retry.
4. Verify the exact recovered contents with the normal signed-point restore.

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

- Supply every required batch for the point. Both inventories must refer to the same store.
- The batch issuer must include retained dependencies such as shared payloads and tool layers.
- JSON lines identify the batch digest and zero-based index for each result.
- Any pending, archived, missing, denied, unreachable or unverified version yields a nonzero exit.

These records describe temporary availability. The signed-point restore verifies content after recall. Lock evidence
comes from the [site lock audit](#audit-retained-object-versions).
