"""The steps of the procedure cluster-state (its recipe): every Kubernetes object of a cluster, Secrets included, captured
as one archive and restored in dependency order into an empty API server.

  capture [--exclude|--include <group>/<resource>|*/<resource>]... [--force-include <group>/<resource>[@<owner category>]]...
      writes the archive to standard output: every object of every listable resource the API server stores itself
      (aggregated APIs are left out), each as objects/<group>/<resource>/<namespace>/<name>.json without its
      managedFields, resourceVersion, generation and status (but for a resource --keep-status <group>/<resource> names), then
      index.json with the resources' kinds, scopes and categories, what was left out and why, and each file's size and
      SHA-256; --drop-annotation <key> leaves an annotation out that changes without the object changing (a
      controller's heartbeat). Left out are the platform's resources (DEFAULT_EXCLUDE, plus
      --exclude, minus --include), objects controllers make again, and what a namespace's operators exclude for their
      own namespace (the annotation or label EXCLUDE_KEY, see Exclusions) unless --force-include names it. Lists are
      paginated, consistent reads (no resourceVersion, so the API server serves them from its watch cache where it can),
      at most --qps requests a second.
  classify [policy options]
      reads the archive from standard input and writes the dry run of a restore to standard output: each object's
      class under the policy, counted per resource, every object no class takes (unmatched), and the classes the mode
      restores. It signs in to no API server.
  restore [--namespace <name>]... [policy options]
      reads the archive from standard input, checks it against its index and creates its objects in dependency order:
      custom resource definitions (waiting until they are established), namespaces, the other cluster-scoped objects,
      service accounts, Secrets and ConfigMaps, the other namespaced objects, workloads, and admission configuration
      and aggregated APIs last. Owners come before their dependents, whose ownerReferences take the owners' new UIDs.
      It takes the objects of the classes the mode restores (with the Namespace objects and definitions they need);
      in adopt mode the policy's pauses are set and its holds applied until unpause. An object that exists already is
      left as it is. Writes a JSON report to standard output.
  compare --expect disjoint|subset [policy options]
      reads the archive from standard input and compares the external names its objects hold (the policy's
      identities) with the live cluster's: disjoint fails on a name both hold, subset on a live object with no name or
      one the point does not hold. Writes a JSON report to standard output.
  reconcile [--namespace <name>]... [policy options]
      reads a newer archive from standard input and brings a cluster restored from an older one up to it, touching
      only objects that carry the policy's stamp with --run-id: a missing object is created, a changed one replaced
      with the point's content, and one the point no longer holds deleted. Writes a JSON report to standard output.
  verify --report <file> [--expect-cold] [--stamp-check] [--expect-classified] [policy options]
      reads the archive from standard input and checks that every object the report says the restore created exists with
      the archive's content (labels, annotations, data and spec; what the API server defaults may be added); with
      --expect-cold that every restored object is paused, held and dormant as the policy wants, with --stamp-check
      that every created object keeps its stamp and no other field manager wrote it, and with --expect-classified that
      a rule of the policy classes every object of the point; it names each object no rule classes on a line of its own.
  unpause [policy options]
      reads the archive from standard input and takes back what an adopt restore changed on the point's objects:
      pauses, holds and dormant workloads, set back to the values the objects record (FROZEN_KEY).
  freeze --record <file> [--only <wave>]... [policy options]
      changes a live cluster so that nothing in it acts: every hold first (the configuration manager), then dormant
      workloads, then pauses; each change is recorded on the object (FROZEN_KEY) and in the record file before the
      next. With --only, just what the named release waves take back. What is frozen already is left as it is.
  release [--wave <name>]... [--record <file>] [policy options]
      takes back on a live cluster what a restore or a freeze changed, as the objects record it: the named waves in
      the policy's order, or everything (pauses, dormant workloads, holds last); the objects come from the record or
      from listing the resources the policy may change.

Policy options: --policy <file>... and --policy-json <document> name policy documents (format cluster-state-policy/v1,
README.md), merged in the order given, whatever kind each is; --mode fresh|adopt (default adopt); --unmatched
fail|skip|carry (default carry) says what happens to an object no class takes: restore and reconcile refuse to start,
leave it out, or take it;
--run-id [<id>] (the parameter run; none without a value) is the value of the policy's stamp label on every object a
restore creates; with --seed a fresh restore (and its classify) takes only the objects the policy's fresh.seed selects.

Every command but classify signs in with --credentials, a binding's directory of the keys token, ca.crt and optionally
server (else --token-file or KUBE_TOKEN, and --ca-file), and waits up to --ready-timeout seconds for the API server to be
ready. It reads the token file again for every request: a replay renews the token of a binding given as a kubeconfig
while a step runs, with the key expires beside it, and a request refused with 401 then waits for the renewed token.
Standard library only: the steps run in the upstream Python image."""

# The API server's address is the step's own argument and the step's own target.
# ruff: noqa: S310
# A procedure's script is one file of its runtime, not a package, and keeps each phase in one function.
# ruff: noqa: INP001, C901, PLR0911, PLR0912, PLR0913, PLR0917

from __future__ import annotations

import argparse
import base64
import copy
import fnmatch
import hashlib
import io
import json
import os
import ssl
import sys
import tarfile
import time
import urllib.error
import urllib.request
from dataclasses import asdict, dataclass, field
from pathlib import Path
from typing import IO, Any
from urllib.parse import quote

FORMAT = "cluster-state/v1"
INDEX = "index.json"
OBJECTS = "objects/"
# the directory of cluster-scoped objects: a namespace's name is a DNS label, so it never holds an underscore
CLUSTER = "_cluster"
CORE = "core"
TIMEOUT = 120
MAX_OBJECT = 16 << 20
UNAUTHORIZED, NOT_FOUND, CONFLICT, GONE = 401, 404, 409, 410
# how long a request refused with 401 waits for a renewed token of a binding whose token expires, and how often it looks
RENEWAL_WAIT, RENEWAL_POLL = 180, 1.0

# Resources that hold no state of their own: what controllers and the API server make again, and records of what
# happened. Jobs and Pods are left out so that a restore never runs a finished job again.
DEFAULT_EXCLUDE = frozenset(
    {
        "core/events",
        "events.k8s.io/events",
        "coordination.k8s.io/leases",
        "core/pods",
        "batch/jobs",
        "apps/controllerrevisions",
        "core/nodes",
        "storage.k8s.io/csinodes",
        "storage.k8s.io/volumeattachments",
        "certificates.k8s.io/certificatesigningrequests",
        "core/componentstatuses",
        "core/bindings",
        "cert-manager.io/certificaterequests",
        "acme.cert-manager.io/orders",
        "acme.cert-manager.io/challenges",
        # Yoink!'s own runs: their history lies in the repositories, and a restored run would run again
        "backup.yoink-backup.org/backups",
        "backup.yoink-backup.org/restores",
        # a restored Preservation, whose status the capture drops, would have the copier write another locked copy
        "backup.yoink-backup.org/preservations",
        # the API server's allocations of Services' cluster IPs, which it makes again for the restored Services
        "networking.k8s.io/ipaddresses",
    }
)
# the label Yoink! sets on what it makes for one of its runs, such as a run's step Secrets
RUN_LABEL = "yoink-backup.org/run"
# the label of an IPAddress that says who made it, and its value on those the API server allocates to Services
IP_MANAGER, IP_ALLOCATOR = "ipaddress.kubernetes.io/managed-by", "ipallocator.k8s.io"
# the controllers that write Endpoints and EndpointSlices of Services with a selector
ENDPOINT_CHANGE = "endpoints.kubernetes.io/last-change-trigger-time"
SLICE_MANAGERS = frozenset({"endpointslice-controller.k8s.io", "endpointslicemirroring-controller.k8s.io"})
# metadata the API server sets, which a create refuses or replaces
SERVER_METADATA = (
    "uid",
    "resourceVersion",
    "generation",
    "creationTimestamp",
    "deletionTimestamp",
    "deletionGracePeriodSeconds",
    "selfLink",
    "managedFields",
)
PVC_BINDING = (
    "pv.kubernetes.io/bind-completed",
    "pv.kubernetes.io/bound-by-controller",
    "volume.beta.kubernetes.io/storage-provisioner",
    "volume.kubernetes.io/storage-provisioner",
    "volume.kubernetes.io/selected-node",
)

# restore phases
CRDS, NAMESPACES, CLUSTER_SCOPED, BASICS, NAMESPACED, WORKLOADS, AGGREGATED, ADMISSION = range(8)
BASIC_RESOURCES = frozenset(
    {
        "core/serviceaccounts",
        "core/secrets",
        "core/configmaps",
        "core/limitranges",
        "core/resourcequotas",
        "rbac.authorization.k8s.io/roles",
        "rbac.authorization.k8s.io/rolebindings",
    }
)
WORKLOAD_RESOURCES = frozenset({"apps/deployments", "apps/statefulsets", "apps/daemonsets", "apps/replicasets", "batch/cronjobs"})
# a webhook or admission policy refuses every later create it covers while its server is absent, so they come last,
# after the aggregated APIs (whose objects exist in every API server and would meet the webhooks too)
ADMISSION_GROUP, AGGREGATION_GROUP = "admissionregistration.k8s.io", "apiregistration.k8s.io"
# resources a restore leaves out: a volume of the old cluster is the storage's own, and its data comes back through its
# own data set
RESTORE_SKIP = frozenset({"core/persistentvolumes"})


@dataclass
class Resource:
    group: str
    version: str
    resource: str
    kind: str
    namespaced: bool
    categories: list[str] = field(default_factory=list)
    count: int = 0

    @property
    def key(self) -> str:
        return f"{self.group or CORE}/{self.resource}"

    @property
    def api_version(self) -> str:
        return f"{self.group}/{self.version}" if self.group else self.version

    def path(self, namespace: str = "", name: str = "") -> str:
        base = f"/apis/{self.group}/{self.version}" if self.group else f"/api/{self.version}"
        if self.namespaced and namespace:
            base += f"/namespaces/{quote(namespace, safe='')}"
        base += f"/{self.resource}"
        return base + (f"/{quote(name, safe='')}" if name else "")


@dataclass
class Entry:
    path: str
    size: int
    sha256: str


class APIError(Exception):
    def __init__(self, status: int, reason: str) -> None:
        super().__init__(f"{status} {reason}")
        self.status, self.reason = status, reason


class Token:
    """The bearer token: a file, read again for every request (a replay renews a kubeconfig binding's token while a
    step runs and writes the key expires beside it then), or a fixed value."""

    def __init__(self, value: str = "", path: Path | None = None) -> None:
        self.value, self.path = value, path

    def current(self) -> str:
        return self.path.read_text(encoding="utf-8").strip() if self.path else self.value

    def renewed(self, refused: str, deadline: float) -> str | None:
        """After a 401, wait until the request's renewal deadline for a different token of an expiring binding.
        Return the token observed, not a boolean followed by another read of the file."""
        if self.path is None or not (self.path.parent / "expires").is_file():
            return None
        while (remaining := deadline - time.monotonic()) > 0:
            token = self.current()
            if token and token != refused:
                return token
            time.sleep(min(RENEWAL_POLL, remaining))
        return None


class API:
    """A Kubernetes API server, signed in to with a bearer token, at most qps requests a second."""

    def __init__(self, server: str, token: str | Token, ca_file: str | None, qps: float = 10) -> None:
        self.server, self.interval, self.last = server.rstrip("/"), 1 / qps if qps > 0 else 0, 0.0
        self.token = token if isinstance(token, Token) else Token(token)
        self.context = ssl.create_default_context(cafile=ca_file) if ca_file else ssl.create_default_context()

    def request(
        self, method: str, path: str, body: Any = None, content_type: str = "application/json", accept: str = "application/json"
    ) -> Any:
        wait = self.last + self.interval - time.monotonic()
        if wait > 0:
            time.sleep(wait)
        self.last = time.monotonic()
        data = json.dumps(body).encode() if body is not None else None
        if method != "GET":
            path += ("&" if "?" in path else "?") + "fieldManager=" + FIELD_MANAGER
        token = self.token.current()
        renewal_deadline: float | None = None
        while True:
            headers = {"Authorization": f"Bearer {token}", "Accept": accept}
            if data is not None:
                headers["Content-Type"] = content_type
            req = urllib.request.Request(self.server + path, data=data, headers=headers, method=method)
            try:
                with urllib.request.urlopen(req, timeout=TIMEOUT, context=self.context) as answer:
                    raw = answer.read()
                    return json.loads(raw or b"{}") if accept == "application/json" else raw.decode()
            except urllib.error.HTTPError as e:
                try:
                    if e.code == UNAUTHORIZED:
                        if renewal_deadline is None:
                            renewal_deadline = time.monotonic() + RENEWAL_WAIT
                        if (fresh := self.token.renewed(token, renewal_deadline)) is not None:
                            # A replacement may have expired too; keep the original renewal deadline.
                            token = fresh
                            continue
                    # the answer's message only: it names the object and the reason, never the object's data
                    try:
                        reason = json.loads(e.read()).get("message", e.reason)
                    except ValueError:
                        reason = str(e.reason)
                    raise APIError(e.code, reason) from None
                finally:
                    e.close()

    def get(self, path: str) -> Any:
        return self.request("GET", path)


