"""The steps of the object-set recipe (values.yaml): the exact object versions of an S3 bucket, kept as one archive in the
point, written into a private S3 store by a restore test and back into an empty bucket by an into.

Every command talks to one bucket, named and reached through the binding's variables: S3_BUCKET, AWS_ENDPOINT_URL_S3
(https://s3.<region>.amazonaws.com when unset), AWS_REGION, AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and optionally
AWS_SESSION_TOKEN. Requests are signed with AWS Signature Version 4 and address the bucket by path.

  capture [--prefix <prefix>] [--workers <n>] [--scratch <directory>] [--stage-below <bytes>]
      lists the bucket's object versions and takes each key's current version (none for a key whose current version is
      a delete marker), reads every one by its version ID and writes one uncompressed archive to standard output:
      index.json first (the bucket, and each object's key, version, size, Last-Modified, metadata and archive member),
      then every object in key order as the member objects/<SHA-256 of key and version>, whose PAX record YOINK.sha256
      holds the SHA-256 of its bytes. Workers read that many objects at once: an object smaller than --stage-below
      (64 MiB) into the scratch directory, a larger one twice, its SHA-256 first and then into the archive as it
      streams, so the scratch directory holds no more than twice the workers' small objects however large the bucket.
      The same version always makes the same member, so the platform's chunks find what the previous point holds.
  restore [--existing] [--sample-objects <n>] [--sample-bytes <n>] [--written <file>] [--replace true|false]
      reads that archive from standard input, checks every object against its index and its SHA-256, and writes the
      objects with their metadata under their keys into S3_BUCKET: every object, or with a sample limit the objects
      in the order of their keys' SHA-256 within that many objects and bytes. It creates the bucket first, or with
      --existing requires an existing one. It never writes over an object: the bucket must be empty, unless --replace
      true deletes every object it holds first. The written keys go to the file, {"keys": [...]}.
  verify --written <file>
      reads that archive from standard input again and fails unless the bucket holds exactly the written keys, each
      with the archive's size, SHA-256 and metadata, then prints how many objects it checked.
  list
      reads that archive from standard input and prints its index.

Standard library only: the steps run in the upstream Python image."""

# ruff: noqa: INP001

from __future__ import annotations

import argparse
import concurrent.futures
import contextlib
import datetime as dt
import hashlib
import hmac
import http.client
import io
import json
import os
import sys
import tarfile
import tempfile
import time
import urllib.parse
import xml.etree.ElementTree as ET
from collections import deque
from pathlib import Path
from typing import IO, TYPE_CHECKING, Any

if TYPE_CHECKING:
    from collections.abc import Iterator, Mapping

EMPTY_SHA256 = hashlib.sha256(b"").hexdigest()
S3_NAMESPACE = "{http://s3.amazonaws.com/doc/2006-03-01/}"
INDEX = "index.json"
SHA256_RECORD = "YOINK.sha256"
FORMAT = 1
# the headers an object keeps besides its user metadata (x-amz-meta-*)
CONTENT_HEADERS = ("cache-control", "content-disposition", "content-encoding", "content-language", "content-type", "expires")
# S3 takes up to 5 GiB in one PUT; larger objects go in parts of this size
SINGLE_PUT_LIMIT = 5 << 30
PART_SIZE = 64 << 20
ATTEMPTS = 5
# an answer of S3 from this status on is an error, and from SERVER_ERROR on worth another attempt
ERROR_STATUS = 300
SERVER_ERROR = 500
COPY_BUFFER = 1 << 20
# an object of this size or more streams into the archive instead of a scratch file, read once more for its SHA-256
STAGE_BELOW = 64 << 20


class StepError(Exception):
    """A failure the step reports in one line."""


