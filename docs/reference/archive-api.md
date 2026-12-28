# The archive API

## Overview

The in-cluster command `yoink api` (`internal/archive/archiveserver`) serves the archive API, an aggregated Kubernetes
API in the group `archive.yoink-backup.org/v1alpha1`. The API keeps what the platform holds outside the cluster's
state and serves it through the API server, so `kubectl`, the console and the MCP server read with the person's own
identity and the cluster's access rules. This page lists the API's kinds, its command's flags, what it stores and
who may read it, for whoever deploys `yoink api` or reads the API from a program.

| Kind | What it is | Verbs |
| --- | --- | --- |
| `StepLog` | What one attempt of a run's step, or one service of a Restore's target, wrote to its error output | create (the coordinator), get, list, delete, deletecollection; no update, no watch |
| `RecoveryPoint` | One backup run's point in the cluster's repositories | get, list; no watch |
| `recoverypoints/download` | A subresource that streams a chunked point's files | get |

## Synopsis

```text
yoink api --bucket <bucket> --region <region> --identity-seed <seed file> --cluster <cluster> \
  --points site-a=<bucket> --points site-b=<bucket> --objects site-a=<bucket> --objects site-b=<bucket> \
  --site site-a=region-a --site site-b=region-b \
  --region-endpoint region-a=<base URL> --region-endpoint region-b=<base URL> \
  --log-key-dir <dir> --catalog-key-dir <dir> --tls-cert-file <cert> --tls-private-key-file <key>
```

| Flag | Meaning |
| --- | --- |
| `--region-endpoint` | Names every region's object storage; `--s3-path-style` for one that addresses buckets by path |
| `--log-key-dir` | The log bucket's key: a directory of its `--log-site` (default: `--region`) with the key files of that site's driver (`--driver <site>=<driver>`). The bucket lies in `--region` |
| `--catalog-key-dir` | The catalog identity's keys: one such directory per site, named after it |
| `--authentication-kubeconfig`, `--requestheader-*`, … | The delegation flags of the Kubernetes API server library, which default to the in-cluster configuration |