# ---- capture ----


def discover(api: API) -> list[Resource]:
    """Every resource the API server stores itself that can be listed, in each group's preferred version."""
    aggregated = {
        s["spec"]["group"]
        for s in api.get("/apis/apiregistration.k8s.io/v1/apiservices").get("items") or []
        if (s.get("spec") or {}).get("service")
    }
    versions = [("", "v1")]
    versions += [
        (g["name"], g["preferredVersion"]["version"]) for g in api.get("/apis").get("groups") or [] if g["name"] not in aggregated
    ]
    out = []
    for group, version in versions:
        listing = api.get(f"/apis/{group}/{version}" if group else f"/api/{version}")
        for r in listing.get("resources") or []:
            if "/" in r["name"] or "list" not in (r.get("verbs") or []) or "create" not in (r.get("verbs") or []):
                continue
            out.append(Resource(group, version, r["name"], r["kind"], r["namespaced"], sorted(r.get("categories") or [])))
    return sorted(out, key=lambda r: r.key)


def regenerated(res: Resource, obj: dict[str, Any]) -> bool:
    """Whether a controller makes the object again from another object: managed endpoints, controller-owned replica
    sets, service account token Secrets, Yoink!'s run Secrets and private restore Services, the cluster's root
    certificate in every namespace and the API server's IPAddresses of Services' cluster IPs, which it removes where it
    did not make them."""
    meta = obj.get("metadata") or {}
    if res.key == "core/services":
        labels = meta.get("labels") or {}
        return (
            labels.get("app.kubernetes.io/name") == "yoink-target"
            and bool(labels.get(RUN_LABEL) and labels.get("yoink-backup.org/target"))
            and any(
                owner_key(ref) == ("backup.yoink-backup.org", "Restore")
                and ref.get("controller")
                and ref.get("uid") == labels[RUN_LABEL]
                for ref in meta.get("ownerReferences") or []
            )
        )
    if res.key == "networking.k8s.io/ipaddresses":
        return (meta.get("labels") or {}).get(IP_MANAGER) == IP_ALLOCATOR
    if res.key == "core/endpoints":
        return ENDPOINT_CHANGE in (meta.get("annotations") or {})
    if res.key == "discovery.k8s.io/endpointslices":
        return (meta.get("labels") or {}).get("endpointslice.kubernetes.io/managed-by") in SLICE_MANAGERS
    if res.key == "apps/replicasets":
        return any(o.get("controller") for o in meta.get("ownerReferences") or [])
    if res.key == "core/secrets":
        return obj.get("type") == "kubernetes.io/service-account-token" or RUN_LABEL in (meta.get("labels") or {})
    if res.key == "core/configmaps":
        return bool(meta.get("name") == "kube-root-ca.crt")
    return False


def object_key(res: Resource, obj: dict[str, Any]) -> str:
    """The object identifier shared by archive paths and the exclusion index."""
    meta = obj["metadata"]
    return f"{res.key}/{meta.get('namespace') or CLUSTER}/{meta['name']}"


def object_path(res: Resource, obj: dict[str, Any]) -> str:
    return f"{OBJECTS}{object_key(res, obj)}.json"


def list_objects(api: API, res: Resource, page_size: int) -> list[dict[str, Any]]:
    """All objects of one resource, paginated; a list whose continue token expired starts again."""
    for _ in range(3):
        items: list[dict[str, Any]] = []
        token = ""
        try:
            while True:
                query = f"?limit={page_size}" + (f"&continue={quote(token, safe='')}" if token else "")
                page = api.get(res.path() + query)
                items += page.get("items") or []
                token = (page.get("metadata") or {}).get("continue") or ""
                if not token:
                    return items
        except APIError as e:
            if e.status != GONE:
                raise
    raise SystemExit(f"the list of {res.key} kept expiring")


@dataclass
class ForceInclude:
    """Objects of one resource that no namespace's exclusion leaves out: all of them, or with an owner category those
    owned by an object of that category, such as the connection Secrets a managed resource writes."""

    resource: str
    owner_category: str = ""

    def matches(self, res: Resource, obj: dict[str, Any], categories: dict[tuple[str, str], list[str]]) -> bool:
        if res.key != self.resource:
            return False
        if not self.owner_category:
            return True
        return any(
            self.owner_category in categories.get((str(o.get("apiVersion", "")).rpartition("/")[0], str(o.get("kind", ""))), [])
            for o in obj["metadata"].get("ownerReferences") or []
        )


def parse_force_include(spec: str) -> ForceInclude:
    """<group>/<resource>[@<owner category>]"""
    resource, _, category = spec.partition("@")
    return ForceInclude(resource, category)


@dataclass
class Exclusions:
    """What the platform leaves out of every point and what each namespace's own operators leave out of theirs.

    The platform's list is the default exclusions with --exclude added and --include taken away; an entry */<resource>
    names the resource in every group. A namespace's
    operators name resources (<group>/<resource>) or single objects (<group>/<resource>/<name>) of their namespace in
    its annotation EXCLUDE_KEY, separated by commas, or label an object of it with EXCLUDE_KEY: "true". Neither
    reaches beyond the namespace, the Namespace object itself or anything --force-include names."""

    platform: frozenset[str]
    force: list[ForceInclude]
    namespaces: dict[str, set[str]] = field(default_factory=dict)
    categories: dict[tuple[str, str], list[str]] = field(default_factory=dict)
    record: dict[str, Any] = field(default_factory=dict)

    def platform_excludes(self, res: Resource) -> bool:
        """Whether the platform leaves the resource out: by <group>/<resource>, or by */<resource> in every group."""
        return res.key in self.platform or f"*/{res.resource}" in self.platform

    def left_out(self, res: Resource, obj: dict[str, Any]) -> str:
        """Why the object is left out, or an empty string."""
        meta = obj.get("metadata") or {}
        if meta.get("deletionTimestamp"):
            return "deleting"
        if regenerated(res, obj):
            return "regenerated"
        namespace = meta.get("namespace") or ""
        if not namespace or any(f.matches(res, obj, self.categories) for f in self.force):
            return ""
        if (meta.get("labels") or {}).get(EXCLUDE_KEY) == "true":
            return "label"
        rules = self.namespaces.get(namespace, set())
        if res.key in rules or f"{res.key}/{meta['name']}" in rules:
            return "namespace"
        return ""


# the namespace annotation and the object label of a namespace's own exclusions
EXCLUDE_KEY = "yoink-backup.org/cluster-state-exclude"


def namespace_rules(namespaces: list[dict[str, Any]]) -> dict[str, set[str]]:
    out = {}
    for ns in namespaces:
        value = (ns["metadata"].get("annotations") or {}).get(EXCLUDE_KEY, "")
        rules = {r.strip() for r in value.split(",") if r.strip()}
        if rules:
            out[ns["metadata"]["name"]] = rules
    return out


def capture(
    api: API,
    exclude: set[str],
    include: set[str],
    force: list[ForceInclude],
    page_size: int,
    out: IO[bytes],
    keep_status: frozenset[str] = frozenset(),
    drop_annotations: frozenset[str] = frozenset(),
) -> dict[str, Any]:
    started = int(time.time())
    discovered = discover(api)
    rules = Exclusions((DEFAULT_EXCLUDE | exclude) - include, force)
    rules.categories = {(r.group, r.kind): r.categories for r in discovered}
    resources = [r for r in discovered if not rules.platform_excludes(r)]
    namespaces = next((r for r in resources if r.key == "core/namespaces"), None)
    if namespaces is not None:
        rules.namespaces = namespace_rules(list_objects(api, namespaces, page_size))
    left: dict[str, Any] = {"regenerated": {}, "deleting": {}, "label": [], "namespace": []}
    entries: list[Entry] = []
    with tarfile.open(fileobj=out, mode="w|", format=tarfile.PAX_FORMAT) as tar:

        def add(name: str, data: bytes) -> None:
            info = tarfile.TarInfo(name)
            # no time in the archive but the index's, so that unchanged objects store as before
            info.size, info.mode, info.mtime = len(data), 0o600, 0
            tar.addfile(info, io.BytesIO(data))

        for res in resources:
            objects = []
            for obj in list_objects(api, res, page_size):
                obj.setdefault("apiVersion", res.api_version)
                obj.setdefault("kind", res.kind)
                why = rules.left_out(res, obj)
                if why in {"regenerated", "deleting"}:
                    left[why][res.key] = left[why].get(res.key, 0) + 1
                    continue
                if why:
                    left[why].append(object_key(res, obj))
                    continue
                # what changes with every write, not with the object's content: a restore sets no status, so the
                # point keeps one only for a resource --keep-status names
                obj["metadata"].pop("managedFields", None)
                obj["metadata"].pop("resourceVersion", None)
                # some kinds raise it with every write of their status or operation (Argo CD's Applications)
                obj["metadata"].pop("generation", None)
                annotations = obj["metadata"].get("annotations") or {}
                for key in drop_annotations:
                    annotations.pop(key, None)
                if res.key not in keep_status:
                    obj.pop("status", None)
                objects.append(obj)
            res.count = len(objects)
            for obj in sorted(objects, key=lambda o: object_path(res, o)):
                data = json.dumps(obj, sort_keys=True, indent=1).encode()
                name = object_path(res, obj)
                entries.append(Entry(name, len(data), hashlib.sha256(data).hexdigest()))
                add(name, data)
        version = api.get("/version")
        excluded = {
            "resources": sorted(rules.platform),
            "droppedAnnotations": sorted(drop_annotations),
            "forceIncluded": sorted(f"{f.resource}@{f.owner_category}" if f.owner_category else f.resource for f in force),
            "namespaceRules": {ns: sorted(r) for ns, r in sorted(rules.namespaces.items())},
            "regenerated": left["regenerated"],
            "deleting": left["deleting"],
            "byLabel": sorted(left["label"]),
            "byNamespace": sorted(left["namespace"]),
        }
        index = {
            "format": FORMAT,
            "capturedAt": started,
            "server": version.get("gitVersion", ""),
            "resources": [asdict(r) for r in resources],
            "excluded": excluded,
            "objects": [asdict(e) for e in entries],
        }
        add(INDEX, json.dumps(index, sort_keys=True, indent=1).encode())
    return index


# ---- reading the archive ----


@dataclass
class Item:
    res: Resource
    obj: dict[str, Any]
    metadata_paths: frozenset[tuple[str, ...]] = frozenset()
    # whether a DataSet of the point covers the object (mark_covered), which the selector key coveredByDataSet reads
    covered: bool = False

    @property
    def namespace(self) -> str:
        return str(self.obj["metadata"].get("namespace") or "")

    @property
    def name(self) -> str:
        return str(self.obj["metadata"]["name"])

    @property
    def uid(self) -> str:
        return str(self.obj["metadata"].get("uid") or "")

    @property
    def ref(self) -> str:
        return f"{self.res.key} {self.namespace + '/' if self.namespace else ''}{self.name}"


def read_archive(source: IO[bytes]) -> tuple[dict[str, Any], list[Item]]:
    """The archive's index and its objects, each checked against the index. The index's leftOut counts per resource the
    objects of the archive that are not among them."""
    files: dict[str, bytes] = {}
    index: dict[str, Any] | None = None
    with tarfile.open(fileobj=source, mode="r|") as tar:
        for member in tar:
            if not member.isfile():
                continue
            if member.size > MAX_OBJECT:
                raise SystemExit(f"the archive's {member.name} is larger than {MAX_OBJECT} bytes")
            handle = tar.extractfile(member)
            content = handle.read() if handle else b""
            if member.name == INDEX:
                index = json.loads(content)
            else:
                files[member.name] = content
    if index is None:
        raise SystemExit("the archive holds no index")
    if index.get("format") != FORMAT:
        raise SystemExit(f"the archive's format is {index.get('format')!r}, not {FORMAT}")
    resources = {r.key: r for r in (Resource(**r) for r in index["resources"])}
    items, problems = [], []
    left: dict[str, int] = {}
    for e in (Entry(**e) for e in index["objects"]):
        data: bytes | None = files.pop(e.path) if e.path in files else None
        if data is None or len(data) != e.size or hashlib.sha256(data).hexdigest() != e.sha256:
            problems.append(f"{e.path} is {'missing' if data is None else 'not as indexed'}")
            continue
        key = "/".join(e.path.removeprefix(OBJECTS).split("/")[:2])
        if key not in resources:
            problems.append(f"{e.path} belongs to no indexed resource")
            continue
        obj = json.loads(data)
        # what a capture today leaves out as made again, which an older capture may have kept (a run's Secrets): a
        # restore never takes it, so no policy needs to class it
        if regenerated(resources[key], obj):
            left[key] = left.get(key, 0) + 1
        else:
            items.append(Item(resources[key], obj))
    problems += [f"{name} is not indexed" for name in files]
    if problems:
        raise SystemExit("; ".join(problems[:20]))
    mark_covered(items)
    index["leftOut"] = dict(sorted(left.items()))
    return index, items