def sign(  # noqa: PLR0913, PLR0917 what Signature Version 4 signs
    method: str,
    host: str,
    path: str,
    query: Mapping[str, str],
    headers: Mapping[str, str],
    payload: str,
    *,
    region: str,
    access_key: str,
    secret_key: str,
    when: dt.datetime,
) -> dict[str, str]:
    """The headers of a request signed with AWS Signature Version 4 for S3: headers, host, x-amz-date,
    x-amz-content-sha256 and Authorization. path is the request's path as sent, already escaped."""
    amz_date = when.strftime("%Y%m%dT%H%M%SZ")
    day = amz_date[:8]
    signed = {k.lower(): " ".join(v.strip().split()) for k, v in headers.items()}
    signed |= {"host": host, "x-amz-date": amz_date, "x-amz-content-sha256": payload}
    names = sorted(signed)
    canonical_query = "&".join(
        f"{urllib.parse.quote(k, safe='-_.~')}={urllib.parse.quote(v, safe='-_.~')}" for k, v in sorted(query.items())
    )
    canonical = "\n".join([method, path, canonical_query, "".join(f"{n}:{signed[n]}\n" for n in names), ";".join(names), payload])
    scope = f"{day}/{region}/s3/aws4_request"
    to_sign = "\n".join(["AWS4-HMAC-SHA256", amz_date, scope, hashlib.sha256(canonical.encode()).hexdigest()])
    key = ("AWS4" + secret_key).encode()
    for part in (day, region, "s3", "aws4_request"):
        key = hmac.new(key, part.encode(), hashlib.sha256).digest()
    signature = hmac.new(key, to_sign.encode(), hashlib.sha256).hexdigest()
    out = dict(headers)
    out |= {"host": host, "x-amz-date": amz_date, "x-amz-content-sha256": payload}
    out["Authorization"] = (
        f"AWS4-HMAC-SHA256 Credential={access_key}/{scope}, SignedHeaders={';'.join(names)}, Signature={signature}"
    )
    return out