Both key directories are read at every use, so a rotated key needs no restart, and no key comes from the environment
([stores and keys](copier-and-age-reader.md#stores-and-keys)). `tests/test_lab_yoink_api.py` runs the command in a
kind cluster (`YOINK_KIND_LAB=1`).

## Who may do what

1. The API server authenticates every caller and passes the request on through its front proxy.
2. `yoink api` checks the proxy's client certificate.
3. `yoink api` asks the API server with a SubjectAccessReview whether the caller may do what they ask.

A person reads StepLogs where they may read the namespace's Pod logs; the platform's roles grant both together.

## StepLogs

A StepLog is named `<run uid>.<step>.<pod>` and carries the labels `yoink-backup.org/run`, `step` and `attempt`. A
list leaves the logs out; a get returns one StepLog with at most 1 MiB of its log, the log's beginning and its end.

Each StepLog is two objects in the cluster's log bucket:

```text
logs/<namespace>/<run uid>/<step>/<pod>.json                 names and counts, without the log, in clear
logs/<namespace>/<run uid>/<step>/<pod>.<StepLog UID>.age    the log itself, encrypted with age
```

- The UID ties the ciphertext to the writer that published the metadata. Logs archived by earlier versions are named
  `<pod>.age` and remain readable and removable.
- Only `yoink api` holds the decryption identity, which it derives with HKDF-SHA-256 from a seed of at least 32 random
  characters, which the hosting generates, so no key is made by hand.

!!! note
    After a rollback to an older `yoink api`, reading text from newly written logs requires upgrading `yoink api`
    again.

A StepLog is kept as long as its run:

| When | What removes the StepLogs |
| --- | --- |
| The coordinator prunes the run | The coordinator deletes the run's StepLogs, by the label `run` |
| The run archive's two years pass | The log bucket's lifecycle expires whatever is left, so a log never outlives the time its run stays browsable |
| The namespace is deleted | The namespace controller deletes the namespace's StepLogs through the API (deletecollection) |

## Recovery points

A `RecoveryPoint` is named `<data set>.<run>` and labelled with the data set's `yoink-backup.org/data-set` and the
manifest's `kind`. A RecoveryPoint is read from the repositories, never stored: `yoink api` lists
`<cluster>/<namespace>/` in the in-region and the remote repository (and each region's objects repository, for the
points that reference stored objects) and reads each point's manifest, its clear catalog and its file list, never a
part.

| A RecoveryPoint carries | Detail |
| --- | --- |
| The point's ID | Its manifest's SHA-256, what a Restore names |
| Run, times, kind, tier, size and digest | From the manifest |
| `logicalBytes` | What the point captured |
| `storedBytes` | What the repositories hold for the point, the sum of its copies |
| The registration and the Backup | The registration its catalog was frozen for, and the Backup that made it |
| A copy per repository that holds it | The reader's state (`Visible`, `MissingParts`, `Unverified`), the manifest's lock and the copy's `size` |
| Whether a DataSet of its name exists now | `yoink api` asks with its own ServiceAccount (`get` on `datasets`) |
| The point's files | On a get only |

A copy's `size` has four fields:

| Field | Bytes of |
| --- | --- |
| `ownBytes` | The copy's own objects |
| `referencedBytes` | Every object the copy references, in full |
| `storedBytes` | The sum of both |
| `uniqueBytes` | Its own objects and the referenced ones no other point of the data set at that site references. Absent while a manifest of the data set there cannot be read |

A copy has no `size` where the site's objects repository is not listed for a point that references objects.

Each replica keeps a namespace's listing for 60 s from when it was read; a get reads its point fresh. A large listing
is read to its end even when the request that started it is gone, and a list that has waited 45 s for it answers `429
Too Many Requests` with `Retry-After`, which `kubectl` and client libraries follow. A get has no such help. The memory
a list or get needs grows with the points it reads, not with the objects the repositories hold: listings are read a
page at a time and not kept, and only one data set at a time has its stored objects (some tens of bytes each) and its
manifests in memory. `yoink api` reads the repositories with a separate identity, `backup-catalog-<cluster>`, which
may only list and read them: the log bucket's key never reads a repository, and the catalog identity never reads the
log bucket ([storage permissions](storage-permissions.md)).

## Downloads

The subresource `recoverypoints/download` streams a chunked point's files:

```text
GET .../namespaces/<namespace>/recoverypoints/<data set>.<run>/download?path=/point/<path>&offset=<n>&length=<n>
```

| Part of the request | Meaning |
| --- | --- |
| `path` | One file as the file list names it. Without `path`: the tar of all the point's files (`point/<path>`, as a restore expands them) |
| `offset`, `length` | The range. One request reads at most 64 MiB, so a large file is read in ranges that each end within the API server's request timeout |
| Answer headers `Yoink-Size`, `Yoink-Digest` | The whole length and the file's SHA-256 |

**The right.** `get` on `recoverypoints/download` allows a download. No built-in role aggregates that right and `get`
on `recoverypoints` does not include it: the chart's ClusterRole `yoink-point-downloader` grants it, and the hosting
binds that role where a person or agent may download.

**The path of a download.** `yoink api` holds no key that decrypts a point:

1. It hands the broker (`--broker <URL>`, with its projected token of audience `backup-broker` in
   `--broker-token-file`) the person's identity as the API server authenticated it.
2. The broker, the only holder of the restore master, asks the API server again with a SubjectAccessReview.
3. The broker decrypts only the chunks of the range and records the download.

Every download leaves three records:

| Record | Content |
| --- | --- |
| A structured log line of the broker (`download`) | user, cluster, namespace, data set, point, file, offset, bytes, time |
| The counters `yoink_broker_downloads_total` and `yoink_broker_download_bytes_total` | The first by data set and outcome: `served`, `failed`, `refused` |
| An Event `PointDownloaded` on the DataSet (`PointDownloadFailed` for one that failed before or during streaming) | The person, the file, the point and the bytes |
