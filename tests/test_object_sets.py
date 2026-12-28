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
import time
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
        # key -> for each GET of it in turn, how its body arrives: ("trickle", n) sends n bytes at once and the rest a
        # few bytes at a time, ("cut", n) closes the connection after n bytes; a GET beyond the list sends the whole body
        self.faults: dict[str, list[tuple[str, int]]] = {}
        # the Range header of every GET of a key in faults
        self.ranges: list[str | None] = []
        # whether a GET answers a Range with the whole object, as a store without ranges does
        self.ignores_ranges = False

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

        def get(self, bucket: str, key: str, query: dict[str, str]) -> None:  # noqa: C901, RET503 one GET; the handlers return None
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
            headers = {"Content-Type": "binary/octet-stream", "ETag": f'"{hashlib.sha256(body).hexdigest()}"'} | metadata
            if self.command == "GET" and self.headers["If-Match"] not in {None, headers["ETag"]}:
                return self.error(412, "PreconditionFailed")
            status, asked = 200, self.headers["Range"]
            if self.command == "GET" and asked is not None and not s3.ignores_ranges:
                start = int(asked.removeprefix("bytes=").removesuffix("-"))
                status, headers["Content-Range"] = 206, f"bytes {start}-{len(body) - 1}/{len(body)}"
                body = body[start:]
            if self.command == "GET" and key in s3.faults:
                s3.ranges.append(asked)
                if s3.faults[key]:
                    return self.faulty(status, body, headers, *s3.faults[key].pop(0))
            self.answer(status, body, headers)

        def faulty(self, status: int, body: bytes, headers: dict[str, str], fault: str, at_once: int) -> None:
            """Answers with the whole body's length, sends at_once bytes, then trickles the rest or ends the connection."""
            self.send_response(status)
            for k, v in headers.items():
                self.send_header(k, v)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.close_connection = True
            with contextlib.suppress(OSError):
                self.wfile.write(body[:at_once])
                for i in range(at_once, len(body) if fault == "trickle" else 0, 8):
                    threading.Event().wait(0.005)
                    self.wfile.write(body[i : i + 8])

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


LARGE = bytes(range(256)) * 1024


@pytest.fixture
def quick_window(monkeypatch: pytest.MonkeyPatch) -> None:
    """A connection is judged after 50 ms of waiting, in which the fake store's trickle sends less than 256 KiB/s."""
    monkeypatch.setattr(object_sets, "RATE_WINDOW", 0.05)


def large_source(fake: FakeS3, *faults: tuple[str, int]) -> None:
    fake.buckets["source"] = {}
    fake.put("source", "large", LARGE)
    fake.faults["large"] = list(faults)


@pytest.mark.usefixtures("quick_window")
@pytest.mark.parametrize("fault", ["trickle", "cut"])
def test_a_streamed_read_goes_on_over_a_new_connection(
    s3: tuple[FakeS3, str], tmp_path: Path, capsys: pytest.CaptureFixture[str], fault: str
) -> None:
    # the writer's read has bytes in the archive already, so the new connection must bring exactly the rest
    fake, endpoint = s3
    large_source(fake, (fault, 100_000))
    store, out = bucket(endpoint, "source"), io.BytesIO()
    with patch_sleep():
        object_sets.capture_directory(store, store.current_versions(""), 1, str(tmp_path), out, carryable={}, stage_below=8)
    with tarfile.open(fileobj=io.BytesIO(out.getvalue())) as archive:
        member, last = archive.getmembers()
        assert archive.extractfile(member).read() == LARGE  # type: ignore[union-attr]
        index = json.loads(archive.extractfile(last).read())  # type: ignore[union-attr]
    assert index["objects"][0]["sha256"] == hashlib.sha256(LARGE).hexdigest()
    first, second = fake.ranges
    assert first is None
    assert second is not None
    assert 100_000 <= int(second.removeprefix("bytes=").removesuffix("-")) < len(LARGE)
    told = capsys.readouterr().err
    assert "new connection" in told
    assert "large" not in told


@pytest.mark.usefixtures("quick_window")
@pytest.mark.parametrize("stage_below", [8, object_sets.STAGE_BELOW])
def test_both_reads_of_a_capture_replace_a_slow_connection(s3: tuple[FakeS3, str], tmp_path: Path, stage_below: int) -> None:
    fake, endpoint = s3
    large_source(fake)
    expected = capture(endpoint, tmp_path, stage_below=stage_below)
    fake.faults["large"] = [("trickle", 1000)]
    with patch_sleep():
        assert capture(endpoint, tmp_path, stage_below=stage_below) == expected
    assert not list(tmp_path.iterdir())


