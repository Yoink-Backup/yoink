#!/usr/bin/env python3
"""Put a release's binaries into a collection: a GitLab project from which the hosting's own tool installs programs on
operators' workstations (docs/releasing.md "Publishing elsewhere").

The six binaries go to `<COLLECTION_FOLDER>/<program>_<os>_<arch>[.exe]` of the project COLLECTION_PROJECT as Git LFS
objects, under names without the version, so the collection keeps naming the same files; `<COLLECTION_FOLDER>/VERSION` names
the version, and `.gitattributes` stores the binaries, not VERSION, with Git LFS. The script reads the files from the
release's file repository (RELEASE_DOWNLOAD_URL, scripts/publish_release.py) and checks each against the release's
SHA256SUMS, uploads them through the collection's Git LFS batch API, commits the pointer files to a branch `<program>-X.Y.Z`
(no slash: some server hooks refuse a bot's branch with one) and opens a merge request, with the label COLLECTION_MERGE_LABEL
when one is set.

The version is the tag's in a release tag's pipeline, and the newest GitLab release on main, which also brings a release
whose tag pipeline did not reach this job. Nothing happens when the collection already holds that version or a newer one, or
when a merge request of the branch exists in any state: a merge request that a person closed stays closed.

The collection's project access token (COLLECTION_TOKEN, a protected variable: main and the release tags only) never
reaches an output: errors name the call and its status.

Environment: COLLECTION_TOKEN, COLLECTION_PROJECT, COLLECTION_FOLDER, COLLECTION_MERGE_LABEL, RELEASE_DOWNLOAD_URL,
CI_SERVER_URL, CI_API_V4_URL, CI_PROJECT_ID, CI_PROJECT_URL, CI_JOB_TOKEN, CI_COMMIT_TAG, CI_COMMIT_REF_PROTECTED.
Usage: scripts/collection_release.py
"""

from __future__ import annotations

import base64
import hashlib
import json
import os
import re
import sys
import urllib.parse
from dataclasses import dataclass
from http import HTTPStatus
from pathlib import Path
from typing import Any

sys.path.insert(0, str(Path(__file__).resolve().parent))
import build_release
import publish_release

ATTRIBUTES_FILE = ".gitattributes"
TARGET = "main"
# The first release under the program's present name: earlier releases were published under a former name, whose files lie
# in folders of that name, so they never come into this folder.
FIRST_RELEASE = "0.27.0"
LFS_MEDIA_TYPE = "application/vnd.git-lfs+json"
SUMS_LINE = re.compile(r"^(?P<digest>[0-9a-f]{64}) [ *](?P<name>\S+)$")

request = publish_release.request


class CollectionError(Exception):
    """A refusal or a failed call, whose message holds no credential."""


@dataclass(frozen=True)
class Settings:
    """Where the collection is and what it is given: the hosting's settings of the job."""

    project: str  # the collection's project path
    folder: str  # the program's folder in it
    label: str  # the merge request's label, "" for none
    download: str  # the release's file repository (scripts/publish_release.py)

    @property
    def version_file(self) -> str:
        return f"{self.folder}/VERSION"

    @property
    def attributes_line(self) -> str:
        """The binaries only: VERSION is a plain file, which a pattern for the whole folder would claim as an LFS pointer."""
        return f"{self.folder}/{build_release.PROGRAM}_* filter=lfs diff=lfs merge=lfs -text"

    @classmethod
    def of(cls, environment: dict[str, str]) -> Settings:
        missing = [
            name for name in ("COLLECTION_PROJECT", "COLLECTION_FOLDER", "RELEASE_DOWNLOAD_URL") if not environment.get(name)
        ]
        if missing:
            raise CollectionError(f"the job has no {', '.join(missing)}")
        return cls(
            project=environment["COLLECTION_PROJECT"].strip("/"),
            folder=environment["COLLECTION_FOLDER"].strip("/"),
            label=environment.get("COLLECTION_MERGE_LABEL", ""),
            download=environment["RELEASE_DOWNLOAD_URL"].rstrip("/"),
        )