class Bucket:
    """One bucket of an S3 API, addressed by path, from the binding's variables."""

    def __init__(self, env: Mapping[str, str]) -> None:
        try:
            self.name = env["S3_BUCKET"]
            self.access_key = env["AWS_ACCESS_KEY_ID"]
            self.secret_key = env["AWS_SECRET_ACCESS_KEY"]
        except KeyError as missing:
            raise StepError(f"the binding lacks {missing.args[0]}") from None
        self.region = env.get("AWS_REGION") or "us-east-1"
        self.token = env.get("AWS_SESSION_TOKEN", "")
        endpoint = urllib.parse.urlsplit(env.get("AWS_ENDPOINT_URL_S3") or f"https://s3.{self.region}.amazonaws.com")
        if endpoint.scheme not in ("http", "https") or not endpoint.netloc:
            raise StepError("AWS_ENDPOINT_URL_S3 is no http or https address")
        self.scheme, self.host, self.base = endpoint.scheme, endpoint.netloc, endpoint.path.rstrip("/")

    def path(self, key: str = "") -> str:
        path = f"{self.base}/{urllib.parse.quote(self.name, safe='-_.~')}"
        return path + "/" + urllib.parse.quote(key, safe="/-_.~") if key else path

    def connect(self) -> http.client.HTTPConnection:
        if self.scheme == "https":
            return http.client.HTTPSConnection(self.host, timeout=300)
        return http.client.HTTPConnection(self.host, timeout=300)

    def send(  # noqa: PLR0913 the parts of a request
        self,
        method: str,
        key: str = "",
        query: Mapping[str, str] | None = None,
        *,
        headers: Mapping[str, str] | None = None,
        body: bytes | IO[bytes] | None = None,
        payload: str = EMPTY_SHA256,
    ) -> tuple[http.client.HTTPConnection, http.client.HTTPResponse]:
        """Sends one request and returns its connection and response, whose body the caller reads and then closes the
        connection; a status of 300 or more fails, with S3's error code."""
        query = dict(query or {})
        headers = dict(headers or {})
        if self.token:
            headers["x-amz-security-token"] = self.token
        path = self.path(key)
        signed = sign(
            method,
            self.host,
            path,
            query,
            headers,
            payload,
            region=self.region,
            access_key=self.access_key,
            secret_key=self.secret_key,
            when=dt.datetime.now(dt.UTC),
        )
        target = path + ("?" + urllib.parse.urlencode(sorted(query.items()), quote_via=urllib.parse.quote) if query else "")
        conn = self.connect()
        try:
            conn.request(method, target, body=body, headers=signed)
            response = conn.getresponse()
        except BaseException:
            conn.close()
            raise
        if response.status >= ERROR_STATUS:
            with contextlib.closing(conn):
                text = response.read(64 << 10)
            code = ""
            with contextlib.suppress(ET.ParseError):
                code = ET.fromstring(text).findtext("Code") or ""  # noqa: S314 the bucket's own answer
            raise StatusError(response.status, f"{method} answered {response.status} {code}".rstrip())
        return conn, response

    def call(
        self,
        method: str,
        key: str = "",
        query: Mapping[str, str] | None = None,
        headers: Mapping[str, str] | None = None,
        body: bytes = b"",
    ) -> tuple[bytes, http.client.HTTPMessage]:
        """A request whose body fits in memory, repeated on a failed connection or a status of 500 or more."""
        payload = hashlib.sha256(body).hexdigest()
        for attempt in range(ATTEMPTS):
            try:
                conn, response = self.send(method, key, query, headers=headers, body=body or None, payload=payload)
                with contextlib.closing(conn):
                    return response.read(), response.headers
            except (OSError, http.client.HTTPException, StatusError) as e:
                if (isinstance(e, StatusError) and e.status < SERVER_ERROR) or attempt == ATTEMPTS - 1:
                    raise
                time.sleep(min(2**attempt, 30))
        raise AssertionError  # unreachable

    def open(
        self, method: str, key: str = "", query: Mapping[str, str] | None = None
    ) -> tuple[http.client.HTTPConnection, http.client.HTTPResponse]:
        """A request without a body whose answer's body the caller streams: sent again on a failed connection or a
        status of 500 or more until its answer begins, so before the caller read anything of it."""
        for attempt in range(ATTEMPTS):
            try:
                return self.send(method, key, query)
            except (OSError, http.client.HTTPException, StatusError) as e:
                if (isinstance(e, StatusError) and e.status < SERVER_ERROR) or attempt == ATTEMPTS - 1:
                    raise
                time.sleep(min(2**attempt, 30))
        raise AssertionError  # unreachable

    def create(self) -> None:
        """Creates the bucket in its region; one that exists already counts as made."""
        body = b""
        if self.region != "us-east-1":
            body = (
                f'<CreateBucketConfiguration xmlns="{S3_NAMESPACE[1:-1]}"><LocationConstraint>'
                f"{self.region}</LocationConstraint></CreateBucketConfiguration>"
            ).encode()
        try:
            self.call("PUT", body=body)
        except StatusError as e:
            if e.status != 409:  # noqa: PLR2004 the bucket exists already
                raise

    def delete(self, key: str) -> None:
        """Deletes the object's current version; in a versioned bucket its earlier versions stay."""
        self.call("DELETE", key)

    def keys(self) -> Iterator[str]:
        """Every key the bucket holds now (ListObjectsV2)."""
        token = ""
        while True:
            query = {"list-type": "2", "encoding-type": "url"}
            if token:
                query["continuation-token"] = token
            body, _ = self.call("GET", query=query)
            root = ET.fromstring(body)  # noqa: S314 the bucket's own answer
            encoded = root.findtext(f"{S3_NAMESPACE}EncodingType") == "url"
            for item in root.iter(f"{S3_NAMESPACE}Contents"):
                yield decode_key(item.findtext(f"{S3_NAMESPACE}Key") or "", encoded=encoded)
            token = root.findtext(f"{S3_NAMESPACE}NextContinuationToken") or ""
            if root.findtext(f"{S3_NAMESPACE}IsTruncated") != "true" or not token:
                return

    def current_versions(self, prefix: str) -> list[dict[str, Any]]:
        """Each key's current version (ListObjectVersions), sorted by key; a key whose current version is a delete
        marker has none."""
        out: dict[str, dict[str, Any]] = {}
        key_marker = version_marker = ""
        while True:
            query = {"versions": "", "encoding-type": "url", "prefix": prefix}
            if key_marker:
                query["key-marker"] = key_marker
                if version_marker:
                    query["version-id-marker"] = version_marker
            body, _ = self.call("GET", query=query)
            root = ET.fromstring(body)  # noqa: S314 the bucket's own answer
            encoded = root.findtext(f"{S3_NAMESPACE}EncodingType") == "url"
            for item in root:
                kind = item.tag.removeprefix(S3_NAMESPACE)
                if kind not in ("Version", "DeleteMarker") or item.findtext(f"{S3_NAMESPACE}IsLatest") != "true":
                    continue
                key = decode_key(item.findtext(f"{S3_NAMESPACE}Key") or "", encoded=encoded)
                if kind == "DeleteMarker":
                    out.pop(key, None)
                    continue
                out[key] = {
                    "key": key,
                    "versionId": item.findtext(f"{S3_NAMESPACE}VersionId") or "null",
                    "size": int(item.findtext(f"{S3_NAMESPACE}Size") or "0"),
                    "lastModified": item.findtext(f"{S3_NAMESPACE}LastModified") or "",
                }
            if root.findtext(f"{S3_NAMESPACE}IsTruncated") != "true":
                return [out[k] for k in sorted(out)]
            key_marker = decode_key(root.findtext(f"{S3_NAMESPACE}NextKeyMarker") or "", encoded=encoded)
            version_marker = root.findtext(f"{S3_NAMESPACE}NextVersionIdMarker") or ""
            if not key_marker:
                raise StepError("the bucket's version listing is truncated without a marker")