@pytest.mark.usefixtures("quick_window")
def test_a_capture_whose_every_connection_is_slow_fails_and_names_the_rate(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    large_source(fake, *[("trickle", 0)] * 20)
    with patch_sleep(), pytest.raises(OSError, match=r"delivered \d+ KiB/s .* less than the 256 KiB/s"):
        capture(endpoint, tmp_path)
    assert len(fake.ranges) == object_sets.ATTEMPTS
    assert not list(tmp_path.iterdir())


@pytest.mark.usefixtures("quick_window")
def test_verify_replaces_a_slow_connection(s3: tuple[FakeS3, str]) -> None:
    fake, endpoint = s3
    large_source(fake, ("trickle", 1000))
    with patch_sleep():
        size, digest, _ = object_sets.read_back(bucket(endpoint, "source"), "large")
    assert (size, digest) == (len(LARGE), hashlib.sha256(LARGE).hexdigest())
    assert len(fake.ranges) == 2


def test_a_slow_reader_does_not_make_its_connection_slow(s3: tuple[FakeS3, str], monkeypatch: pytest.MonkeyPatch) -> None:
    # only the time a read waits for the store counts, not the time its caller takes between two reads
    monkeypatch.setattr(object_sets, "RATE_WINDOW", 0.2)
    fake, endpoint = s3
    large_source(fake)
    fake.faults["large"] = []
    with contextlib.closing(bucket(endpoint, "source").read("large")) as body:
        read = b""
        while chunk := body.read(16 << 10):
            read += chunk
            time.sleep(0.05)
    assert read == LARGE
    assert fake.ranges == [None]


def test_a_store_that_ignores_the_range_fails_the_read(s3: tuple[FakeS3, str]) -> None:
    fake, endpoint = s3
    large_source(fake, ("cut", 1000))
    fake.ignores_ranges = True
    with (
        patch_sleep(),
        contextlib.closing(bucket(endpoint, "source").read("large")) as body,
        pytest.raises(object_sets.StepError, match="does not continue"),
    ):
        body.read(len(LARGE))


def test_an_object_written_over_while_it_is_read_fails_the_read(s3: tuple[FakeS3, str]) -> None:
    fake, endpoint = s3
    large_source(fake, ("cut", 1000))
    with patch_sleep(), contextlib.closing(bucket(endpoint, "source").read("large")) as body:
        fake.put("source", "large", LARGE[::-1])
        with pytest.raises(object_sets.StatusError, match="412"):
            body.read(len(LARGE))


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


@pytest.mark.parametrize("directory", [False, True])
def test_capture_of_an_empty_bucket_with_allow_empty_restores_and_verifies_nothing(
    s3: tuple[FakeS3, str], tmp_path: Path, monkeypatch: pytest.MonkeyPatch, directory: bool
) -> None:
    fake, endpoint = s3
    fake.buckets["source"] = {}
    fake.put("source", "gone", b"deleted later")
    fake.delete("source", "gone")
    for k, v in {
        "AWS_ACCESS_KEY_ID": "key",
        "AWS_SECRET_ACCESS_KEY": "secret",
        "AWS_REGION": "us-east-1",
        "AWS_ENDPOINT_URL_S3": endpoint,
        "S3_BUCKET": "source",
    }.items():
        monkeypatch.setenv(k, v)
    command = ["capture", "--scratch", str(tmp_path)] + (["--directory"] if directory else [])
    assert object_sets.main(command) == 1
    out = io.BytesIO()
    monkeypatch.setattr("sys.stdout", io.TextIOWrapper(out))
    assert object_sets.main([*command, "--allow-empty"]) == 0
    sys.stdout.flush()
    point = read_back(point_files(out.getvalue())) if directory else out.getvalue()

    monkeypatch.setenv("S3_BUCKET", "restore")
    written = tmp_path / "written.json"
    monkeypatch.setattr("sys.stdin", io.TextIOWrapper(io.BytesIO(point)))
    assert object_sets.main(["restore", "--written", str(written)]) == 0
    monkeypatch.setattr("sys.stdin", io.TextIOWrapper(io.BytesIO(point)))
    monkeypatch.setattr("sys.stdout", io.StringIO())
    assert object_sets.main(["verify", "--written", str(written)]) == 0
    assert sys.stdout.getvalue().strip() == "0"  # type: ignore[union-attr]
    assert fake.current("restore") == {}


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
    """A GET the bucket refuses closes the scratch file download opened for it."""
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
    assert len(opened) == 1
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


# The directory variant (capture --directory): the platform's artifact of `directory: true` takes a tar stream whose
# regular members become the point's files, a carry member references a file of the newest point by its listed digest,
# and a step reading the artifact gets the canonical tar of every file in path order. The helpers below play that part.

CARRY_DIGEST = "YOINK.carry.digest"
CARRY_SIZE = "YOINK.carry.size"
SEGMENT = re.compile(r"[A-Za-z0-9_-][A-Za-z0-9._-]*")


def point_files(stream: bytes, previous: dict[str, bytes] | None = None) -> dict[str, bytes]:
    """The files the platform makes of a capture stream: each regular member's bytes, a carry member's from the
    previous point after checking its listed size and digest."""
    previous = previous or {}
    files: dict[str, bytes] = {}
    with tarfile.open(fileobj=io.BytesIO(stream), mode="r|") as archive:
        for info in archive:
            assert info.isfile(), f"{info.name} is no regular member"
            assert all(SEGMENT.fullmatch(s) for s in info.name.split("/")), info.name
            assert info.name not in files, f"{info.name} twice"
            if CARRY_DIGEST in info.pax_headers:
                assert info.size == 0
                held = previous[info.name]
                assert info.pax_headers[CARRY_DIGEST] == "sha256:" + hashlib.sha256(held).hexdigest()
                assert info.pax_headers[CARRY_SIZE] == str(len(held))
                files[info.name] = held
            else:
                files[info.name] = archive.extractfile(info).read()  # type: ignore[union-attr]
    return files


def read_back(files: dict[str, bytes], order: list[str] | None = None) -> bytes:
    """The tar a step reading the directory artifact gets: every file in byte-wise path order (or the given order),
    plain members of mode 0644 and mtime 0 without PAX records."""
    out = io.BytesIO()
    with tarfile.open(fileobj=out, mode="w|", format=tarfile.USTAR_FORMAT) as archive:
        for name in order or sorted(files, key=str.encode):
            info = tarfile.TarInfo(name)
            info.size, info.mode, info.mtime = len(files[name]), 0o644, 0
            archive.addfile(info, io.BytesIO(files[name]))
    return out.getvalue()


def carryable_file(tmp_path: Path, files: dict[str, bytes]) -> Path:
    """The listing YOINK_CARRYABLE names: every file of the previous point with its size and digest."""
    listing = tmp_path / "carryable.json"
    entries = [{"path": p, "size": len(b), "digest": "sha256:" + hashlib.sha256(b).hexdigest()} for p, b in sorted(files.items())]
    listing.write_text(json.dumps({"files": entries}), encoding="utf-8")
    return listing


def capture_directory(
    endpoint: str,
    scratch: Path,
    *,
    carryable: Path | None = None,
    workers: int = 2,
    stage_below: int = object_sets.STAGE_BELOW,
    stage_budget: int | None = None,
) -> bytes:
    env = {"YOINK_CARRYABLE": str(carryable)} if carryable else {}
    store = bucket(endpoint, "source")
    out = io.BytesIO()
    object_sets.capture_directory(
        store,
        store.current_versions(""),
        workers,
        str(scratch),
        out,
        carryable=object_sets.read_carryable(env),
        stage_below=stage_below,
        stage_budget=stage_budget,
    )
    return out.getvalue()


def gets(fake: FakeS3, key: str) -> int:
    return sum(1 for r in fake.requests if r.startswith(f"GET {key} ") and "versionId" in r)


def test_directory_capture_writes_every_object_then_its_index(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    current = source(fake)
    scratch = tmp_path / "scratch"
    scratch.mkdir()
    stream = capture_directory(endpoint, scratch)
    with tarfile.open(fileobj=io.BytesIO(stream)) as archive:
        members = archive.getmembers()
        assert members[-1].name == "index.json"
        index = json.loads(archive.extractfile(members[-1]).read())  # type: ignore[union-attr]
        bodies = {m.name: archive.extractfile(m).read() for m in members[:-1]}  # type: ignore[union-attr]
    assert index["format"] == 2
    assert [o["key"] for o in index["objects"]] == sorted(current)
    for o in index["objects"]:
        assert o["member"] == object_sets.member_of(o["key"], o["versionId"])
        assert bodies[o["member"]] == current[o["key"]]
        assert o["sha256"] == hashlib.sha256(current[o["key"]]).hexdigest()
    assert next(o for o in index["objects"] if o["key"] == "a/old")["metadata"]["x-amz-meta-owner"] == "ops"
    assert set(bodies) == {o["member"] for o in index["objects"]}
    assert all(not m.pax_headers.get(CARRY_DIGEST) for m in members)
    point_files(stream)
    assert list(scratch.iterdir()) == [], "the scratch files are removed"


def test_directory_capture_carries_the_listed_files_of_the_same_size(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    source(fake)
    first = point_files(capture_directory(endpoint, tmp_path))
    fake.put("source", "a/old", b"third write")
    fake.put("source", "new", b"added")
    # a listed file of another size than the version's is read, not carried
    old_empty = object_sets.member_of("empty", fake.current("source")["empty"][0])
    listed = dict(first) | {old_empty: b"other size"}
    fake.requests.clear()
    stream = capture_directory(endpoint, tmp_path, carryable=carryable_file(tmp_path, listed))
    with tarfile.open(fileobj=io.BytesIO(stream)) as archive:
        carried = {m.name for m in archive.getmembers() if CARRY_DIGEST in m.pax_headers}
        index = json.loads(archive.extractfile("index.json").read())  # type: ignore[union-attr]
    by_member = {o["member"]: o for o in index["objects"]}
    unchanged = {"@scope/pkg/-/pkg-1.0.0.tgz", "v2/library%2Fredis/sha256%3Aabc", "with space+plus/ü", "../escape"}
    assert {by_member[m]["key"] for m in carried} == unchanged
    for key in unchanged:
        assert gets(fake, quote(key, safe="/-_.~")) == 0, f"{key} is carried without a read"
    for key in ("a/old", "new", "empty"):
        assert gets(fake, key) == 1
    files = point_files(stream, listed)
    current = {k: v[1] for k, v in fake.current("source").items()}
    for o in index["objects"]:
        assert files[o["member"]] == current[o["key"]]
        assert o["sha256"] == hashlib.sha256(current[o["key"]]).hexdigest()
    # the metadata of a carried object comes from its HEAD
    assert by_member[
        object_sets.member_of("@scope/pkg/-/pkg-1.0.0.tgz", fake.current("source")["@scope/pkg/-/pkg-1.0.0.tgz"][0])
    ]["metadata"] == {"content-type": "application/gzip"}


def test_directory_capture_reads_a_large_object_once_as_it_streams(
    s3: tuple[FakeS3, str], tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, endpoint = s3
    source(fake)
    fake.put("source", "large", bytes(range(256)) * 4096)
    staged = point_files(capture_directory(endpoint, tmp_path))
    sizes: list[int] = []
    unlink = Path.unlink

    def counting_unlink(path: Path, *args: Any, **kwargs: Any) -> None:
        sizes.append(path.stat().st_size)
        unlink(path, *args, **kwargs)

    monkeypatch.setattr(Path, "unlink", counting_unlink)
    fake.requests.clear()
    streamed = point_files(capture_directory(endpoint, tmp_path, stage_below=8))
    assert streamed == staged
    assert gets(fake, "large") == 1
    assert max(sizes) < 8
    assert not list(tmp_path.iterdir())


def test_directory_capture_stages_large_objects_within_a_byte_budget(
    s3: tuple[FakeS3, str], tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Objects larger than the recipe's 64 MiB are read once and at once when a step raises --stage-below, while the
    staged objects the archive has not taken hold no more than --stage-budget bytes (or one object)."""
    fake, endpoint = s3
    for n in range(6):
        fake.put("source", f"big-{n}", bytes([n]) * 3000)
    whole = point_files(capture_directory(endpoint, tmp_path))
    # the bytes staged and not yet taken, counted as each staged file appears (its download returns) and disappears
    # (the capture removes it once the archive took it), under one lock: no listing of the scratch directory, whose
    # files the workers write and remove meanwhile
    lock = threading.Lock()
    staged: dict[str, int] = {}
    most = count = 0
    download, unlink = object_sets.download, Path.unlink

    def staging(*args: Any, **kwargs: Any) -> Any:
        nonlocal most, count
        fetched = download(*args, **kwargs)
        if fetched.name is not None:
            with lock:
                count += 1
                staged[fetched.name] = Path(fetched.name).stat().st_size
                most = max(most, sum(staged.values()))
        return fetched

    def taken(path: Path, *args: Any, **kwargs: Any) -> None:
        with lock:
            staged.pop(str(path), None)
        unlink(path, *args, **kwargs)

    monkeypatch.setattr(object_sets, "download", staging)
    monkeypatch.setattr(Path, "unlink", taken)
    fake.requests.clear()
    budgeted = point_files(capture_directory(endpoint, tmp_path, workers=4, stage_below=10_000, stage_budget=7000))
    assert budgeted == whole
    assert all(gets(fake, f"big-{n}") == 1 for n in range(6))
    # every object was staged (none was read by the writer), and never more than the budget at once
    assert count == 6
    assert 3000 <= most <= 7000
    assert not staged


def test_the_same_versions_make_the_same_directory_stream(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    source(fake)
    assert capture_directory(endpoint, tmp_path, workers=1) == capture_directory(endpoint, tmp_path, workers=4)


def test_a_directory_read_back_restores_verifies_and_lists(
    s3: tuple[FakeS3, str], tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    fake, endpoint = s3
    current = source(fake)
    first = point_files(capture_directory(endpoint, tmp_path))
    archive = read_back(point_files(capture_directory(endpoint, tmp_path, carryable=carryable_file(tmp_path, first)), first))
    written = object_sets.restore(
        bucket(endpoint, "restore"), io.BytesIO(archive), existing=False, max_objects=None, max_bytes=None
    )
    assert sorted(written) == sorted(current)
    assert {k: v[1] for k, v in fake.current("restore").items()} == current
    assert fake.current("restore")["a/old"][2]["x-amz-meta-owner"] == "ops"
    assert object_sets.verify(bucket(endpoint, "restore"), io.BytesIO(archive), set(written)) == len(current)
    monkeypatch.setattr("sys.stdin", io.TextIOWrapper(io.BytesIO(archive)))
    assert object_sets.main(["list"]) == 0
    listed = json.loads(capsys.readouterr().out)
    assert listed["format"] == 2
    assert [o["key"] for o in listed["objects"]] == sorted(current)


def test_a_directory_read_back_takes_the_objects_in_any_order(s3: tuple[FakeS3, str], tmp_path: Path) -> None:
    fake, endpoint = s3
    current = source(fake)
    files = point_files(capture_directory(endpoint, tmp_path))
    order = ["index.json", *sorted((n for n in files if n != "index.json"), reverse=True)]
    archive = read_back(files, order)
    written = object_sets.restore(
        bucket(endpoint, "restore"), io.BytesIO(archive), existing=False, max_objects=None, max_bytes=None
    )
    assert sorted(written) == sorted(current)


@pytest.mark.parametrize(
    ("change", "match"),
    [
        ("missing", "lacks"),
        ("extra", "does not list"),
        ("duplicate", "twice"),
        ("corrupt", "differs from its SHA-256"),
        ("sha256-record", "differs from its SHA-256"),
    ],
)
def test_a_directory_read_back_with_a_wrong_member_fails(s3: tuple[FakeS3, str], tmp_path: Path, change: str, match: str) -> None:
    fake, endpoint = s3
    source(fake)
    files = point_files(capture_directory(endpoint, tmp_path))
    tarball = next(n for n, b in files.items() if b == b"tarball")
    order = sorted(files, key=str.encode)
    if change == "missing":
        del files[tarball]
        order.remove(tarball)
    elif change == "extra":
        files["objects/extra"] = b"x"
        order.append("objects/extra")
    elif change == "duplicate":
        order.append(tarball)
    elif change == "corrupt":
        files[tarball] = b"tarbalL"
    archive = read_back(files, order)
    if change == "sha256-record":
        # a YOINK.sha256 record that disagrees with the index
        out = io.BytesIO()
        with (
            tarfile.open(fileobj=io.BytesIO(archive), mode="r|") as source_archive,
            tarfile.open(fileobj=out, mode="w|", format=tarfile.PAX_FORMAT) as archive_out,
        ):
            for info in source_archive:
                body = source_archive.extractfile(info).read()  # type: ignore[union-attr]
                if info.name == tarball:
                    info.pax_headers = {"YOINK.sha256": "0" * 64}
                archive_out.addfile(info, io.BytesIO(body))
        archive = out.getvalue()
    # a sample of none checks every object without writing one
    with pytest.raises(object_sets.StepError, match=match):
        object_sets.restore(bucket(endpoint, "restore"), io.BytesIO(archive), existing=False, max_objects=0, max_bytes=None)


def test_the_carryable_listing_comes_from_the_environment(tmp_path: Path) -> None:
    assert object_sets.read_carryable({}) == {}
    listing = carryable_file(tmp_path, {"objects/a": b"abc"})
    assert object_sets.read_carryable({"YOINK_CARRYABLE": str(listing)}) == {
        "objects/a": object_sets.Listed(3, "sha256:" + hashlib.sha256(b"abc").hexdigest())
    }
    listing.write_text(json.dumps({"files": [{"path": "objects/a", "size": 3, "digest": "md5:00"}]}), encoding="utf-8")
    with pytest.raises(object_sets.StepError, match="YOINK_CARRYABLE lists a file without"):
        object_sets.read_carryable({"YOINK_CARRYABLE": str(listing)})


def test_capture_directory_runs_from_the_command_line(
    s3: tuple[FakeS3, str], tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, endpoint = s3
    current = source(fake)
    for k, v in {
        "AWS_ACCESS_KEY_ID": "key",
        "AWS_SECRET_ACCESS_KEY": "secret",
        "AWS_REGION": "us-east-1",
        "AWS_ENDPOINT_URL_S3": endpoint,
        "S3_BUCKET": "source",
    }.items():
        monkeypatch.setenv(k, v)
    first = point_files(capture_directory(endpoint, tmp_path))
    monkeypatch.setenv("YOINK_CARRYABLE", str(carryable_file(tmp_path, first)))
    out = io.BytesIO()
    monkeypatch.setattr("sys.stdout", io.TextIOWrapper(out))
    assert object_sets.main(["capture", "--directory", "--scratch", str(tmp_path)]) == 0
    sys.stdout.flush()
    with tarfile.open(fileobj=io.BytesIO(out.getvalue())) as archive:
        assert all(CARRY_DIGEST in m.pax_headers for m in archive.getmembers() if m.name != "index.json")
    assert len(point_files(out.getvalue(), first)) == len(current) + 1


@pytest.mark.parametrize("listed", [-1, 1])
def test_a_streamed_object_of_another_size_than_listed_fails_the_directory_capture(
    s3: tuple[FakeS3, str], tmp_path: Path, listed: int
) -> None:
    fake, endpoint = s3
    fake.buckets["source"] = {}
    fake.put("source", "large", b"x" * 64)
    store = bucket(endpoint, "source")
    entries = store.current_versions("")
    entries[0]["size"] += listed
    with pytest.raises((object_sets.StepError, OSError)):
        object_sets.capture_directory(store, entries, 1, str(tmp_path), io.BytesIO(), carryable={}, stage_below=8)


# The archive reader (TarReader) reads a tar stream as tarfile's stream mode does, member for member and byte for byte,
# with each body read straight from the source instead of through tarfile's 10 KiB stream buffer.


def tarred(fmt: int, members: list[tuple[tarfile.TarInfo, bytes]], global_headers: dict[str, str] | None = None) -> bytes:
    out = io.BytesIO()
    with tarfile.open(fileobj=out, mode="w|", format=fmt, pax_headers=global_headers or {}) as archive:
        for info, body in members:
            archive.addfile(info, io.BytesIO(body) if info.isfile() else None)
    return out.getvalue()


def member(
    name: str, body: bytes, pax: dict[str, str] | None = None, kind: bytes = tarfile.REGTYPE
) -> tuple[tarfile.TarInfo, bytes]:
    info = tarfile.TarInfo(name)
    info.type, info.mode, info.mtime = kind, 0o644, 0
    info.size = len(body) if kind == tarfile.REGTYPE else 0
    info.pax_headers = pax or {}
    return info, body


def size_from_pax_only(archive: bytes, name: str) -> bytes:
    """The archive with the size field of the member name's own header zeroed, so only its PAX record gives its size."""
    at = archive.index(name.encode() + b"\0", 512)
    at -= at % 512
    header = bytearray(archive[at : at + 512])
    header[124:136] = b"0" * 11 + b"\0"
    header[148:156] = b" " * 8
    header[148:156] = b"%06o\0 " % sum(header)
    return archive[:at] + bytes(header) + archive[at + 512 :]


BODIES = [b"", b"x", bytes(range(256)) * 2, bytes(range(256)) * 2 + b"!", os.urandom(3 << 20)]

ARCHIVES = {
    "pax records": tarred(
        tarfile.PAX_FORMAT,
        [member(f"objects/{i:064x}", b, {"YOINK.sha256": hashlib.sha256(b).hexdigest()}) for i, b in enumerate(BODIES)],
    ),
    "ustar read-back": read_back({f"objects/{i:064x}": b for i, b in enumerate(BODIES)} | {"index.json": b"{}"}),
    "long and non-ascii names": tarred(
        tarfile.PAX_FORMAT,
        [member("objects/" + "a" * 200, b"long"), member("objekte/größe", b"umlaut"), member("d", b"", kind=tarfile.DIRTYPE)],
    ),
    "gnu long names": tarred(tarfile.GNU_FORMAT, [member("objects/" + "b" * 150, b"gnu"), member("short", b"s")]),
    "global records": tarred(tarfile.PAX_FORMAT, [member("one", b"1"), member("two", b"22")], {"comment": "global"}),
    "size from pax": size_from_pax_only(
        tarred(tarfile.PAX_FORMAT, [member("big", b"y" * 600, {"size": "600"}), member("next", b"z")]), "big"
    ),
}


def members_by_tarfile(data: bytes) -> list[tuple[str, int, bytes, dict[str, str], bytes]]:
    with tarfile.open(fileobj=io.BytesIO(data), mode="r|") as archive:
        return [
            (i.name, i.size, i.type, dict(i.pax_headers), archive.extractfile(i).read() if i.isfile() else b"")  # type: ignore[union-attr]
            for i in archive
        ]


@pytest.mark.parametrize("name", ARCHIVES)
@pytest.mark.parametrize("piece", [7, 4096, 1 << 20])
def test_the_reader_reads_every_member_as_tarfile_does(name: str, piece: int) -> None:
    data = ARCHIVES[name]
    got = []
    with object_sets.TarReader(io.BytesIO(data)) as archive:
        while (info := archive.next()) is not None:
            body = bytearray()
            if info.isfile():
                f = archive.extractfile(info)
                if piece == 7:
                    buf = bytearray(piece)
                    while n := f.readinto(buf):
                        body += buf[:n]
                else:
                    while chunk := f.read(piece):
                        body += chunk
            got.append((info.name, info.size, info.type, dict(info.pax_headers), bytes(body)))
    assert got == members_by_tarfile(data)


@pytest.mark.parametrize("name", ARCHIVES)
def test_the_reader_skips_what_a_caller_leaves_unread(name: str) -> None:
    data = ARCHIVES[name]
    with object_sets.TarReader(io.BytesIO(data)) as archive:
        names: list[str] = []
        while (info := archive.next()) is not None:
            if info.isfile() and info.size > 1:
                assert archive.extractfile(info).read(1) == members_by_tarfile(data)[len(names)][4][:1]
            names.append(info.name)
    assert names == [m[0] for m in members_by_tarfile(data)]


@pytest.mark.parametrize(
    "cut",
    [
        pytest.param(lambda d: d[: d.index(BODIES[4][:64]) + 1000], id="inside a body"),
        pytest.param(lambda d: d[: d.index(BODIES[4][:64]) - 100], id="inside a header"),
        pytest.param(lambda d: d[: d.index(BODIES[3]) + len(BODIES[3]) + 100], id="inside the padding"),
        pytest.param(lambda d: d[:1536] + b"\x01" * 512 + d[2048:], id="a broken header"),
    ],
)
def test_the_reader_fails_on_a_cut_or_broken_archive(cut: Any) -> None:
    def read_whole(data: bytes) -> None:
        with object_sets.TarReader(io.BytesIO(data)) as archive:
            while (info := archive.next()) is not None:
                if info.isfile():
                    archive.extractfile(info).read()

    with pytest.raises(object_sets.StepError):
        read_whole(cut(ARCHIVES["pax records"]))


class NoBucket:
    name = "b"

    def keys(self) -> Iterator[str]:
        return iter(())


@pytest.mark.parametrize("command", ["restore", "verify", "list"])
def test_restore_verify_and_list_read_through_the_reader(
    command: str, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    def refused(*_: Any, **__: Any) -> None:
        raise AssertionError("tarfile reads the archive")

    # an index of another format: each command fails on it, after the reader read it
    stream = io.BytesIO(read_back({"index.json": b"{}"}))
    monkeypatch.setattr(tarfile, "open", refused)
    if command == "list":
        monkeypatch.setattr(sys, "stdin", type("Stdin", (), {"buffer": stream})())
        assert object_sets.main(["list"]) == 1
        assert "of another format" in capsys.readouterr().err
        return

    def run() -> object:
        if command == "restore":
            return object_sets.restore(NoBucket(), stream, existing=True, max_objects=None, max_bytes=None)
        return object_sets.verify(NoBucket(), stream, set())

    with pytest.raises(object_sets.StepError, match="of another format"):
        run()


# Checks: every object hashed against its SHA-256, with more than one CPU beside the thread that reads the archive.


def checked(data: bytes, workers: int, written: dict[str, bytes] | None = None) -> list[str]:
    """Checks every member of a read-back against its PAX SHA-256 record with Checks; returns the checked names."""
    names = []
    with object_sets.TarReader(io.BytesIO(data)) as archive, object_sets.Checks(workers) as checks:
        while (info := archive.next()) is not None:
            entry = {"member": info.name, "size": info.size}
            sink = None
            if written is not None:
                written[info.name] = b""

                def sink(chunk: Any, name: str = info.name) -> None:
                    written[name] += bytes(chunk)

            checks.check(entry, archive.extractfile(info), info.pax_headers["YOINK.sha256"], sink)
            names.append(info.name)
    return names


@pytest.mark.parametrize("workers", [1, 4])
def test_checks_hash_every_object_and_hand_on_its_bytes(workers: int) -> None:
    written: dict[str, bytes] = {}
    names = checked(ARCHIVES["pax records"], workers, written)
    assert names == [f"objects/{i:064x}" for i in range(len(BODIES))]
    assert list(written.values()) == BODIES


@pytest.mark.parametrize("workers", [1, 4])
def test_checks_fail_on_an_object_that_differs_from_its_sha256(workers: int) -> None:
    with pytest.raises(object_sets.StepError, match=f"objects/{4:064x} differs from its SHA-256"):
        checked(corrupt(ARCHIVES["pax records"], BODIES[4][1000:1064]), workers)


@pytest.mark.parametrize("workers", [1, 4])
def test_checks_end_on_an_archive_that_ends_inside_an_object(workers: int) -> None:
    data = ARCHIVES["pax records"]
    with pytest.raises(object_sets.StepError, match="ends inside a member"):
        checked(data[: data.index(BODIES[4][:64]) + (2 << 20)], workers)


@pytest.mark.parametrize(
    ("affinity", "cpu_max", "cpus"),
    [(16, "max 100000\n", 16), (16, "100000 100000\n", 1), (16, "250000 100000\n", 2), (2, "800000 100000\n", 2), (16, None, 16)],
)
def test_the_cpus_are_the_affinity_within_the_cgroups_quota(
    affinity: int, cpu_max: str | None, cpus: int, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(os, "process_cpu_count", lambda: affinity)
    limit = tmp_path / "cpu.max"
    if cpu_max is not None:
        limit.write_text(cpu_max, encoding="utf-8")
    assert object_sets.available_cpus(limit) == cpus


# The archive writer (TarWriter) writes what tarfile's stream mode writes in the PAX format, byte for byte, with each
# body copied straight from its source in pieces of 1 MiB.

WRITTEN = {
    "objects": [member(f"objects/{i:064x}", b, {"YOINK.sha256": hashlib.sha256(b).hexdigest()}) for i, b in enumerate(BODIES)],
    "index first": [member("index.json", b'{"format": 1}'), member("objects/" + "c" * 64, b"z" * 10000)],
    "long and non-ascii names": [member("objects/" + "a" * 200, b"long"), member("objekte/größe", b"umlaut")],
    "a whole record": [member("r", bytes(10240 - 3 * 512))],
    "nothing": [],
}


def tarfile_wrote(members: list[tuple[tarfile.TarInfo, bytes]]) -> bytes:
    return tarred(tarfile.PAX_FORMAT, members)


@pytest.mark.parametrize("name", WRITTEN)
def test_the_writer_writes_what_tarfile_writes(name: str) -> None:
    out = io.BytesIO()
    with object_sets.TarWriter(out) as archive:
        for info, body in WRITTEN[name]:
            archive.addfile(info, io.BytesIO(body))
    assert out.getvalue() == tarfile_wrote(WRITTEN[name])


def test_the_writer_fails_on_a_body_shorter_than_its_header() -> None:
    info, _ = member("short", b"12345")
    with pytest.raises(OSError, match="unexpected end of data"), object_sets.TarWriter(io.BytesIO()) as archive:
        archive.addfile(info, io.BytesIO(b"123"))


def test_a_capture_writes_through_the_writer(s3: tuple[FakeS3, str], tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    fake, endpoint = s3
    source(fake)
    expected = capture(endpoint, tmp_path)

    def refused(*_: Any, **__: Any) -> None:
        raise AssertionError("tarfile writes the archive")

    monkeypatch.setattr(tarfile, "open", refused)
    assert capture(endpoint, tmp_path) == expected
    scratch = tmp_path / "scratch"
    scratch.mkdir()
    monkeypatch.undo()
    expected_directory = capture_directory(endpoint, scratch)
    monkeypatch.setattr(tarfile, "open", refused)
    assert capture_directory(endpoint, scratch) == expected_directory


def test_check_digest_checks_one_object_where_it_is_read() -> None:
    data = ARCHIVES["pax records"]
    with object_sets.TarReader(io.BytesIO(corrupt(data, BODIES[4][1000:1064]))) as archive:
        while (info := archive.next()) is not None:
            entry = {"member": info.name, "size": info.size}
            hashing = object_sets.Hashing(archive.extractfile(info), info.size)
            if info.name.endswith("4"):
                with pytest.raises(object_sets.StepError, match="differs from its SHA-256"):
                    object_sets.check_digest(entry, hashing, info.pax_headers["YOINK.sha256"])
            else:
                object_sets.check_digest(entry, hashing, info.pax_headers["YOINK.sha256"])


# YOINK_STDIN_LISTING: the listing of the directory artifact on standard input, which the platform checked against the
# point's record and checks every byte it hands on against. An object it lists with the index's size and SHA-256 is
# read through without hashing it again.


def listing_file(tmp_path: Path, files: dict[str, bytes]) -> dict[str, str]:
    path = tmp_path / "listing.json"
    entries = [{"path": p, "size": len(b), "digest": "sha256:" + hashlib.sha256(b).hexdigest()} for p, b in sorted(files.items())]
    path.write_text(json.dumps({"files": entries}), encoding="utf-8")
    return {"YOINK_STDIN_LISTING": str(path)}


def test_the_stdin_listing_comes_from_the_environment(tmp_path: Path) -> None:
    assert object_sets.read_stdin_listing({}) == {}
    env = listing_file(tmp_path, {"objects/a": b"abc"})
    assert object_sets.read_stdin_listing(env) == {
        "objects/a": object_sets.Listed(3, "sha256:" + hashlib.sha256(b"abc").hexdigest())
    }


@pytest.mark.parametrize("workers", [1, 4])
def test_checks_read_a_listed_object_through_without_hashing_it(workers: int, monkeypatch: pytest.MonkeyPatch) -> None:
    body = b"bytes the platform checked"
    listed = {"objects/x": object_sets.Listed(len(body), "sha256:" + hashlib.sha256(body).hexdigest())}
    handed: list[bytes] = []

    def no_hash(*_: Any) -> None:
        raise AssertionError("a listed object was hashed")

    monkeypatch.setattr(hashlib, "sha256", no_hash)
    with object_sets.Checks(workers, listed) as checks:
        checks.check(
            {"member": "objects/x", "size": len(body)},
            io.BytesIO(body),
            listed["objects/x"].digest[7:],
            lambda c: handed.append(bytes(c)),
        )
    assert b"".join(handed) == body


@pytest.mark.parametrize("workers", [1, 4])
def test_checks_fail_on_an_object_whose_listing_differs_from_its_sha256(workers: int) -> None:
    body = b"bytes"
    listed = {"objects/x": object_sets.Listed(len(body), "sha256:" + hashlib.sha256(b"other").hexdigest())}
    with pytest.raises(object_sets.StepError, match="differs from its SHA-256"), object_sets.Checks(workers, listed) as checks:
        checks.check({"member": "objects/x", "size": len(body)}, io.BytesIO(body), hashlib.sha256(body).hexdigest())


@pytest.mark.parametrize("workers", [1, 4])
def test_checks_hash_an_object_the_listing_does_not_name(workers: int) -> None:
    body = b"bytes"
    with pytest.raises(object_sets.StepError, match="differs from its SHA-256"), object_sets.Checks(workers, {}) as checks:
        checks.check({"member": "objects/x", "size": len(body)}, io.BytesIO(body), hashlib.sha256(b"other").hexdigest())


def test_restore_and_verify_trust_the_stdin_listing(
    s3: tuple[FakeS3, str], tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, endpoint = s3
    source(fake)
    scratch = tmp_path / "scratch"
    scratch.mkdir()
    files = point_files(capture_directory(endpoint, scratch))
    stream = read_back(files)
    listed = object_sets.read_stdin_listing(listing_file(tmp_path, files))
    objects = len(files) - 1  # beside the index
    through: list[str] = []
    real = object_sets.Checks.through

    def counted(self: Any, entry: dict[str, Any], body: Any, sink: Any) -> None:
        through.append(entry["member"])
        real(self, entry, body, sink)

    def no_hash(*_: Any) -> None:
        raise AssertionError("a listed object was hashed")

    monkeypatch.setattr(object_sets.Checks, "through", counted)
    monkeypatch.setattr(object_sets.Checks, "hash", no_hash)
    target = bucket(endpoint, "target")
    keys = object_sets.restore(target, io.BytesIO(stream), existing=False, max_objects=1, max_bytes=None, listed=listed)
    assert len(keys) == 1
    assert len(through) == objects - 1
    through.clear()
    assert object_sets.verify(target, io.BytesIO(stream), set(keys), listed=listed) == 1
    assert len(through) == objects