def collection_name(goos: str, goarch: str) -> str:
    """The binary's name in the collection: the release's name without the version."""
    return f"{build_release.PROGRAM}_{goos}_{goarch}" + (".exe" if goos == "windows" else "")


def parse_sums(text: str) -> dict[str, str]:
    """The SHA-256 of each file of a SHA256SUMS file."""
    sums = {}
    for line in text.splitlines():
        match = SUMS_LINE.match(line.strip())
        if match:
            sums[match.group("name")] = match.group("digest")
    return sums


def pointer(data: bytes) -> str:
    """The Git LFS pointer file of these bytes."""
    return f"version https://git-lfs.github.com/spec/v1\noid sha256:{hashlib.sha256(data).hexdigest()}\nsize {len(data)}\n"


def with_attributes(current: str, line: str) -> str | None:
    """`.gitattributes` with the binaries' Git LFS line, or None when it has the line already."""
    if line in current.splitlines():
        return None
    return (current if not current or current.endswith("\n") else current + "\n") + line + "\n"


def semver(version: str) -> tuple[int, int, int]:
    if not build_release.SEMVER.match(version):
        raise CollectionError(f"{version!r} is no X.Y.Z version")
    major, minor, patch = (int(part) for part in version.split("."))
    return major, minor, patch


def newer(candidate: str, current: str | None) -> bool:
    """Whether the candidate is newer than what the collection holds (None: nothing yet)."""
    return current is None or semver(candidate) > semver(current)


def call(url: str, *, method: str = "GET", headers: dict[str, str], body: Any = None) -> tuple[int, Any]:
    """One JSON call; the status and the decoded answer (None when the answer is no JSON)."""
    data = json.dumps(body).encode() if body is not None else None
    status, answer = request(url, method=method, headers={"Content-Type": "application/json", **headers}, data=data)
    try:
        return status, json.loads(answer) if answer else None
    except ValueError:
        return status, None


def expect(status: int, what: str, *accepted: int) -> None:
    if status not in (accepted or (HTTPStatus.OK,)):
        raise CollectionError(f"{what} answered {status}")


def target_version(environment: dict[str, str]) -> str:
    """The release tag's version, or on main the newest GitLab release's."""
    tag = environment.get("CI_COMMIT_TAG")
    if tag:
        try:
            return publish_release.check_ref(tag, environment.get("CI_COMMIT_REF_PROTECTED"))
        except publish_release.PublishError as error:
            raise CollectionError(str(error)) from error
    url = f"{environment['CI_API_V4_URL']}/projects/{environment['CI_PROJECT_ID']}/releases?per_page=1"
    status, releases = call(url, headers={"JOB-TOKEN": environment["CI_JOB_TOKEN"]})
    expect(status, "the list of releases")
    if not releases:
        raise CollectionError("the project has no release yet")
    tag = str(releases[0]["tag_name"])
    if not publish_release.TAG.match(tag):
        raise CollectionError(f"the newest release {tag} is no release tag vX.Y.Z")
    return tag.removeprefix("v")


def release_files(settings: Settings, version: str) -> dict[str, bytes]:
    """The release's binaries by their names in the collection, each checked against the release's SHA256SUMS."""
    sums_url = publish_release.download_url(settings.download, version, build_release.sums_name(version))
    status, sums_file = request(sums_url, method="GET", headers={})
    expect(status, f"the checksums of {version}")
    sums = parse_sums(sums_file.decode())
    files = {}
    for goos, goarch in build_release.PLATFORMS:
        name = build_release.binary_name(version, goos, goarch)
        status, data = request(publish_release.download_url(settings.download, version, name), method="GET", headers={})
        expect(status, name)
        if name not in sums:
            raise CollectionError(f"{name} is not in the checksums of {version}")
        if hashlib.sha256(data).hexdigest() != sums[name]:
            raise CollectionError(f"{name} does not match its checksum")
        files[f"{settings.folder}/{collection_name(goos, goarch)}"] = data
    return files


