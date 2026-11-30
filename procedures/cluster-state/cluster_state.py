"""The steps of the procedure cluster-state (manifests.yaml): every Kubernetes object of a cluster, Secrets included, captured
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
  restore [--namespace <name>]... [--pause <category>=<annotation>=<value>]... [--hold <group>/<Kind>:<path>]...
      reads the archive from standard input, checks it against its index and creates its objects in dependency order:
      custom resource definitions (waiting until they are established), namespaces, the other cluster-scoped objects,
      service accounts, Secrets and ConfigMaps, the other namespaced objects, workloads, and admission configuration
      and aggregated APIs last. Owners come before their dependents, whose ownerReferences take the owners' new UIDs.
      Objects of a --pause category get the annotation (a controller then leaves them as they are), and a --hold path is
      left out, until unpause. An object that exists already is left as it is. Writes a JSON report to standard output.
  verify --report <file>
      reads the archive from standard input and checks that every object the report says the restore created exists with
      the archive's content (labels, annotations, data and spec; what the API server defaults may be added).
  unpause [--pause ...]... [--hold ...]...
      reads the archive from standard input and takes back what restore added: the pause annotations the captured
      objects did not carry and the held paths, set to their captured values.

Every command signs in with --credentials, a binding's directory of the keys token, ca.crt and optionally server (else
--token-file or KUBE_TOKEN, and --ca-file), and waits up to --ready-timeout seconds for the API server to be ready.
Standard library only: the steps run in the upstream Python image."""

# The API server's address is the step's own argument and the step's own target.
# ruff: noqa: S310
# A procedure's script is one file of its runtime, not a package, and keeps each phase in one function.
# ruff: noqa: INP001, C901, PLR0911, PLR0912, PLR0913, PLR0917

from __future__ import annotations

import argparse
import copy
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
NOT_FOUND, CONFLICT, GONE = 404, 409, 410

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
        # the API server's allocations of Services' cluster IPs, which it makes again for the restored Services
        "networking.k8s.io/ipaddresses",
    }
)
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


class API:
    """A Kubernetes API server, signed in to with a bearer token, at most qps requests a second."""

    def __init__(self, server: str, token: str, ca_file: str | None, qps: float = 10) -> None:
        self.server, self.token, self.interval, self.last = server.rstrip("/"), token, 1 / qps if qps > 0 else 0, 0.0
        self.context = ssl.create_default_context(cafile=ca_file) if ca_file else ssl.create_default_context()

    def request(
        self, method: str, path: str, body: Any = None, content_type: str = "application/json", accept: str = "application/json"
    ) -> Any:
        wait = self.last + self.interval - time.monotonic()
        if wait > 0:
            time.sleep(wait)
        self.last = time.monotonic()
        data = json.dumps(body).encode() if body is not None else None
        headers = {"Authorization": f"Bearer {self.token}", "Accept": accept}
        if data is not None:
            headers["Content-Type"] = content_type
        req = urllib.request.Request(self.server + path, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=TIMEOUT, context=self.context) as answer:
                raw = answer.read()
                return json.loads(raw or b"{}") if accept == "application/json" else raw.decode()
        except urllib.error.HTTPError as e:
            # the answer's message only: it names the object and the reason, never the object's data
            try:
                reason = json.loads(e.read()).get("message", e.reason)
            except ValueError:
                reason = str(e.reason)
            raise APIError(e.code, reason) from None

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
    sets, token Secrets of service accounts and the cluster's root certificate in every namespace."""
    meta = obj.get("metadata") or {}
    if res.key == "core/endpoints":
        return ENDPOINT_CHANGE in (meta.get("annotations") or {})
    if res.key == "discovery.k8s.io/endpointslices":
        return (meta.get("labels") or {}).get("endpointslice.kubernetes.io/managed-by") in SLICE_MANAGERS
    if res.key == "apps/replicasets":
        return any(o.get("controller") for o in meta.get("ownerReferences") or [])
    if res.key == "core/secrets":
        return bool(obj.get("type") == "kubernetes.io/service-account-token")
    if res.key == "core/configmaps":
        return bool(meta.get("name") == "kube-root-ca.crt")
    return False


def object_path(res: Resource, obj: dict[str, Any]) -> str:
    meta = obj["metadata"]
    return f"{OBJECTS}{res.key}/{meta.get('namespace') or CLUSTER}/{meta['name']}.json"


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
                    left[why].append(object_path(res, obj).removeprefix(OBJECTS).removesuffix(".json"))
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
    """The archive's index and its objects, each checked against the index."""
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
    for e in (Entry(**e) for e in index["objects"]):
        data: bytes | None = files.pop(e.path) if e.path in files else None
        if data is None or len(data) != e.size or hashlib.sha256(data).hexdigest() != e.sha256:
            problems.append(f"{e.path} is {'missing' if data is None else 'not as indexed'}")
            continue
        key = "/".join(e.path.removeprefix(OBJECTS).split("/")[:2])
        if key not in resources:
            problems.append(f"{e.path} belongs to no indexed resource")
            continue
        items.append(Item(resources[key], json.loads(data)))
    problems += [f"{name} is not indexed" for name in files]
    if problems:
        raise SystemExit("; ".join(problems[:20]))
    return index, items