class StatusError(StepError):
    """An answer of S3 with a status of 300 or more."""

    def __init__(self, status: int, message: str) -> None:
        super().__init__(message)
        self.status = status


def decode_key(key: str, *, encoded: bool) -> str:
    return urllib.parse.unquote_plus(key) if encoded else key


def metadata_of(headers: http.client.HTTPMessage) -> dict[str, str]:
    """An object's metadata as S3 answers it: its content headers and its user metadata, by lower-case name."""
    out = {}
    for name, value in headers.items():
        lower = name.lower()
        if lower in CONTENT_HEADERS or lower.startswith("x-amz-meta-"):
            out[lower] = value
    return out


def member_of(key: str, version: str) -> str:
    return "objects/" + hashlib.sha256(f"{key}\0{version}".encode()).hexdigest()


def download(bucket: Bucket, entry: dict[str, Any], scratch: str, stage_below: int) -> tuple[str | None, str, dict[str, str]]:
    """Reads one version: its path in the scratch directory (None for an object of stage_below bytes or more, which only
    its SHA-256 is read of now), its SHA-256 and its metadata. A body of another size than the listing's fails."""
    staged = entry["size"] < stage_below
    for attempt in range(ATTEMPTS):
        name = None
        try:
            digest = hashlib.sha256()
            size = 0
            # the file is closed on every path, also when the request fails before a byte is read
            with contextlib.ExitStack() as stack:
                f = None
                if staged:
                    fd, name = tempfile.mkstemp(dir=scratch)
                    f = stack.enter_context(os.fdopen(fd, "wb"))
                conn, response = bucket.send("GET", entry["key"], {"versionId": entry["versionId"]})
                with contextlib.closing(conn):
                    metadata = metadata_of(response.headers)
                    while chunk := response.read(COPY_BUFFER):
                        if f is not None:
                            f.write(chunk)
                        digest.update(chunk)
                        size += len(chunk)
            require_size(entry, size)
            return name, digest.hexdigest(), metadata
        except (OSError, http.client.HTTPException, StatusError) as e:
            if name is not None:
                Path(name).unlink()
            if (isinstance(e, StatusError) and e.status < SERVER_ERROR) or attempt == ATTEMPTS - 1:
                raise
            time.sleep(min(2**attempt, 30))
        except BaseException:
            if name is not None:
                Path(name).unlink()
            raise
    raise AssertionError  # unreachable


def require_size(entry: dict[str, Any], size: int) -> None:
    if size != entry["size"]:
        raise StepError(f"object {entry['member']} changed while it was read: {size} bytes, listed {entry['size']}")


def require_digest(entry: dict[str, Any], body: Hashing, digest: str) -> None:
    if body.digest.hexdigest() != digest:
        raise StepError(f"object {entry['member']} differs from its SHA-256")


def head_metadata(bucket: Bucket, entry: dict[str, Any]) -> dict[str, str]:
    _, headers = bucket.call("HEAD", entry["key"], {"versionId": entry["versionId"]})
    return metadata_of(headers)