class Collection:
    """The collection's API and Git LFS batch API, with its project access token."""

    def __init__(self, server: str, token: str, settings: Settings) -> None:
        self.server, self.settings = server.rstrip("/"), settings
        self.api = f"{self.server}/api/v4/projects/{urllib.parse.quote(settings.project, safe='')}"
        self.headers = {"PRIVATE-TOKEN": token}
        basic = base64.b64encode(f"{build_release.PROGRAM}:{token}".encode()).decode()
        self.lfs_headers = {"Authorization": f"Basic {basic}", "Accept": LFS_MEDIA_TYPE, "Content-Type": LFS_MEDIA_TYPE}

    def file(self, path: str) -> str | None:
        """A file of the target branch, None when it is missing."""
        url = f"{self.api}/repository/files/{urllib.parse.quote(path, safe='')}/raw?ref={TARGET}"
        status, answer = request(url, method="GET", headers=self.headers)
        if status == HTTPStatus.NOT_FOUND:
            return None
        expect(status, path)
        return answer.decode()

    def folder(self) -> set[str]:
        """The paths in the target branch's folder."""
        folder = self.settings.folder
        status, entries = call(f"{self.api}/repository/tree?path={folder}&ref={TARGET}&per_page=100", headers=self.headers)
        if status == HTTPStatus.NOT_FOUND:
            return set()
        expect(status, f"the tree of {folder}")
        return {str(entry["path"]) for entry in entries or [] if entry.get("type") == "blob"}

    def merge_requests(self, branch: str) -> list[dict[str, Any]]:
        url = f"{self.api}/merge_requests?state=all&source_branch={urllib.parse.quote(branch, safe='')}"
        status, found = call(url, headers=self.headers)
        expect(status, f"the merge requests of {branch}")
        return list(found or [])

    def branch_exists(self, branch: str) -> bool:
        status, _ = call(f"{self.api}/repository/branches/{urllib.parse.quote(branch, safe='')}", headers=self.headers)
        if status == HTTPStatus.NOT_FOUND:
            return False
        expect(status, f"the branch {branch}")
        return True

    def upload(self, files: dict[str, bytes]) -> None:
        """Every file as a Git LFS object; objects the server holds already are left alone."""
        objects = {hashlib.sha256(data).hexdigest(): data for data in files.values()}
        body = {
            "operation": "upload",
            "transfers": ["basic"],
            "objects": [{"oid": oid, "size": len(data)} for oid, data in objects.items()],
        }
        url = f"{self.server}/{self.settings.project}.git/info/lfs/objects/batch"
        status, answer = call(url, method="POST", headers=self.lfs_headers, body=body)
        expect(status, "the Git LFS batch request")
        for item in (answer or {}).get("objects", []):
            oid = str(item.get("oid"))
            if "error" in item or oid not in objects:
                raise CollectionError(f"the Git LFS batch request refused {oid}: {item.get('error', {}).get('message', '')}")
            actions = item.get("actions") or {}
            if "upload" in actions:
                action = actions["upload"]
                # GitLab asks for a chunked upload, but the request sends the whole object with its length
                headers = {
                    "Content-Type": "application/octet-stream",
                    **{key: value for key, value in action.get("header", {}).items() if key.lower() != "transfer-encoding"},
                }
                status, _ = request(str(action["href"]), method="PUT", headers=headers, data=objects[oid])
                expect(status, f"the upload of {oid}", HTTPStatus.OK, HTTPStatus.CREATED)
            if "verify" in actions:
                action = actions["verify"]
                headers = {**self.lfs_headers, **action.get("header", {})}
                status, _ = call(
                    str(action["href"]), method="POST", headers=headers, body={"oid": oid, "size": len(objects[oid])}
                )
                expect(status, f"the verification of {oid}")

    def commit(self, branch: str, message: str, actions: list[dict[str, str]]) -> None:
        body = {"branch": branch, "start_branch": TARGET, "commit_message": message, "actions": actions}
        status, _ = call(f"{self.api}/repository/commits", method="POST", headers=self.headers, body=body)
        expect(status, f"the commit to {branch}", HTTPStatus.CREATED)

    def open_merge_request(self, branch: str, title: str, description: str) -> str:
        body = {
            "source_branch": branch,
            "target_branch": TARGET,
            "title": title,
            "description": description,
            "remove_source_branch": True,
            **({"labels": self.settings.label} if self.settings.label else {}),
        }
        status, created = call(f"{self.api}/merge_requests", method="POST", headers=self.headers, body=body)
        expect(status, f"the merge request of {branch}", HTTPStatus.CREATED)
        return str((created or {}).get("web_url", ""))