DATA_SETS = "backup.yoink-backup.org/datasets"


def mark_covered(items: list[Item]) -> None:
    """Mark what a DataSet of the point covers: its subject (its subjectRef, in the DataSet's namespace) and, of a
    subject StatefulSet, each claim of its volumeClaimTemplates (<template>-<StatefulSet>-<ordinal>), whose data the
    data set restores."""
    subjects: set[tuple[str, str, str, str]] = set()
    for i in items:
        if i.res.key == DATA_SETS:
            ref = (i.obj.get("spec") or {}).get("subjectRef") or {}
            group = str(ref.get("apiVersion", "")).rpartition("/")[0]
            subjects.add((group, str(ref.get("kind", "")), i.namespace, str(ref.get("name", ""))))
    claims: set[tuple[str, str]] = set()
    for i in items:
        if (i.res.group, i.res.kind, i.namespace, i.name) not in subjects:
            continue
        i.covered = True
        if i.res.key == "apps/statefulsets":
            for template in (i.obj.get("spec") or {}).get("volumeClaimTemplates") or []:
                claims.add((i.namespace, f"{(template.get('metadata') or {}).get('name', '')}-{i.name}-"))
    for i in items:
        if i.res.key == "core/persistentvolumeclaims" and any(
            i.namespace == ns and i.name.startswith(prefix) and i.name[len(prefix) :].isdigit() for ns, prefix in claims
        ):
            i.covered = True


# ---- policy ----

POLICY_FORMAT = "cluster-state-policy/v1"
DEFAULT_ADOPT_CLASSES = ("binding", "declared", "derived", "identity", "carried")
CLASSES = (*DEFAULT_ADOPT_CLASSES, "ephemeral")
UNMATCHED = "unmatched"
MODES = ("fresh", "adopt")
# the annotation that records, on the object itself, what an adopt restore or a freeze changed and the values before
FROZEN_KEY = "yoink-backup.org/cluster-state-frozen"
RECORD_FORMAT = "cluster-state-record/v1"
# the node label no node carries, which keeps a dormant DaemonSet's Pods off every node
DORMANT_NODE_LABEL = "yoink-backup.org/dormant"
# how a workload of each resource is made dormant: the field and its value
DORMANT_PATHS: dict[str, tuple[list[str], Any]] = {
    "apps/deployments": (["spec", "replicas"], 0),
    "apps/statefulsets": (["spec", "replicas"], 0),
    "apps/replicasets": (["spec", "replicas"], 0),
    "batch/cronjobs": (["spec", "suspend"], True),
    "apps/daemonsets": (["spec", "template", "spec", "nodeSelector", DORMANT_NODE_LABEL], "true"),
}
# a release takes back bindings' pauses first and the configuration manager's holds last, the reverse of a freeze
RELEASE_ORDER = ("pause", "dormant", "hold")
# the field manager of every write, which the stamp check tells from other writers
FIELD_MANAGER = "yoink-cluster-state"
# the label the API server gives every namespace, its name
NAME_LABEL = "kubernetes.io/metadata.name"
# a hold that leaves its path out, rather than setting a value
ABSENT: Any = object()
SELECTOR_KEYS = frozenset(
    {
        "resource",
        "group",
        "kind",
        "category",
        "namespace",
        "name",
        "label",
        "annotation",
        "field",
        "owner",
        "ownerCategory",
        "coveredByDataSet",
    }
)
MODE_KEYS = {
    "fresh": frozenset({"restore", "seed", "transforms", "onExisting"}),
    "adopt": frozenset({"restore", "pause", "hold", "dormant", "release"}),
}


def split_path(path: str) -> list[str]:
    """A field path: names separated by dots, a dot inside a name escaped as a backslash and a dot."""
    parts, current, escaped = [], "", False
    for c in path:
        if escaped:
            current, escaped = current + c, False
        elif c == "\\":
            escaped = True
        elif c == ".":
            parts.append(current)
            current = ""
        else:
            current += c
    return [*parts, current]


def as_list(value: Any) -> list[str]:
    return [str(v) for v in value] if isinstance(value, list) else [str(value)]


def has_pair(pairs: dict[str, Any], spec: str) -> bool:
    """Whether a label or annotation exists (key) or has a value (key=value)."""
    key, sep, value = spec.partition("=")
    return key in pairs and (not sep or str(pairs[key]) == value)


def owner_key(ref: dict[str, Any]) -> tuple[str, str]:
    return str(ref.get("apiVersion", "")).rpartition("/")[0], str(ref.get("kind", ""))


@dataclass
class Selector:
    """Which objects a rule means: every key given must match. resource is <group>/<resource> (core for the core
    group), kind is <Kind> or <group>/<Kind>, owner is <group>/<Kind> of an owner reference; resource, namespace,
    name and owner are glob patterns (owner "*" matches any owner); label and annotation are a key or key=value (or a
    list of them, each of which must hold); field is <path>=<value>; ownerCategory is a category of an owner's kind;
    coveredByDataSet (true or false) whether a DataSet of the point covers the object (mark_covered). A namespace
    pattern never matches a cluster-scoped object."""

    spec: dict[str, Any]

    @staticmethod
    def parse(spec: Any, where: str) -> Selector:
        if not isinstance(spec, dict) or not spec:
            raise SystemExit(f"{where}: an empty selector matches nothing; name at least one key")
        for key in spec:
            if key not in SELECTOR_KEYS:
                raise SystemExit(f"{where}: unknown selector key {key}")
        if "coveredByDataSet" in spec and not isinstance(spec["coveredByDataSet"], bool):
            raise SystemExit(f"{where}: coveredByDataSet is true or false")
        return Selector(dict(spec))

    def matches(self, item: Item, categories: dict[tuple[str, str], list[str]]) -> bool:
        s, res, meta = self.spec, item.res, item.obj.get("metadata") or {}
        checks = {
            "resource": lambda v: fnmatch.fnmatchcase(res.key, str(v)),
            "group": lambda v: fnmatch.fnmatchcase(res.group or CORE, str(v)),
            "kind": lambda v: (f"{res.group or CORE}/{res.kind}" if "/" in str(v) else res.kind) == str(v),
            "category": lambda v: str(v) in res.categories,
            "namespace": lambda v: bool(item.namespace) and fnmatch.fnmatchcase(item.namespace, str(v)),
            "name": lambda v: fnmatch.fnmatchcase(item.name, str(v)),
            "label": lambda v: all(has_pair(meta.get("labels") or {}, x) for x in as_list(v)),
            "annotation": lambda v: all(has_pair(meta.get("annotations") or {}, x) for x in as_list(v)),
            "field": lambda v: self.field(item.obj, str(v)),
            "owner": lambda v: any(
                fnmatch.fnmatchcase("/".join(owner_key(o)).removeprefix("/"), p)
                for o in meta.get("ownerReferences") or []
                for p in {str(v), str(v).removeprefix(CORE + "/")}
            ),
            "ownerCategory": lambda v: any(str(v) in categories.get(owner_key(o), []) for o in meta.get("ownerReferences") or []),
            "coveredByDataSet": lambda v: item.covered is v,
        }
        return all(checks[k](v) for k, v in s.items())

    @staticmethod
    def field(obj: dict[str, Any], spec: str) -> bool:
        path, _, value = spec.partition("=")
        found, live = lookup(obj, split_path(path))
        return found and (str(live).lower() if isinstance(live, bool) else str(live)) == value


@dataclass
class Rule:
    name: str
    selectors: list[Selector]


@dataclass
class Pause:
    """A pause the owner documents as an annotation: set on every object of an adopt restore the selector matches."""

    selector: Selector
    annotation: str
    value: str


@dataclass
class Hold:
    """A field held until release: left out, or set to value, on every object of an adopt restore the selector
    matches; release sets it back to its captured value."""

    selector: Selector
    path: list[str]
    value: Any = ABSENT


class TransformError(Exception):
    """A transform that cannot apply to an object: a patch path that does not exist, say."""


def pointer(path: str) -> list[str]:
    """The reference tokens of a JSON pointer (RFC 6901)."""
    if not path.startswith("/"):
        raise TransformError(f"{path!r} is not a JSON pointer")
    return [t.replace("~1", "/").replace("~0", "~") for t in path[1:].split("/")]


def pointed(doc: Any, tokens: list[str]) -> tuple[bool, Any]:
    for t in tokens:
        if isinstance(doc, dict) and t in doc:
            doc = doc[t]
        elif isinstance(doc, list) and t.isdigit() and int(t) < len(doc):
            doc = doc[int(t)]
        else:
            return False, None
    return True, doc


def patch_op(doc: Any, op: dict[str, Any], tokens: list[str]) -> None:
    """Applies one add, remove or replace operation (RFC 6902) in place."""
    found, parent = pointed(doc, tokens[:-1])
    last, kind = tokens[-1], op.get("op")
    if not found or not isinstance(parent, (dict, list)):
        raise TransformError(f"{kind} {op.get('path')}: the parent does not exist")
    if isinstance(parent, dict):
        if kind in {"remove", "replace"} and last not in parent:
            raise TransformError(f"{kind} {op.get('path')}: the field does not exist")
        if kind == "remove":
            del parent[last]
        else:
            parent[last] = copy.deepcopy(op.get("value"))
        return
    index = len(parent) if last == "-" and kind == "add" else int(last) if last.isdigit() else -1
    if not 0 <= index <= len(parent) - (kind != "add"):
        raise TransformError(f"{kind} {op.get('path')}: no such index")
    if kind == "add":
        parent.insert(index, copy.deepcopy(op.get("value")))
    elif kind == "remove":
        del parent[index]
    else:
        parent[index] = copy.deepcopy(op.get("value"))


def secret_patch_op(op: dict[str, Any], tokens: list[str]) -> dict[str, Any]:
    """Express a policy's text operand in Kubernetes' base64 representation without touching other Secret entries."""
    if op["op"] == "remove":
        return op

    def encoded(value: Any) -> Any:
        if op["op"] == "test" and not isinstance(value, str):
            return value
        return base64.b64encode(str(value).encode()).decode("ascii")

    value = op.get("value")
    match tokens:
        case ["data", _]:
            return {**op, "value": encoded(value)}
        case ["data"]:
            if isinstance(value, dict):
                return {**op, "value": {key: encoded(entry) for key, entry in value.items()}}
            if op["op"] != "test":
                raise TransformError("a Secret's data must be a map")
    return op


def apply_patch(
    obj: dict[str, Any], ops: list[dict[str, Any]], metadata_paths: set[tuple[str, ...]], *, secret: bool
) -> list[str]:
    """Applies a guarded JSON patch to the object in place and says what it changed. Its test operations guard it:
    when one fails, nothing of the patch applies. In a Secret, data/<key> addresses the decoded value."""
    for op in ops:
        if op["op"] == "test":
            tokens = pointer(op["path"])
            found, value = pointed(obj, tokens)
            operand = secret_patch_op(op, tokens) if secret else op
            if not found or value != operand.get("value"):
                return [f"patch skipped: test {op['path']} failed"]
    changes = []
    for op in ops:
        if op["op"] != "test":
            tokens = pointer(op["path"])
            patch_op(obj, secret_patch_op(op, tokens) if secret else op, tokens)
            if tokens[0] == "metadata":
                metadata_paths.add(tuple(tokens))
            changes.append(f"{op['op']} {op['path']}")
    return changes


TRANSFORM_KEYS = frozenset({"match", "dropAnnotations", "dropLabels", "namespace", "patch"})
PATCH_OPS = frozenset({"add", "remove", "replace", "test"})


