#!/usr/bin/env python3
"""Publish a release's binaries and checksums to a file repository of the hosting (a generic file repository that takes a PUT of
each file), from where machines read them without a GitLab token, which the release assets of a private project
need.

Runs in the pipeline of a protected release tag only and refuses any other ref. The job's ID token (RELEASE_ID_TOKEN) is
exchanged at RELEASE_TOKEN_URL for a token that may write the repository; each file goes to
`PUT <RELEASE_FILES_URL>/<program>/<version>/<file>` and is served at `<RELEASE_DOWNLOAD_URL>/<program>/<version>/<file>`. A
release is immutable: an upload that answers 409 counts as published only when the repository serves these very bytes, so a
retried job publishes the missing files and fails on a file that differs.

The tokens never reach an output: errors name the call and its status.

Environment: CI_COMMIT_TAG, CI_COMMIT_REF_PROTECTED, RELEASE_ID_TOKEN, RELEASE_TOKEN_URL, RELEASE_FILES_URL,
RELEASE_DOWNLOAD_URL. Usage: scripts/publish_release.py [--dist dist]
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import sys
import urllib.error
import urllib.request
from http import HTTPStatus
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import build_release

PROGRAM = build_release.PROGRAM
TAG = re.compile(r"^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$")
TIMEOUT = 300


class PublishError(Exception):
    """A refusal or a failed call, whose message holds no credential."""


def check_ref(tag: str | None, protected: str | None) -> str:
    """The version of the protected release tag this pipeline runs for; anything else is refused."""
    if not tag or not TAG.match(tag):
        raise PublishError(f"{tag or 'no tag'} is no release tag vX.Y.Z: only a release publishes")
    if protected != "true":
        raise PublishError(f"the tag {tag} is not protected: only a protected pipeline publishes")
    return tag.removeprefix("v")


def setting(environment: dict[str, str], name: str) -> str:
    """A setting the hosting gives the job; its absence is a refusal."""
    value = environment.get(name, "").rstrip("/")
    if not value:
        raise PublishError(f"the job has no {name}")
    return value


def download_url(base: str, version: str, name: str) -> str:
    """Where machines read a published file, below the repository's download address."""
    return f"{base}/{PROGRAM}/{version}/{name}"


def files_of(dist: Path, version: str) -> list[Path]:
    """The release's files in dist: every binary and the checksum file of exactly this version."""
    found = sorted(path for path in dist.glob(f"{PROGRAM}_*") if path.is_file())
    stale = [path.name for path in found if not path.name.startswith(f"{PROGRAM}_{version}_")]
    if stale:
        raise PublishError(f"not files of version {version}: {', '.join(stale)}")
    if not any(path.name.endswith("SHA256SUMS") for path in found):
        raise PublishError(f"no checksum file of version {version} in {dist}")
    return found


def request(url: str, *, method: str, headers: dict[str, str], data: bytes | None = None) -> tuple[int, bytes]:
    """One request; any HTTP status comes back, a connection failure is a PublishError."""
    if not url.startswith("https://"):
        raise PublishError("the repository is reached over https only")
    call = urllib.request.Request(url, data=data, method=method, headers=headers)
    try:
        with urllib.request.urlopen(call, timeout=TIMEOUT) as reply:
            return int(reply.status), bytes(reply.read())
    except urllib.error.HTTPError as error:
        return error.code, error.read()
    except OSError as error:
        raise PublishError(f"{method} {url.split('?', maxsplit=1)[0]}: {type(error).__name__}") from error


def registry_token(token_url: str, id_token: str | None) -> str:
    """The repository token that the job's ID token is worth."""
    if not id_token:
        raise PublishError("the job has no RELEASE_ID_TOKEN")
    status, body = request(token_url, method="POST", headers={"Authorization": f"Bearer {id_token}"}, data=b"")
    if status != HTTPStatus.OK:
        raise PublishError(f"the registry refused the job's ID token ({status})")
    try:
        return str(json.loads(body)["access_token"])
    except (ValueError, KeyError) as error:
        raise PublishError("the registry's token answer holds no access_token") from error


def upload(files_url: str, download: str, token: str, version: str, path: Path) -> str:
    """One file; `published`, or `exists` when the repository already serves these very bytes."""
    data = path.read_bytes()
    url = f"{files_url}/{PROGRAM}/{version}/{path.name}"
    headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/octet-stream"}
    status, body = request(url, method="PUT", headers=headers, data=data)
    if status in (HTTPStatus.OK, HTTPStatus.CREATED):
        return "published"
    if status == HTTPStatus.CONFLICT:
        served, held = request(download_url(download, version, path.name), method="GET", headers={})
        if served == HTTPStatus.OK and hashlib.sha256(held).digest() == hashlib.sha256(data).digest():
            return "exists"
        raise PublishError(f"{path.name}: the repository holds other bytes for {version}: a release is immutable")
    raise PublishError(f"{path.name}: the upload answered {status} {body[:120]!r}")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=(__doc__ or "").split("\n\n", maxsplit=1)[0])
    parser.add_argument("--dist", type=Path, default=Path(__file__).resolve().parent.parent / "dist")
    args = parser.parse_args(argv)
    try:
        environment = dict(os.environ)
        version = check_ref(environment.get("CI_COMMIT_TAG"), environment.get("CI_COMMIT_REF_PROTECTED"))
        files_url, download = setting(environment, "RELEASE_FILES_URL"), setting(environment, "RELEASE_DOWNLOAD_URL")
        files = files_of(args.dist, version)
        token = registry_token(setting(environment, "RELEASE_TOKEN_URL"), environment.get("RELEASE_ID_TOKEN"))
        for path in files:
            print(
                f"{path.name}: {upload(files_url, download, token, version, path)} {download_url(download, version, path.name)}"
            )
    except PublishError as error:
        print(f"ERROR {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