def capture(  # noqa: PLR0913 the bucket, what of it and how it is read
    bucket: Bucket, prefix: str, workers: int, scratch: str, out: IO[bytes], *, stage_below: int = STAGE_BELOW
) -> int:
    """Writes the archive of the bucket's current versions to out; returns the number of objects."""
    entries = bucket.current_versions(prefix)
    if not entries:
        raise StepError("the bucket holds no object")
    for entry in entries:
        entry["member"] = member_of(entry["key"], entry["versionId"])
    # the metadata belongs into the index, which comes first: a HEAD of each version, which never changes
    with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as pool:
        for entry, metadata in zip(entries, pool.map(lambda e: head_metadata(bucket, e), entries), strict=True):
            entry["metadata"] = metadata
    index = json.dumps({"format": FORMAT, "bucket": bucket.name, "objects": entries}, sort_keys=True, indent=1).encode()
    with tarfile.open(fileobj=out, mode="w|", format=tarfile.PAX_FORMAT) as archive:
        add_member(archive, INDEX, len(index), 0, {}, io.BytesIO(index))
        with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as pool:
            pending: deque[tuple[dict[str, Any], concurrent.futures.Future[tuple[str, str, dict[str, str]]]]] = deque()
            queue = iter(entries)
            try:
                for entry in queue:
                    pending.append((entry, pool.submit(download, bucket, entry, scratch, stage_below)))
                    if len(pending) >= 2 * workers:
                        write_object(archive, bucket, *pending.popleft())
                while pending:
                    write_object(archive, bucket, *pending.popleft())
            finally:
                for _, future in pending:
                    future.cancel()
                for _, future in pending:
                    if not future.cancelled() and future.exception() is None and (name := future.result()[0]) is not None:
                        Path(name).unlink()
    return len(entries)


def add_member(  # noqa: PLR0913, PLR0917 a tar member's header and body
    archive: tarfile.TarFile, name: str, size: int, mtime: int, pax: dict[str, str], body: IO[bytes]
) -> None:
    info = tarfile.TarInfo(name)
    info.size, info.mtime, info.mode, info.pax_headers = size, mtime, 0o644, pax
    archive.addfile(info, body)


def write_object(
    archive: tarfile.TarFile,
    bucket: Bucket,
    entry: dict[str, Any],
    future: concurrent.futures.Future[tuple[str | None, str, dict[str, str]]],
) -> None:
    name, digest, metadata = future.result()
    try:
        if metadata != entry["metadata"]:
            raise StepError(f"object {entry['member']}'s metadata differs between its HEAD and its GET")
        mtime = int(parse_time(entry["lastModified"]))
        if name is not None:
            with Path(name).open("rb") as body:
                add_member(archive, entry["member"], entry["size"], mtime, {SHA256_RECORD: digest}, body)
            return
        # a large object streams from a second read of its version, which must bring the bytes the first one hashed: a
        # body that differs fails the capture, whose stream then never becomes a point
        conn, response = bucket.open("GET", entry["key"], {"versionId": entry["versionId"]})
        with contextlib.closing(conn):
            body = Hashing(response, entry["size"])  # type: ignore[arg-type]
            add_member(archive, entry["member"], entry["size"], mtime, {SHA256_RECORD: digest}, body)  # type: ignore[arg-type]
        require_digest(entry, body, digest)
    finally:
        if name is not None:
            Path(name).unlink()


def parse_time(value: str) -> float:
    if not value:
        return 0
    return dt.datetime.fromisoformat(value).timestamp()


def read_index(archive: tarfile.TarFile) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    """The archive's index, its first member, checked: every key and member once, sizes and metadata present."""
    first = archive.next()
    if first is None or first.name != INDEX or not first.isfile():
        raise StepError("the archive does not start with its index")
    f = archive.extractfile(first)
    if f is None:
        raise StepError("the archive's index is no file")
    index = json.loads(f.read())
    if index.get("format") != FORMAT or not isinstance(index.get("objects"), list):
        raise StepError("the archive's index is of another format")
    objects: list[dict[str, Any]] = index["objects"]
    keys, members = set(), set()
    for o in objects:
        if not isinstance(o.get("key"), str) or not o["key"] or o["key"] in keys:
            raise StepError("the archive's index repeats a key or holds an empty one")
        if o.get("member") != member_of(o["key"], o.get("versionId", "")) or o["member"] in members:
            raise StepError("the archive's index names a member that is not its object's")
        if not isinstance(o.get("size"), int) or o["size"] < 0 or not isinstance(o.get("metadata"), dict):
            raise StepError("the archive's index lacks an object's size or metadata")
        keys.add(o["key"])
        members.add(o["member"])
    return index, objects


def objects_of(archive: tarfile.TarFile, objects: list[dict[str, Any]]) -> Iterator[tuple[dict[str, Any], IO[bytes], str]]:
    """Each object of the index with its member's reader and its recorded SHA-256, in the index's order; a member
    missing, out of order, of another size or beyond the index fails."""
    for entry in objects:
        info = archive.next()
        if info is None or info.name != entry["member"] or not info.isfile() or info.size != entry["size"]:
            raise StepError(f"the archive lacks object {entry['member']} or holds another in its place")
        digest = info.pax_headers.get(SHA256_RECORD, "")
        if len(digest) != 64:  # noqa: PLR2004 hex SHA-256
            raise StepError(f"object {entry['member']} has no SHA-256")
        body = archive.extractfile(info)
        if body is None:
            raise StepError(f"object {entry['member']} is no file")
        yield entry, body, digest
    if archive.next() is not None:
        raise StepError("the archive holds a member its index does not list")


