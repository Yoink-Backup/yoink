# The broker and the workers

## Overview

In a cluster the platform's steps hold no provider key (`internal/broker`, `internal/worker`). The coordinator's seal
Job runs `yoink worker seal` in the data's namespace as the ServiceAccount `yoink-seal`, its fetch Job `yoink
worker fetch` as `yoink-fetch`, each with a projected token of the audience `backup-broker`. The broker, the one holder
of the cluster's writer key, checks the token with the API server (TokenReview): the namespace comes from the token, and
only those two accounts count, besides the coordinator's and the archive API's for the three requests that name them. It keeps a token's review, a seal's verdict on its run and a fetch's on its point for 30
seconds (a refusal not at all), so a seal or a restore test that asks for many grants does not ask the API server for
each. It answers:

| Request | Answer |
| --- | --- |
| `POST /v1/begin` | for a seal of a `Backup` that finished its capture: the run's ID, the recipients (the escrow key and the namespace's), the part size and the namespace's chunker and object keys |
| `POST /v1/upload` | for a seal: one presigned PUT of a part or the manifest under the data set's place in the in-region repository (an object part of the point's object sets in the objects repository), signing `x-amz-checksum-sha256` and `If-None-Match: *`, never `Content-MD5`; only for a run of the last day |
| `POST /v1/uploads` | for a seal: the same grants for up to 64 objects of the run in one request, which the seal asks for its chunks and its object sets' parts and records a batch at a time |
| `POST /v1/stored` | for a seal of its current run: for up to 64 derived object IDs, each one's record in the objects repository, or whether its first part exists without one, and the namespace's key, which opens the records |
| `POST /v1/written` | for a seal of its current run: whether an object it uploaded exists with the given size and SHA-256 (the backend's stored checksum, or the object read back), and its version: a create-only upload that answered 412 after an attempt whose answer was lost, which then counts as written |
| `POST /v1/read` | for a seal its data set's newest point, whose chunks and object sets it may reuse; for a fetch the point an open `Restore` names: the manifest, a presigned GET per part and the namespace's key |
| `POST /v1/objects` | for a fetch: a presigned GET per part of the chunks and objects the point its open `Restore` names references, in the objects repository (`--object-bucket`), by version, and the namespace's key |
| `POST /v1/catalog` | for the coordinator's ServiceAccount only: a procedure point's frozen catalog, the declarations its restore steps run from, before anything is decrypted |
| `POST /v1/chain` | for the coordinator's ServiceAccount only: a chained data set's links around a point, read from the manifests alone ([procedure runs](procedure-runs.md)) |
| `POST /v1/download` | for the archive API's ServiceAccount only, on behalf of the person the API server authenticated: a range of at most 64 MiB of a point's file, or of the tar of all its files, in plaintext, once a SubjectAccessReview finds that the person may get `recoverypoints/download` of the point; every download it serves is recorded as an Event on the DataSet |

The broker signs nothing for the second region. The seal encrypts each part of the point before it leaves the namespace,
uploads it and writes the manifest last. An upload that object storage answers 408, 429 or 5xx, or whose connection is
lost, is sent again after a growing pause (six attempts); a 412 to such a retry counts as written only if
`POST /v1/written` finds the object with the body's size and SHA-256. No tool's output is printed or recorded, since it may quote data.
`yoink install <path>` copies the program into a volume, so a step's tool image runs it.

## Restore from another cluster's backups

A cluster that succeeds another in a switchover restores the other cluster's points into its own stores through a
`ClusterBackupImport`: a person creates it, with their own identity, for at most a day. It names the other cluster's
repositories, two Secrets of the platform's namespace (a reader credential for those repositories, issued for this
import, and the decryption keys of the mapped namespaces only) and each pair of the other cluster's data set and this
cluster's data set it serves:

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupImport
metadata: {name: <switchover ID>}
spec:
  sourceCluster: <other cluster>
  repositories:
    - {site: <site>, bucket: <region>/<bucket>, objectBucket: <region>/<bucket>, endpoint: https://<s3 endpoint>}
  credentialsRef: {name: <secret with access_key and secret_key>}
  keysRef: {name: <secret: one key per other cluster's namespace, its age identity>}
  dataSets:
    - {from: <namespace>/<data set>, to: <namespace>/<data set>}
  expires: <time, at most a day after the import is created>
```

A `Restore` in mode `into` names the import instead of a target, and restores the other cluster's point into its
DataSet's own store, which must exist, be empty and be of a kind the procedure restores into (`spec.into`):

```yaml
spec:
  mode: into
  dataSetRef: {name: <data set>}
  reason: <why>
  import: {name: <switchover ID>, dataSet: <other cluster's namespace>/<data set>, point: sha256:<hex>}
```

The webhook admits it only from a person who may update the store and may `use` the import (the verb `use` on its
`clusterbackupimports` object), for a pair the import lists, while it has not expired; it stamps the DataSet's own store
as the target. No final point is taken. The coordinator reads the point's catalog through the import, checks that it is
the listed data set's of the other cluster, and runs its frozen into steps for this cluster's data set (the catalog's
DataSet becomes the Restore's, its declarations move to the Restore's namespace). The broker serves the Restore's fetch
Job from the import's repositories, the first that holds the point, exactly as it serves its own points: presigned
reads signed with the import's reader credential, never its writer key, and the namespace's key from the import. It
keeps no verdict on an import, so it refuses a read at once after the import expired, for a pair it does not list and
once the import is gone. `--import-namespace` names the namespace of the imports' Secrets (the chart passes its own);
the broker's Role there reads Secrets. The coordinator sets each import's condition `Ready` (`Serving`, or `False`
with `Expired` or `Invalid`); the switchover that made an import deletes it and its Secrets.