@dataclass
class Transform:
    """A change a fresh restore makes to the objects it takes that the transform's match selects (a selector, and
    optionally the class): annotations and labels dropped, the namespace changed, a guarded JSON patch applied."""

    selector: Selector | None
    cls: str | None
    drop_annotations: list[str] = field(default_factory=list)
    drop_labels: list[str] = field(default_factory=list)
    namespace: str | None = None
    patch: list[dict[str, Any]] = field(default_factory=list)

    @staticmethod
    def parse(entry: Any, where: str) -> Transform:
        if not isinstance(entry, dict) or not isinstance(entry.get("match"), dict):
            raise SystemExit(f"{where}: a transform names its match")
        for key in entry:
            if key not in TRANSFORM_KEYS:
                raise SystemExit(f"{where}: unknown transform key {key}")
        match = dict(entry["match"])
        cls = match.pop("class", None)
        if cls is not None and cls not in (*CLASSES, UNMATCHED):
            raise SystemExit(f"{where}: class {cls} is not one of {', '.join(CLASSES)}")
        if not match and cls is None:
            raise SystemExit(f"{where}: an empty match selects nothing; name at least one key")
        ops = list(entry.get("patch") or [])
        for op in ops:
            if not isinstance(op, dict) or op.get("op") not in PATCH_OPS or not str(op.get("path", "")).startswith("/"):
                raise SystemExit(f"{where}: a patch operation is one of {', '.join(sorted(PATCH_OPS))} with a JSON pointer")
        return Transform(
            Selector.parse(match, where) if match else None,
            cls,
            as_list(entry.get("dropAnnotations") or []),
            as_list(entry.get("dropLabels") or []),
            entry.get("namespace"),
            ops,
        )

    def matches(self, item: Item, cls: str, categories: dict[tuple[str, str], list[str]]) -> bool:
        return (self.cls is None or self.cls == cls) and (self.selector is None or self.selector.matches(item, categories))

    def apply(self, obj: dict[str, Any], metadata_paths: set[tuple[str, ...]], *, secret: bool) -> list[str]:
        """Changes the object in place and says what changed."""
        meta, changes = obj["metadata"], []
        for kind, keys in (("annotation", self.drop_annotations), ("label", self.drop_labels)):
            pairs = meta.get(kind + "s") or {}
            for key in keys:
                metadata_paths.add(("metadata", kind + "s", key))
                if key in pairs:
                    del pairs[key]
                    changes.append(f"{kind} {key} dropped")
            if kind + "s" in meta and not pairs:
                del meta[kind + "s"]
        if self.namespace and meta.get("namespace") and meta["namespace"] != self.namespace:
            changes.append(f"namespace {meta['namespace']} to {self.namespace}")
            meta["namespace"] = self.namespace
        if self.patch:
            changes += apply_patch(obj, self.patch, metadata_paths, secret=secret)
        return changes


@dataclass
class Change:
    """One field an adopt restore or a freeze changes so that no controller acts on the object: a pause annotation, a
    held field or a workload made dormant, with the value before (ABSENT: the field was not set) and after."""

    kind: str
    path: list[str]
    before: Any
    after: Any
    wave: str = ""

    def entry(self) -> dict[str, Any]:
        """As the object's annotation FROZEN_KEY and a record keep it."""
        out: dict[str, Any] = {"kind": self.kind, "path": self.path, "wave": self.wave}
        if self.before is ABSENT:
            out["absent"] = True
        else:
            out["before"] = self.before
        return out

    @staticmethod
    def of_entry(entry: dict[str, Any]) -> Change:
        return Change(
            str(entry["kind"]),
            list(entry["path"]),
            ABSENT if entry.get("absent") else entry.get("before"),
            None,
            entry.get("wave", ""),
        )


def frozen_entries(obj: dict[str, Any]) -> list[dict[str, Any]]:
    """What the object's annotation FROZEN_KEY says a restore or freeze changed."""
    raw = ((obj.get("metadata") or {}).get("annotations") or {}).get(FROZEN_KEY)
    try:
        entries = json.loads(raw) if raw else []
    except ValueError:
        return []
    return [e for e in entries if isinstance(e, dict) and "path" in e and "kind" in e]


def controller_owned(obj: dict[str, Any]) -> bool:
    return any(o.get("controller") for o in (obj.get("metadata") or {}).get("ownerReferences") or [])


@dataclass
class Wave:
    """One wave of a release: which pauses (categories or selectors), holds (all or selectors) and dormant workloads
    (selectors, or rest: whatever no earlier wave took) it takes back."""

    name: str
    pause: list[Selector]
    hold: list[Selector] | None
    dormant: list[Selector] | None

    @staticmethod
    def parse(entry: Any, where: str) -> Wave:
        if not isinstance(entry, dict) or not entry.get("name"):
            raise SystemExit(f"{where}: a release wave names itself")
        for key in entry:
            if key not in {"name", "pause", "hold", "dormant"}:
                raise SystemExit(f"{where}: unknown release key {key}")

        def selectors(value: Any, everything: str) -> list[Selector] | None:
            if value == everything:
                return None
            return [Selector({"category": v}) if isinstance(v, str) else Selector.parse(v, where) for v in value or []]

        pause = selectors(entry.get("pause"), "all")
        return Wave(
            str(entry["name"]),
            pause if pause is not None else [Selector({"category": "*"})],
            selectors(entry.get("hold"), "all") if "hold" in entry else [],
            selectors(entry.get("dormant"), "rest") if "dormant" in entry else [],
        )

    def takes(self, kind: str, item: Item, categories: dict[tuple[str, str], list[str]]) -> bool:
        if kind == "pause":
            return any(self.category_or(s, item, categories) for s in self.pause)
        chosen = self.hold if kind == "hold" else self.dormant
        return chosen is None or any(s.matches(item, categories) for s in chosen)

    @staticmethod
    def category_or(s: Selector, item: Item, categories: dict[tuple[str, str], list[str]]) -> bool:
        if set(s.spec) == {"category"}:
            return any(fnmatch.fnmatchcase(c, str(s.spec["category"])) for c in item.res.categories)
        return s.matches(item, categories)


@dataclass
class Dormant:
    """Which workloads an adopt restore or a freeze makes dormant (scaled to zero, suspended, or kept off every node)
    until release: all, or those the selectors match, but none an except selector matches and none a controller owns
    (its owner's controller is dormant itself)."""

    workloads: list[Selector] | None = field(default_factory=list)
    exceptions: list[Selector] = field(default_factory=list)

    def selects(self, item: Item, categories: dict[tuple[str, str], list[str]]) -> bool:
        if item.res.key not in DORMANT_PATHS or controller_owned(item.obj):
            return False
        if self.workloads is not None and not any(s.matches(item, categories) for s in self.workloads):
            return False
        return not any(s.matches(item, categories) for s in self.exceptions)


@dataclass
class Guards:
    """What a restore adds to what it creates: in adopt mode the policy's pauses, holds and dormant workloads, so that
    no controller acts on it (with the categories of the point's kinds, which their selectors match against), each
    change recorded on the object (FROZEN_KEY) for its release in the policy's waves, and in either mode the policy's
    stamp label with the run's ID. A freeze applies the same changes to a live cluster."""

    pauses: list[Pause] = field(default_factory=list)
    holds: list[Hold] = field(default_factory=list)
    categories: dict[tuple[str, str], list[str]] = field(default_factory=dict)
    # the label every object the restore creates carries, and its value: the run's ID
    stamp: tuple[str, str] | None = None
    dormant: Dormant = field(default_factory=Dormant)
    waves: list[Wave] = field(default_factory=list)

    @staticmethod
    def of(policy: Policy, mode: str, items: list[Item], run_id: str = "") -> Guards:
        stamp = (policy.stamp, run_id) if policy.stamp and run_id else None
        return Guards(
            policy.pauses(mode), policy.holds(mode), categories_of(items), stamp, policy.dormant(mode), policy.waves(mode)
        )

    def pause(self, item: Item) -> list[Pause]:
        return [p for p in self.pauses if p.selector.matches(item, self.categories)]

    def hold(self, item: Item) -> list[Hold]:
        return [h for h in self.holds if h.selector.matches(item, self.categories)]

    def wave(self, kind: str, item: Item) -> str:
        """The first wave that releases the change, or an empty string: only a release of everything takes it."""
        return next((w.name for w in self.waves if w.takes(kind, item, self.categories)), "")

    def changes(self, item: Item) -> list[Change]:
        """The changes that keep controllers off the object as it is now, in the order a freeze makes them: holds (the
        configuration manager first), dormant workloads, pauses. A field already as wanted needs no change."""
        out = []
        for h in self.hold(item):
            found, before = lookup(item.obj, h.path)
            if h.value is ABSENT and found:
                out.append(Change("hold", h.path, before, ABSENT))
            elif h.value is not ABSENT and (not found or before != h.value):
                out.append(setting(item.obj, "hold", h.path, h.value))
        if self.dormant.selects(item, self.categories):
            path, value = DORMANT_PATHS[item.res.key]
            found, before = lookup(item.obj, path)
            if not found or before != value:
                out.append(setting(item.obj, "dormant", path, value))
        for p in self.pause(item):
            path = ["metadata", "annotations", p.annotation]
            found, before = lookup(item.obj, path)
            if not found or before != p.value:
                out.append(setting(item.obj, "pause", path, p.value))
        for c in out:
            c.wave = self.wave(c.kind, item)
        return out


def setting(obj: dict[str, Any], kind: str, path: list[str], value: Any) -> Change:
    """The change that sets the path to the value, made at the first field of the path the object lacks, so that
    taking it back leaves no empty parent behind. An annotation is set by its own key: the record of the change lives
    beside it, and the API server drops an empty map of annotations itself."""
    for n in range(3 if path[:2] == ["metadata", "annotations"] else 1, len(path)):
        found, _ = lookup(obj, path[:n])
        if not found:
            return Change(kind, path[:n], ABSENT, nested(path[n:], value))
    found, before = lookup(obj, path)
    return Change(kind, path, before if found else ABSENT, value)


def put(obj: dict[str, Any], path: list[str], value: Any) -> None:
    """Sets the path to the value in place, or removes it for ABSENT."""
    if value is ABSENT:
        found, parent = lookup(obj, path[:-1])
        if found and isinstance(parent, dict):
            parent.pop(path[-1], None)
    else:
        set_path(obj, path, value)


def frozen_annotation(obj: dict[str, Any], changes: list[Change]) -> str:
    """The annotation FROZEN_KEY with the changes added to what it already lists; a path listed already keeps the
    value it had before the first change."""
    entries = frozen_entries(obj)
    known = {json.dumps(e["path"]) for e in entries}
    entries += [c.entry() for c in changes if json.dumps(c.path) not in known]
    return json.dumps(entries, sort_keys=True, separators=(",", ":"))


@dataclass
class Identity:
    """Where the objects a selector matches keep their external name: the field that binds them to a resource outside
    the cluster, which compare checks for sharing; None for objects that bind none by a name of their own, such as
    those named only inside a server another object reaches, which compare leaves out."""

    selector: Selector
    path: list[str] | None


