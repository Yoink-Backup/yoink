"""The object-set recipe's script (procedures/object-sets/object_sets.py, a file of its runtime): its capture writes a
bucket's current object versions with their index into one archive; restore writes them, or a sample, into an empty
bucket and checks every object against its SHA-256; verify checks the bucket against the archive.

Usage: pytest tests/test_object_sets.py"""

from __future__ import annotations

import contextlib
import datetime as dt
import hashlib
import importlib.util
import io
import json
import os
import re
import sys
import tarfile
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import TYPE_CHECKING, Any
from urllib.parse import parse_qs, quote, unquote, urlsplit

import pytest

if TYPE_CHECKING:
    from collections.abc import Iterator
    from types import ModuleType

SCRIPT = Path(__file__).resolve().parents[1] / "procedures/object-sets/object_sets.py"
S3 = "http://s3.amazonaws.com/doc/2006-03-01/"


def load() -> ModuleType:
    spec = importlib.util.spec_from_file_location("object_sets", SCRIPT)
    assert spec is not None
    assert spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules["object_sets"] = module
    spec.loader.exec_module(module)
    return module


object_sets = load()


class FakeS3:
    """Versioned buckets in memory behind a minimal S3 API: list versions and keys, get, head, put, multipart."""

    def __init__(self) -> None:
        # bucket -> key -> versions, oldest first: (version, body, metadata) or None for a delete marker
        self.buckets: dict[str, dict[str, list[tuple[str, bytes, dict[str, str]] | None]]] = {}
        self.uploads: dict[str, list[bytes]] = {}
        self.page = 2
        self.counter = 0
        self.requests: list[str] = []
        self.broken_once: set[str] = set()
        # keys whose body reads otherwise at every GET after the first, as a store that broke would answer
        self.changing: set[str] = set()
        self.reads: dict[str, int] = {}
        # (bucket, key) -> the GETs of it, counted from 1, that answer 503 SlowDown
        self.slow_reads: dict[tuple[str, str], set[int]] = {}
        self.gets: dict[tuple[str, str], int] = {}

    def put(self, bucket: str, key: str, body: bytes, metadata: dict[str, str] | None = None) -> str:
        self.counter += 1
        version = f"v{self.counter}"
        self.buckets.setdefault(bucket, {}).setdefault(key, []).append((version, body, metadata or {}))
        return version

    def delete(self, bucket: str, key: str) -> None:
        self.buckets[bucket][key].append(None)

    def current(self, bucket: str) -> dict[str, tuple[str, bytes, dict[str, str]]]:
        return {k: v[-1] for k, v in self.buckets[bucket].items() if v and v[-1] is not None}