# ---- restore ----


@dataclass
class Pause:
    category: str
    annotation: str
    value: str


def parse_pause(spec: str) -> Pause:
    category, annotation, value = spec.split("=", 2)
    return Pause(category, annotation, value)


@dataclass
class Hold:
    group: str
    kind: str
    path: list[str]

    def matches(self, item: Item) -> bool:
        return item.res.group == self.group and item.res.kind == self.kind


def parse_hold(spec: str) -> Hold:
    """<group>/<Kind>:<path>, the path as dot-separated field names, such as spec.syncPolicy.automated."""
    kind, path = spec.split(":", 1)
    group, kind = kind.rsplit("/", 1) if "/" in kind else ("", kind)
    return Hold(group, kind, path.split("."))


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


def plan(items: list[Item], namespaces: list[str]) -> list[tuple[int, Item]]:
    """The objects a restore creates, in order: by phase, owners before their dependents (an object's phase is never
    before its owners'), then by resource, namespace and name. A selection of namespaces takes their objects, their
    Namespace objects and the custom resource definitions of the kinds they hold."""
    chosen = [i for i in items if i.res.key not in RESTORE_SKIP]
    if namespaces:
        wanted = set(namespaces)
        kept = [i for i in chosen if i.namespace in wanted or (i.res.key == "core/namespaces" and i.name in wanted)]
        kinds = {(i.res.group, i.res.resource) for i in kept}
        crds = [
            i
            for i in chosen
            if i.res.key == "apiextensions.k8s.io/customresourcedefinitions"
            and ((i.obj.get("spec") or {}).get("group"), ((i.obj.get("spec") or {}).get("names") or {}).get("plural")) in kinds
        ]
        chosen = crds + kept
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


def prepared(item: Item, uids: dict[str, str], pauses: list[Pause], holds: list[Hold]) -> dict[str, Any]:
    """The object as a create takes it: without what the API server sets, its status or the old cluster's addresses and
    volume bindings, with ownerReferences to the restored owners only, paused and held."""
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
    for p in pauses:
        if p.category in item.res.categories:
            meta.setdefault("annotations", {})[p.annotation] = p.value
    for h in holds:
        if h.matches(item):
            parent_found, parent = lookup(obj, h.path[:-1])
            if parent_found and isinstance(parent, dict):
                parent.pop(h.path[-1], None)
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


def restore(
    api: API, items: list[Item], namespaces: list[str], pauses: list[Pause], holds: list[Hold], crd_timeout: float = 120
) -> dict[str, Any]:
    uids: dict[str, str] = {}
    report: dict[str, Any] = {"created": [], "existing": [], "failed": {}}
    order = plan(items, namespaces)
    current = -1
    crds: list[str] = []
    for phase, item in order:
        if phase != current and current == CRDS and crds:
            for name in wait_established(api, crds, crd_timeout):
                report["failed"][f"apiextensions.k8s.io/customresourcedefinitions {name}"] = "not established"
        current = phase
        outcome, live = create(api, item, prepared(item, uids, pauses, holds))
        if live is not None and item.uid:
            uids[item.uid] = live["metadata"]["uid"]
        if outcome == "created":
            report["created"].append(item.ref)
            if phase == CRDS:
                crds.append(item.name)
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


def verify(api: API, items: list[Item], report: dict[str, Any], pauses: list[Pause], holds: list[Hold]) -> list[str]:
    created = set(report.get("created") or [])
    # an owner that existed already maps to its live UID as in the restore, so its dependents keep their reference
    existing = set(report.get("existing") or [])
    problems = list(report.get("failed") or {})
    uids: dict[str, str] = {}
    for _, item in plan(items, []):
        if item.ref not in created and item.ref not in existing:
            continue
        try:
            live = api.get(item.res.path(item.namespace, item.name))
        except APIError as e:
            problems.append(f"{item.ref}: {e.status}")
            continue
        if item.uid:
            uids[item.uid] = live["metadata"]["uid"]
        if item.ref not in created:
            continue
        expected = prepared(item, uids, pauses, holds)
        parts = ("data", "stringData", "binaryData", "spec", "rules", "roleRef", "subjects", "type")
        problems.extend(f"{item.ref}: {p} differs" for p in parts if p in expected and not contains(live.get(p), expected[p]))
        meta, live_meta = expected["metadata"], live["metadata"]
        problems.extend(
            f"{item.ref}: {p} differ"
            for p in ("labels", "annotations")
            if not contains(live_meta.get(p) or {}, meta.get(p) or {})
        )
        if not contains(live_meta.get("ownerReferences") or [], meta.get("ownerReferences") or []):
            problems.append(f"{item.ref}: ownerReferences differ")
    return problems


