# The broker and the workers

## Overview

In a cluster the platform's steps hold no provider key (`internal/broker`, `internal/worker`). The broker is the one
holder of the cluster's writer key, and of the read-only keys for [copies at other sites](#copies-at-other-sites). The
seal and fetch Jobs ask it for grants: presigned requests for one object each.
This page lists the broker's requests, how it knows its caller and how it serves another cluster's points, for
whoever operates or reviews the platform.

| Job of the coordinator | Command | ServiceAccount, in the data's namespace |
| --- | --- | --- |
| Seal | `yoink worker seal` | `yoink-seal` |
| Fetch | `yoink worker fetch` | `yoink-fetch` |

`yoink install <path>` copies the program into a volume, so a container of a step's tool image can run the program.

## How the broker knows its caller

1. Each Job sends a projected token of the audience `backup-broker`.
2. The broker checks the token with the API server (TokenReview). The namespace comes from the token. A token the API
   server refuses gets 401; a review the broker could not make, as while the API server times out, gets 503, which its
   callers try again.
3. The broker accepts only `yoink-seal` and `yoink-fetch`, besides the coordinator's and the archive API's
   ServiceAccounts for the three requests that name them.
4. A caller sends a request again for up to five minutes while the broker refuses connections or answers 503, as
   during a rollout. A request that only reads or grants (`read`, `objects`, `upload`, `uploads`, `written`, `catalog`,
   `chain`, `pick`, `oldest`) is also sent again when it gets no answer or its connection breaks, since repeating it changes nothing.
   A run's `begin` is not.

The broker keeps a token's review and its own verdict on a seal's run or a fetch's point for 30 seconds (a refusal not
at all), so it does not ask the API server for each grant of a seal or a fetch that asks for many.

## Requests