def handler(s3: FakeS3) -> type[BaseHTTPRequestHandler]:  # noqa: C901 one fake S3 server
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_: object) -> None:
            pass

        def answer(self, status: int, body: bytes = b"", headers: dict[str, str] | None = None) -> None:
            self.send_response(status)
            for k, v in (headers or {}).items():
                self.send_header(k, v)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            if self.command != "HEAD":
                self.wfile.write(body)

        def error(self, status: int, code: str) -> None:
            self.answer(status, f"<Error><Code>{code}</Code></Error>".encode())

        def parse(self) -> tuple[str, str, dict[str, str]]:
            assert self.headers["Authorization"].startswith("AWS4-HMAC-SHA256 Credential=key/")
            parts = urlsplit(self.path)
            bucket, _, key = parts.path.lstrip("/").partition("/")
            query = {k: v[0] for k, v in parse_qs(parts.query, keep_blank_values=True).items()}
            s3.requests.append(f"{self.command} {key} {sorted(query)}")
            return unquote(bucket), unquote(key), query

        def body(self) -> bytes:
            return self.rfile.read(int(self.headers.get("Content-Length", "0")))

        def do_GET(self) -> None:
            bucket, key, query = self.parse()
            if bucket not in s3.buckets:
                return self.error(404, "NoSuchBucket")
            if not key and "versions" in query:
                return self.versions(bucket, query)
            if not key:
                return self.list(bucket, query)
            return self.get(bucket, key, query)

        def do_HEAD(self) -> None:
            bucket, key, query = self.parse()
            return self.get(bucket, key, query)

        def get(self, bucket: str, key: str, query: dict[str, str]) -> None:  # noqa: RET503 the handlers return None
            versions = s3.buckets.get(bucket, {}).get(key, [])
            if "versionId" in query:
                found = [v for v in versions if v is not None and v[0] == query["versionId"]]
            else:
                found = [versions[-1]] if versions and versions[-1] is not None else []
            if not found or found[0] is None:
                return self.error(404, "NoSuchKey")
            _, body, metadata = found[0]
            if self.command == "GET" and key in s3.changing:
                s3.reads[key] = s3.reads.get(key, 0) + 1
                if s3.reads[key] > 1:
                    body = body[:-1] + b"!"
            if self.command == "GET" and (bucket, key) in s3.slow_reads:
                s3.gets[bucket, key] = s3.gets.get((bucket, key), 0) + 1
                if s3.gets[bucket, key] in s3.slow_reads[bucket, key]:
                    return self.error(503, "SlowDown")
            if self.command == "GET" and key in s3.broken_once:
                s3.broken_once.discard(key)
                return self.error(503, "SlowDown")
            self.answer(200, body, {"Content-Type": "binary/octet-stream"} | metadata)

        def versions(self, bucket: str, query: dict[str, str]) -> None:
            entries = []
            for key in sorted(s3.buckets[bucket]):
                if not key.startswith(query.get("prefix", "")):
                    continue
                versions = s3.buckets[bucket][key]
                for i, v in reversed(list(enumerate(versions))):
                    latest = "true" if i == len(versions) - 1 else "false"
                    if v is None:
                        entries.append(
                            (
                                key,
                                f"<DeleteMarker><Key>{quote(key)}</Key><VersionId>d{i}</VersionId><IsLatest>{latest}</IsLatest></DeleteMarker>",
                            )
                        )
                    else:
                        entries.append(
                            (
                                key,
                                (
                                    f"<Version><Key>{quote(key)}</Key><VersionId>{v[0]}</VersionId><IsLatest>{latest}</IsLatest>"
                                    f"<LastModified>2026-01-02T03:04:05.000Z</LastModified><Size>{len(v[1])}</Size></Version>"
                                ),
                            )
                        )
            start = 0
            if "key-marker" in query:
                start = next(i for i, e in enumerate(entries) if e[0] == query["key-marker"]) + 1
                while start < len(entries) and entries[start][0] == query["key-marker"]:
                    start += 1
            page = entries[start : start + s3.page]
            # a page ends with a whole key, as the markers name a key
            while start + len(page) < len(entries) and page and entries[start + len(page)][0] == page[-1][0]:
                page.append(entries[start + len(page)])
            truncated = start + len(page) < len(entries)
            marker = f"<NextKeyMarker>{quote(page[-1][0])}</NextKeyMarker>" if truncated else ""
            body = (
                f'<ListVersionsResult xmlns="{S3}"><EncodingType>url</EncodingType><IsTruncated>{str(truncated).lower()}</IsTruncated>'
                f"{marker}{''.join(e[1] for e in page)}</ListVersionsResult>"
            )
            self.answer(200, body.encode())

        def list(self, bucket: str, query: dict[str, str]) -> None:
            keys = sorted(s3.current(bucket))
            start = int(query.get("continuation-token", "0"))
            page = keys[start : start + s3.page]
            truncated = start + s3.page < len(keys)
            token = f"<NextContinuationToken>{start + s3.page}</NextContinuationToken>" if truncated else ""
            body = (
                f'<ListBucketResult xmlns="{S3}"><EncodingType>url</EncodingType><IsTruncated>{str(truncated).lower()}</IsTruncated>{token}'
                + "".join(f"<Contents><Key>{quote(k)}</Key></Contents>" for k in page)
                + "</ListBucketResult>"
            )
            self.answer(200, body.encode())

        def do_PUT(self) -> None:  # noqa: RET503 the handlers return None
            bucket, key, query = self.parse()
            body = self.body()
            if not key:
                if bucket in s3.buckets:
                    return self.error(409, "BucketAlreadyOwnedByYou")
                s3.buckets[bucket] = {}
                return self.answer(200)
            if hashlib.sha256(body).hexdigest() != self.headers["x-amz-content-sha256"]:
                return self.error(400, "XAmzContentSHA256Mismatch")
            if "uploadId" in query:
                s3.uploads[query["uploadId"]].append(body)
                return self.answer(200, headers={"ETag": f'"{len(body)}"'})
            metadata = {
                k.lower(): v
                for k, v in self.headers.items()
                if k.lower() in object_sets.CONTENT_HEADERS or k.lower().startswith("x-amz-meta-")
            }
            s3.put(bucket, key, body, metadata)
            self.answer(200)

        def do_POST(self) -> None:  # noqa: RET503 the handlers return None
            bucket, key, query = self.parse()
            self.body()
            if "uploads" in query:
                upload = f"u{len(s3.uploads)}"
                s3.uploads[upload] = []
                s3.uploads[upload + "/meta"] = [
                    json.dumps(
                        {
                            k.lower(): v
                            for k, v in self.headers.items()
                            if k.lower().startswith("x-amz-meta-") or k.lower() == "content-type"
                        }
                    ).encode()
                ]
                return self.answer(
                    200,
                    f'<InitiateMultipartUploadResult xmlns="{S3}"><UploadId>{upload}</UploadId></InitiateMultipartUploadResult>'.encode(),
                )
            parts = s3.uploads.pop(query["uploadId"])
            metadata = json.loads(s3.uploads.pop(query["uploadId"] + "/meta")[0])
            s3.put(bucket, key, b"".join(parts), metadata)
            self.answer(200, b"<CompleteMultipartUploadResult/>")

        def do_DELETE(self) -> None:
            bucket, key, query = self.parse()
            if key and "uploadId" not in query and key in s3.buckets.get(bucket, {}):
                s3.delete(bucket, key)
            self.answer(204)

    return Handler