def changes(
    settings: Settings, files: dict[str, bytes], present: set[str], attributes: str | None, version: str
) -> list[dict[str, str]]:
    """The commit's actions: a pointer file per binary, the version file and, where it lacks the line, `.gitattributes`."""
    actions = [
        {"action": "update" if path in present else "create", "file_path": path, "content": pointer(data)}
        for path, data in sorted(files.items())
    ]
    version_file = settings.version_file
    actions.append(
        {"action": "update" if version_file in present else "create", "file_path": version_file, "content": f"{version}\n"}
    )
    updated = with_attributes(attributes or "", settings.attributes_line)
    if updated is not None:
        actions.append({"action": "create" if attributes is None else "update", "file_path": ATTRIBUTES_FILE, "content": updated})
    return actions


def description(version: str, files: dict[str, bytes], source: str) -> str:
    listed = "\n".join(f"- `{path}`: `{hashlib.sha256(data).hexdigest()}`" for path, data in sorted(files.items()))
    return (
        f"{build_release.PROGRAM} {version} for operators' workstations, from the release pipeline of {source} "
        f"([release v{version}]({source}/-/releases/v{version})). The binaries are Git LFS objects; each SHA-256 below is the "
        f"release's `SHA256SUMS` entry, checked before the upload.\n\n{listed}\n"
    )


def publish(environment: dict[str, str]) -> str:
    """What the run did, in one line."""
    token = environment.get("COLLECTION_TOKEN")
    if not token:
        raise CollectionError("the job has no COLLECTION_TOKEN (a protected variable: main and the release tags only)")
    settings = Settings.of(environment)
    version = target_version(environment)
    if semver(version) < semver(FIRST_RELEASE):
        return f"{version} was released under a former name: nothing to do before {build_release.PROGRAM} {FIRST_RELEASE}"
    collection = Collection(environment["CI_SERVER_URL"], token, settings)
    current = collection.file(settings.version_file)
    current = current.strip() if current is not None else None
    if not newer(version, current):
        return f"the collection holds {build_release.PROGRAM} {current}: nothing to do for {version}"
    branch = f"{build_release.PROGRAM}-{version}"
    existing = collection.merge_requests(branch)
    if existing:
        return f"{branch} has a merge request already ({existing[0].get('state')}): {existing[0].get('web_url')}"
    files = release_files(settings, version)
    title = f"feat({build_release.PROGRAM}): {build_release.PROGRAM} {version}"
    if not collection.branch_exists(branch):
        collection.upload(files)
        actions = changes(settings, files, collection.folder(), collection.file(ATTRIBUTES_FILE), version)
        collection.commit(branch, title, actions)
    url = collection.open_merge_request(branch, title, description(version, files, environment["CI_PROJECT_URL"]))
    return f"merge request for {build_release.PROGRAM} {version}: {url}"


def main() -> int:
    try:
        print(publish(dict(os.environ)))
    except (CollectionError, publish_release.PublishError) as error:
        print(f"ERROR {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