class Hashing:
    """A reader that hashes what it hands on and counts it."""

    def __init__(self, body: IO[bytes], limit: int) -> None:
        self.body, self.left, self.digest = body, limit, hashlib.sha256()

    def read(self, n: int = -1) -> bytes:
        if self.left <= 0:
            return b""
        n = self.left if n < 0 else min(n, self.left)
        data = self.body.read(n)
        self.left -= len(data)
        self.digest.update(data)
        return data


def check_digest(entry: dict[str, Any], body: Hashing, digest: str) -> None:
    while body.read(COPY_BUFFER):
        pass
    require_digest(entry, body, digest)


def sample(objects: list[dict[str, Any]], max_objects: int | None, max_bytes: int | None) -> set[str]:
    """The keys a restore writes: all, or within the limits those first in the order of their keys' SHA-256."""
    if max_objects is None and max_bytes is None:
        return {o["key"] for o in objects}
    chosen: set[str] = set()
    total = 0
    for o in sorted(objects, key=lambda o: hashlib.sha256(o["key"].encode()).digest()):
        if max_objects is not None and len(chosen) >= max_objects:
            break
        if max_bytes is not None and total + o["size"] > max_bytes:
            continue
        chosen.add(o["key"])
        total += o["size"]
    return chosen


def put(  # noqa: PLR0913 an object and how it is written
    bucket: Bucket, entry: dict[str, Any], body: IO[bytes], digest: str, *, part_size: int, single_limit: int
) -> None:
    """Writes one object with its metadata, in one PUT or in parts; the bytes are checked against digest."""
    hashing = Hashing(body, entry["size"])
    headers = dict(entry["metadata"])
    if entry["size"] <= single_limit:
        headers["Content-Length"] = str(entry["size"])
        conn, response = bucket.send("PUT", entry["key"], headers=headers, body=hashing, payload=digest)  # type: ignore[arg-type]
        with contextlib.closing(conn):
            response.read()
        require_digest(entry, hashing, digest)
        return
    answer, _ = bucket.call("POST", entry["key"], {"uploads": ""}, headers)
    upload = ET.fromstring(answer).findtext(f"{S3_NAMESPACE}UploadId") or ""  # noqa: S314 the bucket's own answer
    try:
        tags = []
        number = 1
        while part := hashing.read(part_size):
            _, part_headers = bucket.call("PUT", entry["key"], {"partNumber": str(number), "uploadId": upload}, body=part)
            tags.append(f"<Part><PartNumber>{number}</PartNumber><ETag>{part_headers.get('ETag', '')}</ETag></Part>")
            number += 1
        require_digest(entry, hashing, digest)
        done = f"<CompleteMultipartUpload>{''.join(tags)}</CompleteMultipartUpload>".encode()
        bucket.call("POST", entry["key"], {"uploadId": upload}, body=done)
    except BaseException:
        bucket.call("DELETE", entry["key"], {"uploadId": upload})
        raise


def restore(  # noqa: PLR0913 the archive, the bucket and how much to write
    bucket: Bucket,
    source: IO[bytes],
    *,
    existing: bool,
    max_objects: int | None,
    max_bytes: int | None,
    part_size: int = PART_SIZE,
    single_limit: int = SINGLE_PUT_LIMIT,
    replace: bool = False,
) -> list[str]:
    """Writes the archive's objects (all, or a sample) into the bucket; returns the written keys. A replacing restore
    deletes every object the bucket holds first, instead of requiring it empty."""
    with tarfile.open(fileobj=source, mode="r|") as archive:
        _, objects = read_index(archive)
        chosen = sample(objects, max_objects, max_bytes)
        if not existing:
            bucket.create()
        if replace:
            for key in list(bucket.keys()):
                bucket.delete(key)
        if next(bucket.keys(), None) is not None:
            raise StepError(f"bucket {bucket.name} holds objects: a restore writes only into an empty bucket")
        written = []
        for entry, body, digest in objects_of(archive, objects):
            if entry["key"] in chosen:
                put(bucket, entry, body, digest, part_size=part_size, single_limit=single_limit)
                written.append(entry["key"])
            else:
                check_digest(entry, Hashing(body, entry["size"]), digest)
    return written