@pytest.fixture
def s3() -> Iterator[tuple[FakeS3, str]]:
    fake = FakeS3()
    server = ThreadingHTTPServer(("127.0.0.1", 0), handler(fake))
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield fake, f"http://127.0.0.1:{server.server_address[1]}"
    finally:
        server.shutdown()


def bucket(endpoint: str, name: str) -> Any:
    return object_sets.Bucket(
        {
            "S3_BUCKET": name,
            "AWS_ACCESS_KEY_ID": "key",
            "AWS_SECRET_ACCESS_KEY": "secret",
            "AWS_REGION": "us-east-1",
            "AWS_ENDPOINT_URL_S3": endpoint,
        }
    )


def source(fake: FakeS3) -> dict[str, bytes]:
    """A versioned bucket with every form of key, overwritten and deleted objects and metadata."""
    fake.buckets["source"] = {}
    fake.put("source", "a/old", b"first")
    fake.put("source", "a/old", b"second write", {"content-type": "text/plain", "x-amz-meta-owner": "ops"})
    fake.put("source", "@scope/pkg/-/pkg-1.0.0.tgz", b"tarball", {"content-type": "application/gzip"})
    fake.put("source", "v2/library%2Fredis/sha256%3Aabc", b'{"schemaVersion":2}')
    fake.put("source", "with space+plus/ü", b"unicode")
    fake.put("source", "../escape", b"no path")
    fake.put("source", "empty", b"")
    fake.put("source", "gone", b"deleted later")
    fake.delete("source", "gone")
    return {k: v[1] for k, v in fake.current("source").items()}


def capture(endpoint: str, tmp_path: Path, workers: int = 2, stage_below: int = object_sets.STAGE_BELOW) -> bytes:
    out = io.BytesIO()
    object_sets.capture(bucket(endpoint, "source"), "", workers, str(tmp_path), out, stage_below=stage_below)
    return out.getvalue()


def test_signature_matches_awss_example() -> None:
    # the GET example of AWS's Signature Version 4 documentation for S3
    headers = object_sets.sign(
        "GET",
        "examplebucket.s3.amazonaws.com",
        "/test.txt",
        {},
        {"Range": "bytes=0-9"},
        object_sets.EMPTY_SHA256,
        region="us-east-1",
        access_key="AKIAIOSFODNN7EXAMPLE",
        secret_key="wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",  # noqa: S106 AWS's documented example
        when=dt.datetime(2013, 5, 24, tzinfo=dt.UTC),
    )
    assert headers["Authorization"].endswith("Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41")