def unpause(api: API, items: list[Item], pauses: list[Pause], holds: list[Hold]) -> dict[str, int]:
    """Takes back, on the live objects, what restore added: each pause annotation the captured object lacked, removed,
    and each held path, set to its captured value. An object that is gone is left out."""
    counts = {"unpaused": 0, "released": 0, "missing": 0}
    for item in items:
        patch: dict[str, Any] = {}
        captured = item.obj["metadata"].get("annotations") or {}
        for p in pauses:
            if p.category in item.res.categories and p.annotation not in captured:
                patch.setdefault("metadata", {}).setdefault("annotations", {})[p.annotation] = None
        released = False
        for h in holds:
            found, value = lookup(item.obj, h.path)
            if h.matches(item) and found:
                patch = merge(patch, nested(h.path, value))
                released = True
        if not patch:
            continue
        try:
            api.request("PATCH", item.res.path(item.namespace, item.name), patch, "application/merge-patch+json")
        except APIError as e:
            if e.status != NOT_FOUND:
                raise
            counts["missing"] += 1
            continue
        counts["unpaused"] += "metadata" in patch
        counts["released"] += released
    return counts


def merge(a: dict[str, Any], b: dict[str, Any]) -> dict[str, Any]:
    out = dict(a)
    for k, v in b.items():
        out[k] = merge(out[k], v) if isinstance(out.get(k), dict) and isinstance(v, dict) else v
    return out


# ---- command line ----


def connect(args: argparse.Namespace, environ: dict[str, str]) -> API:
    """The API server: --server, the token and the CA from --credentials (a binding's directory of the keys server,
    token and ca.crt), else --token-file or KUBE_TOKEN and --ca-file."""
    server, token, ca_file = args.server, environ.get("KUBE_TOKEN", ""), args.ca_file
    if args.credentials:
        directory = Path(args.credentials)
        if (directory / "server").is_file() and not server:
            server = (directory / "server").read_text(encoding="utf-8").strip()
        token = (directory / "token").read_text(encoding="utf-8").strip()
        if (directory / "ca.crt").is_file():
            ca_file = str(directory / "ca.crt")
    if args.token_file:
        token = Path(args.token_file).read_text(encoding="utf-8").strip()
    if not server:
        raise SystemExit("no API server (--server or a credentials directory's server)")
    if not token:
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


def main(argv: list[str], stdin: IO[bytes], stdout: IO[bytes], environ: dict[str, str]) -> None:
    parser = argparse.ArgumentParser(
        prog="cluster_state.py", description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    commands = parser.add_subparsers(dest="command", required=True)
    for name in ("capture", "restore", "verify", "unpause"):
        command = commands.add_parser(name)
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
        if name == "restore":
            command.add_argument("--namespace", action="append", default=[])
        if name == "verify":
            command.add_argument("--report", required=True)
        if name != "capture":
            command.add_argument("--pause", action="append", default=[], type=parse_pause)
            command.add_argument("--hold", action="append", default=[], type=parse_hold)
    args = parser.parse_args(argv)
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
    index, items = read_archive(stdin)
    if args.command == "restore":
        # what the point left out, so that a restore shows it
        print(f"the point left out: {json.dumps(index.get('excluded', {}), sort_keys=True)}", file=sys.stderr)
        report = restore(api, items, args.namespace, args.pause, args.hold)
        report["excluded"] = index.get("excluded") or {}
        stdout.write(json.dumps(report, indent=1, sort_keys=True).encode())
        print(f"restore: {report['counts']}", file=sys.stderr)
        if report["failed"]:
            for ref, reason in sorted(report["failed"].items())[:50]:
                print(f"failed: {ref}: {reason}", file=sys.stderr)
            raise SystemExit(f"{len(report['failed'])} objects were not restored")
    elif args.command == "verify":
        report = json.loads(Path(args.report).read_text(encoding="utf-8"))
        problems = verify(api, items, report, args.pause, args.hold)
        if problems:
            raise SystemExit("; ".join(problems[:50]))
        print(f"verified {len(report.get('created', []))} restored objects", file=sys.stderr)
    else:
        print(f"unpause: {unpause(api, items, args.pause, args.hold)}", file=sys.stderr)


if __name__ == "__main__":
    main(sys.argv[1:], sys.stdin.buffer, sys.stdout.buffer, dict(os.environ))
