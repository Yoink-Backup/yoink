"""A fake Kubernetes API for the console's browser tests: an HTTPS server, in the test's own process, that serves the objects
of a fixture file the way the API server does for the reads the console makes with its caller's bearer token: lists and gets
of DataSets, Restores, Jobs and Pods, short watches, label selectors and pod logs.

It answers only what the console asks and refuses the rest with the API server's Status errors, so a test sees the console's
own handling of 401, 403 and 404. A token may be limited to some namespaces, like a namespace-only operator whose role
cannot list a whole cluster. The fixture's timestamps are written for REFERENCE and shifted to the test's now, so durations
and "overdue" stay what the fixture describes whenever the tests run. Tests change objects with `update`, which bumps the
resource version and ends every waiting watch, as a controller's status write does.
"""

from __future__ import annotations

import copy
import json
import re
import ssl
import threading
from dataclasses import dataclass, field
from datetime import UTC, datetime, timedelta
from functools import partial
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import TYPE_CHECKING, Any, ClassVar, Self
from urllib.parse import parse_qs, urlsplit

import trustme

if TYPE_CHECKING:
    from pathlib import Path

REFERENCE = datetime(2026, 11, 27, 12, 0, 0, tzinfo=UTC)
TIMESTAMP = re.compile(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$")
# the kinds the console reads, by apiVersion and kind: their resource names in the API's paths
RESOURCES = {
    ("backup.yoink-backup.org/v1alpha2", "DataSet"): "datasets",
    ("backup.yoink-backup.org/v1alpha2", "Restore"): "restores",
    ("batch/v1", "Job"): "jobs",
    ("v1", "Pod"): "pods",
    ("backup.yoink-backup.org/v1alpha2", "Backup"): "backups",
    ("backup.yoink-backup.org/v1alpha2", "BackupTier"): "backuptiers",
    ("v1", "Event"): "events",
    ("archive.yoink-backup.org/v1alpha1", "StepLog"): "steplogs",
    ("archive.yoink-backup.org/v1alpha1", "RecoveryPoint"): "recoverypoints",
    # what the Coverage page reads: the policies, their procedures and quotas, and the stores with their namespaces
    ("backup.yoink-backup.org/v1alpha2", "BackupEnrollmentPolicy"): "backupenrollmentpolicies",
    ("backup.yoink-backup.org/v1alpha2", "ClusterBackupProcedure"): "clusterbackupprocedures",
    ("backup.yoink-backup.org/v1alpha2", "BackupQuota"): "backupquotas",
    ("stores.example.com/v1alpha1", "PostgreSQLDatabase"): "postgresqldatabases",
    ("v1", "Namespace"): "namespaces",
}
# the kinds of the data sets' stores, which the console discovers to ask what its caller may do with a store:
# their group's resources, by group/version
STORES = {
    "backup.yoink-backup.org/v1alpha2": [{"name": "datasets", "kind": "DataSet", "namespaced": True, "verbs": ["list"]}],
    "stores.example.com/v1alpha1": [
        {"name": "postgresqldatabases", "kind": "PostgreSQLDatabase", "namespaced": True, "verbs": ["get", "update"]}
    ],
    "external-secrets.io/v1": [
        {"name": "externalsecrets", "kind": "ExternalSecret", "namespaced": True, "verbs": ["get", "update"]}
    ],
}
DISCOVERY = re.compile(r"^/apis/(?P<group>[^/]+)/(?P<version>[^/]+)$")
# /api/v1/... or /apis/<group>/<version>/..., then [namespaces/<namespace>/]<resource>[/<name>[/<subresource>]]
PATH = re.compile(
    r"^/(?:api/(?P<core>v1)|apis/(?P<group>[^/]+)/(?P<version>[^/]+))"
    r"(?:/namespaces/(?P<namespace>[^/]+))?/(?P<resource>[^/]+)(?:/(?P<name>[^/]+)(?:/(?P<sub>[^/]+))?)?$"
)

type Object = dict[str, Any]


def shifted(value: Any, delta: timedelta) -> Any:
    """The fixture's value with every RFC 3339 UTC timestamp moved by delta."""
    if isinstance(value, dict):
        return {key: shifted(item, delta) for key, item in value.items()}
    if isinstance(value, list):
        return [shifted(item, delta) for item in value]
    if isinstance(value, str) and TIMESTAMP.match(value):
        moved = datetime.strptime(value, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=UTC) + delta
        return moved.strftime("%Y-%m-%dT%H:%M:%SZ")
    return value


@dataclass
class Cluster:
    """One cluster's objects and the tokens it knows: None for a token that may read every namespace, or the namespaces it
    may read."""

    objects: list[Object]
    logs: dict[str, str]
    tokens: dict[str, frozenset[str] | None]
    # resources a token may not read at all, like an operator role without Backups
    denied: dict[str, frozenset[str]] = field(default_factory=dict)
    # resources a token may create and patch, like a backup operator's Backups and Restores
    creators: dict[str, frozenset[str]] = field(default_factory=dict)
    # resources a token may update without the right to create them, like a store's owner who may make no new one
    updaters: dict[str, frozenset[str]] = field(default_factory=dict)
    # resources whose API server does not answer, like the archive API while yoink-api is down
    unavailable: set[str] = field(default_factory=set)
    version: int = 0
    # the deleted objects at the resource version of their deletion, for the watches
    deleted: list[Object] = field(default_factory=list)
    changed: threading.Condition = field(default_factory=threading.Condition)

    @classmethod
    def load(
        cls,
        fixture: Path,
        tokens: dict[str, frozenset[str] | None],
        denied: dict[str, frozenset[str]] | None = None,
        now: datetime | None = None,
        creators: dict[str, frozenset[str]] | None = None,
        updaters: dict[str, frozenset[str]] | None = None,
    ) -> Cluster:
        raw = json.loads(fixture.read_text(encoding="utf-8"))
        delta = timedelta(seconds=int(((now or datetime.now(UTC)) - REFERENCE).total_seconds()))
        cluster = cls(
            objects=[],
            logs=raw.get("logs", {}),
            tokens=dict(tokens),
            denied=dict(denied or {}),
            creators=dict(creators or {}),
            updaters=dict(updaters or {}),
        )
        for item in shifted(raw["objects"], delta):
            cluster.add(item)
        return cluster

    def add(self, item: Object) -> None:
        if (item["apiVersion"], item["kind"]) not in RESOURCES:
            raise ValueError(f"the fake API serves no {item['apiVersion']} {item['kind']}")
        with self.changed:
            self.version += 1
            item["metadata"]["resourceVersion"] = str(self.version)
            item["metadata"].setdefault("uid", f"fake-{self.version:08d}")
            item["metadata"].setdefault("generation", 1)
            self.objects.append(item)
            self.changed.notify_all()

    def update(self, kind: str, namespace: str | None, name: str, change: dict[str, Any]) -> None:
        """Merge change into the object's top-level fields (a status write replaces status), as a new resource version."""
        with self.changed:
            item = self.find(kind, namespace, name)
            item.update(copy.deepcopy(change))
            self.version += 1
            item["metadata"]["resourceVersion"] = str(self.version)
            self.changed.notify_all()

    def remove(self, kind: str, namespace: str, name: str) -> None:
        """Delete the object, as a new resource version."""
        with self.changed:
            item = self.find(kind, namespace, name)
            self.objects.remove(item)
            self.version += 1
            item["metadata"]["resourceVersion"] = str(self.version)
            self.deleted.append(item)
            self.changed.notify_all()

    def append_log(self, namespace: str, pod: str, container: str, line: str) -> None:
        """Add a line to a container's log, as the container writes it; following readers get it."""
        with self.changed:
            key = f"{namespace}/{pod}/{container}"
            self.logs[key] = self.logs.get(key, "") + line + "\n"
            self.changed.notify_all()

    def find(self, kind: str, namespace: str | None, name: str) -> Object:
        for item in self.objects:
            meta = item["metadata"]
            if item["kind"] == kind and meta.get("namespace") == namespace and meta["name"] == name:
                return item
        raise KeyError(f"{kind} {namespace}/{name}")

    @staticmethod
    def matches(item: Object, resource: str, api_version: str, namespace: str | None) -> bool:
        """Whether the object is of the resource and, when one is named, in the namespace."""
        if RESOURCES[item["apiVersion"], item["kind"]] != resource or not same_version(item["apiVersion"], api_version, resource):
            return False
        return namespace is None or item["metadata"].get("namespace") == namespace

    def select(self, resource: str, api_version: str, namespace: str | None, selector: str, fields: str = "") -> list[Object]:
        """The objects of the resource in the namespace that the label selector (key=value or key, the label's existence)
        and the field selector (involvedObject.<field>=value) match."""
        terms = [term.split("=", 1) for term in selector.split(",") if term]
        wanted = [term.split("=", 1) for term in fields.split(",") if term]
        found = []
        for item in self.objects:
            if not self.matches(item, resource, api_version, namespace):
                continue
            labels = item["metadata"].get("labels", {})
            if not all(labels.get(t[0]) == t[1] if len(t) == 2 else t[0] in labels for t in terms):
                continue
            if not all(self.field(item, path) == value for path, value in wanted):
                continue
            found.append(item)
        return found

    @staticmethod
    def field(item: Object, path: str) -> str:
        value: Any = item
        for part in path.split("."):
            value = value.get(part, "") if isinstance(value, dict) else ""
        return str(value)


# the resources the backup group serves in both its versions, as the API server does: the same objects in either
BOTH_VERSIONS = {"datasets", "restores"}


def same_version(stored: str, asked: str, resource: str) -> bool:
    """Whether an object stored under one apiVersion is served under the one asked for."""
    group = "yoink-backup.org/"
    if resource in BOTH_VERSIONS and stored.startswith(group) and asked.startswith(group):
        return True
    return stored == asked


def metadata_only(body: Object) -> Object:
    """An object or a list as the API server answers a request for metadata alone."""
    version = "meta.k8s.io/v1"
    if "items" not in body:
        return {"apiVersion": version, "kind": "PartialObjectMetadata", "metadata": body["metadata"]}
    items = [metadata_only(item) for item in body["items"]]
    return {"apiVersion": version, "kind": "PartialObjectMetadataList", "metadata": body["metadata"], "items": items}


def status_error(code: int, reason: str, message: str, details: Object | None = None) -> Object:
    error: Object = {
        "kind": "Status",
        "apiVersion": "v1",
        "metadata": {},
        "status": "Failure",
        "message": message,
        "reason": reason,
        "code": code,
    }
    if details:
        error["details"] = details
    return error


class Handler(BaseHTTPRequestHandler):
    cluster: ClassVar[Cluster]
    server_version = "fake-kube"

    def log_message(self, format: str, *args: Any) -> None:  # noqa: A002 - the base class's signature
        """Quiet: the tests report what they assert."""

    def reply(self, code: int, body: Object | str) -> None:
        data = (body if isinstance(body, str) else json.dumps(body)).encode()
        self.send_response(code)
        self.send_header("Content-Type", "text/plain" if isinstance(body, str) else "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def refusal(self, namespace: str | None, resource: str) -> tuple[int, Object] | None:
        """The API server's answer for a caller who may not read the resource there, or None."""
        token = self.headers.get("Authorization", "").removeprefix("Bearer ")
        if token not in self.cluster.tokens:
            return 401, status_error(401, "Unauthorized", "Unauthorized")
        allowed = self.cluster.tokens[token]
        if resource in self.cluster.denied.get(token, frozenset()):
            return 403, status_error(403, "Forbidden", f'cannot list resource "{resource}"')
        if allowed is not None and namespace not in allowed:
            scope = f'in the namespace "{namespace}"' if namespace else "at the cluster scope"
            return 403, status_error(403, "Forbidden", f'cannot list resource "{resource}" {scope}')
        return None

    def do_POST(self) -> None:
        url = urlsplit(self.path)
        length = int(self.headers.get("Content-Length", "0"))
        raw = self.rfile.read(length)
        token = self.headers.get("Authorization", "").removeprefix("Bearer ")
        if REVIEWS.match(url.path):
            self.reply(*review(self.cluster, token, decode_review(raw)))
            return
        route = PATH.match(url.path)
        if route is None or route["resource"] not in CREATABLE or route["name"] is not None or route["namespace"] is None:
            self.reply(405, status_error(405, "MethodNotAllowed", "the fake API creates only Backups and Restores"))
            return
        if token not in self.cluster.tokens:
            self.reply(401, status_error(401, "Unauthorized", "Unauthorized"))
            return
        if route["resource"] not in self.cluster.creators.get(token, frozenset()):
            self.reply(403, status_error(403, "Forbidden", f'cannot create resource "{route["resource"]}"'))
            return
        dry = "All" in parse_qs(url.query).get("dryRun", [])
        self.reply(*create(self.cluster, token, route["namespace"], route["resource"], json.loads(raw), dry=dry))

    def do_PATCH(self) -> None:
        """A person's stop of a run: a merge patch of spec.stop, which admission stamps with who asked."""
        url = urlsplit(self.path)
        raw = self.rfile.read(int(self.headers.get("Content-Length", "0")))
        token = self.headers.get("Authorization", "").removeprefix("Bearer ")
        route = PATH.match(url.path)
        if route is None or route["resource"] not in CREATABLE or route["name"] is None or token not in self.cluster.tokens:
            self.reply(405, status_error(405, "MethodNotAllowed", "the fake API patches only a run's stop"))
            return
        if route["resource"] not in self.cluster.creators.get(token, frozenset()):
            self.reply(403, status_error(403, "Forbidden", f'cannot patch resource "{route["resource"]}"'))
            return
        stop = json.loads(raw).get("spec", {}).get("stop")
        kind = {"backups": "Backup", "restores": "Restore"}[route["resource"]]
        try:
            item = self.cluster.find(kind, route["namespace"], route["name"])
        except KeyError:
            self.reply(404, status_error(404, "NotFound", f'{route["resource"]} "{route["name"]}" not found'))
            return
        spec = {**item["spec"], "stop": {**(stop or {}), "requestedBy": "oidc:" + token.removesuffix("-token")}}
        self.cluster.update(kind, route["namespace"], route["name"], {"spec": spec})
        self.reply(200, item)

    def do_GET(self) -> None:
        url = urlsplit(self.path)
        query = {key: values[-1] for key, values in parse_qs(url.query).items()}
        discovered = DISCOVERY.match(url.path)
        if (
            discovered
            and f"{discovered['group']}/{discovered['version']}" in STORES
            and self.headers.get("Authorization", "").removeprefix("Bearer ") in self.cluster.tokens
        ):
            group_version = f"{discovered['group']}/{discovered['version']}"
            listed = {
                "apiVersion": "v1",
                "kind": "APIResourceList",
                "groupVersion": group_version,
                "resources": STORES[group_version],
            }
            self.reply(200, listed)
            return
        route = PATH.match(url.path)
        api_version = "" if route is None else "v1" if route["core"] else f"{route['group']}/{route['version']}"
        served = {(v, r) for (v, _), r in RESOURCES.items()} | {("backup.yoink-backup.org/v1alpha2", r) for r in BOTH_VERSIONS}
        if route is None or (api_version, route["resource"]) not in served:
            self.reply(404, status_error(404, "NotFound", f"the server could not find the requested resource {url.path}"))
            return
        namespace, resource, name = route["namespace"], route["resource"], route["name"]
        refused = self.refusal(namespace, resource)
        if resource in self.cluster.unavailable:
            self.reply(503, status_error(503, "ServiceUnavailable", "the server is currently unable to handle the request"))
        elif refused:
            self.reply(*refused)
        elif name is None and query.get("watch") in {"true", "1"}:
            self.watch(resource, api_version, namespace, query)
        elif route["sub"] == "log" and query.get("follow") == "true":
            self.follow(f"{namespace}/{name}/{query.get('container', '')}", query.get("sinceTime", ""))
        elif resource == "recoverypoints" and route["sub"] == "download":
            self.download(namespace, str(name), query)
        else:
            code, body = self.read(resource, api_version, namespace, name, route["sub"], query)
            # a read of metadata alone, as the Coverage page lists the stores
            if code == 200 and isinstance(body, dict) and "as=PartialObjectMetadata" in self.headers.get("Accept", ""):
                body = metadata_only(body)
            self.reply(code, body)

    def download(self, namespace: str | None, name: str, query: dict[str, str]) -> None:
        """A range of a point's file, or of the tar of all its files, as the archive API streams it: the file's path as
        its content, and the whole length in Yoink-Size."""
        token = self.headers.get("Authorization", "").removeprefix("Bearer ")
        if "recoverypoints/download" in self.cluster.denied.get(token, frozenset()):
            self.reply(403, status_error(403, "Forbidden", 'cannot get resource "recoverypoints/download"'))
            return
        status, point = self.read("recoverypoints", "archive.yoink-backup.org/v1alpha1", namespace, name, None, {})
        files = [] if status != 200 or isinstance(point, str) else point.get("files", [])
        path = query.get("path", "")
        if status != 200 or (path and path not in {f["path"] for f in files}):
            self.reply(404, status_error(404, "NotFound", f'recoverypoints "{name}" not found'))
            return
        whole = (path or "a tar of " + ", ".join(f["path"] for f in files)).encode()
        offset = int(query.get("offset", "0"))
        data = whole[offset : offset + int(query.get("length", str(len(whole))))]
        self.send_response(200)
        self.send_header("Content-Type", "application/octet-stream")
        self.send_header("Content-Length", str(len(data)))
        self.send_header("Yoink-Size", str(len(whole)))
        self.end_headers()
        self.wfile.write(data)

    def read(
        self, resource: str, api_version: str, namespace: str | None, name: str | None, sub: str | None, query: dict[str, str]
    ) -> tuple[int, Object | str]:
        """A list, an object, or a pod's log."""
        with self.cluster.changed:
            items = copy.deepcopy(
                self.cluster.select(
                    resource, api_version, namespace, query.get("labelSelector", ""), query.get("fieldSelector", "")
                )
            )
            version = str(self.cluster.version)
        if name is None:
            # the archive API lists StepLogs without their logs and RecoveryPoints without their files
            dropped = {"steplogs": "log", "recoverypoints": "files"}.get(resource)
            items = [{key: value for key, value in item.items() if key != dropped} for item in items]
            kind = items[0]["kind"] if items else resource.title().removesuffix("s")
            return 200, {
                "kind": kind + "List",
                "apiVersion": api_version,
                "metadata": {"resourceVersion": version},
                "items": items,
            }
        match = [item for item in items if item["metadata"]["name"] == name]
        if not match:
            # as the API server says it: the missing object's name and resource in the details
            details = {"name": name, "group": api_version.rpartition("/")[0], "kind": resource}
            return 404, status_error(404, "NotFound", f'{resource} "{name}" not found', details)
        if sub == "log":
            return 200, self.cluster.logs.get(f"{namespace}/{name}/{query.get('container', '')}", "")
        return 200, match[0]

    def grown(self, key: str, known: int) -> bool:
        return len(self.cluster.logs.get(key, "")) > known

    def follow(self, key: str, since: str) -> None:
        """A followed log: the lines after since (each starts with its RFC 3339 time), then each new one as the container
        writes it, until the caller leaves or 20 s pass."""
        self.send_response(200)
        self.send_header("Content-Type", "text/plain")
        self.end_headers()
        with self.cluster.changed:
            text = self.cluster.logs.get(key, "")
        lines = [line for line in text.splitlines(keepends=True) if line[:20] > since[:20]]
        self.wfile.write("".join(lines).encode())
        self.wfile.flush()
        sent = len(text)
        deadline = 20.0
        while deadline > 0:
            with self.cluster.changed:
                self.cluster.changed.wait_for(partial(self.grown, key, sent), timeout=1)
                text = self.cluster.logs.get(key, "")
            deadline -= 1
            if len(text) > sent:
                try:
                    self.wfile.write(text[sent:].encode())
                    self.wfile.flush()
                except OSError:
                    return
                sent = len(text)

    def watch(self, resource: str, api_version: str, namespace: str | None, query: dict[str, str]) -> None:
        """Wait until an object of the list changes after the caller's resource version, then send its event and end, or end
        empty when the watch's timeout passes, as the API server does."""
        since = int(query.get("resourceVersion") or 0)
        timeout = min(float(query.get("timeoutSeconds", "20")), 20.0)
        # the API server answers a watch at once and streams its events later
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.flush()

        def changes() -> list[Object]:
            listed = [
                ("MODIFIED", o)
                for o in self.cluster.select(
                    resource, api_version, namespace, query.get("labelSelector", ""), query.get("fieldSelector", "")
                )
            ]
            gone = [("DELETED", o) for o in self.cluster.deleted if self.cluster.matches(o, resource, api_version, namespace)]
            return [
                {"type": kind, "object": copy.deepcopy(o)}
                for kind, o in listed + gone
                if int(o["metadata"]["resourceVersion"]) > since
            ]

        with self.cluster.changed:
            self.cluster.changed.wait_for(lambda: bool(changes()), timeout=timeout)
            events = changes()
        for event in events[:1]:
            self.wfile.write(json.dumps(event).encode() + b"\n")
            self.wfile.flush()


# what the console creates, by resource: the apiVersion the fake keeps it under, where the console reads it
CREATABLE = {"backups": "backup.yoink-backup.org/v1alpha2", "restores": "backup.yoink-backup.org/v1alpha2"}


def create(cluster: Cluster, token: str, namespace: str, resource: str, body: Object, *, dry: bool) -> tuple[int, Object]:
    """Create a Backup or Restore as the API server does: a generated name for generateName, a conflict for a name that
    exists, who asked (spec.requestedBy) and for a Restore the admission's binding of its caller and DataSet
    (spec.authorization)."""
    item = copy.deepcopy(body)
    item["apiVersion"] = CREATABLE[resource]
    meta = item.setdefault("metadata", {})
    meta["namespace"] = namespace
    if "generateName" in meta and "name" not in meta:
        meta["name"] = meta.pop("generateName") + f"{len(cluster.objects):05d}"
    meta.setdefault("creationTimestamp", datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ"))
    with cluster.changed:
        if any(
            o["kind"] == item["kind"] and o["metadata"].get("namespace") == namespace and o["metadata"]["name"] == meta["name"]
            for o in cluster.objects
        ):
            return 409, status_error(409, "AlreadyExists", f'{resource} "{meta["name"]}" already exists')
        # admission stamps who asked
        item["spec"]["requestedBy"] = "oidc:" + token.removesuffix("-token")
        if resource == "restores":
            source = cluster.find("DataSet", namespace, item["spec"]["dataSetRef"]["name"])
            item["spec"]["authorization"] = {
                "cluster": "east",
                "dataSetUID": source["metadata"]["uid"],
                "dataSetGeneration": source["metadata"].get("generation", 1),
                "subjectUID": source.get("status", {}).get("enrollment", {}).get("subjectUID", ""),
                "requestedBy": "oidc:" + token.removesuffix("-token"),
                "requesterUID": "requester-" + token,
                # the store the DataSet's subject names, as admission binds the request to it
                "store": {k: source["spec"].get("subjectRef", {}).get(k, "") for k in ("apiVersion", "kind", "name")},
            }
    if not dry:
        cluster.add(item)
    return 201, item


REVIEWS = re.compile(r"^/apis/(?P<group>authentication|authorization)\.k8s\.io/v1/self(?P<kind>subject|subjectaccess)reviews$")


def fields(data: bytes) -> dict[int, bytes]:
    """The length-delimited fields of a protobuf message by number (the last of each), which is all a review's body has."""
    found: dict[int, bytes] = {}
    i = 0

    def varint() -> int:
        nonlocal i
        value, shift = 0, 0
        while True:
            byte = data[i]
            i += 1
            value |= (byte & 0x7F) << shift
            shift += 7
            if byte < 0x80:
                return value

    while i < len(data):
        tag = varint()
        if tag & 7 == 2:
            length = varint()
            found[tag >> 3] = data[i : i + length]
            i += length
        elif tag & 7 == 0:
            varint()
        else:
            raise ValueError(f"wire type {tag & 7}")
    return found


def decode_review(raw: bytes) -> Object:
    """A review as the console sends it: Kubernetes' protobuf envelope (k8s\0, then runtime.Unknown) or JSON."""
    if not raw.startswith(b"k8s\x00"):
        parsed: Object = json.loads(raw or b"{}")
        return parsed
    unknown = fields(raw[4:])
    kind = fields(unknown[1]).get(2, b"").decode()
    if kind == "SelfSubjectReview":
        return {"kind": kind}
    attributes = fields(fields(fields(unknown[2]).get(2, b"")).get(1, b""))
    names = {1: "namespace", 2: "verb", 3: "group", 4: "version", 5: "resource", 6: "subresource", 7: "name"}
    return {"kind": kind, "spec": {"resourceAttributes": {names[n]: v.decode() for n, v in attributes.items() if n in names}}}


def review(cluster: Cluster, token: str, body: Object) -> tuple[int, Object]:
    """The API server's answer to who a token is (SelfSubjectReview) or what it may do (SelfSubjectAccessReview): a token
    may read what the fixture lets it list, and create what it lets it create."""
    if token not in cluster.tokens:
        return 401, status_error(401, "Unauthorized", "Unauthorized")
    if body.get("kind") == "SelfSubjectReview":
        name = token.removesuffix("-token")
        user = {"username": f"oidc:{name}", "groups": ["operators", "system:authenticated"]}
        return 201, {"apiVersion": "authentication.k8s.io/v1", "kind": "SelfSubjectReview", "status": {"userInfo": user}}
    attributes = body.get("spec", {}).get("resourceAttributes", {})
    allowed = cluster.tokens[token]
    resource = attributes.get("resource", "")
    namespace = attributes.get("namespace") or None
    denied = cluster.denied.get(token, frozenset())
    sub = attributes.get("subresource", "")
    reads = attributes.get("verb") in {"get", "list", "watch"} and resource not in denied and f"{resource}/{sub}" not in denied
    # a creator of runs may also stop them, a patch of their spec (a role such as a hosting's backup operators'), and
    # a creator of stores may update them
    creates = attributes.get("verb") in {"create", "patch", "update"} and resource in cluster.creators.get(token, frozenset())
    updates = attributes.get("verb") == "update" and resource in cluster.updaters.get(token, frozenset())
    granted = (reads or creates or updates) and (allowed is None or namespace in allowed)
    return 201, {
        "apiVersion": "authorization.k8s.io/v1",
        "kind": "SelfSubjectAccessReview",
        "spec": body["spec"],
        "status": {"allowed": granted},
    }


class FakeKube:
    """A running fake API for one cluster, with its own certificate authority."""

    def __init__(self, cluster: Cluster) -> None:
        self.cluster = cluster
        self.authority = trustme.CA()
        handler = type("ClusterHandler", (Handler,), {"cluster": cluster})
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), handler)
        self.server.daemon_threads = True
        context = ssl.create_default_context(ssl.Purpose.CLIENT_AUTH)
        self.authority.issue_cert("127.0.0.1").configure_cert(context)
        # the handshake runs in the request's own thread, so a slow client never holds up the others
        self.server.socket = context.wrap_socket(self.server.socket, server_side=True, do_handshake_on_connect=False)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)

    @property
    def url(self) -> str:
        return f"https://127.0.0.1:{self.server.server_address[1]}"

    @property
    def ca_pem(self) -> bytes:
        return self.authority.cert_pem.bytes()

    def __enter__(self) -> Self:
        self.thread.start()
        return self

    def __exit__(self, *_: object) -> None:
        self.server.shutdown()
        self.server.server_close()
