#!/usr/bin/env python3
"""Create the GitLab release of a tag vX.Y.Z: its changelog entry as the description, the image with its digest, and as assets
the binaries and checksums that the tag pipeline built (the job build-release's never-expiring artifacts).

Runs with the job's token (CI_JOB_TOKEN), which may create the release of the pipeline's own tag and read its jobs, and, where
the hosting gives the job an ID token for its registry (RELEASE_ID_TOKEN) and the URL that exchanges it for a registry token
(REGISTRY_TOKEN_URL), with read access to the registry for the image's digest. A release that exists already is left as it is,
so a retried job passes. An image whose digest cannot be read is named without one: the release is still created, and the
digest is in the build-image-release job's log (`pushing manifest for`). RELEASE_INSTALL_NOTE, when the hosting sets it, is
the release's paragraph on how operators get the program.

Environment: CI_API_V4_URL, CI_PROJECT_ID, CI_PROJECT_URL, CI_PIPELINE_ID, CI_COMMIT_TAG, CI_JOB_TOKEN, CONTAINER_REGISTRY_RELEASE,
RELEASE_ID_TOKEN, REGISTRY_TOKEN_URL, RELEASE_INSTALL_NOTE. Usage: scripts/gitlab_release.py
"""

from __future__ import annotations

import base64
import json
import os
import sys
import urllib.error
import urllib.request
from http import HTTPStatus
from pathlib import Path
from typing import Any

sys.path.insert(0, str(Path(__file__).resolve().parent))
import build_release
import check_release
import publish_release

HTTP_CONFLICT = 409
BUILD_JOB = "build-release"
TIMEOUT = 30
MANIFESTS = (
    "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, "
    "application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json"
)


def api(path: str, *, data: dict[str, Any] | None = None) -> Any:
    """One call of the GitLab API with the job's token; the answer's JSON."""
    headers = {"JOB-TOKEN": os.environ["CI_JOB_TOKEN"], "Content-Type": "application/json"}
    payload = json.dumps(data).encode() if data is not None else None
    request = urllib.request.Request(
        f"{os.environ['CI_API_V4_URL']}/projects/{os.environ['CI_PROJECT_ID']}{path}",
        data=payload,
        method="POST" if data is not None else "GET",
        headers=headers,
    )
    with urllib.request.urlopen(request, timeout=TIMEOUT) as response:
        return json.load(response)


def asset_links(project_url: str, job_id: int, names: list[str]) -> list[dict[str, str]]:
    """Links to the binaries and the checksums in the build job's artifacts."""
    return [
        {"name": name, "url": f"{project_url}/-/jobs/{job_id}/artifacts/raw/dist/{name}", "link_type": "package"}
        for name in names
    ]


def image_digest(image: str, tag: str, id_token: str | None, token_url: str | None) -> str | None:
    """The digest of the pushed image, read from the registry with the job's ID token; None where it cannot be read."""
    if not id_token or not token_url or "/" not in image:
        return None
    host, repository = image.split("/", maxsplit=1)
    try:
        status, answer = publish_release.request(
            token_url, method="POST", headers={"Authorization": f"Bearer {id_token}"}, data=b""
        )
        if status != HTTPStatus.OK:
            return None
        token = json.loads(answer)
        auth = base64.b64encode(f"{token['username']}:{token['access_token']}".encode()).decode()
        call = urllib.request.Request(
            f"https://{host}/v2/{repository}/manifests/{tag}",
            method="HEAD",
            headers={"Authorization": f"Basic {auth}", "Accept": MANIFESTS},
        )
        with urllib.request.urlopen(call, timeout=TIMEOUT) as reply:
            digest = reply.headers.get("Docker-Content-Digest")
    except (publish_release.PublishError, OSError, ValueError, KeyError):
        return None
    return digest if digest and digest.startswith("sha256:") else None


def pinned(image: str, tag: str, digest: str | None) -> str:
    """The image as the release names it: with its digest, or where to find the digest."""
    if digest:
        return f"{image}:{tag}@{digest}"
    return f"{image}:{tag} (digest: the build-image-release job's log, `pushing manifest for`)"


def body(tag: str, notes: str, links: list[dict[str, str]], image: str, install: str = "") -> dict[str, Any]:
    """The release: the changelog entry, the install paragraph when the hosting gives one, the image and the binaries."""
    version = tag.removeprefix("v")
    section = (
        "\n\n### Install\n\n"
        + (f"{install.strip()}\n\n" if install.strip() else "")
        + f"Image: `{image}`\n\n"
        + f"Binaries: {', '.join(f'`{path}`' for path in sorted(link['name'] for link in links))}"
    )
    return {
        "tag_name": tag,
        "name": f"{build_release.PROGRAM} {version}",
        "description": notes + section,
        "assets": {"links": links},
    }


def main() -> int:
    tag = os.environ["CI_COMMIT_TAG"]
    version = tag.removeprefix("v")
    notes = check_release.notes(version)
    if not notes:
        print(f"ERROR CHANGELOG.md has no entry for {tag}", file=sys.stderr)
        return 1
    jobs = api(f"/pipelines/{os.environ['CI_PIPELINE_ID']}/jobs?per_page=100")
    build = [job for job in jobs if job["name"] == BUILD_JOB]
    if len(build) != 1:
        print(f"ERROR the pipeline has {len(build)} jobs named {BUILD_JOB}", file=sys.stderr)
        return 1
    names = sorted(path.name for path in Path("dist").iterdir())
    links = asset_links(os.environ["CI_PROJECT_URL"], build[0]["id"], names)
    image = (
        os.environ["CONTAINER_REGISTRY_RELEASE"].lower() + "/" + os.environ.get("CI_PROJECT_NAME", build_release.PROGRAM).lower()
    )
    digest = image_digest(image, tag, os.environ.get("RELEASE_ID_TOKEN"), os.environ.get("REGISTRY_TOKEN_URL"))
    print(f"image {image}:{tag} {digest or 'without a digest'}")
    try:
        created = api(
            "/releases", data=body(tag, notes, links, pinned(image, tag, digest), os.environ.get("RELEASE_INSTALL_NOTE", ""))
        )
        print(f"release {tag}: {created['_links']['self']}")
    except urllib.error.HTTPError as error:
        if error.code == HTTP_CONFLICT:
            print(f"release {tag} exists already: left as it is")
            return 0
        print(f"ERROR creating the release {tag}: HTTP {error.code} {error.read()[:300]!r}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
