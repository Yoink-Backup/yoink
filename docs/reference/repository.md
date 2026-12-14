# The backups' repository

## Overview

The platform writes every backup into a repository: a bucket of one region and one retention class, locked in
compliance mode. A repository is its own catalog (`internal/repository`). This page describes the keys of a
repository, how a point's files become chunks, and how the compression is chosen, for whoever reads a repository
without the platform, sizes its storage or sets a tier's compression.

![A point's parts and manifest lie in the points repository, and the manifest and its chunk index name the chunks in the objects repository](../figures/reference-repository-layout.svg)

## The keys of a repository

```text
<cluster>/<namespace>/<data set>/backups/<yyyy>/<mm>/<dd>/<run>/data/<nnnnn>.age   the payload in parts of at most 32 MiB
<cluster>/<namespace>/<data set>/backups/<yyyy>/<mm>/<dd>/<run>/manifest.json     written last: what the backup is
<cluster>/<namespace>/<data set>/backups/<yyyy>/<mm>/<dd>/<run>/checkpoint/<nnnnn>.age   a capture's checkpoint of a directory artifact's stored files
<cluster>/<namespace>/<data set>/records/<drill|restore>/<yyyy>/<mm>/<dd>/<run>.json   a restore's record of an earlier version; none is written any more
<cluster>/<namespace>/<data set>/objects/<id>/<nnnnn>.age                          in the objects repository: the points' chunks
```

- A run is named after its start in UTC (`20261124t101500z`).
- A backup counts once its manifest exists. The platform overwrites and deletes nothing in a repository.
- Each part is an [age](https://age-encryption.org/v1) file of its own, encrypted to two recipients before it leaves
  the data's namespace: the trust zone's escrow key and the namespace's key
  ([keys and encryption](../security-model.md#keys-and-encryption)).
- The manifest holds no data and no secret. It names the data set, the run, the tier and schedule, the engine's and
  tool's versions, the recipients, and each part's size and SHA-256 with the plaintext's.

## Chunks and compression

A procedure point's payload is a tar of its frozen catalog, its chunk index `chunks.json` and the steps' evidence. The
payload holds no file's bytes:

1. The seal cuts every file of the point into chunks by their content.
2. The seal stores each chunk as one object `objects/<id>/00000.age` of the data set's place in the objects repository:
   compressed, then encrypted to the point's recipients, under a random ID.
3. The chunk index names every chunk once (its size and SHA-256 as captured, its compression, its stored copy's size,
   SHA-256, ID, version and write time) and each file's chunks in order.
4. The manifest holds the index's SHA-256 (check `chunks`) and lists the chunks' IDs among its `references`. The
   copier copies the referenced objects to every other site before the manifest, and the reader counts them.

The manifest also records:

| Field | Meaning |
| --- | --- |
| `compression` | The compression of the point's chunks |
| `chunkCount`, `chunksStored` | The point's chunks, and those the seal stored |
| `chunkBytes` | The distinct chunks' bytes |
| `storedBytes` | The bytes the seal stored, after compression |

**Reading a point.** A fetch, a restore test and `--offline restore` read each chunk by its version, check its stored
copy, decompress it, check it and every file against the index, and hand over the files. A restore test reads every
chunk. `--offline restore` of a chunked point needs the region's objects repository beside its backups
(`--object-bucket <region>/<bucket>`) and writes the tar with the files as `point/<path>`. Points sealed before
chunking hold their files in the tar and restore as before.

### How the seal chunks

| Part | Choice | Why |
| --- | --- | --- |
| Chunker | FastCDC: a gear hash with normalized chunking | Finds the chunks after an insertion or deletion again, several times faster than a Rabin fingerprint |
| Chunk sizes | at least 512 KiB, on average 1 MiB, at most 8 MiB | Each chunk costs one write, one age header and one index entry; 1 MiB keeps that near 0.05 % while a changed row still costs about one chunk |
| Gear table | derived per namespace from the restore master (HKDF-SHA-256) | The stored sizes do not reveal a known file by its chunk boundaries; a restore needs no such key |
| Compression | per chunk, before encryption: `zstd` at a level, or `none` | A chunk that compresses to no fewer bytes is stored as it is |

### Which chunks a seal stores

- A seal stores only the chunks its data set's newest point lacks.
- The seal references a chunk of that point only if the stored copy is reusable at the run's start: written at most
  the reuse window of 30 days, less a day, before that start. So the objects repository's lock outlasts the run's
  retention and no key needs a right to extend a lock.
- The window is fixed in the program: the 60-day objects lock the program assumes less the 30-day point lock
  (`ObjectDays` and `PointDays` in `internal/repository`).
- When a plan's objects store at a copy's site locks for less than that copy's retention plus the window, the tiers
  that name the plan fail.
- Chunks are never shared between data sets: another data set's points may be encrypted to another namespace's key,
  and the broker grants a fetch only the objects of its own data set's points.

!!! note
    Extending locks instead would save the copy a seal stores again once per reuse window. Extending needs a
    retention right (`PutObjectRetention`) that can lock any object for any time, in compliance mode beyond anyone's
    reach, at every site, so no key has that right.

### Who chooses the compression

The compression comes from the custom resources, the same for every procedure:

| Field | Set by | Meaning |
| --- | --- | --- |
| `BackupTier.spec.compression.default` | platform admin | The compression of the tier's DataSets that choose none |
| `BackupTier.spec.compression.algorithms` | platform admin | The algorithms a procedure or DataSet may choose (`zstd`, `none`); the default's alone when unset |
| `BackupTier.spec.compression.minLevel`, `maxLevel` | platform admin | The zstd levels a procedure or DataSet may choose; 1 to 22 when unset |
| `BackupProcedure.spec.compression` | procedure author | The compression of the procedure's DataSets, such as `none` for media that is compressed already |
| `DataSet.spec.compression` | app operator | This DataSet's compression, over the procedure's |

| Case | Compression used |
| --- | --- |
| More than one resource chooses | The DataSet's choice wins over the procedure's, which wins over the tier's default |
| The tier has no `compression` | `zstd` at level 3 |
| A choice names an algorithm the tier does not allow | The tier's default |
| A choice names a level outside the tier's range | The nearest level within it |

The program's zstd encoder offers four strengths and maps each zstd level to the nearest: 1 and 2, 3 to 5, 6 to 9, and
10 and above.

```yaml
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupTier
metadata:
  name: <tier>
spec:
  captureEvery: 6h
  planRef: <plan>
  retentionRef: <retention>
  restoreTests: [{every: 7d, select: [latest], copies: onlineOnly}]
  compression:
    default: {algorithm: zstd, level: 3}
    algorithms: [zstd, none]
    minLevel: 1
    maxLevel: 9   # higher levels cost seal CPU for little gain on dumps
```