@dataclass
class Policy:
    """The merged policy documents (format cluster-state-policy/v1, README.md "Policy documents"): rules that put
    each object into one class, the first that matches in document order, and per mode the classes a restore takes,
    how it changes them (fresh) and how it pauses and holds what it creates (adopt). Later documents' rules come after
    earlier ones'; a later restore set, onExisting or stamp replaces an earlier one; seed, transform, pause and hold
    entries add up."""

    rules: list[Rule] = field(default_factory=list)
    modes: dict[str, dict[str, Any]] = field(default_factory=dict)
    stamp: str = ""
    identities: list[Identity] = field(default_factory=list)

    @staticmethod
    def load(documents: list[Any]) -> Policy:
        policy = Policy(
            modes={
                m: {
                    "restore": None,
                    "pause": [],
                    "hold": [],
                    "seed": [],
                    "transforms": [],
                    "onExisting": "skip",
                    "dormant": Dormant(),
                    "release": [],
                }
                for m in MODES
            }
        )
        for n, d in enumerate(documents, 1):
            where = f"policy document {n}"
            if not isinstance(d, dict) or d.get("format") != POLICY_FORMAT:
                raise SystemExit(f"{where}: the format is not {POLICY_FORMAT}")
            for key in d:
                if key not in {"format", "classes", "stamp", "identities", *MODES}:
                    raise SystemExit(f"{where}: unknown key {key}")
            for rule in d.get("classes") or []:
                name = rule.get("name") if isinstance(rule, dict) else None
                if name not in CLASSES:
                    raise SystemExit(f"{where}: class {name} is not one of {', '.join(CLASSES)}")
                policy.rules.append(Rule(name, [Selector.parse(m, f"{where}, class {name}") for m in rule.get("match") or []]))
            if "stamp" in d:
                label = (d["stamp"] or {}).get("label") if isinstance(d["stamp"], dict) else None
                if not label:
                    raise SystemExit(f"{where}: stamp names its label")
                policy.stamp = str(label)
            for entry in d.get("identities") or []:
                # a field of null: the objects bind no external resource by a name of their own
                if not isinstance(entry, dict) or "field" not in entry or not isinstance(entry.get("match"), dict):
                    raise SystemExit(f"{where}: an identity names its match and its field")
                if entry["field"] is not None and not entry["field"]:
                    raise SystemExit(f"{where}: an identity's field is a path, or null for no external name")
                path = None if entry["field"] is None else split_path(str(entry["field"]))
                policy.identities.append(Identity(Selector.parse(entry["match"], f"{where}, identities"), path))
            for mode in MODES:
                policy.section(mode, d.get(mode) or {}, where)
        return policy

    def section(self, mode: str, section: dict[str, Any], where: str) -> None:
        """Merges one document's section of a mode."""
        into = self.modes[mode]
        for key in section:
            if key not in MODE_KEYS[mode]:
                raise SystemExit(f"{where}: unknown key {mode}.{key}")
        if "restore" in section:
            unknown = [c for c in section["restore"] if c not in CLASSES]
            if unknown:
                raise SystemExit(f"{where}: {mode}.restore names class {unknown[0]}, not one of {', '.join(CLASSES)}")
            into["restore"] = set(section["restore"])
        if "onExisting" in section:
            if section["onExisting"] not in {"skip", "fail"}:
                raise SystemExit(f"{where}: {mode}.onExisting is skip or fail")
            into["onExisting"] = section["onExisting"]
        for entry in section.get("pause") or []:
            spec = {k: v for k, v in entry.items() if k not in {"annotation", "value"}}
            if "annotation" not in entry or "value" not in entry:
                raise SystemExit(f"{where}: a {mode}.pause entry names its annotation and value")
            into["pause"].append(
                Pause(Selector.parse(spec, f"{where}, {mode}.pause"), str(entry["annotation"]), str(entry["value"]))
            )
        for entry in section.get("hold") or []:
            spec = {k: v for k, v in entry.items() if k not in {"path", "value"}}
            if not entry.get("path"):
                raise SystemExit(f"{where}: a {mode}.hold entry names its path")
            into["hold"].append(
                Hold(Selector.parse(spec, f"{where}, {mode}.hold"), split_path(str(entry["path"])), entry.get("value", ABSENT))
            )
        into["seed"] += [Selector.parse(e, f"{where}, {mode}.seed") for e in section.get("seed") or []]
        if "dormant" in section:
            spec = section["dormant"] if isinstance(section["dormant"], dict) else {}
            for key in spec:
                if key not in {"workloads", "except"}:
                    raise SystemExit(f"{where}: unknown key {mode}.dormant.{key}")
            if "workloads" in spec:
                w = spec["workloads"]
                into["dormant"].workloads = (
                    None if w == "all" else [Selector.parse(e, f"{where}, {mode}.dormant") for e in w or []]
                )
            into["dormant"].exceptions += [Selector.parse(e, f"{where}, {mode}.dormant.except") for e in spec.get("except") or []]
        into["release"] += [Wave.parse(e, f"{where}, {mode}.release") for e in section.get("release") or []]
        into["transforms"] += [Transform.parse(e, f"{where}, {mode}.transforms") for e in section.get("transforms") or []]

    @staticmethod
    def read(given: list[tuple[str, str]]) -> Policy:
        """The documents of --policy (a file) and --policy-json (inline), merged in the order the command line gives
        them, whatever kind each is: the first matching rule decides."""
        documents = []
        for kind, value in given:
            if kind == "file":
                try:
                    documents.append(json.loads(Path(value).read_text(encoding="utf-8")))
                except (OSError, ValueError) as e:
                    raise SystemExit(f"the policy document {value} cannot be read: {e}") from None
                continue
            try:
                documents.append(json.loads(value))
            except ValueError as e:
                raise SystemExit(f"an inline policy document is not JSON: {e}") from None
        return Policy.load(documents)

    def classify(self, item: Item, categories: dict[tuple[str, str], list[str]]) -> str:
        for rule in self.rules:
            if any(s.matches(item, categories) for s in rule.selectors):
                return rule.name
        return UNMATCHED

    def restore(self, mode: str) -> set[str]:
        chosen = self.modes[mode]["restore"]
        return set(DEFAULT_ADOPT_CLASSES) if chosen is None and mode == "adopt" else set(chosen or ())

    def pauses(self, mode: str) -> list[Pause]:
        return list(self.modes[mode]["pause"])

    def holds(self, mode: str) -> list[Hold]:
        return list(self.modes[mode]["hold"])

    def transforms(self, mode: str) -> list[Transform]:
        return list(self.modes[mode]["transforms"])

    def seed(self, mode: str) -> list[Selector]:
        return list(self.modes[mode]["seed"])

    def on_existing(self, mode: str) -> str:
        return str(self.modes[mode]["onExisting"])

    def dormant(self, mode: str) -> Dormant:
        d: Dormant = self.modes[mode]["dormant"]
        return d

    def waves(self, mode: str) -> list[Wave]:
        return list(self.modes[mode]["release"])


def categories_of(items: list[Item]) -> dict[tuple[str, str], list[str]]:
    """Each kind's categories, as the point's index records them."""
    return {(i.res.group, i.res.kind): i.res.categories for i in items}


@dataclass
class Selection:
    """Which objects of a point a restore takes under a policy and a mode: each object's class, the point's objects
    with the taken ones transformed (a fresh restore's transforms), the references of those it takes after the
    transforms, and what each transform changed."""

    classes: dict[str, str]
    items: list[Item]
    refs: set[str]
    renamed: dict[str, str]
    changes: dict[str, list[str]]
    failed: dict[str, str]

    @staticmethod
    def of(items: list[Item], policy: Policy, mode: str, unmatched: str, *, seed: bool = False) -> Selection:
        categories = categories_of(items)
        classes = {i.ref: policy.classify(i, categories) for i in items}
        taken = policy.restore(mode) | ({UNMATCHED} if unmatched == "carry" else set())
        chosen = {i.ref for i in items if classes[i.ref] in taken}
        if seed:
            seeds = policy.seed(mode)
            chosen = {i.ref for i in items if i.ref in chosen and any(s.matches(i, categories) for s in seeds)}
        out: list[Item] = []
        refs: set[str] = set()
        renamed: dict[str, str] = {}
        changes: dict[str, list[str]] = {}
        failed: dict[str, str] = {}
        moved: dict[str, str] = {}
        for item in items:
            if item.ref not in chosen:
                out.append(item)
                continue
            obj: dict[str, Any] = copy.deepcopy(item.obj)
            done: list[str] = []
            metadata_paths: set[tuple[str, ...]] = set()
            try:
                for t in policy.transforms(mode):
                    if t.matches(Item(item.res, obj), classes[item.ref], categories):
                        done += t.apply(obj, metadata_paths, secret=item.res.key == "core/secrets")
            except TransformError as e:
                failed[item.ref] = f"transform: {e}"
                continue
            new = Item(item.res, obj, frozenset(metadata_paths))
            if new.namespace != item.namespace:
                moved[item.namespace] = new.namespace
            out.append(new)
            refs.add(new.ref)
            renamed[item.ref] = new.ref
            if done:
                changes[new.ref] = done
        # a namespace the objects moved to takes the Namespace object of the one they came from, under its new name,
        # unless the point holds one of that name
        names = {i.name for i in items if i.res.key == "core/namespaces"}
        for item in items:
            if item.res.key == "core/namespaces" and item.name in moved and moved[item.name] not in names:
                ns = copy.deepcopy(item.obj)
                ns["metadata"]["name"] = moved[item.name]
                ns["metadata"].pop("uid", None)
                # the label the API server sets to every namespace's name
                labels = ns["metadata"].get("labels") or {}
                if NAME_LABEL in labels:
                    labels[NAME_LABEL] = moved[item.name]
                out.append(Item(item.res, ns))
        return Selection(classes, out, refs, renamed, changes, failed)

    def unmatched(self) -> list[str]:
        return sorted(ref for ref, c in self.classes.items() if c == UNMATCHED)


def classify_report(items: list[Item], policy: Policy, mode: str, unmatched: str, *, seed: bool = False) -> dict[str, Any]:
    """The dry run of a restore: each class's objects counted per resource, every unmatched object, what the mode's
    restore takes and what its transforms change in each object."""
    result = Selection.of(items, policy, mode, unmatched, seed=seed)
    by_ref = {i.ref: i for i in items}
    classes: dict[str, dict[str, int]] = {c: {} for c in (*CLASSES, UNMATCHED)}
    for ref, c in result.classes.items():
        key = by_ref[ref].res.key
        classes[c][key] = classes[c].get(key, 0) + 1
    return {
        "mode": mode,
        "restore": sorted(policy.restore(mode)),
        "unmatchedPolicy": unmatched,
        "classes": {c: dict(sorted(v.items())) for c, v in classes.items() if c != UNMATCHED},
        "unmatched": result.unmatched(),
        "transformed": dict(sorted(result.changes.items())),
        "failed": dict(sorted(result.failed.items())),
        "counts": {
            **{c: sum(v.values()) for c, v in classes.items()},
            "restored": len(result.refs),
        },
    }


def lookup(obj: Any, path: list[str]) -> tuple[bool, Any]:
    for key in path:
        if not isinstance(obj, dict) or key not in obj:
            return False, None
        obj = obj[key]
    return True, obj


def nested(path: list[str], value: Any) -> dict[str, Any]:
    out: Any = value
    for key in reversed(path):
        out = {key: out}
    return dict(out)


def base_phase(item: Item) -> int:
    key, res = item.res.key, item.res
    if key == "apiextensions.k8s.io/customresourcedefinitions":
        return CRDS
    if key == "core/namespaces":
        return NAMESPACES
    if res.group == ADMISSION_GROUP:
        return ADMISSION
    if res.group == AGGREGATION_GROUP:
        return AGGREGATED
    if not res.namespaced:
        return CLUSTER_SCOPED
    if key in BASIC_RESOURCES:
        return BASICS
    if key in WORKLOAD_RESOURCES:
        return WORKLOADS
    return NAMESPACED


def with_needs(chosen: list[Item], kept: list[Item]) -> list[Item]:
    """The kept objects with the Namespace objects of their namespaces and the custom resource definitions of their
    kinds, which they need to be created."""
    names = {i.namespace for i in kept}
    kinds = {(i.res.group, i.res.resource) for i in kept}
    refs = {i.ref for i in kept}
    needs = [
        i
        for i in chosen
        if i.ref not in refs
        and (
            (i.res.key == "core/namespaces" and i.name in names)
            or (
                i.res.key == "apiextensions.k8s.io/customresourcedefinitions"
                and ((i.obj.get("spec") or {}).get("group"), ((i.obj.get("spec") or {}).get("names") or {}).get("plural"))
                in kinds
            )
        )
    ]
    return needs + kept


def plan(items: list[Item], namespaces: list[str], refs: set[str] | None = None) -> list[tuple[int, Item]]:
    """The objects a restore creates, in order: by phase, owners before their dependents (an object's phase is never
    before its owners'), then by resource, namespace and name. A selection of namespaces takes their objects, their
    Namespace objects and the custom resource definitions of the kinds they hold; a selection of objects (refs, the
    classes a mode restores) takes them, with the same Namespace objects and definitions."""
    chosen = [i for i in items if i.res.key not in RESTORE_SKIP]
    if namespaces:
        wanted = set(namespaces)
        chosen = with_needs(
            chosen, [i for i in chosen if i.namespace in wanted or (i.res.key == "core/namespaces" and i.name in wanted)]
        )
    if refs is not None:
        chosen = with_needs(chosen, [i for i in chosen if i.ref in refs])
    by_uid = {i.uid: i for i in chosen if i.uid}
    phases: dict[str, int] = {}

    def phase(item: Item, seen: frozenset[str] = frozenset()) -> int:
        if item.uid in phases:
            return phases[item.uid]
        p = base_phase(item)
        # definitions and namespaces come first whoever owns them (a package manager's revision, say): what they hold
        # needs them, and a reference to an owner restored later is dropped, as the owner takes them over again
        if p in (CRDS, NAMESPACES):
            if item.uid:
                phases[item.uid] = p
            return p
        for o in item.obj["metadata"].get("ownerReferences") or []:
            owner = by_uid.get(o.get("uid", ""))
            if owner is not None and owner.uid not in seen:
                p = max(p, phase(owner, seen | {item.uid}))
        if item.uid:
            phases[item.uid] = p
        return p

    depth: dict[str, int] = {}

    def owners_depth(item: Item, seen: frozenset[str] = frozenset()) -> int:
        if item.uid in depth:
            return depth[item.uid]
        d = 0
        for o in item.obj["metadata"].get("ownerReferences") or []:
            owner = by_uid.get(o.get("uid", ""))
            if owner is not None and owner.uid not in seen:
                d = max(d, 1 + owners_depth(owner, seen | {item.uid}))
        if item.uid:
            depth[item.uid] = d
        return d

    return sorted(
        ((phase(i), i) for i in chosen), key=lambda pi: (pi[0], owners_depth(pi[1]), pi[1].res.key, pi[1].namespace, pi[1].name)
    )