| Request | Caller | Answer |
| --- | --- | --- |
| `POST /v1/begin` | A seal of a `Backup` that finished its capture | The run's ID, the recipients (the namespace's key, then the escrow key, which a restore with the namespace's key tries first), the part size, the namespace's chunker and object keys and the checksums the backend verifies on upload, which the seal computes for each object and no others |
| `POST /v1/upload` | A seal, only for a run of the last day | One presigned PUT of a part or the manifest under the data set's place in the in-region repository (a chunk in the objects repository). The broker signs `x-amz-checksum-sha256` and `If-None-Match: *`, never `Content-MD5` |
| `POST /v1/uploads` | A seal | The same grants for up to 64 objects of the run in one request. The seal asks for its chunks' grants a batch at a time |
| `POST /v1/written` | A seal of its current run | Whether an object it uploaded exists with the given size and SHA-256 (the backend's stored checksum, or the object read back), and its version. The seal asks after a create-only upload was answered 412 following an attempt whose answer was lost; an object found this way counts as written |
| `POST /v1/read` | A seal | Its data set's newest point, whose chunks the seal may reuse |
| `POST /v1/read` | A fetch | The point an open `Restore` names: the manifest, a presigned GET per part and the namespace's key |
| `POST /v1/objects` | A fetch | For the point the fetch's open `Restore` names: a presigned GET, by version, per part of each chunk and object the point references in the objects repository (`--object-bucket`), at most 500 parts a request, and the namespace's key. The broker keeps the references it read from the manifests of the last 4 points it was asked about, each for 5 minutes after its last use, so a fetch's many requests read the manifest once; each request still checks the open `Restore` and the import |
| `POST /v1/catalog` | The coordinator's ServiceAccount only | A procedure point's frozen catalog, the declarations its restore steps run from, before anything is decrypted |
| `POST /v1/chain` | The coordinator's ServiceAccount only | A chained data set's links around a point, read from the manifests alone ([procedure runs](procedure-runs.md)) |
| `POST /v1/pick` | The coordinator's ServiceAccount only | The name of a data set's oldest or a random kept point, for a scheduled [restore test](procedure-runs.md#which-point-a-restore-test-restores) |
| `POST /v1/oldest` | The coordinator's ServiceAccount only | The names of a data set's oldest kept points, one per procedure generation and set of runtimes, for the [replacement checks](procedure-runs.md#replacement-checks) |
| `POST /v1/download` | The archive API's ServiceAccount only, on behalf of the person the API server authenticated | A range of at most 64 MiB of a point's file, or of the tar of all its files, in plaintext, once a SubjectAccessReview finds that the person may get `recoverypoints/download` of the point. The broker records every download it serves as an Event on the DataSet ([downloads](archive-api.md#downloads)) |

The broker writes at the capture site only.

## Copies at other sites

A restore test whose rule [names a site](procedure-runs.md#which-copy-a-restore-test-reads) reads the copy there. Its
`read`, `objects`, `catalog` and `chain` requests carry `site`, and the broker:

- answers one only while an unfinished `Restore` of the data set and point has that site in `spec.schedule.site`, for
  the coordinator's requests too. A request without `site` is answered only for a `Restore` that names none;
- signs with the site's own read-only key, from that site's points and objects repositories, and never from another
  site's. It signs a read of the objects without the version ID the point records, which is the capture site's;
- repeats `site` in the answer. The coordinator and the workers take no answer without it, as a broker of an earlier
  version gives.

| Flag | Chart value |
| --- | --- |
| `--test-site=<JSON>`, one per site: `name`, `driver`, `endpoint`, `region`, `pathStyle`, `accountKey`, `backupBucket`, `objectBucket` | `broker.testSites`, by name, from `storageCatalog.sites` |
| `--test-key-dir`, laid out per site as `--key-dir` | `keys.testReader` |

Without the flag or the key the broker refuses the request with 409 and says which of the two is missing for which
site. Everything else it serves stays unaffected.

## The seal's uploads

1. The seal encrypts each part of the point before it leaves the namespace.
2. It uploads each part and writes the manifest last.
3. An upload that object storage answers 408, 429 or 5xx, whose connection is lost, or that has no answer after five
   minutes, is sent again after a growing pause (six attempts).
4. Each attempt sends a grant that is valid for at least one more minute. The seal asks the broker for a fresh grant
   when the one it holds expires sooner: a grant of a batch expires while the parts before it upload, and an attempt can
   outlast its grant while it waits for the client's timeout.
5. A 403 is sent again once, at once, with a fresh grant, since a grant can expire on its way. A second 403 fails the
   upload.
6. A 412 to such a retry counts as written only if `POST /v1/written` finds the object with the body's size and
   SHA-256.

No tool's output is printed or recorded, since it may quote data.

## Imports of another cluster's backups

A cluster that takes over another cluster's data, such as a rebuilt one, restores the other cluster's points into its own
stores through a `ClusterBackupImport`. A person creates it, with their own identity, for at most a day:

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupImport
metadata: {name: <import>}
spec:
  sourceCluster: <other cluster>
  repositories:
    - {site: <site>, bucket: <region>/<bucket>, objectBucket: <region>/<bucket>, endpoint: https://<s3 endpoint>}
  credentialsRef: {name: <Secret>}      # its keys: access_key and secret_key
  keysRef: {name: <Secret>}             # one key per mapped namespace of the other cluster: its age identity
  dataSets:
    - {from: <namespace>/<data set>, to: <namespace>/<data set>}
  expires: <RFC 3339 time>              # at most a day after the import is created
```

| Field | Names |
| --- | --- |
| `repositories` | The other cluster's repositories |
| `credentialsRef` | A Secret of the platform's namespace: a reader credential for those repositories, issued for this import |
| `keysRef` | A Secret of the platform's namespace: the decryption keys of the mapped namespaces only |
| `dataSets` | Each pair of the other cluster's data set and this cluster's data set it serves |

A `Restore` in mode `into` names the import instead of a target. The other cluster's point is restored into the own
store of the Restore's DataSet. That store must exist, be empty and be of a kind the procedure restores into
(`spec.into`):

```yaml
spec:
  mode: into
  dataSetRef: {name: <data set>}
  reason: <why>
  import: {name: <import>, dataSet: <other cluster's namespace>/<data set>, point: sha256:<hex>}
```

What happens to such a Restore:

1. **The webhook** admits the Restore only from a person who may update the store and may `use` the import (the verb
   `use` on its `clusterbackupimports` object), for a pair the import lists, while the import has not expired. The
   webhook stamps the DataSet's own store as the target. No final point is taken.
2. **The coordinator** reads the point's catalog through the import and checks that the catalog is that of the listed
   data set of the other cluster. It runs the point's frozen into steps for this cluster's data set: the catalog's
   DataSet becomes the Restore's, and the catalog's declarations move to the Restore's namespace.
3. **The broker** serves the Restore's fetch Job from the import's repositories, the first that holds the point,
   exactly as it serves the cluster's own points: presigned reads, signed with the import's reader credential and
   never with the cluster's writer key, and the namespace's key, taken from the import.

The broker keeps no verdict on an import, so it refuses a read at once when the import has expired, does not list the
pair or is gone.

| Detail | Value |
| --- | --- |
| The namespace of the imports' Secrets | `--import-namespace` (the chart passes its own); the broker's Role there allows reading Secrets |
| The import's condition `Ready` | Set by the coordinator: `Serving`, or `False` with `Expired` or `Invalid` |
| Cleanup | The person who made an import deletes it and its Secrets |