def read_back(bucket: Bucket, key: str) -> tuple[int, str, dict[str, str]]:
    """An object's size, SHA-256 and metadata as the bucket holds it. It keeps nothing of the bytes, so a read that
    fails on a failed connection or a status of 500 or more, also partway through, is read again whole."""
    for attempt in range(ATTEMPTS):
        try:
            conn, response = bucket.open("GET", key)
            with contextlib.closing(conn):
                metadata = metadata_of(response.headers)
                copy = Hashing(response, 1 << 62)  # type: ignore[arg-type]
                size = 0
                while chunk := copy.read(COPY_BUFFER):
                    size += len(chunk)
            return size, copy.digest.hexdigest(), metadata
        except (OSError, http.client.HTTPException, StatusError) as e:
            if (isinstance(e, StatusError) and e.status < SERVER_ERROR) or attempt == ATTEMPTS - 1:
                raise
            time.sleep(min(2**attempt, 30))
    raise AssertionError  # unreachable


def verify(bucket: Bucket, source: IO[bytes], written: set[str]) -> int:
    """Fails unless the bucket holds exactly the written keys with the archive's bytes and metadata."""
    held = set(bucket.keys())
    if held != written:
        beyond, lacking = len(held - written), len(written - held)
        raise StepError(f"bucket {bucket.name} holds {beyond} keys beyond the written ones and lacks {lacking}")
    checked = 0
    with tarfile.open(fileobj=source, mode="r|") as archive:
        _, objects = read_index(archive)
        for entry, body, digest in objects_of(archive, objects):
            check_digest(entry, Hashing(body, entry["size"]), digest)
            if entry["key"] not in written:
                continue
            size, held_digest, metadata = read_back(bucket, entry["key"])
            if size != entry["size"] or held_digest != digest:
                raise StepError(f"object {entry['member']} differs in the bucket")
            for name, value in entry["metadata"].items():
                if metadata.get(name) != value:
                    raise StepError(f"object {entry['member']}'s {name} differs in the bucket")
            checked += 1
    return checked


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="command", required=True)
    c = sub.add_parser("capture")
    c.add_argument("--prefix", default="")
    c.add_argument("--workers", type=int, default=4)
    c.add_argument("--scratch", default=tempfile.gettempdir())
    c.add_argument("--stage-below", type=int, default=STAGE_BELOW)
    r = sub.add_parser("restore")
    r.add_argument("--existing", action="store_true")
    r.add_argument("--sample-objects", type=int)
    r.add_argument("--sample-bytes", type=int)
    r.add_argument("--written")
    r.add_argument("--replace", choices=["true", "false"], default="false")
    v = sub.add_parser("verify")
    v.add_argument("--written", required=True)
    sub.add_parser("list")
    args = parser.parse_args(argv)
    if args.command == "capture" and args.workers < 1:
        parser.error("--workers takes at least 1")
    try:
        if args.command == "list":
            with tarfile.open(fileobj=sys.stdin.buffer, mode="r|") as archive:
                index, _ = read_index(archive)
            json.dump(index, sys.stdout, indent=1)
            print()
            return 0
        bucket = Bucket(os.environ)
        if args.command == "capture":
            count = capture(bucket, args.prefix, args.workers, args.scratch, sys.stdout.buffer, stage_below=args.stage_below)
            print(f"captured {count} objects of bucket {bucket.name}", file=sys.stderr)
        elif args.command == "restore":
            keys = restore(
                bucket,
                sys.stdin.buffer,
                existing=args.existing,
                max_objects=args.sample_objects,
                max_bytes=args.sample_bytes,
                replace=args.replace == "true",
            )
            if args.written:
                with Path(args.written).open("x", encoding="utf-8") as f:
                    json.dump({"keys": keys}, f)
            print(f"wrote {len(keys)} objects into bucket {bucket.name}", file=sys.stderr)
        else:
            with Path(args.written).open(encoding="utf-8") as f:
                written = set(json.load(f)["keys"])
            print(verify(bucket, sys.stdin.buffer, written))
    except (StepError, OSError, http.client.HTTPException, json.JSONDecodeError, tarfile.TarError) as e:
        print(f"object_sets.py {args.command}: {e}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