def prepared(item: Item, uids: dict[str, str], guards: Guards) -> dict[str, Any]:
    """The object as a create takes it: without what the API server sets, its status or the old cluster's addresses and
    volume bindings, with ownerReferences to the restored owners only, stamped, and in adopt mode paused, held and
    dormant, each change recorded on the object."""
    obj = copy.deepcopy(item.obj)
    obj.pop("status", None)
    meta = obj["metadata"]
    for key in SERVER_METADATA:
        meta.pop(key, None)
    if meta.get("name"):
        meta.pop("generateName", None)
    refs = [{**o, "uid": uids[o["uid"]]} for o in meta.get("ownerReferences") or [] if o.get("uid") in uids]
    if refs:
        meta["ownerReferences"] = refs
    else:
        meta.pop("ownerReferences", None)
    spec = obj.get("spec")
    if item.res.key == "core/services" and isinstance(spec, dict):
        if spec.get("clusterIP") != "None":
            spec.pop("clusterIP", None)
            spec.pop("clusterIPs", None)
        spec.pop("healthCheckNodePort", None)
        for port in spec.get("ports") or []:
            port.pop("nodePort", None)
    if item.res.key == "core/persistentvolumeclaims" and isinstance(spec, dict):
        spec.pop("volumeName", None)
        annotations = meta.get("annotations") or {}
        for key in PVC_BINDING:
            annotations.pop(key, None)
    if guards.stamp:
        meta.setdefault("labels", {})[guards.stamp[0]] = guards.stamp[1]
    changes = guards.changes(item)
    for c in changes:
        put(obj, c.path, c.after)
    if changes:
        meta.setdefault("annotations", {})[FROZEN_KEY] = frozen_annotation(item.obj, changes)
    if meta.get("annotations") == {}:
        meta.pop("annotations")
    return obj


TRANSIENT = frozenset({NOT_FOUND, CONFLICT, 429, 500, 502, 503, 504})


def create(api: API, item: Item, body: dict[str, Any], attempts: int = 5) -> tuple[str, dict[str, Any] | None]:
    """Creates one object: created with the new object, existing, or failed with the reason. A custom resource's API
    may not serve yet right after its definition was established, and a webhook may not answer yet: those are
    retried."""
    reason = ""
    for attempt in range(attempts):
        try:
            return "created", api.request("POST", item.res.path(item.namespace), body)
        except APIError as e:
            if e.status == CONFLICT and "already exists" in e.reason:
                return "existing", api.get(item.res.path(item.namespace, item.name))
            reason = f"{e.status} {e.reason}"
            if e.status not in TRANSIENT or attempt == attempts - 1:
                break
            time.sleep(min(2**attempt, 10))
    return "failed: " + reason, None


def wait_established(api: API, names: list[str], timeout: float) -> list[str]:
    """The custom resource definitions that are not established with their names accepted within the timeout."""
    deadline, pending = time.monotonic() + timeout, list(names)
    while pending and time.monotonic() < deadline:
        still = []
        for name in pending:
            crd = api.get(f"/apis/apiextensions.k8s.io/v1/customresourcedefinitions/{quote(name, safe='')}")
            # right after the create, status and its conditions may still be null
            conditions = {c["type"]: c["status"] for c in (crd.get("status") or {}).get("conditions") or []}
            if conditions.get("Established") != "True" or conditions.get("NamesAccepted") != "True":
                still.append(name)
        pending = still
        if pending:
            time.sleep(1)
    return pending


def set_path(obj: dict[str, Any], path: list[str], value: Any) -> None:
    for key in path[:-1]:
        child = obj.get(key)
        if not isinstance(child, dict):
            child = obj[key] = {}
        obj = child
    obj[path[-1]] = value


def restore(
    api: API,
    items: list[Item],
    namespaces: list[str],
    guards: Guards,
    selection: Selection | None = None,
    on_existing: str = "skip",
    crd_timeout: float = 120,
) -> dict[str, Any]:
    """Creates the objects in order and reports each as created, existing or failed (an existing one fails too with
    on_existing fail); with a selection, only the objects it takes and what they need, as it transformed them."""
    uids: dict[str, str] = {}
    report: dict[str, Any] = {"created": [], "existing": [], "failed": {}}
    if selection is not None:
        items = selection.items
        report["failed"].update(selection.failed)
        report["transformed"] = dict(sorted(selection.changes.items()))
    order = plan(items, namespaces, selection.refs if selection else None)
    if selection is not None:
        taken = {i.ref for _, i in order}
        skipped: dict[str, int] = {}
        for ref, c in selection.classes.items():
            if selection.renamed.get(ref, ref) not in taken and ref not in selection.failed:
                skipped[c] = skipped.get(c, 0) + 1
        report["skipped"] = skipped
    current = -1
    crds: list[str] = []
    for phase, item in order:
        if phase != current and current == CRDS and crds:
            for name in wait_established(api, crds, crd_timeout):
                report["failed"][f"apiextensions.k8s.io/customresourcedefinitions {name}"] = "not established"
        current = phase
        outcome, live = create(api, item, prepared(item, uids, guards))
        if live is not None and item.uid:
            uids[item.uid] = live["metadata"]["uid"]
        if outcome == "created":
            report["created"].append(item.ref)
            if phase == CRDS:
                crds.append(item.name)
        elif outcome == "existing" and on_existing == "fail" and selection is not None and item.ref in selection.refs:
            report["failed"][item.ref] = "exists already, and the policy says onExisting: fail"
        elif outcome == "existing":
            report["existing"].append(item.ref)
        else:
            report["failed"][item.ref] = outcome.removeprefix("failed: ")
    if current == CRDS and crds:
        for name in wait_established(api, crds, crd_timeout):
            report["failed"][f"apiextensions.k8s.io/customresourcedefinitions {name}"] = "not established"
    report["counts"] = {k: len(report[k]) for k in ("created", "existing", "failed")}
    return report


# ---- verify and unpause ----


def contains(live: Any, expected: Any) -> bool:
    """Whether live holds everything expected holds; what the API server defaulted may be added."""
    if isinstance(expected, dict):
        return isinstance(live, dict) and all(k in live and contains(live[k], v) for k, v in expected.items())
    if isinstance(expected, list):
        return isinstance(live, list) and len(live) == len(expected) and all(map(contains, live, expected))
    return bool(live == expected)


EXACT_DATA_FIELDS = {"core/secrets": ("data",), "core/configmaps": ("data", "binaryData")}


def differing_fields(resource: str, live: dict[str, Any], expected: dict[str, Any]) -> list[str]:
    """Compare Secret and ConfigMap payloads exactly and allow API defaults in other resource fields."""
    exact = EXACT_DATA_FIELDS.get(resource, ())
    differences = [key for key in exact if (live.get(key) or {}) != (expected.get(key) or {})]
    ignored = {"apiVersion", "kind", "metadata", "status", *exact}
    differences.extend(
        key for key, value in expected.items() if key not in ignored and (key not in live or not contains(live[key], value))
    )
    return differences


def owners(metadata: dict[str, Any]) -> dict[str, dict[str, Any]]:
    """Kubernetes identifies owners by UID. Both optional flags default to false."""
    return {
        owner["uid"]: {key: value for key, value in owner.items() if key not in {"controller", "blockOwnerDeletion"} or value}
        for owner in metadata.get("ownerReferences") or []
    }


def live_owner_uids(api: API, item: Item, live: dict[str, Any], planned: dict[str, Item], uids: dict[str, str]) -> dict[str, str]:
    """Resolve an already-attached owner that comes later in the restore plan, such as a package revision owning a CRD."""
    attached = {ref["uid"] for ref in live["metadata"].get("ownerReferences") or []}
    resolved = {}
    for ref in item.obj["metadata"].get("ownerReferences") or []:
        uid = ref["uid"]
        if uid in uids:
            resolved[uid] = uids[uid]
            continue
        if not attached or uid not in planned:
            continue
        owner = planned[uid]
        try:
            target = api.get(owner.res.path(owner.namespace, owner.name))
        except APIError as e:
            if e.status == NOT_FOUND:
                continue
            raise
        target_uid = target["metadata"]["uid"]
        if target_uid in attached:
            resolved[uid] = target_uid
    return resolved


def verify(
    api: API, items: list[Item], report: dict[str, Any], guards: Guards, *, expect_cold: bool = False, stamp_check: bool = False
) -> list[str]:
    """Checks every object the report says the restore created against the point; with expect_cold, that every
    created or existing object is paused, held and dormant as the policy wants, so nothing acts on it; with
    stamp_check, that every created object still carries the run's stamp and no other writer changed it."""
    created = set(report.get("created") or [])
    # an owner that existed already maps to its live UID as in the restore, so its dependents keep their reference
    existing = set(report.get("existing") or [])
    pending = created | existing
    problems = list(report.get("failed") or {})
    uids: dict[str, str] = {}
    order = plan(items, [])
    planned = {item.uid: item for _, item in order if item.uid and item.ref in pending}
    for _, item in order:
        if item.ref not in pending:
            continue
        pending.remove(item.ref)
        try:
            live = api.get(item.res.path(item.namespace, item.name))
            if item.ref in created:
                owner_uids = live_owner_uids(api, item, live, planned, uids)
        except APIError as e:
            problems.append(f"{item.ref}: {e.status}")
            continue
        if item.uid:
            uids[item.uid] = live["metadata"]["uid"]
        if expect_cold:
            problems.extend(f"{item.ref}: not cold, {c.kind} {'.'.join(c.path)}" for c in guards.changes(Item(item.res, live)))
        if item.ref not in created:
            continue
        if stamp_check:
            problems.extend(stamp_problems(item, live, guards))
        expected = prepared(item, owner_uids, guards)
        problems.extend(f"{item.ref}: {key} differs" for key in differing_fields(item.res.key, live, expected))
        meta, live_meta = expected["metadata"], live["metadata"]
        problems.extend(
            f"{item.ref}: {p} differ"
            for p in ("labels", "annotations")
            if not contains(live_meta.get(p) or {}, meta.get(p) or {})
        )
        if owners(live_meta) != owners(meta):
            problems.append(f"{item.ref}: ownerReferences differ")
    problems.extend(f"{ref}: reported by restore but absent from the verification plan" for ref in sorted(pending))
    return problems


def stamp_problems(item: Item, live: dict[str, Any], guards: Guards) -> list[str]:
    """Whether a created object still carries the run's stamp and only this procedure wrote it: any other writer of
    its content (a manager entry without a subresource) took it over."""
    meta = live.get("metadata") or {}
    problems = []
    if guards.stamp and (meta.get("labels") or {}).get(guards.stamp[0]) != guards.stamp[1]:
        problems.append(f"{item.ref}: the stamp {guards.stamp[0]} is gone")
    others = sorted(
        {
            str(m.get("manager", ""))
            for m in meta.get("managedFields") or []
            if m.get("manager") != FIELD_MANAGER and not m.get("subresource")
        }
    )
    if others:
        problems.append(f"{item.ref}: written by {', '.join(others)}")
    return problems


def unpause(api: API, items: list[Item], guards: Guards) -> dict[str, int]:
    """Takes back, on the live objects of the point, everything an adopt restore changed so that no controller acts on
    them, as a release of every wave. An object that is gone is left out."""
    live, missing = [], 0
    for item in items:
        if not guards.changes(item) and not frozen_entries(item.obj):
            continue
        try:
            live.append(Item(item.res, api.get(item.res.path(item.namespace, item.name))))
        except APIError as e:
            if e.status != NOT_FOUND:
                raise
            missing += 1
    counts = release_items(api, live, guards, [])
    counts["missing"] += missing
    return counts


def merge(a: dict[str, Any], b: dict[str, Any]) -> dict[str, Any]:
    out = dict(a)
    for k, v in b.items():
        out[k] = merge(out[k], v) if isinstance(out.get(k), dict) and isinstance(v, dict) else v
    return out


# ---- freeze and release ----


def might_match(s: Selector, res: Resource) -> bool:
    """Whether a selector can match objects of the resource, judged by its resource, group, kind and category keys."""
    spec = s.spec
    if "resource" in spec and not fnmatch.fnmatchcase(res.key, str(spec["resource"])):
        return False
    if "group" in spec and not fnmatch.fnmatchcase(res.group or CORE, str(spec["group"])):
        return False
    if "kind" in spec and (f"{res.group or CORE}/{res.kind}" if "/" in str(spec["kind"]) else res.kind) != str(spec["kind"]):
        return False
    return "category" not in spec or any(fnmatch.fnmatchcase(c, str(spec["category"])) for c in res.categories)


def candidates(resources: list[Resource], guards: Guards) -> list[Resource]:
    """The resources whose objects a freeze or release may change."""
    out = []
    for res in resources:
        selectors = [p.selector for p in guards.pauses] + [h.selector for h in guards.holds]
        if any(might_match(s, res) for s in selectors) or (res.key in DORMANT_PATHS and guards.dormant.workloads != []):
            out.append(res)
    return out


