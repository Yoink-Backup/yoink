# The archive API

## Overview

The in-cluster command `yoink api` (`internal/archive/archiveserver`) serves the backup platform's archive API, an
aggregated Kubernetes API in the group `archive.yoink-backup.org/v1alpha1`. It keeps what the platform holds outside
the cluster's state and lets people read it through the API server, so `kubectl`, the web console and the MCP server read
with the person's own identity and the cluster's access rules. It serves two kinds: `StepLog`, what one
attempt of a run's step, or one service of a Restore's target, wrote to its error output, and `RecoveryPoint`, one
backup run's point in the cluster's repositories.

- **Who may do what.** The API server authenticates every caller and passes them on through its front proxy; `yoink api`
  checks the proxy's client certificate and asks the API server with a SubjectAccessReview whether the caller may do what
  they ask. The coordinator creates StepLogs; a person reads them where they may read the namespace's Pod logs, which the
  platform's roles grant together. A StepLog never changes: there is no update and no watch.
- **Where it lies.** Each StepLog is two objects in the cluster's log bucket, under
  `logs/<namespace>/<run uid>/<step>/<pod>`: the object without its log in clear (`.json`: names and counts) and the log
  itself encrypted with age (`.<StepLog UID>.age`). The UID ties the ciphertext to the writer that published the metadata.
  Earlier archives use `.age` and remain readable and removable. After a rollback to an older archive server,
  reading text from newly written logs requires upgrading the server again. Only `yoink api` holds the decryption identity. It derives it
  with HKDF-SHA-256 from a seed of at least 32 random characters, which the hosting generates, so no key is made by hand. Its name is
  `<run uid>.<step>.<pod>`, which places it there, and it carries the labels `yoink-backup.org/run`, `step` and
  `attempt`. A list leaves the logs out; a get returns one with its log, at most 1 MiB, its beginning and its end.
- **How long.** As long as its run: the coordinator deletes a run's StepLogs (by the label `run`) when it prunes the
  run, and the log bucket's lifecycle expires whatever is left after the run archive's two years, so a log never
  outlives the time its run stays browsable. A namespace that goes takes its StepLogs with it: the namespace controller
  deletes them through the API (deletecollection).
- **Recovery points.** A `RecoveryPoint` (`<data set>.<run>`, labelled with the data set's `yoink-backup.org/data-set`
  and the manifest's `kind`) is read from the repositories, never stored: `yoink api` lists `<cluster>/<namespace>/` in
  the in-region and the remote repository (and each region's objects repository, for the points that reference stored
  objects) and reads each point's manifest, its clear catalog and its file list, never a part. It carries the point's ID (its manifest's SHA-256, what a Restore names), run, times, kind, tier, size and digest,
  what it captured (`logicalBytes`) and what the repositories hold for it (`storedBytes`, the sum of its copies),
  the registration its catalog was frozen for, the Backup that made it, a copy per repository that holds it with the age
  reader's state (`Visible`, `MissingParts`, `Unverified`), the manifest's lock and the copy's `size` (`ownBytes`: its
  own objects; `referencedBytes`: every object it references, in full; `storedBytes`: both; `uniqueBytes`: its own
  objects and the referenced ones no other point of the data set at that site references, absent while a manifest of
  the data set there cannot be read; no `size` where the site's objects repository is not listed for a point that
  references objects), and whether a DataSet of its name
  exists now, which `yoink api` asks with its own ServiceAccount (`get` on `datasets`); a get adds the point's files. It
  is read-only: get and list, no watch. A namespace's listing is kept 60 s in each replica; a get reads its point fresh.
  The repositories are read with an identity of their own, `backup-catalog-<cluster>`, which may only list and read
  them: the log bucket's key never reads a repository, and that identity never the log bucket.
- **Downloads.** The subresource `recoverypoints/download` streams a chunked point's files:
  `GET .../namespaces/<namespace>/recoverypoints/<data set>.<run>/download?path=/point/<path>&offset=<n>&length=<n>`
  reads a range of one file as the file list names it, without `path` a range of the tar of all its files
  (`point/<path>`, as a restore expands them). Its own right, `get` on `recoverypoints/download`, allows it, which no
  built-in role aggregates and `get` on `recoverypoints` does not include: the chart's ClusterRole
  `yoink-point-downloader` grants it, bound by the hosting where a person or agent may download. `yoink api` holds no
  key: it hands the broker (`--broker <URL>`, with its projected token of audience `backup-broker` in
  `--broker-token-file`) the person as the API server authenticated them, and the broker, the only holder of the
  restore master, asks the cluster again with a SubjectAccessReview, decrypts only the chunks of the range and records
  the download. One request reads at most 64 MiB, so a large file is read in ranges that each end within the API
  server's request timeout; the answer's headers `Yoink-Size` and `Yoink-Digest` give the whole length and the file's
  SHA-256. Every download is a structured log line of the broker (`download`: user, cluster, namespace, data set,
  point, file, offset, bytes, time), the counters `yoink_broker_downloads_total` (by data set and outcome: `served`,
  `failed`, `refused`) and `yoink_broker_download_bytes_total`, and an Event `PointDownloaded` (`PointDownloadFailed`
  for one that failed before or during streaming) on the DataSet that names the person, the file, the point and the bytes.
- **Run it.** `yoink api --bucket <bucket> --region <region> --identity-seed <seed file> --cluster <cluster>
  --points site-a=<bucket> --points site-b=<bucket> --objects site-a=<bucket> --objects site-b=<bucket>
  --site site-a=region-a --site site-b=region-b --region-endpoint region-a=<base URL> --region-endpoint region-b=<base URL>
  --log-key-dir <dir> --catalog-key-dir <dir> --tls-cert-file <cert> --tls-private-key-file <key>`, every region's object
  storage named by `--region-endpoint` (`--s3-path-style` for one that addresses buckets by path), with the log bucket's key
  in `--log-key-dir`, a directory of its `--log-site` (default: `--region`) with the key files of that site's driver
  (`--driver <site>=<driver>`; the bucket lies in `--region`), and the catalog
  identity's in `--catalog-key-dir`, one such directory per site, named after it; both are read at every use, so a
  rotated key needs no restart, and no key comes from the environment; the delegation flags are
  the Kubernetes API server library's (`--authentication-kubeconfig`, `--requestheader-*`, …), which default to the
  in-cluster configuration. `tests/test_lab_yoink_api.py` runs it in a kind cluster (`YOINK_KIND_LAB=1`).