def test_capture_writes_the_current_versions_with_their_index(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    current = source(fake)
    with tarfile.open(fileobj=io.BytesIO(capture(endpoint, tmp_path))) as archive:
        members = archive.getmembers()
        assert members[0].name == "index.json"
        index = json.loads(archive.extractfile(members[0]).read())  # type: ignore[union-attr]
        assert [o["key"] for o in index["objects"]] == sorted(current)
        assert "gone" not in {o["key"] for o in index["objects"]}
        old = next(o for o in index["objects"] if o["key"] == "a/old")
        assert old["metadata"]["x-amz-meta-owner"] == "ops"
        assert old["versionId"] == fake.current("source")["a/old"][0]
        for o, member in zip(index["objects"], members[1:], strict=True):
            body = archive.extractfile(member).read()  # type: ignore[union-attr]
            assert member.name == o["member"]
            assert body == current[o["key"]]
            assert member.pax_headers["YOINK.sha256"] == hashlib.sha256(body).hexdigest()
    assert list(tmp_path.iterdir()) == [], "the scratch files are removed"


def test_the_same_versions_make_the_same_archive(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    source(fake)
    assert capture(endpoint, tmp_path, workers=1) == capture(endpoint, tmp_path, workers=4)


def test_capture_streams_a_large_object_into_the_archive_without_staging_it(
    s3: tuple[FakeS3, str], tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    # an object of stage_below bytes or more is read twice, its SHA-256 first and then into the archive as it streams:
    # the scratch directory holds no copy of it, and the archive is the one a capture that stages every object writes
    fake, endpoint = s3
    source(fake)
    fake.put("source", "large", bytes(range(256)) * 4096)
    staged = capture(endpoint, tmp_path)
    sizes: list[int] = []
    unlink = Path.unlink

    def counting_unlink(path: Path, *args: Any, **kwargs: Any) -> None:
        sizes.append(path.stat().st_size)
        unlink(path, *args, **kwargs)

    monkeypatch.setattr(Path, "unlink", counting_unlink)
    streamed = capture(endpoint, tmp_path, stage_below=8)
    assert streamed == staged
    assert sizes
    assert max(sizes) < 8
    assert not list(tmp_path.iterdir())


def test_a_large_object_that_reads_otherwise_the_second_time_fails_the_capture(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    fake.buckets["source"] = {}
    fake.put("source", "large", b"x" * 64)
    fake.changing.add("large")
    with pytest.raises(object_sets.StepError, match="differs from its SHA-256"):
        capture(endpoint, tmp_path, stage_below=8)


def test_capture_retries_the_streaming_read_of_a_large_object(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    # a large object's second read, which streams into the archive, is tried again on an answer of an S3 under load
    # as long as nothing of it reached the archive
    fake, endpoint = s3
    source(fake)
    fake.put("source", "large", bytes(range(256)) * 4096)
    staged = capture(endpoint, tmp_path)
    fake.slow_reads["source", "large"] = {2, 3}
    with patch_sleep():
        assert capture(endpoint, tmp_path, stage_below=8) == staged
    assert fake.gets["source", "large"] == 4


def test_verify_retries_a_failed_read(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    current = source(fake)
    archive = capture(endpoint, tmp_path)
    written = object_sets.restore(
        bucket(endpoint, "restore"), io.BytesIO(archive), existing=False, max_objects=None, max_bytes=None
    )
    fake.slow_reads["restore", "a/old"] = {1}
    with patch_sleep():
        assert object_sets.verify(bucket(endpoint, "restore"), io.BytesIO(archive), set(written)) == len(current)
    assert fake.gets["restore", "a/old"] == 2


def test_capture_retries_a_failed_read(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    source(fake)
    fake.broken_once.add("empty")
    with patch_sleep():
        capture(endpoint, tmp_path)
    assert not fake.broken_once


def test_capture_of_an_empty_bucket_fails(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    fake.buckets["source"] = {}
    with pytest.raises(object_sets.StepError, match="no object"):
        capture(endpoint, tmp_path)


def test_restore_writes_every_object_and_verify_checks_them(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    current = source(fake)
    archive = capture(endpoint, tmp_path)
    written = object_sets.restore(
        bucket(endpoint, "restore"), io.BytesIO(archive), existing=False, max_objects=None, max_bytes=None
    )
    assert sorted(written) == sorted(current)
    restored = fake.current("restore")
    assert {k: v[1] for k, v in restored.items()} == current
    assert restored["a/old"][2]["x-amz-meta-owner"] == "ops"
    assert object_sets.verify(bucket(endpoint, "restore"), io.BytesIO(archive), set(written)) == len(current)


def test_restore_writes_large_objects_in_parts(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    fake.buckets["source"] = {}
    big = bytes(range(256)) * 40
    fake.put("source", "big", big, {"x-amz-meta-size": "large"})
    archive = capture(endpoint, tmp_path)
    object_sets.restore(
        bucket(endpoint, "restore"),
        io.BytesIO(archive),
        existing=False,
        max_objects=None,
        max_bytes=None,
        part_size=4096,
        single_limit=5000,
    )
    assert fake.current("restore")["big"][1] == big
    assert any("uploadId" in r and "partNumber" in r for r in fake.requests)


def test_a_sample_writes_within_its_limits_and_checks_every_object(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    current = source(fake)
    archive = capture(endpoint, tmp_path)
    written = object_sets.restore(bucket(endpoint, "restore"), io.BytesIO(archive), existing=False, max_objects=3, max_bytes=20)
    assert 0 < len(written) <= 3
    assert sum(len(current[k]) for k in written) <= 20
    assert sorted(fake.current("restore")) == sorted(written)
    assert object_sets.verify(bucket(endpoint, "restore"), io.BytesIO(archive), set(written)) == len(written)


def test_restore_refuses_a_bucket_with_objects(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    source(fake)
    archive = capture(endpoint, tmp_path)
    fake.put("restore", "there", b"already")
    with pytest.raises(object_sets.StepError, match="empty bucket"):
        object_sets.restore(bucket(endpoint, "restore"), io.BytesIO(archive), existing=True, max_objects=None, max_bytes=None)
    assert sorted(fake.current("restore")) == ["there"]


def test_a_replacing_restore_removes_what_the_bucket_holds_first(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    source(fake)
    archive = capture(endpoint, tmp_path)
    fake.put("restore", "written-by-the-app", b"later")
    fake.put("restore", "a", b"an earlier attempt's")
    written = object_sets.restore(
        bucket(endpoint, "restore"), io.BytesIO(archive), existing=True, max_objects=None, max_bytes=None, replace=True
    )
    assert sorted(fake.current("restore")) == sorted(written)
    assert "written-by-the-app" not in written
    assert object_sets.verify(bucket(endpoint, "restore"), io.BytesIO(archive), set(written)) == len(written)


def test_restore_with_existing_needs_the_bucket(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    source(fake)
    archive = capture(endpoint, tmp_path)
    with pytest.raises(object_sets.StatusError):
        object_sets.restore(bucket(endpoint, "absent"), io.BytesIO(archive), existing=True, max_objects=None, max_bytes=None)
    assert "absent" not in fake.buckets


def corrupt(archive: bytes, body: bytes) -> bytes:
    """The archive with the first object whose bytes are body changed in place."""
    at = archive.index(body)
    return archive[:at] + bytes([body[0] ^ 1]) + archive[at + 1 :]


def test_restore_fails_on_an_object_that_differs_from_its_sha256(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    source(fake)
    archive = corrupt(capture(endpoint, tmp_path), b"tarball")
    with pytest.raises(object_sets.StepError):
        object_sets.restore(bucket(endpoint, "restore"), io.BytesIO(archive), existing=False, max_objects=0, max_bytes=None)


def test_verify_fails_on_a_changed_or_extra_object(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    source(fake)
    archive = capture(endpoint, tmp_path)
    written = set(
        object_sets.restore(bucket(endpoint, "restore"), io.BytesIO(archive), existing=False, max_objects=None, max_bytes=None)
    )
    fake.put("restore", "unicode-extra", b"x")
    with pytest.raises(object_sets.StepError, match="beyond"):
        object_sets.verify(bucket(endpoint, "restore"), io.BytesIO(archive), written)
    fake.delete("restore", "unicode-extra")
    fake.put("restore", "empty", b"now full")
    with pytest.raises(object_sets.StepError, match="differs in the bucket"):
        object_sets.verify(bucket(endpoint, "restore"), io.BytesIO(archive), written)


def test_no_failure_names_a_key(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    fake.buckets["source"] = {}
    fake.put("source", "secret-customer-name", b"tarball")
    archive = corrupt(capture(endpoint, tmp_path), b"tarball")
    with pytest.raises(object_sets.StepError) as failed:
        object_sets.restore(bucket(endpoint, "restore"), io.BytesIO(archive), existing=False, max_objects=None, max_bytes=None)
    assert "secret-customer-name" not in str(failed.value)


def test_list_prints_the_index(
    s3: tuple[FakeS3, str], tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    fake, endpoint = s3
    current = source(fake)
    archive = capture(endpoint, tmp_path)
    monkeypatch.setattr("sys.stdin", io.TextIOWrapper(io.BytesIO(archive)))
    assert object_sets.main(["list"]) == 0
    assert [o["key"] for o in json.loads(capsys.readouterr().out)["objects"]] == sorted(current)


def test_the_commands_read_the_binding_from_the_environment(
    s3: tuple[FakeS3, str], tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    fake, endpoint = s3
    current = source(fake)
    env = {
        "AWS_ACCESS_KEY_ID": "key",
        "AWS_SECRET_ACCESS_KEY": "secret",
        "AWS_REGION": "us-east-1",
        "AWS_ENDPOINT_URL_S3": endpoint,
    }
    for k, v in env.items():
        monkeypatch.setenv(k, v)
    monkeypatch.setenv("S3_BUCKET", "source")
    out = io.BytesIO()
    monkeypatch.setattr("sys.stdout", io.TextIOWrapper(out))
    assert object_sets.main(["capture", "--scratch", str(tmp_path)]) == 0
    archive = out.getvalue()
    monkeypatch.setenv("S3_BUCKET", "restore")
    monkeypatch.setattr("sys.stdin", io.TextIOWrapper(io.BytesIO(archive)))
    written = tmp_path / "written.json"
    assert object_sets.main(["restore", "--written", str(written)]) == 0
    monkeypatch.setattr("sys.stdin", io.TextIOWrapper(io.BytesIO(archive)))
    monkeypatch.setattr("sys.stdout", io.StringIO())
    assert object_sets.main(["verify", "--written", str(written)]) == 0
    assert sys.stdout.getvalue().strip() == str(len(current))  # type: ignore[union-attr]
    monkeypatch.delenv("S3_BUCKET")
    assert object_sets.main(["capture"]) == 1
    assert re.search("lacks S3_BUCKET", capsys.readouterr().err)


@contextlib.contextmanager
def patch_sleep() -> Iterator[None]:
    original = object_sets.time.sleep
    object_sets.time.sleep = lambda _: None
    try:
        yield
    finally:
        object_sets.time.sleep = original


def test_a_failed_read_closes_its_scratch_file(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    """A GET the bucket refuses closes the scratch file download opened for it, on every attempt."""
    opened: list[int] = []
    mkstemp = object_sets.tempfile.mkstemp

    def recording(*args: Any, **kwargs: Any) -> tuple[int, str]:
        fd, name = mkstemp(*args, **kwargs)
        opened.append(fd)
        return fd, name

    def refused(*_: object, **__: object) -> None:
        raise object_sets.StatusError(503, "GET answered 503 SlowDown")

    monkeypatch.setattr(object_sets.tempfile, "mkstemp", recording)
    store = bucket("http://127.0.0.1:1", "source")
    monkeypatch.setattr(store, "send", refused)
    entry = {"key": "k", "versionId": "v1", "size": 1, "member": object_sets.member_of("k", "v1")}
    with patch_sleep(), pytest.raises(object_sets.StatusError):
        object_sets.download(store, entry, str(tmp_path), object_sets.STAGE_BELOW)
    assert len(opened) == object_sets.ATTEMPTS
    for fd in opened:
        with pytest.raises(OSError, match="Bad file descriptor"):
            os.fstat(fd)
    assert list(tmp_path.iterdir()) == []


def test_a_failed_put_closes_its_connection(monkeypatch: pytest.MonkeyPatch) -> None:
    """A PUT whose answer cannot be read closes its connection."""
    closed: list[bool] = []

    class Connection:
        def close(self) -> None:
            closed.append(True)

    class Response:
        def read(self, *_: object) -> bytes:
            raise ConnectionResetError

    store = bucket("http://127.0.0.1:1", "restore")
    monkeypatch.setattr(store, "send", lambda *_, **__: (Connection(), Response()))
    entry = {"key": "k", "size": 1, "metadata": {}, "member": object_sets.member_of("k", "v1")}
    with pytest.raises(ConnectionResetError):
        object_sets.put(store, entry, io.BytesIO(b"x"), hashlib.sha256(b"x").hexdigest(), part_size=1, single_limit=1)
    assert closed == [True]