@dataclass
class Record:
    """The record of a freeze, written after every change so that an interrupted freeze is released exactly: each
    object changed, its resource, and the changes, in the order they were made."""

    path: Path | None
    entries: list[dict[str, Any]] = field(default_factory=list)

    def add(self, item: Item, changes: list[Change]) -> None:
        self.entries.append(
            {
                "resource": asdict(item.res),
                "namespace": item.namespace,
                "name": item.name,
                "changes": [c.entry() for c in changes],
            }
        )
        if self.path is not None:
            tmp = self.path.with_name(self.path.name + ".tmp")
            tmp.write_text(json.dumps({"format": RECORD_FORMAT, "entries": self.entries}, indent=1, sort_keys=True))
            tmp.replace(self.path)

    @staticmethod
    def read(path: str) -> list[dict[str, Any]]:
        data = json.loads(Path(path).read_text(encoding="utf-8"))
        if data.get("format") != RECORD_FORMAT:
            raise SystemExit(f"{path} is not a record of the format {RECORD_FORMAT}")
        return list(data.get("entries") or [])


def patch_object(api: API, item: Item, body: dict[str, Any]) -> bool:
    """A merge patch of one object; False if it is gone. Any other refusal stops the freeze or release there: what it
    changed so far is on the objects and in the record."""
    try:
        api.request("PATCH", item.res.path(item.namespace, item.name), body, "application/merge-patch+json")
    except APIError as e:
        if e.status != NOT_FOUND:
            raise SystemExit(f"stopped at {item.ref}: {e}; what was changed before is recorded") from None
        return False
    return True


def live_items(api: API, resources: list[Resource], page_size: int = 500) -> list[Item]:
    return [Item(res, obj) for res in resources for obj in list_objects(api, res, page_size)]


def freeze(api: API, resources: list[Resource], guards: Guards, only: list[str], record: Record) -> dict[str, int]:
    """Makes the guards' changes on the live cluster, in order: every hold first, so that no configuration manager
    undoes the rest, then dormant workloads, then pauses. Each object's changes of one kind are one patch, recorded on
    the object and in the record before the next. With only, just the changes of the named waves. An object already
    changed is left as it is, so a freeze can run again after an interruption."""
    require_waves(guards, only)
    items = [i for i in live_items(api, candidates(resources, guards)) if not i.obj["metadata"].get("deletionTimestamp")]
    counts = {"hold": 0, "dormant": 0, "pause": 0, "missing": 0}
    for kind in ("hold", "dormant", "pause"):
        for item in items:
            done = {json.dumps(e["path"]) for e in frozen_entries(item.obj)}
            changes = [
                c
                for c in guards.changes(item)
                if c.kind == kind and json.dumps(c.path) not in done and (not only or c.wave in only)
            ]
            if not changes:
                continue
            body: dict[str, Any] = {}
            for c in changes:
                body = merge(body, nested(c.path, None if c.after is ABSENT else c.after))
            annotation = frozen_annotation(item.obj, changes)
            body = merge(body, {"metadata": {"annotations": {FROZEN_KEY: annotation}}})
            if not patch_object(api, item, body):
                counts["missing"] += 1
                continue
            for c in changes:
                put(item.obj, c.path, c.after)
            item.obj["metadata"].setdefault("annotations", {})[FROZEN_KEY] = annotation
            record.add(item, changes)
            counts[kind] += 1
    return counts


def release(
    api: API, resources: list[Resource], guards: Guards, waves: list[str], record: list[dict[str, Any]] | None
) -> dict[str, int]:
    """Takes back what a restore or a freeze changed, as the objects' annotation FROZEN_KEY lists it: the changes of
    the named waves, in the policy's order of waves, or all of them without --wave, in reverse order of a freeze
    (pauses, dormant workloads, holds last). Objects come from the record, else from listing the resources the policy
    may change."""
    if record is not None:
        items = []
        for e in record:
            res = Resource(**e["resource"])
            try:
                items.append(Item(res, api.get(res.path(e["namespace"], e["name"]))))
            except APIError as err:
                if err.status != NOT_FOUND:
                    raise
    else:
        items = live_items(api, candidates(resources, guards))
    return release_items(api, items, guards, waves)


def require_waves(guards: Guards, waves: list[str]) -> None:
    """Refuses wave names the policy's release does not declare: a misspelt one would select no change at all."""
    known = [w.name for w in guards.waves]
    unknown = [w for w in waves if w not in known]
    if unknown:
        raise SystemExit(f"the policy has no release wave {', '.join(unknown)}")


def release_items(api: API, items: list[Item], guards: Guards, waves: list[str]) -> dict[str, int]:
    """Takes back, on the live objects given, the changes their annotation FROZEN_KEY lists: of the named waves, or
    all of them."""
    require_waves(guards, waves)
    if waves:
        rank = {w.name: n for n, w in enumerate(guards.waves)}
        passes: list[tuple[str | None, str]] = [(w, k) for w in sorted(set(waves), key=rank.__getitem__) for k in RELEASE_ORDER]
    else:
        passes = [(None, k) for k in RELEASE_ORDER]
    counts = {"pause": 0, "dormant": 0, "hold": 0, "missing": 0}
    for wave, kind in passes:
        for item in items:
            entries = frozen_entries(item.obj)
            taken = [e for e in entries if e["kind"] == kind and (wave is None or e.get("wave", "") == wave)]
            if not taken:
                continue
            body: dict[str, Any] = {}
            for e in taken:
                c = Change.of_entry(e)
                body = merge(body, nested(c.path, None if c.before is ABSENT else c.before))
            left = [e for e in entries if e not in taken]
            annotation = json.dumps(left, sort_keys=True, separators=(",", ":")) if left else None
            body = merge(body, {"metadata": {"annotations": {FROZEN_KEY: annotation}}})
            if not patch_object(api, item, body):
                counts["missing"] += 1
                continue
            for e in taken:
                c = Change.of_entry(e)
                put(item.obj, c.path, c.before)
            annotations = item.obj["metadata"].setdefault("annotations", {})
            if left:
                annotations[FROZEN_KEY] = annotation
            else:
                annotations.pop(FROZEN_KEY, None)
            counts[kind] += 1
    return counts


# ---- compare and reconcile ----


def identities(
    items: list[Item], policy: Policy, categories: dict[tuple[str, str], list[str]]
) -> dict[str, tuple[str, str | None]]:
    """Each object's external name under the policy's identities, by reference: (its kind's key, the name, or None
    when the object has the field's rule but no name yet)."""
    out: dict[str, tuple[str, str | None]] = {}
    for item in items:
        for rule in policy.identities:
            if rule.selector.matches(item, categories):
                if rule.path is None:
                    break
                found, value = lookup(item.obj, rule.path)
                out[item.ref] = (item.res.key, str(value) if found and value not in (None, "") else None)
                break
    return out


def compare(api: API, items: list[Item], policy: Policy, expect: str) -> dict[str, Any]:
    """The external names of the point's objects against those of the live cluster's: in fresh mode (disjoint) no
    name may be shared, in adopt mode (subset) every live object must have a name the point holds."""
    if not policy.identities:
        raise SystemExit("the policy declares no identities, so there is nothing to compare")
    resources = discover(api)
    categories = {(r.group, r.kind): r.categories for r in resources} | categories_of(items)
    wanted = [r for r in resources if any(might_match(rule.selector, r) for rule in policy.identities)]
    source = identities(items, policy, categories)
    target = identities(live_items(api, wanted), policy, categories)
    names = {(key, name): ref for ref, (key, name) in source.items() if name}
    shared = sorted(
        f"{ref} has {name}, as {names[key, name]} in the point"
        for ref, (key, name) in target.items()
        if name and (key, name) in names
    )
    unnamed = sorted(ref for ref, (_, name) in target.items() if name is None)
    extra = sorted(
        f"{ref} has {name}, which the point does not hold"
        for ref, (key, name) in target.items()
        if name and (key, name) not in names
    )
    problems = shared if expect == "disjoint" else unnamed + extra
    return {
        "expect": expect,
        "source": len(source),
        "target": len(target),
        "shared": shared,
        "unnamed": unnamed,
        "extra": extra,
        "problems": problems,
    }


def obsolete(
    api: API,
    index: dict[str, Any],
    namespaces: list[str],
    stamp: tuple[str, str],
    order: list[tuple[int, Item]],
    selection: Selection,
) -> list[Item]:
    """Run-owned objects absent from the newer point, within its captured types and the requested namespaces."""
    # A failed transform leaves its intended target name unknown. A mode can also skip objects the point still holds.
    if selection.failed:
        return []
    kept = {i.ref for _, i in order} | (selection.classes.keys() - selection.renamed.keys())
    out = []
    label, run_id = stamp
    query = f"?labelSelector={quote(f'{label}={run_id}', safe='')}"
    scopes = sorted(set(namespaces) - {""}) if namespaces else [""]
    exclusions = index.get("excluded") or {}
    omitted = set(exclusions.get("byLabel", [])) | set(exclusions.get("byNamespace", []))
    for raw in index["resources"]:
        res = Resource(**raw)
        if res.key in RESTORE_SKIP or (namespaces and not res.namespaced):
            continue
        for namespace in scopes:
            try:
                page = api.get(res.path(namespace) + query)
            except APIError as e:
                if e.status == NOT_FOUND:
                    continue
                raise
            for obj in page.get("items") or []:
                item = Item(res, obj)
                if item.ref not in kept and object_key(res, obj) not in omitted and not regenerated(res, obj):
                    out.append(item)
    return out


def reconcile(api: API, namespaces: list[str], guards: Guards, selection: Selection, index: dict[str, Any]) -> dict[str, Any]:
    """Brings a target up to a newer point of the same data set, touching only what this run stamped: an object the
    point holds that is missing is created, one this run created that changed is replaced by the point's content,
    and one this run created that the point no longer holds is deleted. Everything else is left as it is."""
    if guards.stamp is None:
        raise SystemExit("a reconcile needs the policy's stamp and the run's ID (--run-id)")
    label, run_id = guards.stamp
    report: dict[str, Any] = {
        "created": [],
        "updated": [],
        "unchanged": [],
        "deleted": [],
        "foreign": [],
        "failed": dict(selection.failed),
    }
    order = plan(selection.items, namespaces, selection.refs)
    planned = {item.uid: item for _, item in order if item.uid}
    uids: dict[str, str] = {}
    for _, item in order:
        path = item.res.path(item.namespace, item.name)
        try:
            live: dict[str, Any] | None = api.get(path)
        except APIError as e:
            if e.status != NOT_FOUND:
                report["failed"][item.ref] = f"{e.status} {e.reason}"
                continue
            live = None
        if live is None:
            outcome, created = create(api, item, prepared(item, uids, guards))
            if created is not None and item.uid:
                uids[item.uid] = created["metadata"]["uid"]
            if outcome == "created":
                report["created"].append(item.ref)
            elif outcome != "existing":
                report["failed"][item.ref] = outcome.removeprefix("failed: ")
            continue
        if item.uid:
            uids[item.uid] = live["metadata"]["uid"]
        if (live["metadata"].get("labels") or {}).get(label) != run_id:
            report["foreign"].append(item.ref)
            continue
        try:
            body = prepared(item, live_owner_uids(api, item, live, planned, uids), guards)
            preserve_target_metadata(item, guards, live["metadata"], body["metadata"])
            changed = update_restored(api, path, item.res.key, live, body)
        except APIError as e:
            report["failed"][item.ref] = f"{e.status} {e.reason}"
            continue
        report["updated" if changed else "unchanged"].append(item.ref)
    gone = obsolete(api, index, namespaces, guards.stamp, order, selection)
    for item in sorted(gone, key=base_phase, reverse=True):
        try:
            api.request(
                "DELETE",
                item.res.path(item.namespace, item.name),
                {
                    "apiVersion": "v1",
                    "kind": "DeleteOptions",
                    "preconditions": {key: item.obj["metadata"][key] for key in ("uid", "resourceVersion")},
                },
            )
        except APIError as e:
            if e.status != NOT_FOUND:
                report["failed"][item.ref] = f"{e.status} {e.reason}"
                continue
        report["deleted"].append(item.ref)
    report["counts"] = {k: len(report[k]) for k in ("created", "updated", "unchanged", "deleted", "foreign", "failed")}
    return report


def preserve_target_metadata(item: Item, guards: Guards, live: dict[str, Any], desired: dict[str, Any]) -> None:
    """Carry target-added labels and annotations into the replacement unless the policy controls their paths."""
    controlled = item.metadata_paths.union(tuple(h.path) for h in guards.hold(item))
    for field_name in ("labels", "annotations"):
        path = ("metadata", field_name)
        if ("metadata",) in controlled or path in controlled:
            continue
        for key, value in (live.get(field_name) or {}).items():
            if (*path, key) not in controlled:
                desired.setdefault(field_name, {}).setdefault(key, value)
    if item.res.key == "core/persistentvolumeclaims":
        annotations = live.get("annotations") or {}
        for key in PVC_BINDING:
            if key in annotations:
                desired.setdefault("annotations", {})[key] = annotations[key]


def update_restored(api: API, path: str, resource: str, live: dict[str, Any], body: dict[str, Any]) -> bool:
    """Replace changed content, or patch just the ownership when other fields already match."""
    metadata = body["metadata"]
    version = live["metadata"]["resourceVersion"]
    if same_content(resource, live, body):
        if owners(live["metadata"]) == owners(metadata):
            return False
        patch = {"metadata": {"ownerReferences": metadata.get("ownerReferences"), "resourceVersion": version}}
        api.request("PATCH", path, patch, "application/merge-patch+json")
    else:
        # A new claim binds on its target. A replacement must retain the binding the target assigned.
        if resource == "core/persistentvolumeclaims" and "volumeName" in live["spec"]:
            body["spec"]["volumeName"] = live["spec"]["volumeName"]
        # Finalizers on an existing object belong to the controllers handling its deletion on this cluster.
        metadata["finalizers"] = live["metadata"].get("finalizers", [])
        metadata["resourceVersion"] = version
        api.request("PUT", path, body)
    return True


def same_content(resource: str, live: dict[str, Any], body: dict[str, Any]) -> bool:
    """Whether the live object holds the body's content, labels and annotations: a Secret's or ConfigMap's data
    exactly, everything else with what the API server or a controller adds allowed."""
    if differing_fields(resource, live, body):
        return False
    meta, live_meta = body["metadata"], live["metadata"]
    return all((live_meta.get(p) or {}) == (meta.get(p) or {}) for p in ("labels", "annotations"))


# ---- command line ----


def connect(args: argparse.Namespace, environ: dict[str, str]) -> API:
    """The API server: --server, the token and the CA from --credentials (a binding's directory of the keys server,
    token and ca.crt), else --token-file or KUBE_TOKEN and --ca-file."""
    server, token, ca_file = args.server, Token(environ.get("KUBE_TOKEN", "")), args.ca_file
    if args.credentials:
        directory = Path(args.credentials)
        if (directory / "server").is_file() and not server:
            server = (directory / "server").read_text(encoding="utf-8").strip()
        token = Token(path=directory / "token")
        if (directory / "ca.crt").is_file():
            ca_file = str(directory / "ca.crt")
    if args.token_file:
        token = Token(path=Path(args.token_file))
    if not server:
        raise SystemExit("no API server (--server or a credentials directory's server)")
    if not token.current():
        raise SystemExit("no token (--credentials, --token-file or KUBE_TOKEN)")
    return API(server, token, ca_file, args.qps)


def wait_ready(api: API, timeout: float) -> None:
    """Waits until the API server is ready (/readyz), as a target that just started may not be."""
    deadline = time.monotonic() + timeout
    while True:
        try:
            api.request("GET", "/readyz", accept="text/plain")
        except (APIError, OSError) as e:
            if time.monotonic() > deadline:
                raise SystemExit(f"the API server was not ready within {timeout:.0f} s: {e}") from None
            time.sleep(2)
        else:
            return


class PolicyDocument(argparse.Action):
    """--policy (any number of files) and --policy-json (one document) append to one list, ("file", path) or
    ("inline", document), in the order given."""

    def __call__(
        self, _parser: argparse.ArgumentParser, namespace: argparse.Namespace, value: Any, option: str | None = None
    ) -> None:
        given = list(getattr(namespace, self.dest) or [])
        if option == "--policy":
            given += [("file", str(path)) for path in value]
        else:
            given.append(("inline", str(value)))
        setattr(namespace, self.dest, given)


def command_line() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="cluster_state.py", description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    commands = parser.add_subparsers(dest="command", required=True)
    for name in ("capture", "classify", "restore", "verify", "unpause", "freeze", "release", "compare", "reconcile"):
        command = commands.add_parser(name)
        if name != "capture":
            # one list of both, in the order given
            command.add_argument("--policy", dest="policies", action=PolicyDocument, default=[], nargs="*")
            command.add_argument("--policy-json", dest="policies", action=PolicyDocument, default=[])
            command.add_argument("--mode", choices=MODES, default="adopt")
            command.add_argument("--unmatched", choices=("fail", "skip", "carry"), default="carry")
            command.add_argument("--run-id", default="", nargs="?", const="")
        if name in {"classify", "restore"}:
            command.add_argument("--seed", action="store_true")
        if name == "classify":
            continue
        command.add_argument("--server", default="")
        command.add_argument("--credentials")
        command.add_argument("--ready-timeout", type=float, default=0)
        command.add_argument("--token-file")
        command.add_argument("--ca-file")
        # the capture reads a live cluster gently; a restore writes into a cluster that waits for it
        command.add_argument("--qps", type=float, default=10 if name == "capture" else 50)
        if name == "capture":
            command.add_argument("--exclude", action="append", default=[])
            command.add_argument("--include", action="append", default=[])
            command.add_argument("--force-include", action="append", default=[], type=parse_force_include)
            command.add_argument("--page-size", type=int, default=500)
            command.add_argument("--keep-status", action="append", default=[])
            command.add_argument("--drop-annotation", action="append", default=[])
        if name in {"restore", "reconcile"}:
            command.add_argument("--namespace", action="append", default=[])
        if name in {"restore", "verify"}:
            # the file the number of restored (verified) objects goes to: the procedure's restoredCount output
            command.add_argument("--count")
        if name == "compare":
            command.add_argument("--expect", choices=("disjoint", "subset"), required=True)
        if name == "verify":
            command.add_argument("--report", required=True)
            command.add_argument("--expect-cold", action="store_true")
            command.add_argument("--stamp-check", action="store_true")
            command.add_argument("--expect-classified", action="store_true")
        if name == "freeze":
            command.add_argument("--record", required=True)
            command.add_argument("--only", action="append", default=[])
        if name == "release":
            command.add_argument("--wave", action="append", default=[])
            command.add_argument("--record")
    return parser


def emit(stdout: IO[bytes], report: dict[str, Any]) -> None:
    stdout.write(json.dumps(report, indent=1, sort_keys=True).encode())


def on_live_cluster(api: API, args: argparse.Namespace, policy: Policy) -> None:
    """freeze and release: a live cluster's objects, no archive."""
    resources = discover(api)
    guards = Guards.of(policy, args.mode, [], args.run_id)
    guards.categories = {(r.group, r.kind): r.categories for r in resources}
    if args.command == "freeze":
        counts = freeze(api, resources, guards, args.only, Record(Path(args.record)))
    else:
        counts = release(api, resources, guards, args.wave, Record.read(args.record) if args.record else None)
    print(f"{args.command}: {json.dumps(counts, sort_keys=True)}", file=sys.stderr)


def select_for_write(items: list[Item], policy: Policy, args: argparse.Namespace, *, seed: bool = False) -> Selection:
    """Apply the mode and require a complete classification when the operator selected strict matching."""
    selection = Selection.of(items, policy, args.mode, args.unmatched, seed=seed)
    if args.unmatched == "fail" and (unmatched := selection.unmatched()):
        raise SystemExit(f"{len(unmatched)} unmatched objects, which no class of the policy takes: {', '.join(unmatched[:50])}")
    return selection


def nothing_restored(selection: Selection, restored_classes: list[str], mode: str) -> str:
    """The line a restore that takes none of the point's objects says: each class with its count, and what the mode
    restores, so that an empty restore is never mistaken for a full one."""
    counts: dict[str, int] = {}
    for c in selection.classes.values():
        counts[c] = counts.get(c, 0) + 1
    classes = ", ".join(f"{c} {n}" for c, n in sorted(counts.items())) or "no object at all"
    restores = ", ".join(restored_classes) or "no"
    return (
        f"0 objects restored: every object of the point was {classes} under mode {mode}; "
        f"mode {mode} restores only {restores} objects"
    )


def write_count(path: str | None, count: int) -> None:
    """The number of objects a restore restored or a verify verified, as the procedure's restoredCount output reads it."""
    if path:
        Path(path).write_text(str(count), encoding="utf-8")


def with_point(api: API, args: argparse.Namespace, policy: Policy, stdin: IO[bytes], stdout: IO[bytes]) -> None:
    """restore, verify, unpause, compare and reconcile: the point's archive on standard input against a cluster."""
    index, items = read_archive(stdin)
    guards = Guards.of(policy, args.mode, items, args.run_id)
    if args.command == "restore":
        # what the point left out, so that a restore shows it
        print(f"the point left out: {json.dumps(index.get('excluded', {}), sort_keys=True)}", file=sys.stderr)
        print(f"the restore leaves out of the point, as made again: {json.dumps(index['leftOut'])}", file=sys.stderr)
        selection = select_for_write(items, policy, args, seed=args.seed)
        report = restore(api, items, args.namespace, guards, selection, policy.on_existing(args.mode))
        report["excluded"] = index.get("excluded") or {}
        report["leftOut"] = index["leftOut"]
        emit(stdout, report)
        print(f"restore: {report['counts']}", file=sys.stderr)
        restored = report["counts"]["created"] + report["counts"]["existing"]
        if not selection.refs:
            print(nothing_restored(selection, sorted(policy.restore(args.mode)), args.mode), file=sys.stderr)
        write_count(args.count, restored)
        if report["failed"]:
            for ref, reason in sorted(report["failed"].items())[:50]:
                print(f"failed: {ref}: {reason}", file=sys.stderr)
            raise SystemExit(f"{len(report['failed'])} objects were not restored")
    elif args.command == "compare":
        result = compare(api, items, policy, args.expect)
        emit(stdout, result)
        if result["problems"]:
            raise SystemExit(f"compare ({args.expect}): " + "; ".join(result["problems"][:50]))
        print(f"compare ({args.expect}): {result['source']} names in the point, {result['target']} live", file=sys.stderr)
    elif args.command == "reconcile":
        result = reconcile(api, args.namespace, guards, select_for_write(items, policy, args), index)
        emit(stdout, result)
        print(f"reconcile: {result['counts']}", file=sys.stderr)
        if result["failed"]:
            raise SystemExit(f"{len(result['failed'])} objects were not reconciled: " + "; ".join(sorted(result["failed"])[:50]))
    elif args.command == "verify":
        report = json.loads(Path(args.report).read_text(encoding="utf-8"))
        # the objects as the restore transformed them, which the report names
        selection = Selection.of(items, policy, args.mode, args.unmatched)
        problems = verify(api, selection.items, report, guards, expect_cold=args.expect_cold, stamp_check=args.stamp_check)
        if problems:
            raise SystemExit("; ".join(problems[:50]))
        if args.expect_classified and (unmatched := selection.unmatched()):
            # every one, one per line, so that each gets its rule
            for ref in unmatched:
                print(f"unmatched: {ref}", file=sys.stderr)
            raise SystemExit(
                f"{len(unmatched)} unmatched objects, which no rule of the policy classes: {', '.join(unmatched[:50])}"
            )
        # what the restore restored: the objects it created and those it found existing, as its own count
        created = len(report.get("created", []))
        existing = len(report.get("existing", []))
        restored = created + existing
        if restored:
            print(f"verified objects: {restored} ({created} created, {existing} existing)", file=sys.stderr)
        else:
            print("verified nothing: the restore restored 0 objects", file=sys.stderr)
        write_count(args.count, restored)
    else:
        print(f"unpause: {unpause(api, items, guards)}", file=sys.stderr)


def main(argv: list[str], stdin: IO[bytes], stdout: IO[bytes], environ: dict[str, str]) -> None:
    args = command_line().parse_args(argv)
    if args.command == "classify":
        _, items = read_archive(stdin)
        report = classify_report(items, Policy.read(args.policies), args.mode, args.unmatched, seed=args.seed)
        emit(stdout, report)
        print(f"classify ({args.mode}): {json.dumps(report['counts'], sort_keys=True)}", file=sys.stderr)
        return
    api = connect(args, environ)
    if args.ready_timeout:
        wait_ready(api, args.ready_timeout)
    if args.command == "capture":
        index = capture(
            api,
            set(args.exclude),
            set(args.include),
            args.force_include,
            args.page_size,
            stdout,
            frozenset(args.keep_status),
            frozenset(args.drop_annotation),
        )
        print(f"captured {len(index['objects'])} objects of {len(index['resources'])} resources", file=sys.stderr)
        print(f"left out: {json.dumps(index['excluded'], sort_keys=True)}", file=sys.stderr)
        return
    policy = Policy.read(args.policies)
    if args.command in {"freeze", "release"}:
        on_live_cluster(api, args, policy)
    else:
        with_point(api, args, policy, stdin, stdout)


if __name__ == "__main__":
    main(sys.argv[1:], sys.stdin.buffer, sys.stdout.buffer, dict(os.environ))
