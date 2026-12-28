"""The cluster-state procedure's script (procedures/cluster-state/cluster_state.py, a file of its runtime): its capture lists
every stored resource of an API server, paginated and without what controllers make again, into one archive with its
index; restore creates the archive's objects in dependency order in another API server, owners first, paused and held;
verify checks them there; unpause takes the pauses and holds back. A small in-memory API server stands in for both.

Usage: pytest tests/test_cluster_state.py"""

# The stand-in API server answers each request with one return statement per route.
# ruff: noqa: RET502, RET503, PLR0911

from __future__ import annotations

import copy
import importlib.util
import io
import json
import sys
import tarfile
import threading
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import TYPE_CHECKING, Any
from urllib.parse import parse_qs, unquote, urlparse

import pytest

if TYPE_CHECKING:
    from collections.abc import Iterator
    from types import ModuleType

SCRIPT = Path(__file__).resolve().parents[1] / "procedures/cluster-state/cluster_state.py"
TOKEN = "test-token"


def load() -> ModuleType:
    spec = importlib.util.spec_from_file_location("cluster_state", SCRIPT)
    assert spec is not None
    assert spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


cs = load()

# each resource's group, version, plural, kind, whether it is namespaced, and its categories
RESOURCES = [
    ("", "v1", "namespaces", "Namespace", False, []),
    ("", "v1", "secrets", "Secret", True, []),
    ("", "v1", "configmaps", "ConfigMap", True, []),
    ("", "v1", "services", "Service", True, []),
    ("", "v1", "pods", "Pod", True, []),
    ("", "v1", "events", "Event", True, []),
    ("", "v1", "endpoints", "Endpoints", True, []),
    ("", "v1", "persistentvolumes", "PersistentVolume", False, []),
    ("", "v1", "persistentvolumeclaims", "PersistentVolumeClaim", True, []),
    ("apps", "v1", "deployments", "Deployment", True, []),
    ("apps", "v1", "replicasets", "ReplicaSet", True, []),
    ("apiextensions.k8s.io", "v1", "customresourcedefinitions", "CustomResourceDefinition", False, []),
    ("admissionregistration.k8s.io", "v1", "validatingwebhookconfigurations", "ValidatingWebhookConfiguration", False, []),
    ("apiregistration.k8s.io", "v1", "apiservices", "APIService", False, []),
    ("metrics.k8s.io", "v1beta1", "pods", "PodMetrics", True, []),
    ("example.org", "v1", "buckets", "Bucket", True, ["managed", "example"]),
    # provider-sql's objects inside a database: a role named within the server its provider config reaches
    ("postgresql.sql.crossplane.io", "v1alpha1", "roles", "Role", False, ["managed", "crossplane"]),
    ("postgresql.sql.m.crossplane.io", "v1alpha1", "grants", "Grant", True, ["managed", "crossplane"]),
    ("networking.k8s.io", "v1", "ipaddresses", "IPAddress", False, []),
    ("example.org", "v1", "revisions", "Revision", False, []),
    ("example.org", "v1", "configs", "Config", False, []),
    ("argoproj.io", "v1alpha1", "applications", "Application", True, []),
    ("backup.yoink-backup.org", "v1alpha2", "backups", "Backup", True, []),
    ("backup.yoink-backup.org", "v1alpha2", "restores", "Restore", True, []),
    ("backup.yoink-backup.org", "v1alpha2", "preservations", "Preservation", True, []),
]


class Store:
    """An API server's objects in memory: discovery, paginated lists, create, get and merge patch. A custom resource
    is served only once its definition exists, which becomes established at once."""

    def __init__(self, resources: list[tuple[str, str, str, str, bool, list[str]]], page: int = 2) -> None:
        self.resources = {(g, r): (g, v, r, k, n, c) for g, v, r, k, n, c in resources}
        self.objects: dict[tuple[str, str, str, str], dict[str, Any]] = {}
        self.page, self.expire_once = page, set[str]()
        self.calls: list[str] = []
        # the definitions created but not yet read once, with the status they get then
        self.establishing: dict[str, Any] = {}
        self.custom = {("example.org", "buckets"), ("argoproj.io", "applications"), ("example.org", "configs")}
        # how many more merge patches the server takes (None: any number)
        self.patch_budget: int | None = None

    def read(self, group: str, resource: str, namespace: str, name: str) -> dict[str, Any] | None:
        """One object as a get answers; a definition read for the first time after its create has a null status."""
        obj = self.objects.get((group, resource, namespace, name))
        if obj is not None and name in self.establishing:
            obj["status"] = self.establishing.pop(name)
            return {**obj, "status": None}
        return obj

    def served(self, group: str, resource: str) -> bool:
        if (group, resource) not in self.custom:
            return True
        return any(
            k[0] == "apiextensions.k8s.io" and o["spec"]["group"] == group and o["spec"]["names"]["plural"] == resource
            for k, o in self.objects.items()
        )

    def add(self, group: str, resource: str, obj: dict[str, Any]) -> dict[str, Any]:
        obj = copy.deepcopy(obj)
        meta = obj["metadata"]
        meta.setdefault("uid", str(uuid.uuid4()))
        meta["resourceVersion"] = "1"
        meta["creationTimestamp"] = "2026-01-01T00:00:00Z"
        if group == "apiextensions.k8s.io":
            obj["status"] = {
                "conditions": [{"type": "Established", "status": "True"}, {"type": "NamesAccepted", "status": "True"}]
            }
        self.objects[group, resource, meta.get("namespace", ""), meta["name"]] = obj
        return obj


def labelled(obj: dict[str, Any], selector: str) -> bool:
    """Whether the object has the label key=value."""
    key, _, value = selector.partition("=")
    return bool((obj["metadata"].get("labels") or {}).get(key) == value)


def merge_patch(a: Any, b: Any) -> Any:
    """A JSON merge patch (RFC 7386): null removes a field."""
    if not isinstance(b, dict):
        return b
    out = dict(a) if isinstance(a, dict) else {}
    for k, v in b.items():
        if v is None:
            out.pop(k, None)
        else:
            out[k] = merge_patch(out.get(k), v)
    return out


class Handler(BaseHTTPRequestHandler):
    store: Store

    def log_message(self, *_: object) -> None:
        pass

    def answer(self, code: int, body: Any) -> None:
        data = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def status(self, code: int, message: str) -> None:
        self.answer(code, {"kind": "Status", "code": code, "message": message})

    def route(self) -> tuple[str, str, str, str] | None:
        """(group, resource, namespace, name) of an object or collection path."""
        parts = [unquote(p) for p in urlparse(self.path).path.strip("/").split("/")]
        if parts[0] == "api":
            group, rest = "", parts[2:]
        elif parts[0] == "apis" and len(parts) >= 3:
            group, rest = parts[1], parts[3:]
        else:
            return None
        namespace = ""
        if len(rest) >= 3 and rest[0] == "namespaces":
            namespace, rest = rest[1], rest[2:]
        elif len(rest) == 2 and rest[0] == "namespaces" and group == "":
            return group, "namespaces", "", rest[1]
        if not rest:
            return None
        return group, rest[0], namespace, rest[1] if len(rest) > 1 else ""

    def authorized(self) -> bool:
        if self.headers.get("Authorization") != f"Bearer {TOKEN}":
            self.status(401, "Unauthorized")
            return False
        return True

    def do_GET(self) -> None:
        s = self.store
        if not self.authorized():
            return
        url = urlparse(self.path)
        s.calls.append(url.path + ("?" + url.query if url.query else ""))
        if url.path == "/version":
            return self.answer(200, {"gitVersion": "v1.99.0"})
        if url.path == "/apis":
            groups = sorted({(g, v) for g, v, *_ in s.resources.values() if g})
            return self.answer(200, {"groups": [{"name": g, "preferredVersion": {"version": v}} for g, v in groups]})
        for g, v in {(g, v) for g, v, *_ in s.resources.values()}:
            if url.path == (f"/apis/{g}/{v}" if g else f"/api/{v}"):
                rs = [
                    {"name": r, "kind": k, "namespaced": n, "categories": c, "verbs": ["create", "get", "list"]}
                    for gg, _, r, k, n, c in s.resources.values()
                    if gg == g and s.served(gg, r)
                ]
                rs.append({"name": "x/status", "kind": "X", "namespaced": True, "verbs": ["get", "list"]})
                return self.answer(200, {"resources": rs})
        route = self.route()
        if route is None:
            return self.status(404, "not found")
        group, resource, namespace, name = route
        if not s.served(group, resource):
            return self.status(404, "the server could not find the requested resource")
        if name:
            obj = s.read(group, resource, namespace, name)
            return self.answer(200, obj) if obj else self.status(404, f"{resource} {name} not found")
        query = parse_qs(url.query)
        if resource in s.expire_once and "continue" in query:
            s.expire_once.discard(resource)
            return self.status(410, "the continue token is expired")
        items = sorted(
            (o for k, o in s.objects.items() if k[:2] == (group, resource) and (not namespace or k[2] == namespace)),
            key=lambda o: (o["metadata"].get("namespace", ""), o["metadata"]["name"]),
        )
        items = [o for o in items if all(labelled(o, selector) for selector in query.get("labelSelector", []))]
        start = int(query.get("continue", ["0"])[0])
        limit = int(query.get("limit", [str(len(items))])[0])
        more = start + limit < len(items)
        return self.answer(
            200, {"items": items[start : start + limit], "metadata": {"continue": str(start + limit) if more else ""}}
        )

    def body(self) -> Any:
        return json.loads(self.rfile.read(int(self.headers["Content-Length"])))

    def do_POST(self) -> None:
        s = self.store
        if not self.authorized():
            return
        route = self.route()
        assert route is not None
        group, resource, namespace, _ = route
        obj = self.body()
        if not s.served(group, resource):
            return self.status(404, "the server could not find the requested resource")
        meta = obj["metadata"]
        assert "uid" not in meta
        assert "resourceVersion" not in meta
        assert "status" not in obj
        if (
            (namespace or (s.resources[group, resource][4] is False))
            and group == ""
            and resource != "namespaces"
            and not any(k[:2] == ("", "namespaces") and k[3] == namespace for k in s.objects)
        ):
            return self.status(404, f"namespaces {namespace} not found")
        for o in meta.get("ownerReferences", []):
            assert any(x["metadata"]["uid"] == o["uid"] for x in s.objects.values()), "an owner reference names no object"
        if (group, resource, namespace, meta["name"]) in s.objects:
            return self.status(409, f"{resource} {meta['name']} already exists")
        s.calls.append(f"POST {group}/{resource} {namespace}/{meta['name']}")
        created = s.add(group, resource, {**obj, "metadata": {**meta, "namespace": namespace} if namespace else meta})
        if group == "apiextensions.k8s.io":
            # as the API server answers right after the create: no conditions yet, status null until the next read
            s.establishing[meta["name"]] = created.pop("status")
            created["status"] = None
        self.answer(201, created)

    def do_PUT(self) -> None:
        s = self.store
        if not self.authorized():
            return
        key = self.route()
        assert key is not None
        if key not in s.objects:
            return self.status(404, "not found")
        obj = self.body()
        current = s.objects[key]
        if obj["metadata"].get("resourceVersion") != current["metadata"]["resourceVersion"]:
            return self.status(409, "the object has been modified")
        s.calls.append(f"PUT {key[0]}/{key[1]} {key[2]}/{key[3]}")
        obj["metadata"] = {
            **obj["metadata"],
            "uid": current["metadata"]["uid"],
            "resourceVersion": str(int(current["metadata"]["resourceVersion"]) + 1),
        }
        s.objects[key] = obj
        self.answer(200, obj)

    def do_DELETE(self) -> None:
        s = self.store
        if not self.authorized():
            return
        key = self.route()
        assert key is not None
        if key not in s.objects:
            return self.status(404, "not found")
        options = self.body() if int(self.headers.get("Content-Length", 0)) else {}
        for field, value in options.get("preconditions", {}).items():
            if s.objects[key]["metadata"].get(field) != value:
                return self.status(409, f"{field} precondition failed")
        s.calls.append(f"DELETE {key[0]}/{key[1]} {key[2]}/{key[3]}")
        del s.objects[key]
        self.answer(200, {"kind": "Status", "status": "Success"})

    def do_PATCH(self) -> None:
        s = self.store
        if not self.authorized():
            return
        route = self.route()
        assert route is not None
        assert self.headers["Content-Type"] == "application/merge-patch+json"
        key = route
        if key not in s.objects:
            return self.status(404, "not found")

        if s.patch_budget is not None:
            if s.patch_budget <= 0:
                return self.status(500, "the server refuses further writes")
            s.patch_budget -= 1
        s.calls.append(f"PATCH {key[0]}/{key[1]} {key[2]}/{key[3]}")
        merged = merge_patch(s.objects[key], self.body())
        # an empty map of labels or annotations is dropped, as the API server drops it
        for field_name in ("labels", "annotations"):
            if merged["metadata"].get(field_name) == {}:
                del merged["metadata"][field_name]
        s.objects[key] = merged
        self.answer(200, s.objects[key])


@pytest.fixture
def server() -> Iterator[tuple[str, Store]]:
    yield from serve(Store(RESOURCES))


def serve(store: Store) -> Iterator[tuple[str, Store]]:
    handler = type("H", (Handler,), {"store": store})
    httpd = ThreadingHTTPServer(("127.0.0.1", 0), handler)
    thread = threading.Thread(target=httpd.serve_forever, daemon=True)
    thread.start()
    try:
        yield f"http://127.0.0.1:{httpd.server_address[1]}", store
    finally:
        httpd.shutdown()


def meta(name: str, namespace: str = "", **extra: Any) -> dict[str, Any]:
    m: dict[str, Any] = {
        "name": name,
        "uid": f"old-{namespace}-{name}",
        "resourceVersion": "7",
        "generation": 3,
        "creationTimestamp": "2025-01-01T00:00:00Z",
        "managedFields": [{"manager": "x"}],
    }
    if namespace:
        m["namespace"] = namespace
    m.update(extra)
    return m


def seed(store: Store) -> None:
    a = store.add
    a("", "namespaces", {"metadata": meta("app", labels={cs.NAME_LABEL: "app"})})
    a("", "namespaces", {"metadata": meta("other")})
    a("", "secrets", {"metadata": meta("db", "app"), "type": "Opaque", "data": {"password": "c2VjcmV0"}})
    a("", "secrets", {"metadata": meta("sa-token", "app"), "type": "kubernetes.io/service-account-token", "data": {}})
    a("", "configmaps", {"metadata": meta("kube-root-ca.crt", "app"), "data": {"ca.crt": "x"}})
    a("", "configmaps", {"metadata": meta("settings", "other"), "data": {"k": "v"}})
    # owned by a Namespace that exists already in a restore's target
    a(
        "",
        "configmaps",
        {
            "metadata": meta(
                "ns-owned", "app", ownerReferences=[{"apiVersion": "v1", "kind": "Namespace", "name": "app", "uid": "old--app"}]
            ),
            "data": {"k": "v"},
        },
    )
    a(
        "",
        "services",
        {
            "metadata": meta("web", "app"),
            "spec": {
                "clusterIP": "198.18.0.9",
                "clusterIPs": ["198.18.0.9"],
                "type": "NodePort",
                "ports": [{"port": 80, "nodePort": 31000}],
            },
        },
    )
    a("", "services", {"metadata": meta("headless", "app"), "spec": {"clusterIP": "None", "ports": [{"port": 80}]}})
    a("", "pods", {"metadata": meta("web-1", "app")})
    # the API server's allocation of a Service's cluster IP, which it makes again for the restored Service
    a(
        "networking.k8s.io",
        "ipaddresses",
        {
            "metadata": meta("198.18.0.9", labels={"ipaddress.kubernetes.io/managed-by": "ipallocator.k8s.io"}),
            "spec": {"parentRef": {"resource": "services", "name": "web"}},
        },
    )
    a("", "events", {"metadata": meta("e1", "app")})
    a("", "endpoints", {"metadata": meta("web", "app", annotations={cs.ENDPOINT_CHANGE: "now"})})
    a("", "endpoints", {"metadata": meta("manual", "app"), "subsets": [{"addresses": [{"ip": "192.0.2.1"}]}]})
    a("", "persistentvolumes", {"metadata": meta("pv-1"), "spec": {"capacity": {"storage": "1Gi"}}})
    a("apps", "deployments", {"metadata": meta("web", "app"), "spec": {"replicas": 2}, "status": {"readyReplicas": 2}})
    a(
        "apps",
        "replicasets",
        {
            "metadata": meta(
                "web-abc",
                "app",
                ownerReferences=[
                    {"apiVersion": "apps/v1", "kind": "Deployment", "name": "web", "uid": "old-app-web", "controller": True}
                ],
            )
        },
    )
    a(
        "apiextensions.k8s.io",
        "customresourcedefinitions",
        {
            "metadata": meta("buckets.example.org"),
            "spec": {
                "group": "example.org",
                "names": {"plural": "buckets", "kind": "Bucket", "categories": ["managed"]},
                "scope": "Namespaced",
            },
        },
    )
    a(
        "apiextensions.k8s.io",
        "customresourcedefinitions",
        {
            "metadata": meta("applications.argoproj.io"),
            "spec": {"group": "argoproj.io", "names": {"plural": "applications", "kind": "Application"}, "scope": "Namespaced"},
        },
    )
    # a package manager's definition, owned by a cluster-scoped revision that comes after the definitions
    a(
        "apiextensions.k8s.io",
        "customresourcedefinitions",
        {
            "metadata": meta(
                "configs.example.org",
                ownerReferences=[
                    {"apiVersion": "example.org/v1", "kind": "Revision", "name": "pkg-1", "uid": "old--pkg-1", "controller": True}
                ],
            ),
            "spec": {"group": "example.org", "names": {"plural": "configs", "kind": "Config"}, "scope": "Cluster"},
        },
    )
    a("example.org", "revisions", {"metadata": meta("pkg-1")})
    a("example.org", "configs", {"metadata": meta("default"), "spec": {"x": 1}})
    a(
        "example.org",
        "buckets",
        {
            "metadata": meta("data", "app", annotations={"crossplane.io/external-name": "bucket-123"}),
            "spec": {"forProvider": {"region": "region-a"}},
        },
    )
    # a connection Secret owned by the bucket, as a provider writes it
    a(
        "",
        "secrets",
        {
            "metadata": meta(
                "data-conn",
                "app",
                ownerReferences=[
                    {"apiVersion": "example.org/v1", "kind": "Bucket", "name": "data", "uid": "old-app-data", "controller": True},
                    {"apiVersion": "v1", "kind": "Pod", "name": "gone", "uid": "old-gone"},
                ],
            ),
            "type": "Opaque",
            "data": {"key": "aw=="},
        },
    )
    a("argoproj.io", "applications", {"metadata": meta("web", "app"), "spec": {"syncPolicy": {"automated": {"prune": True}}}})
    a("admissionregistration.k8s.io", "validatingwebhookconfigurations", {"metadata": meta("guard"), "webhooks": []})
    a(
        "apiregistration.k8s.io",
        "apiservices",
        {"metadata": meta("v1beta1.metrics.k8s.io"), "spec": {"group": "metrics.k8s.io", "service": {"name": "metrics"}}},
    )
    a("metrics.k8s.io", "pods", {"metadata": meta("web-1", "app")})
    # Yoink!'s own runs, whose history lies in the repositories and which would run again if restored
    a("backup.yoink-backup.org", "backups", {"metadata": meta("run-1", "app"), "spec": {"trigger": "request"}})
    a("backup.yoink-backup.org", "restores", {"metadata": meta("drill-1", "app"), "spec": {"mode": "drill"}})
    # a person's request for a locked copy, which the copier would make once more if restored without its status
    a("backup.yoink-backup.org", "preservations", {"metadata": meta("kept-1", "app"), "spec": {"class": "preserved"}})


def capture(url: str, *extra: str) -> bytes:
    out = io.BytesIO()
    cs.main(["capture", "--server", url, "--qps", "0", "--page-size", "2", *extra], io.BytesIO(), out, {"KUBE_TOKEN": TOKEN})
    return out.getvalue()


def members(archive: bytes) -> dict[str, bytes]:
    with tarfile.open(fileobj=io.BytesIO(archive)) as tar:
        return {m.name: tar.extractfile(m).read() for m in tar if m.isfile()}  # type: ignore[union-attr]


# the shipped policy documents of the procedure's parameter policy, which pause managed resources and hold Argo CD's
# automated syncs in an adopt restore, the default mode
POLICIES = Path(__file__).resolve().parents[1] / "procedures/cluster-state/policies"
PAUSE = [a for name in ("base", "crossplane", "argo-cd") for a in ("--policy", str(POLICIES / f"{name}.json"))]


def restore(url: str, archive: bytes, *extra: str) -> dict[str, Any]:
    out = io.BytesIO()
    cs.main(["restore", "--server", url, "--qps", "0", *PAUSE, *extra], io.BytesIO(archive), out, {"KUBE_TOKEN": TOKEN})
    report: dict[str, Any] = json.loads(out.getvalue())
    return report


def test_capture_keeps_every_stored_object_but_what_controllers_make_again(server: tuple[str, Store]) -> None:
    url, store = server
    seed(store)
    files = members(capture(url))
    names = list(files)
    # the index comes last, after the objects in the order of their paths
    assert names[-1] == cs.INDEX
    assert names[:-1] == sorted(names[:-1])
    assert "objects/core/secrets/app/db.json" in names
    assert "objects/core/endpoints/app/manual.json" in names
    assert "objects/core/namespaces/_cluster/app.json" in names
    assert "objects/example.org/buckets/app/data.json" in names
    for left_out in (
        "core/pods/",
        "core/events/",
        "core/endpoints/app/web.json",
        "apps/replicasets/",
        "core/secrets/app/sa-token.json",
        "kube-root-ca.crt",
        "metrics.k8s.io/",
        "backup.yoink-backup.org/",
        "networking.k8s.io/ipaddresses/",
    ):
        assert not any(left_out in n for n in names), left_out
    db = json.loads(files["objects/core/secrets/app/db.json"])
    assert db["data"] == {"password": "c2VjcmV0"}
    assert db["apiVersion"] == "v1"
    assert db["kind"] == "Secret"
    assert "managedFields" not in db["metadata"]
    # what changes with every write stays out, so that an unchanged object stores as before
    assert "resourceVersion" not in db["metadata"]
    # nor the generation, which some kinds raise with every write of their status
    assert "generation" not in json.loads(files["objects/apps/deployments/app/web.json"])["metadata"]
    web = json.loads(files["objects/apps/deployments/app/web.json"])
    assert "status" not in web
    assert web["spec"] == {"replicas": 2}
    index = json.loads(files[cs.INDEX])
    assert index["format"] == cs.FORMAT
    assert index["server"] == "v1.99.0"
    assert {r["resource"] for r in index["resources"]} >= {"secrets", "buckets"}
    assert "x/status" not in {r["resource"] for r in index["resources"]}
    assert len(index["objects"]) == len(names) - 1
    # every list is paginated and reads the most recent state, never resourceVersion=0
    lists = [c for c in store.calls if "limit=" in c]
    assert lists
    assert all("resourceVersion" not in c for c in lists)
    assert any("continue=" in c for c in lists)


def test_capture_leaves_out_what_it_is_told_to_and_starts_an_expired_list_again(server: tuple[str, Store]) -> None:
    url, store = server
    seed(store)
    store.expire_once.add("secrets")
    store.objects["apps", "deployments", "app", "web"]["metadata"]["annotations"] = {"agent/last-updated": "now", "keep": "me"}
    names = members(
        capture(
            url, "--exclude", "core/configmaps", "--keep-status", "apps/deployments", "--drop-annotation", "agent/last-updated"
        )
    )
    assert json.loads(names["objects/apps/deployments/app/web.json"])["metadata"]["annotations"] == {"keep": "me"}
    assert json.loads(names[cs.INDEX])["excluded"]["droppedAnnotations"] == ["agent/last-updated"]
    assert json.loads(names["objects/apps/deployments/app/web.json"])["status"] == {"readyReplicas": 2}
    assert not any("/configmaps/" in n for n in names)
    assert "objects/core/secrets/app/data-conn.json" in names
    assert "objects/core/secrets/app/db.json" in names


def test_capture_needs_a_token(server: tuple[str, Store]) -> None:
    url, _ = server
    with pytest.raises(SystemExit, match="no token"):
        cs.main(["capture", "--server", url], io.BytesIO(), io.BytesIO(), {})


def test_restore_creates_in_dependency_order_owners_first_paused_and_held(server: tuple[str, Store], tmp_path: Path) -> None:
    url, store = server
    seed(store)
    settings = ("", "configmaps", "other", "settings")
    store.objects[settings]["immutable"] = True
    archive = capture(url)
    for target in serve(Store(RESOURCES)):
        turl, tstore = target
        tstore.add("", "namespaces", {"metadata": {"name": "app", "labels": {"existing": "yes"}}})
        report = restore(turl, archive)
        assert report["failed"] == {}
        assert "core/namespaces app" in report["existing"]
        posts = [c.removeprefix("POST ") for c in tstore.calls if c.startswith("POST ")]

        def at(entry: str, posts: list[str] = posts) -> int:
            return posts.index(entry)

        assert at("apiextensions.k8s.io/customresourcedefinitions /buckets.example.org") < at("/namespaces /other")
        assert at("/namespaces /other") < at("/secrets app/db")
        assert at("/secrets app/db") < at("example.org/buckets app/data") < at("/secrets app/data-conn")
        assert at("example.org/buckets app/data") < at("apps/deployments app/web")
        assert at("apps/deployments app/web") < at("apiregistration.k8s.io/apiservices /v1beta1.metrics.k8s.io")
        # a webhook whose server is absent would refuse every later create, even of an object that exists
        assert at("apiregistration.k8s.io/apiservices /v1beta1.metrics.k8s.io") < at(
            "admissionregistration.k8s.io/validatingwebhookconfigurations /guard"
        )
        assert posts[-1] == "admissionregistration.k8s.io/validatingwebhookconfigurations /guard"
        assert not any("persistentvolumes" in p for p in posts)
        # a definition comes first even when its owner is restored later, and its custom resource after it
        assert at("apiextensions.k8s.io/customresourcedefinitions /configs.example.org") < at("example.org/configs /default")
        assert at("apiextensions.k8s.io/customresourcedefinitions /configs.example.org") < at("example.org/revisions /pkg-1")
        # the dependent names its owner's new UID; the reference to an owner that is not restored is gone
        bucket = tstore.objects["example.org", "buckets", "app", "data"]
        conn = tstore.objects["", "secrets", "app", "data-conn"]
        assert conn["metadata"]["ownerReferences"] == [
            {
                "apiVersion": "example.org/v1",
                "kind": "Bucket",
                "name": "data",
                "uid": bucket["metadata"]["uid"],
                "controller": True,
            }
        ]
        annotations = dict(bucket["metadata"]["annotations"])
        # what the restore changed is recorded on the object, with the value before, for its release
        assert json.loads(annotations.pop(cs.FROZEN_KEY)) == [
            {"absent": True, "kind": "pause", "path": ["metadata", "annotations", "crossplane.io/paused"], "wave": ""}
        ]
        assert annotations == {"crossplane.io/external-name": "bucket-123", "crossplane.io/paused": "true"}
        assert "automated" not in tstore.objects["argoproj.io", "applications", "app", "web"]["spec"]["syncPolicy"]
        web = tstore.objects["", "services", "app", "web"]["spec"]
        assert "clusterIP" not in web
        assert "clusterIPs" not in web
        assert web["ports"] == [{"port": 80}]
        assert tstore.objects["", "services", "app", "headless"]["spec"]["clusterIP"] == "None"
        assert tstore.objects["", "namespaces", "", "app"]["metadata"]["labels"] == {"existing": "yes"}

        verify(turl, archive, report, tmp_path)
        del tstore.objects[settings]["immutable"]
        with pytest.raises(SystemExit, match="configmaps other/settings: immutable differs"):
            verify(turl, archive, report, tmp_path)
        tstore.objects[settings]["immutable"] = True
        tampered = tstore.objects["", "secrets", "app", "db"]
        tampered["data"] = {"password": "b3RoZXI="}
        with pytest.raises(SystemExit, match="secrets app/db: data differs"):
            verify(turl, archive, report, tmp_path)
        unpause(turl, archive)
        assert tstore.objects["example.org", "buckets", "app", "data"]["metadata"]["annotations"] == {
            "crossplane.io/external-name": "bucket-123"
        }
        assert tstore.objects["argoproj.io", "applications", "app", "web"]["spec"]["syncPolicy"] == {"automated": {"prune": True}}


def verify(url: str, archive: bytes, report: dict[str, Any], tmp: Path, *extra: str) -> None:
    path = tmp / "report.json"
    path.write_text(json.dumps(report))
    cs.main(
        ["verify", "--server", url, "--qps", "0", "--report", str(path), *PAUSE, *extra],
        io.BytesIO(archive),
        io.BytesIO(),
        {"KUBE_TOKEN": TOKEN},
    )


def test_verify_names_reported_objects_absent_from_the_supplied_point(server: tuple[str, Store], tmp_path: Path) -> None:
    url, source = server
    seed(source)
    first = capture(url)
    del source.objects["apps", "deployments", "app", "web"]
    del source.objects["", "configmaps", "other", "settings"]
    second = capture(url)
    for turl, target in serve(Store(RESOURCES)):
        target.add("", "namespaces", {"metadata": meta("other")})
        target.add("", "configmaps", {"metadata": meta("settings", "other")})
        report = restore(turl, first)
        assert "apps/deployments app/web" in report["created"]
        assert "core/configmaps other/settings" in report["existing"]
        verify(turl, first, report, tmp_path)
        with pytest.raises(SystemExit) as failure:
            verify(turl, second, report, tmp_path)
        assert "apps/deployments app/web" in str(failure.value)
        assert "core/configmaps other/settings" in str(failure.value)


def unpause(url: str, archive: bytes) -> None:
    cs.main(["unpause", "--server", url, "--qps", "0", *PAUSE], io.BytesIO(archive), io.BytesIO(), {"KUBE_TOKEN": TOKEN})


def test_a_restore_of_namespaces_takes_their_objects_and_the_definitions_of_their_kinds(server: tuple[str, Store]) -> None:
    url, store = server
    seed(store)
    archive = capture(url)
    for turl, tstore in serve(Store(RESOURCES)):
        report = restore(turl, archive, "--namespace", "app")
        assert report["failed"] == {}
        assert "core/namespaces app" in report["created"]
        assert "apiextensions.k8s.io/customresourcedefinitions buckets.example.org" in report["created"]
        assert not any("other" in r or "guard" in r for r in report["created"])
        assert ("", "configmaps", "other", "settings") not in tstore.objects


def test_a_tampered_or_incomplete_archive_is_refused(server: tuple[str, Store]) -> None:
    url, store = server
    seed(store)
    files = members(capture(url))
    files["objects/core/secrets/app/db.json"] = files["objects/core/secrets/app/db.json"].replace(b"c2VjcmV0", b"b3RoZXI=")
    del files["objects/core/configmaps/other/settings.json"]
    out = io.BytesIO()
    with tarfile.open(fileobj=out, mode="w") as tar:
        for name, data in files.items():
            info = tarfile.TarInfo(name)
            info.size = len(data)
            tar.addfile(info, io.BytesIO(data))
    with pytest.raises(SystemExit, match=r"settings.json is missing; .*db.json is not as indexed"):
        cs.read_archive(io.BytesIO(out.getvalue()))


def test_a_failed_object_fails_the_restore_after_the_others(server: tuple[str, Store]) -> None:
    url, store = server
    seed(store)
    archive = capture(url)
    resources = [r for r in RESOURCES if r[2] != "deployments"]
    for turl, tstore in serve(Store(resources)):
        tstore.resources["apps", "deployments"] = ("apps", "v1", "deployments", "Deployment", True, [])
        tstore.custom.add(("apps", "deployments"))
        with pytest.raises(SystemExit, match="1 objects were not restored"):
            restore(turl, archive)
        assert ("", "secrets", "app", "db") in tstore.objects
        assert ("admissionregistration.k8s.io", "validatingwebhookconfigurations", "", "guard") in tstore.objects


def test_exclusions_of_the_platform_and_of_a_namespace_reach_only_as_far_as_they_may(server: tuple[str, Store]) -> None:
    url, store = server
    seed(store)
    key = cs.EXCLUDE_KEY
    # the namespace's operators leave out its config maps, one Secret, a Secret the platform forces in and objects of
    # another namespace; an object of theirs with the label is left out too
    store.objects["", "namespaces", "", "app"]["metadata"]["annotations"] = {
        key: "core/configmaps, core/secrets/db, core/secrets/data-conn, core/namespaces/app"
    }
    store.add("", "configmaps", {"metadata": meta("cache", "app"), "data": {}})
    store.add("", "configmaps", {"metadata": meta("tmp", "other", labels={key: "true"}), "data": {}})
    store.add("", "configmaps", {"metadata": meta("cluster-wide", "other"), "data": {}})
    files = members(
        capture(
            url,
            "--exclude",
            "core/endpoints",
            "--exclude",
            "*/buckets",
            "--include",
            "core/events",
            "--force-include",
            "core/secrets@managed",
        )
    )
    names = set(files)
    assert "objects/core/configmaps/app/cache.json" not in names
    assert "objects/core/secrets/app/db.json" not in names
    assert "objects/core/configmaps/other/tmp.json" not in names
    # the platform's force-include, another namespace and the Namespace object stay
    assert "objects/core/secrets/app/data-conn.json" in names
    assert "objects/core/configmaps/other/cluster-wide.json" in names
    assert "objects/core/configmaps/other/settings.json" in names
    assert "objects/core/namespaces/_cluster/app.json" in names
    # the platform's own list: an addition and a removal
    assert not any("/endpoints/" in n for n in names)
    assert not any("/buckets/" in n for n in names)
    assert not any("/buckets/" in n for n in names)
    assert "objects/core/events/app/e1.json" in names
    excluded = json.loads(files[cs.INDEX])["excluded"]
    assert "core/endpoints" in excluded["resources"]
    assert "core/events" not in excluded["resources"]
    assert "core/pods" in excluded["resources"]
    assert excluded["forceIncluded"] == ["core/secrets@managed"]
    assert excluded["namespaceRules"] == {
        "app": sorted(["core/configmaps", "core/secrets/db", "core/secrets/data-conn", "core/namespaces/app"])
    }
    assert excluded["byNamespace"] == ["core/configmaps/app/cache", "core/configmaps/app/ns-owned", "core/secrets/app/db"]
    assert excluded["byLabel"] == ["core/configmaps/other/tmp"]
    assert excluded["regenerated"] == {"core/configmaps": 1, "core/secrets": 1, "apps/replicasets": 1}
    # a restore shows what the point left out
    for turl, _ in serve(Store(RESOURCES)):
        archive = capture(url, "--force-include", "core/secrets@managed")
        assert restore(turl, archive)["excluded"]["byNamespace"] == [
            "core/configmaps/app/cache",
            "core/configmaps/app/ns-owned",
            "core/secrets/app/db",
        ]


# ---- policy documents and classify ----


def item(group: str, resource: str, kind: str, obj: dict[str, Any], categories: list[str] | None = None) -> Any:
    namespaced = bool(obj["metadata"].get("namespace"))
    return cs.Item(cs.Resource(group, "v1", resource, kind, namespaced, categories or []), obj)


def doc(**sections: Any) -> dict[str, Any]:
    return {"format": cs.POLICY_FORMAT, **sections}


def test_a_policy_classes_each_object_by_its_first_matching_rule() -> None:
    policy = cs.Policy.load(
        [
            doc(
                classes=[
                    {"name": "identity", "match": [{"namespace": "kube-system", "resource": "core/secrets", "name": "mesh-*"}]}
                ]
            ),
            doc(
                classes=[
                    {"name": "binding", "match": [{"category": "managed"}]},
                    {"name": "declared", "match": [{"annotation": "argocd.argoproj.io/tracking-id"}, {"group": "argoproj.io"}]},
                    {
                        "name": "declared",
                        "match": [{"label": "app.kubernetes.io/managed-by=Helm", "annotation": "meta.helm.sh/release-name"}],
                    },
                    {"name": "declared", "match": [{"resource": "core/secrets", "field": "type=helm.sh/release.v1"}]},
                    {"name": "derived", "match": [{"owner": "cert-manager.io/Certificate"}, {"ownerCategory": "managed"}]},
                    {"name": "derived", "match": [{"kind": "ServiceAccount", "name": "default"}]},
                    {"name": "carried", "match": [{"kind": "core/Secret", "namespace": "app", "name": "keep"}]},
                ]
            ),
        ]
    )
    categories = {("example.org", "Bucket"): ["managed"]}
    cases = [
        ("identity", item("", "secrets", "Secret", {"metadata": {"name": "mesh-ca", "namespace": "kube-system"}})),
        ("binding", item("example.org", "buckets", "Bucket", {"metadata": {"name": "b", "namespace": "app"}}, ["managed"])),
        (
            "declared",
            item(
                "apps",
                "deployments",
                "Deployment",
                {"metadata": {"name": "w", "namespace": "app", "annotations": {"argocd.argoproj.io/tracking-id": "x"}}},
            ),
        ),
        ("declared", item("argoproj.io", "applications", "Application", {"metadata": {"name": "a", "namespace": "argocd"}})),
        (
            "declared",
            item(
                "",
                "configmaps",
                "ConfigMap",
                {
                    "metadata": {
                        "name": "c",
                        "namespace": "app",
                        "labels": {"app.kubernetes.io/managed-by": "Helm"},
                        "annotations": {"meta.helm.sh/release-name": "r"},
                    }
                },
            ),
        ),
        # a label without the annotation the same rule asks for matches nothing
        (
            cs.UNMATCHED,
            item(
                "",
                "configmaps",
                "ConfigMap",
                {"metadata": {"name": "d", "namespace": "app", "labels": {"app.kubernetes.io/managed-by": "Helm"}}},
            ),
        ),
        (
            "declared",
            item(
                "",
                "secrets",
                "Secret",
                {"metadata": {"name": "sh.helm.release.v1.r.v1", "namespace": "app"}, "type": "helm.sh/release.v1"},
            ),
        ),
        (
            "derived",
            item(
                "",
                "secrets",
                "Secret",
                {
                    "metadata": {
                        "name": "tls",
                        "namespace": "app",
                        "ownerReferences": [{"apiVersion": "cert-manager.io/v1", "kind": "Certificate", "uid": "u"}],
                    }
                },
            ),
        ),
        (
            "derived",
            item(
                "",
                "secrets",
                "Secret",
                {
                    "metadata": {
                        "name": "conn",
                        "namespace": "app",
                        "ownerReferences": [{"apiVersion": "example.org/v1", "kind": "Bucket", "uid": "u"}],
                    }
                },
            ),
        ),
        ("derived", item("", "serviceaccounts", "ServiceAccount", {"metadata": {"name": "default", "namespace": "app"}})),
        ("carried", item("", "secrets", "Secret", {"metadata": {"name": "keep", "namespace": "app"}})),
        (cs.UNMATCHED, item("", "secrets", "Secret", {"metadata": {"name": "keep", "namespace": "other"}})),
        # a namespace pattern never matches a cluster-scoped object
        (cs.UNMATCHED, item("", "secrets", "Secret", {"metadata": {"name": "mesh-ca"}})),
    ]
    for want, it in cases:
        assert policy.classify(it, categories) == want, it.ref


def test_the_shipped_kubernetes_policy_classes_what_every_api_server_makes_as_derived() -> None:
    policy = cs.Policy.load([json.loads((POLICIES / "kubernetes.json").read_text())])
    automanaged = {"kube-aggregator.kubernetes.io/automanaged": "onstart"}
    for want, it in (
        (
            "derived",
            item("apiregistration.k8s.io", "apiservices", "APIService", {"metadata": {"name": "v1.apps", "labels": automanaged}}),
        ),
        ("derived", item("", "endpoints", "Endpoints", {"metadata": {"name": "kubernetes", "namespace": "default"}})),
        (
            "derived",
            item(
                "discovery.k8s.io",
                "endpointslices",
                "EndpointSlice",
                {"metadata": {"name": "kubernetes", "namespace": "default"}},
            ),
        ),
        ("derived", item("networking.k8s.io", "servicecidrs", "ServiceCIDR", {"metadata": {"name": "kubernetes"}})),
        (
            "derived",
            item(
                "certificates.k8s.io",
                "clustertrustbundles",
                "ClusterTrustBundle",
                {"metadata": {"name": "kubernetes.io:kube-apiserver-serving:1e3c94b0"}},
            ),
        ),
        # an aggregated API a person or a manager registered is theirs
        (
            cs.UNMATCHED,
            item("apiregistration.k8s.io", "apiservices", "APIService", {"metadata": {"name": "v1beta1.metrics.k8s.io"}}),
        ),
        (cs.UNMATCHED, item("", "endpoints", "Endpoints", {"metadata": {"name": "kubernetes", "namespace": "app"}})),
    ):
        assert policy.classify(it, {}) == want, it.ref


def test_a_policy_document_is_checked_and_the_documents_merge_in_order() -> None:
    for bad, message in (
        ({"format": "other"}, "format"),
        (doc(colors=[]), "unknown key colors"),
        (doc(classes=[{"name": "precious", "match": [{"kind": "Secret"}]}]), "class precious"),
        (doc(classes=[{"name": "carried", "match": [{"colour": "red"}]}]), "selector key colour"),
        (doc(classes=[{"name": "carried", "match": [{}]}]), "empty selector"),
        (doc(fresh={"restore": ["everything"]}), "class everything"),
        (doc(adopt={"hold": [{"kind": "argoproj.io/Application"}]}), "path"),
        (doc(adopt={"pause": [{"category": "managed", "annotation": "x"}]}), "value"),
    ):
        with pytest.raises(SystemExit, match=message):
            cs.Policy.load([bad])
    merged = cs.Policy.load(
        [
            doc(fresh={"restore": ["carried"]}, adopt={"restore": ["carried"], "hold": [{"kind": "a.io/A", "path": "spec.x"}]}),
            doc(adopt={"restore": ["binding", "carried"], "hold": [{"kind": "b.io/B", "path": "spec.y", "value": True}]}),
        ]
    )
    # a later document's restore set replaces an earlier one's, lists add up
    assert merged.restore("fresh") == {"carried"}
    assert merged.restore("adopt") == {"binding", "carried"}
    assert [(h.path, h.value) for h in merged.holds("adopt")] == [(["spec", "x"], cs.ABSENT), (["spec", "y"], True)]
    assert merged.holds("fresh") == []


def test_a_runs_own_secrets_are_neither_captured_nor_restored_from_an_older_point(
    server: tuple[str, Store], tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Secrets that Yoink! labels as a run's own (its step credentials) belong to the run, which no point holds: a
    capture leaves them out as made again, and a point captured before that leaves them out at classify and restore, so
    a restore under --unmatched fail never stops on them."""
    url, store = server
    seed(store)
    store.add("", "secrets", {"metadata": meta("orders-run-seal", "app", labels={cs.RUN_LABEL: "backup-uid"}), "data": {}})
    files = members(capture(url))
    assert "objects/core/secrets/app/orders-run-seal.json" not in files
    assert json.loads(files[cs.INDEX])["excluded"]["regenerated"]["core/secrets"] == 2
    # a point of an older capture, which kept them
    with monkeypatch.context() as m:
        m.setattr(cs, "regenerated", lambda *_: False)
        older = capture(url)
    assert "objects/core/secrets/app/orders-run-seal.json" in members(older)
    report = classify(older, *fresh_policy(tmp_path), "--mode", "fresh", "--unmatched", "fail")
    assert not [ref for ref in report["unmatched"] if "orders-run-seal" in ref]
    for turl, tstore in serve(Store(RESOURCES)):
        restore(turl, older, *PAUSE)
        assert ("", "secrets", "app", "orders-run-seal") not in tstore.objects


def test_a_restore_leaves_out_the_api_servers_addresses_that_an_older_point_holds(
    server: tuple[str, Store], tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    """The API server removes an IPAddress of its allocator that it did not make itself, so a restore that created one
    from a point of an older capture would fail its verification. It says that it leaves it out. An IPAddress of another
    maker that a capture took with --include is restored."""
    url, store = server
    seed(store)
    other = {"metadata": meta("192.0.2.7", labels={"ipaddress.kubernetes.io/managed-by": "example.org"}), "spec": {}}
    store.add("networking.k8s.io", "ipaddresses", other)
    # a point of an older capture, which held every address
    with monkeypatch.context() as m:
        m.setattr(cs, "regenerated", lambda *_: False)
        older = capture(url, "--include", "networking.k8s.io/ipaddresses")
    assert "objects/networking.k8s.io/ipaddresses/_cluster/198.18.0.9.json" in members(older)
    for turl, target in serve(Store(RESOURCES)):
        capsys.readouterr()
        report = restore(turl, older)
        said = capsys.readouterr().err
        # what the API server's repair of its allocations removes
        target.objects.pop(("networking.k8s.io", "ipaddresses", "", "198.18.0.9"), None)
        verify(turl, older, report, tmp_path)
        assert ("networking.k8s.io", "ipaddresses", "", "192.0.2.7") in target.objects
        made_again = ("apps/replicasets", "core/configmaps", "core/endpoints", "core/secrets", "networking.k8s.io/ipaddresses")
        assert report["leftOut"] == dict.fromkeys(made_again, 1)
        assert f"the restore leaves out of the point, as made again: {json.dumps(report['leftOut'], sort_keys=True)}" in said
    # a capture today leaves it out itself, with --include too
    today = members(capture(url, "--include", "networking.k8s.io/ipaddresses"))
    assert "objects/networking.k8s.io/ipaddresses/_cluster/198.18.0.9.json" not in today
    assert "objects/networking.k8s.io/ipaddresses/_cluster/192.0.2.7.json" in today
    assert json.loads(today[cs.INDEX])["excluded"]["regenerated"]["networking.k8s.io/ipaddresses"] == 1


def classify(archive: bytes, *args: str) -> dict[str, Any]:
    out = io.BytesIO()
    # classify reads only the point: it needs no API server
    cs.main(["classify", *args], io.BytesIO(archive), out, {})
    report: dict[str, Any] = json.loads(out.getvalue())
    return report


def fresh_policy(tmp_path: Path) -> list[str]:
    path = tmp_path / "carry.json"
    path.write_text(
        json.dumps(doc(classes=[{"name": "carried", "match": [{"resource": "core/secrets", "namespace": "app", "name": "db"}]}]))
    )
    return [*PAUSE, "--policy", str(path)]


def test_classify_reports_each_class_per_resource_the_unmatched_objects_and_what_a_mode_restores(
    server: tuple[str, Store], tmp_path: Path
) -> None:
    url, store = server
    seed(store)
    archive = capture(url)
    report = classify(archive, *fresh_policy(tmp_path), "--mode", "fresh", "--unmatched", "fail")
    assert report["mode"] == "fresh"
    assert report["restore"] == ["carried"]
    assert report["classes"]["binding"] == {"example.org/buckets": 1}
    assert report["classes"]["derived"] == {"core/secrets": 1}
    assert report["classes"]["declared"] == {"argoproj.io/applications": 1}
    assert report["classes"]["carried"] == {"core/secrets": 1}
    assert "core/secrets app/db" not in report["unmatched"]
    assert "core/configmaps other/settings" in report["unmatched"]
    assert report["counts"]["restored"] == 1
    assert report["counts"]["unmatched"] == len(report["unmatched"])
    # without a decision on them, unmatched objects are carried, as every object is in today's restore
    assert classify(archive, *fresh_policy(tmp_path), "--mode", "fresh")["counts"]["restored"] == 1 + len(report["unmatched"])
    # an adopt restore takes every class, as today's restore does
    adopt = classify(archive, *fresh_policy(tmp_path))
    assert adopt["mode"] == "adopt"
    assert adopt["restore"] == ["binding", "carried", "declared", "derived", "identity"]


@pytest.mark.parametrize("mode", ["adopt", "fresh"])
def test_historical_ephemeral_registration_is_reported_and_left_for_its_controller(
    server: tuple[str, Store], tmp_path: Path, mode: str
) -> None:
    url, source = server
    seed(source)
    archive = capture(url)
    entry = {"resource": "core/configmaps", "namespace": "other", "name": "settings"}
    policy = ["--policy-json", json.dumps(doc(classes=[{"name": "ephemeral", "match": [entry]}])), "--mode", mode]
    assert classify(archive, *policy)["classes"]["ephemeral"] == {"core/configmaps": 1}
    assert "ephemeral" not in classify(archive, *policy)["restore"]
    for target, store in serve(Store(RESOURCES)):
        report = restore(target, archive, *policy)
        assert report["skipped"]["ephemeral"] == 1
        assert ("", "configmaps", "other", "settings") not in store.objects
        assert ("", "secrets", "app", "db") in store.objects
        verify(target, archive, report, tmp_path, *policy)


def test_a_fresh_restore_takes_only_carried_objects_and_refuses_unmatched_ones_before_any_write(
    server: tuple[str, Store], tmp_path: Path
) -> None:
    url, store = server
    seed(store)
    archive = capture(url)
    for turl, tstore in serve(Store(RESOURCES)):
        with pytest.raises(SystemExit, match=r"unmatched objects.*core/configmaps other/settings"):
            restore(turl, archive, *fresh_policy(tmp_path), "--mode", "fresh", "--unmatched", "fail")
        assert not [c for c in tstore.calls if c.startswith("POST ")]
        report = restore(turl, archive, *fresh_policy(tmp_path), "--mode", "fresh", "--unmatched", "skip")
        assert report["failed"] == {}
        # the carried Secret's namespace is created with it, so that it has somewhere to go
        assert report["created"] == ["core/namespaces app", "core/secrets app/db"]
        assert report["skipped"]["binding"] == 1
        assert report["skipped"]["declared"] == 1
        assert report["skipped"][cs.UNMATCHED] >= 1
        assert ("example.org", "buckets", "app", "data") not in tstore.objects


# ---- fresh restores: transforms, seed, stamp, onExisting ----


def fresh_document(**fresh: Any) -> dict[str, Any]:
    return doc(
        classes=[{"name": "carried", "match": [{"resource": "core/secrets", "namespace": "app", "name": "db"}]}],
        fresh={"restore": ["carried"], **fresh},
        stamp={"label": "yoink-backup.org/restore-run"},
    )


def test_a_fresh_restore_transforms_what_it_carries_stamps_it_and_reports_each_change(
    server: tuple[str, Store], tmp_path: Path
) -> None:
    url, store = server
    seed(store)
    store.objects["", "secrets", "app", "db"]["metadata"]["annotations"] = {
        "kubectl.kubernetes.io/last-applied-configuration": "{}"
    }
    store.objects["", "secrets", "app", "db"]["data"] = {
        "endpoint": "aHR0cHM6Ly9vbGQuZXhhbXBsZS5jb20=",
        "password": "c2VjcmV0",
        "keystore": "//8=",
    }
    archive = capture(url)
    document = fresh_document(
        transforms=[
            {
                "match": {"class": "carried"},
                "dropAnnotations": ["kubectl.kubernetes.io/last-applied-configuration"],
                "dropLabels": ["absent"],
            },
            {"match": {"name": "db"}, "patch": [{"op": "add", "path": "/metadata/annotations", "value": {"restored": "yes"}}]},
            {"match": {"namespace": "app"}, "namespace": "moved"},
            {
                "match": {"resource": "core/secrets", "name": "db"},
                "patch": [
                    {"op": "test", "path": "/data/endpoint", "value": "https://old.example.com"},
                    {"op": "replace", "path": "/data/endpoint", "value": "https://new.example.com"},
                ],
            },
            # a guard that does not hold leaves its patch out
            {
                "match": {"name": "db"},
                "patch": [{"op": "test", "path": "/data/password", "value": "other"}, {"op": "remove", "path": "/data/password"}],
            },
        ]
    )
    args = ["--policy-json", json.dumps(document), "--mode", "fresh", "--unmatched", "skip", "--run-id", "sw-1"]
    dry = classify(archive, *args)
    want = [
        "annotation kubectl.kubernetes.io/last-applied-configuration dropped",
        "add /metadata/annotations",
        "namespace app to moved",
        "replace /data/endpoint",
        "patch skipped: test /data/password failed",
    ]
    assert dry["transformed"] == {"core/secrets moved/db": want}
    for turl, tstore in serve(Store(RESOURCES)):
        report = restore(turl, archive, *args)
        assert report["failed"] == {}
        assert report["transformed"] == {"core/secrets moved/db": want}
        # the namespace the objects moved to is the one they came from under its new name
        assert report["created"] == ["core/namespaces moved", "core/secrets moved/db"]
        secret = tstore.objects["", "secrets", "moved", "db"]
        assert secret["data"] == {"endpoint": "aHR0cHM6Ly9uZXcuZXhhbXBsZS5jb20=", "password": "c2VjcmV0", "keystore": "//8="}
        assert secret["metadata"]["annotations"] == {"restored": "yes"}
        assert secret["metadata"]["labels"] == {"yoink-backup.org/restore-run": "sw-1"}
        assert ("", "secrets", "app", "db") not in tstore.objects
        assert tstore.objects["", "namespaces", "", "moved"]["metadata"]["labels"] == {
            cs.NAME_LABEL: "moved",
            "yoink-backup.org/restore-run": "sw-1",
        }
        # verify checks the objects as the restore changed them
        report_file = tmp_path / "report.json"
        report_file.write_text(json.dumps(report))
        cs.main(
            ["verify", "--server", turl, "--qps", "0", "--report", str(report_file), *args],
            io.BytesIO(archive),
            io.BytesIO(),
            {"KUBE_TOKEN": TOKEN},
        )


def test_whole_secret_data_patches_create_compare_replace_and_remove_the_map() -> None:
    obj: dict[str, Any] = {}
    add = {"op": "add", "path": "/data", "value": {"message": "héllo"}}
    check = {"op": "test", "path": "/data", "value": {"message": "héllo"}}
    replace = {"op": "replace", "path": "/data", "value": {"next": "world"}}
    remove = {"op": "remove", "path": "/data"}
    cs.apply_patch(obj, [add], set(), secret=True)
    assert obj["data"] == {"message": "aMOpbGxv"}
    cs.apply_patch(obj, [check, replace], set(), secret=True)
    assert obj["data"] == {"next": "d29ybGQ="}
    cs.apply_patch(obj, [remove], set(), secret=True)
    assert "data" not in obj


def test_a_transform_that_cannot_apply_fails_its_object_and_on_existing_fail_refuses_what_exists(
    server: tuple[str, Store],
) -> None:
    url, store = server
    seed(store)
    archive = capture(url)
    broken = fresh_document(
        transforms=[{"match": {"name": "db"}, "patch": [{"op": "replace", "path": "/data/absent", "value": "x"}]}]
    )
    for turl, tstore in serve(Store(RESOURCES)):
        with pytest.raises(SystemExit, match="1 objects were not restored"):
            restore(turl, archive, "--policy-json", json.dumps(broken), "--mode", "fresh", "--unmatched", "skip")
        assert ("", "secrets", "app", "db") not in tstore.objects
    strict = fresh_document(onExisting="fail")
    for turl, tstore in serve(Store(RESOURCES)):
        tstore.add("", "namespaces", {"metadata": {"name": "app"}})
        tstore.add("", "secrets", {"metadata": {"name": "db", "namespace": "app"}, "data": {}})
        out = io.BytesIO()
        with pytest.raises(SystemExit, match="1 objects were not restored"):
            cs.main(
                [
                    "restore",
                    "--server",
                    turl,
                    "--qps",
                    "0",
                    "--policy-json",
                    json.dumps(strict),
                    "--mode",
                    "fresh",
                    "--unmatched",
                    "skip",
                ],
                io.BytesIO(archive),
                out,
                {"KUBE_TOKEN": TOKEN},
            )
        assert json.loads(out.getvalue())["failed"] == {
            "core/secrets app/db": "exists already, and the policy says onExisting: fail"
        }
        assert tstore.objects["", "secrets", "app", "db"]["data"] == {}


def test_a_seed_restore_takes_only_the_seeded_objects(server: tuple[str, Store]) -> None:
    url, store = server
    seed(store)
    store.add("", "secrets", {"metadata": meta("api-key", "app"), "type": "Opaque", "data": {"key": "aw=="}})
    archive = capture(url)
    document = doc(
        classes=[{"name": "carried", "match": [{"resource": "core/secrets", "namespace": "app"}]}],
        fresh={"restore": ["carried"], "seed": [{"namespace": "app", "name": "api-key"}]},
    )
    args = ["--policy-json", json.dumps(document), "--mode", "fresh", "--unmatched", "skip"]
    for turl, tstore in serve(Store(RESOURCES)):
        report = restore(turl, archive, *args, "--seed")
        assert report["created"] == ["core/namespaces app", "core/secrets app/api-key"]
        assert ("", "secrets", "app", "db") not in tstore.objects
        # the full restore afterwards takes the rest and skips what the seed made
        report = restore(turl, archive, *args)
        assert report["created"] == ["core/secrets app/db"]
        assert report["existing"] == ["core/namespaces app", "core/secrets app/api-key"]


# ---- adopt: dormant workloads, freeze, release in waves ----

LIVE_RESOURCES = [
    *RESOURCES,
    ("apps", "v1", "statefulsets", "StatefulSet", True, []),
    ("apps", "v1", "daemonsets", "DaemonSet", True, []),
    ("batch", "v1", "cronjobs", "CronJob", True, []),
]

WAVES = doc(
    adopt={
        "dormant": {"workloads": "all", "except": [{"namespace": "kube-system"}]},
        "release": [
            {"name": "stores", "pause": ["managed"]},
            {"name": "side-effects", "dormant": [{"namespace": "dns"}]},
            {"name": "apps", "dormant": "rest"},
            {"name": "config-management", "hold": "all"},
        ],
    }
)


def live_cluster(store: Store) -> None:
    """A running cluster: workloads of every kind, one a controller owns and one the policy excepts, a managed
    resource and an Application that syncs by itself."""
    a = store.add
    for ns in ("app", "dns", "kube-system"):
        a("", "namespaces", {"metadata": {"name": ns}})
    a("apps", "deployments", {"metadata": {"name": "web", "namespace": "app"}, "spec": {"replicas": 3}})
    a("apps", "deployments", {"metadata": {"name": "external-dns", "namespace": "dns"}, "spec": {}})
    a("apps", "deployments", {"metadata": {"name": "coredns", "namespace": "kube-system"}, "spec": {"replicas": 2}})
    a(
        "apps",
        "statefulsets",
        {
            "metadata": {
                "name": "db",
                "namespace": "app",
                "ownerReferences": [
                    {"apiVersion": "example.org/v1", "kind": "Cluster", "name": "db", "uid": "u", "controller": True}
                ],
            },
            "spec": {"replicas": 1},
        },
    )
    a(
        "apps",
        "daemonsets",
        {"metadata": {"name": "agent", "namespace": "app"}, "spec": {"template": {"spec": {"containers": []}}}},
    )
    a(
        "batch",
        "cronjobs",
        {"metadata": {"name": "report", "namespace": "app", "annotations": {"keep": "me"}}, "spec": {"suspend": False}},
    )
    a(
        "apiextensions.k8s.io",
        "customresourcedefinitions",
        {"metadata": {"name": "buckets.example.org"}, "spec": {"group": "example.org", "names": {"plural": "buckets"}}},
    )
    a(
        "apiextensions.k8s.io",
        "customresourcedefinitions",
        {"metadata": {"name": "applications.argoproj.io"}, "spec": {"group": "argoproj.io", "names": {"plural": "applications"}}},
    )
    a("example.org", "buckets", {"metadata": {"name": "data", "namespace": "app"}, "spec": {}})
    a(
        "argoproj.io",
        "applications",
        {"metadata": {"name": "web", "namespace": "app"}, "spec": {"syncPolicy": {"automated": {"prune": True}}}},
    )


def snapshot(store: Store) -> dict[Any, str]:
    return {k: json.dumps(v, sort_keys=True) for k, v in store.objects.items()}


def live(url: str, command: str, *args: str) -> None:
    cs.main(
        [command, "--server", url, "--qps", "0", *PAUSE, "--policy-json", json.dumps(WAVES), *args],
        io.BytesIO(),
        io.BytesIO(),
        {"KUBE_TOKEN": TOKEN},
    )


def test_a_freeze_holds_the_manager_first_and_a_release_returns_every_object_byte_for_byte(tmp_path: Path) -> None:
    for url, store in serve(Store(LIVE_RESOURCES)):
        live_cluster(store)
        before = snapshot(store)
        record = tmp_path / "record.json"
        live(url, "freeze", "--record", str(record))
        o = store.objects
        assert "automated" not in o["argoproj.io", "applications", "app", "web"]["spec"]["syncPolicy"]
        assert o["apps", "deployments", "app", "web"]["spec"]["replicas"] == 0
        assert o["apps", "deployments", "dns", "external-dns"]["spec"]["replicas"] == 0
        assert o["batch", "cronjobs", "app", "report"]["spec"]["suspend"] is True
        assert o["apps", "daemonsets", "app", "agent"]["spec"]["template"]["spec"]["nodeSelector"] == {
            cs.DORMANT_NODE_LABEL: "true"
        }
        assert o["example.org", "buckets", "app", "data"]["metadata"]["annotations"]["crossplane.io/paused"] == "true"
        # what the policy excepts and what a controller owns stay as they are
        assert (
            snapshot(store)["apps", "deployments", "kube-system", "coredns"]
            == before["apps", "deployments", "kube-system", "coredns"]
        )
        assert snapshot(store)["apps", "statefulsets", "app", "db"] == before["apps", "statefulsets", "app", "db"]
        patches = [c for c in store.calls if c.startswith("PATCH ")]
        # the configuration manager is held before anything else changes, the bindings are paused last
        assert patches[0] == "PATCH argoproj.io/applications app/web"
        assert patches[-1] == "PATCH example.org/buckets app/data"
        assert len(json.loads(record.read_text())["entries"]) == len(patches)
        # a second freeze finds everything frozen and changes nothing
        live(url, "freeze", "--record", str(tmp_path / "again.json"))
        assert len([c for c in store.calls if c.startswith("PATCH ")]) == len(patches)
        # the release in its waves: the bindings first, the configuration manager last
        live(url, "release", "--wave", "stores")
        assert "crossplane.io/paused" not in (o["example.org", "buckets", "app", "data"]["metadata"].get("annotations") or {})
        assert o["apps", "deployments", "app", "web"]["spec"]["replicas"] == 0
        live(url, "release", "--wave", "side-effects")
        assert "replicas" not in o["apps", "deployments", "dns", "external-dns"]["spec"]
        assert o["apps", "deployments", "app", "web"]["spec"]["replicas"] == 0
        live(url, "release", "--wave", "apps", "--record", str(record))
        assert o["apps", "deployments", "app", "web"]["spec"]["replicas"] == 3
        assert "automated" not in o["argoproj.io", "applications", "app", "web"]["spec"]["syncPolicy"]
        live(url, "release", "--wave", "config-management")
        assert snapshot(store) == before
        with pytest.raises(SystemExit, match="no release wave unknown"):
            live(url, "release", "--wave", "unknown")


def test_a_freeze_of_an_unknown_wave_changes_nothing_and_fails(tmp_path: Path) -> None:
    """A misspelt wave would filter out every change: the freeze refuses it before it changes anything, as a release
    does, so that nothing goes on with the cluster still acting."""
    for url, store in serve(Store(LIVE_RESOURCES)):
        live_cluster(store)
        before = snapshot(store)
        with pytest.raises(SystemExit, match="no release wave strores"):
            live(url, "freeze", "--record", str(tmp_path / "record.json"), "--only", "strores")
        assert snapshot(store) == before


def test_a_freeze_interrupted_halfway_releases_exactly_what_it_changed(tmp_path: Path) -> None:
    for url, store in serve(Store(LIVE_RESOURCES)):
        live_cluster(store)
        before = snapshot(store)
        record = tmp_path / "record.json"
        store.patch_budget = 3
        with pytest.raises(SystemExit, match="stopped at"):
            live(url, "freeze", "--record", str(record))
        entries = json.loads(record.read_text())["entries"]
        assert len(entries) == 3
        changed = {(e["resource"]["group"], e["resource"]["resource"], e["namespace"], e["name"]) for e in entries}
        assert {k for k, v in snapshot(store).items() if v != before[k]} == changed
        store.patch_budget = None
        live(url, "release", "--record", str(record))
        assert snapshot(store) == before


def test_an_adopt_restore_makes_workloads_dormant_and_verify_proves_the_target_cold(
    server: tuple[str, Store], tmp_path: Path
) -> None:
    url, store = server
    seed(store)
    archive = capture(url)
    for turl, tstore in serve(Store(RESOURCES)):
        report = restore(turl, archive, "--policy-json", json.dumps(WAVES))
        assert report["failed"] == {}
        web = tstore.objects["apps", "deployments", "app", "web"]
        assert web["spec"]["replicas"] == 0
        assert json.loads(web["metadata"]["annotations"][cs.FROZEN_KEY]) == [
            {"before": 2, "kind": "dormant", "path": ["spec", "replicas"], "wave": "apps"}
        ]
        path = tmp_path / "report.json"
        path.write_text(json.dumps(report))
        args = ["--server", turl, "--qps", "0", "--report", str(path), *PAUSE, "--policy-json", json.dumps(WAVES)]
        cs.main(["verify", *args, "--expect-cold"], io.BytesIO(archive), io.BytesIO(), {"KUBE_TOKEN": TOKEN})
        # a workload someone scaled up is no longer cold
        web["spec"]["replicas"] = 1
        with pytest.raises(SystemExit, match=r"apps/deployments app/web: not cold, dormant spec.replicas"):
            cs.main(["verify", *args, "--expect-cold"], io.BytesIO(archive), io.BytesIO(), {"KUBE_TOKEN": TOKEN})
        web["spec"]["replicas"] = 0
        # unpause releases every wave
        cs.main(
            ["unpause", "--server", turl, "--qps", "0", *PAUSE, "--policy-json", json.dumps(WAVES)],
            io.BytesIO(archive),
            io.BytesIO(),
            {"KUBE_TOKEN": TOKEN},
        )
        web = tstore.objects["apps", "deployments", "app", "web"]
        assert web["spec"]["replicas"] == 2
        assert cs.FROZEN_KEY not in (web["metadata"].get("annotations") or {})


def test_the_stamp_check_finds_a_restored_object_another_writer_changed(server: tuple[str, Store], tmp_path: Path) -> None:
    url, store = server
    seed(store)
    archive = capture(url)
    document = fresh_document()
    args = ["--policy-json", json.dumps(document), "--mode", "fresh", "--unmatched", "skip", "--run-id", "sw-2"]
    for turl, tstore in serve(Store(RESOURCES)):
        report = restore(turl, archive, *args)
        path = tmp_path / "report.json"
        path.write_text(json.dumps(report))
        check = ["verify", "--server", turl, "--qps", "0", "--report", str(path), *PAUSE, *args, "--stamp-check"]
        secret = tstore.objects["", "secrets", "app", "db"]
        secret["metadata"]["managedFields"] = [{"manager": cs.FIELD_MANAGER, "operation": "Update"}]
        cs.main(check, io.BytesIO(archive), io.BytesIO(), {"KUBE_TOKEN": TOKEN})
        secret["metadata"]["managedFields"].append({"manager": "argocd-controller", "operation": "Apply"})
        with pytest.raises(SystemExit, match="core/secrets app/db: written by argocd-controller"):
            cs.main(check, io.BytesIO(archive), io.BytesIO(), {"KUBE_TOKEN": TOKEN})


# ---- compare and reconcile ----


def compare(url: str, archive: bytes, expect: str) -> dict[str, Any]:
    out = io.BytesIO()
    try:
        cs.main(
            ["compare", "--server", url, "--qps", "0", *PAUSE, "--expect", expect],
            io.BytesIO(archive),
            out,
            {"KUBE_TOKEN": TOKEN},
        )
    finally:
        result: dict[str, Any] = json.loads(out.getvalue() or b"{}")
    return result


def test_compare_finds_a_shared_external_name_in_fresh_mode_and_a_stranger_in_adopt_mode(server: tuple[str, Store]) -> None:
    url, store = server
    seed(store)
    archive = capture(url)
    definition = store.objects["apiextensions.k8s.io", "customresourcedefinitions", "", "buckets.example.org"]

    def target(name: str | None) -> Iterator[tuple[str, Store]]:
        for turl, tstore in serve(Store(RESOURCES)):
            tstore.add("apiextensions.k8s.io", "customresourcedefinitions", definition)
            annotations = {"crossplane.io/external-name": name} if name else {}
            tstore.add(
                "example.org",
                "buckets",
                {"metadata": {"name": "new", "namespace": "app", "annotations": annotations}, "spec": {}},
            )
            yield turl, tstore

    for turl, _ in target("bucket-123"):
        with pytest.raises(
            SystemExit, match=r"example.org/buckets app/new has bucket-123, as example.org/buckets app/data in the point"
        ):
            compare(turl, archive, "disjoint")
        assert compare(turl, archive, "subset")["problems"] == []
    for turl, _ in target("bucket-456"):
        assert compare(turl, archive, "disjoint")["problems"] == []
        with pytest.raises(SystemExit, match="has bucket-456, which the point does not hold"):
            compare(turl, archive, "subset")
    for turl, _ in target(None):
        with pytest.raises(SystemExit, match=r"compare \(subset\): example.org/buckets app/new"):
            compare(turl, archive, "subset")


def test_provider_sql_objects_share_no_external_name_between_two_clusters(server: tuple[str, Store]) -> None:
    """A provider-sql object (a role, a grant, a database) is named only within the database server its provider config
    reaches, so a fresh target's own holds the source's name without sharing anything with it: the shipped crossplane.io
    policy gives provider-sql objects no external identity, and compare passes them in both modes."""
    url, store = server
    sql = [
        (
            "postgresql.sql.crossplane.io",
            "roles",
            {"metadata": {"name": "app", "annotations": {"crossplane.io/external-name": "app"}}},
        ),
        (
            "postgresql.sql.m.crossplane.io",
            "grants",
            {"metadata": {"name": "app-read", "namespace": "app", "annotations": {"crossplane.io/external-name": "app-read"}}},
        ),
    ]

    def definitions(s: Store) -> None:
        for group, plural, kind, scope in (
            ("postgresql.sql.crossplane.io", "roles", "Role", "Cluster"),
            ("postgresql.sql.m.crossplane.io", "grants", "Grant", "Namespaced"),
        ):
            s.add(
                "apiextensions.k8s.io",
                "customresourcedefinitions",
                {
                    "metadata": {"name": f"{plural}.{group}"},
                    "spec": {
                        "group": group,
                        "scope": scope,
                        "names": {"plural": plural, "kind": kind, "categories": ["managed", "crossplane"]},
                        "versions": [{"name": "v1alpha1", "served": True, "storage": True}],
                    },
                },
            )

    seed(store)
    definitions(store)
    for group, plural, obj in sql:
        store.add(group, plural, obj)
    archive = capture(url)
    for turl, tstore in serve(Store(RESOURCES)):
        definitions(tstore)
        for group, plural, obj in sql:
            tstore.add(group, plural, json.loads(json.dumps(obj)))
        assert compare(turl, archive, "disjoint")["problems"] == []
        assert compare(turl, archive, "subset")["problems"] == []


def test_reconcile_brings_the_target_up_to_a_newer_point_and_touches_only_what_the_run_stamped(server: tuple[str, Store]) -> None:
    url, store = server
    seed(store)
    stamp = ["--policy-json", json.dumps(doc(stamp={"label": "yoink-backup.org/restore-run"})), "--run-id", "sw-3"]
    store.add("", "configmaps", {"metadata": meta("freeze", "app"), "data": {"k": "v"}})
    first = capture(url)
    for turl, tstore in serve(Store(RESOURCES)):
        # an object the target had before the run, which the run never touches
        tstore.add("", "namespaces", {"metadata": {"name": "other"}})
        tstore.add("", "configmaps", {"metadata": {"name": "settings", "namespace": "other"}, "data": {"k": "mine"}})
        report = restore(turl, first, *stamp)
        assert report["failed"] == {}
        # the source moves on: a changed Secret, a new ConfigMap, a removed one, and a change to the target's own object
        store.objects["", "secrets", "app", "db"]["data"] = {"password": "bmV3"}
        store.add("", "configmaps", {"metadata": meta("added", "app"), "data": {"k": "v"}})
        del store.objects["", "configmaps", "app", "ns-owned"]
        store.objects["", "configmaps", "other", "settings"]["data"] = {"k": "theirs"}
        store.objects["", "configmaps", "app", "freeze"]["immutable"] = True
        second = capture(url)
        out = io.BytesIO()
        cs.main(["reconcile", "--server", turl, "--qps", "0", *PAUSE, *stamp], io.BytesIO(second), out, {"KUBE_TOKEN": TOKEN})
        result = json.loads(out.getvalue())
        assert result["failed"] == {}
        assert result["created"] == ["core/configmaps app/added"]
        assert set(result["updated"]) == {"core/configmaps app/freeze", "core/secrets app/db"}
        assert tstore.objects["", "configmaps", "app", "freeze"]["immutable"] is True
        assert result["deleted"] == ["core/configmaps app/ns-owned"]
        assert "core/configmaps other/settings" in result["foreign"]
        assert tstore.objects["", "secrets", "app", "db"]["data"] == {"password": "bmV3"}
        assert tstore.objects["", "configmaps", "other", "settings"]["data"] == {"k": "mine"}
        assert ("", "configmaps", "app", "ns-owned") not in tstore.objects
        # the paused binding stays paused: the newer point's object, as the policy restores it
        assert (
            tstore.objects["example.org", "buckets", "app", "data"]["metadata"]["annotations"]["crossplane.io/paused"] == "true"
        )
        # a second reconcile finds nothing to do
        out = io.BytesIO()
        cs.main(["reconcile", "--server", turl, "--qps", "0", *PAUSE, *stamp], io.BytesIO(second), out, {"KUBE_TOKEN": TOKEN})
        again = json.loads(out.getvalue())["counts"]
        assert (again["created"], again["updated"], again["deleted"]) == (0, 0, 0)


def test_a_credentials_token_is_read_again_and_a_renewed_one_waited_for(
    server: tuple[str, Store], tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    url, _ = server
    binding = tmp_path / "binding"
    binding.mkdir()
    (binding / "server").write_text(url)
    (binding / "token").write_text(TOKEN)
    api = cs.connect(cs.command_line().parse_args(["capture", "--credentials", str(binding)]), {})
    assert "groups" in api.get("/apis")
    # the replay renewed the token of a binding that expires; the API server takes only the new one
    monkeypatch.setattr(cs, "RENEWAL_POLL", 0.01)
    monkeypatch.setattr(sys.modules[__name__], "TOKEN", "renewed-token")
    with pytest.raises(cs.APIError, match="401"):
        api.get("/apis")
    (binding / "expires").write_text("2027-01-14T09:20:00Z")
    renew = threading.Timer(0.2, (binding / "token").write_text, ["renewed-token"])
    renew.start()
    assert "groups" in api.get("/apis")
    renew.join()


def test_policy_files_and_inline_documents_merge_in_the_order_given(tmp_path: Path) -> None:
    """The policy options list their documents in order, and the first matching rule decides: an inline document given
    before a file comes before it."""
    first = doc(classes=[{"name": "identity", "match": [{"resource": "core/secrets"}]}])
    later = tmp_path / "later.json"
    later.write_text(json.dumps(doc(classes=[{"name": "carried", "match": [{"resource": "core/secrets"}]}])))
    for argv, want in (
        (["--policy-json", json.dumps(first), "--policy", str(later)], ["identity", "carried"]),
        (["--policy", str(later), "--policy-json", json.dumps(first)], ["carried", "identity"]),
    ):
        args = cs.command_line().parse_args(["classify", *argv])
        assert [rule.name for rule in cs.Policy.read(args.policies).rules] == want


def test_policy_options_take_the_procedures_parameters_as_values(tmp_path: Path) -> None:
    """The procedure puts the options before its parameters' values, which a replay's --set sets as values alone: one
    --policy takes every file after it, in order, and --run-id without a value (an empty parameter) is no run."""
    files = []
    for name, cls in (("a.json", "identity"), ("b.json", "carried")):
        (tmp_path / name).write_text(json.dumps(doc(classes=[{"name": cls, "match": [{"resource": "core/secrets"}]}])))
        files.append(str(tmp_path / name))
    args = cs.command_line().parse_args(["classify", "--policy", *files, "--mode", "fresh", "--unmatched", "fail", "--run-id"])
    assert [rule.name for rule in cs.Policy.read(args.policies).rules] == ["identity", "carried"]
    assert (args.mode, args.unmatched, args.run_id) == ("fresh", "fail", "")
    args = cs.command_line().parse_args(["classify", "--policy", "--run-id", "r1"])
    assert (args.policies, args.run_id) == ([], "r1")


def test_namespace_reconcile_prunes_only_inside_selected_namespaces(server: tuple[str, Store]) -> None:
    url, store = server
    seed(store)
    stamp = ["--policy-json", json.dumps(doc(stamp={"label": "yoink-backup.org/restore-run"})), "--run-id", "scoped"]
    store.add("", "configmaps", {"metadata": meta("obsolete", "app")})
    first = capture(url)
    del store.objects["", "configmaps", "app", "obsolete"]
    second = capture(url)
    for turl, target in serve(Store(RESOURCES)):
        assert restore(turl, first, *stamp)["failed"] == {}
        before = set(target.objects)
        out = io.BytesIO()
        cs.main(
            ["reconcile", "--server", turl, "--qps", "0", "--namespace", "app", *PAUSE, *stamp],
            io.BytesIO(second),
            out,
            {"KUBE_TOKEN": TOKEN},
        )
        report = json.loads(out.getvalue())
        assert report["failed"] == {}
        assert report["deleted"] == ["core/configmaps app/obsolete"]
        assert set(target.objects) == before - {("", "configmaps", "app", "obsolete")}


@pytest.mark.parametrize("changed", ["uid", "resourceVersion"])
def test_reconcile_preserves_an_object_changed_after_the_cleanup_scan(
    server: tuple[str, Store], monkeypatch: pytest.MonkeyPatch, changed: str
) -> None:
    url, store = server
    seed(store)
    point = capture(url)
    label = "yoink-backup.org/restore-run"
    stamp = ["--policy-json", json.dumps(doc(stamp={"label": label})), "--run-id", "scan"]
    key = ("", "configmaps", "app", "obsolete")
    store.add("", "configmaps", {"metadata": meta("obsolete", "app", labels={label: "scan"})})
    delete = Handler.do_DELETE

    def change_then_delete(handler: Handler) -> None:
        assert handler.route() == key
        metadata = store.objects[key]["metadata"]
        metadata["labels"].pop(label)
        metadata[changed] = "2" if changed == "resourceVersion" else str(uuid.uuid4())
        delete(handler)

    monkeypatch.setattr(Handler, "do_DELETE", change_then_delete)
    out = io.BytesIO()
    with pytest.raises(SystemExit, match="1 objects were not reconciled"):
        cs.main(["reconcile", "--server", url, "--qps", "0", *PAUSE, *stamp], io.BytesIO(point), out, {"KUBE_TOKEN": TOKEN})
    report = json.loads(out.getvalue())
    assert report["deleted"] == []
    assert report["failed"] == {"core/configmaps app/obsolete": f"409 {changed} precondition failed"}
    assert key in store.objects


def test_reconcile_removes_the_last_deployment_but_preserves_foreign_and_excluded_resources(server: tuple[str, Store]) -> None:
    url, source = server
    seed(source)
    stamp = ["--policy-json", json.dumps(doc(stamp={"label": "yoink-backup.org/restore-run"})), "--run-id", "last"]
    source.add("apps", "deployments", {"metadata": meta("operator-managed", "app")})
    first = capture(url)
    deployment = ("apps", "deployments", "app", "web")
    del source.objects[deployment]
    source.objects["apps", "deployments", "app", "operator-managed"]["metadata"]["labels"] = {cs.EXCLUDE_KEY: "true"}
    second = capture(url, "--exclude", "core/services")
    for turl, target in serve(Store(RESOURCES)):
        assert restore(turl, first, *stamp)["failed"] == {}
        target.add("apps", "deployments", {"metadata": meta("independent", "app")})
        before = set(target.objects)
        assert deployment in before
        out = io.BytesIO()
        cs.main(["reconcile", "--server", turl, "--qps", "0", *PAUSE, *stamp], io.BytesIO(second), out, {"KUBE_TOKEN": TOKEN})
        report = json.loads(out.getvalue())
        assert report["failed"] == {}
        assert report["deleted"] == ["apps/deployments app/web"]
        assert set(target.objects) == before - {deployment}


def test_reconcile_defers_cleanup_if_a_transform_cannot_determine_the_desired_objects(server: tuple[str, Store]) -> None:
    url, store = server
    seed(store)
    point = capture(url)
    label = "yoink-backup.org/restore-run"
    key = ("apps", "deployments", "app", "obsolete")
    store.add("apps", "deployments", {"metadata": meta("obsolete", "app", labels={label: "partial"})})
    broken = fresh_document(transforms=[{"match": {"name": "db"}, "patch": [{"op": "remove", "path": "/data/missing"}]}])
    args = ["--policy-json", json.dumps(broken), "--mode", "fresh", "--run-id", "partial"]
    out = io.BytesIO()
    with pytest.raises(SystemExit, match="objects were not reconciled"):
        cs.main(["reconcile", "--server", url, "--qps", "0", *args], io.BytesIO(point), out, {"KUBE_TOKEN": TOKEN})
    report = json.loads(out.getvalue())
    assert "core/secrets app/db" in report["failed"]
    assert report["deleted"] == []
    assert key in store.objects


def test_reconcile_refuses_unmatched_objects_before_creating_or_deleting_anything(server: tuple[str, Store]) -> None:
    url, source = server
    seed(source)
    point = capture(url)
    args = ["--policy-json", json.dumps(fresh_document()), "--mode", "fresh", "--unmatched", "fail", "--run-id", "strict"]
    for turl, target in serve(Store(RESOURCES)):
        target.add("", "namespaces", {"metadata": meta("other")})
        target.add("", "configmaps", {"metadata": meta("obsolete", "other", labels={"yoink-backup.org/restore-run": "strict"})})
        before = copy.deepcopy(target.objects)
        with pytest.raises(SystemExit, match=r"unmatched objects.*core/configmaps other/settings"):
            cs.main(["reconcile", "--server", turl, "--qps", "0", *args], io.BytesIO(point), io.BytesIO(), {"KUBE_TOKEN": TOKEN})
        assert target.objects == before


def test_verify_and_reconcile_compare_all_configmap_and_secret_data(server: tuple[str, Store], tmp_path: Path) -> None:
    url, source = server
    seed(source)
    bucket = ("example.org", "buckets", "app", "data")
    source.objects[bucket]["data"] = {"user": "captured"}
    point = capture(url)
    stamp = ["--policy-json", json.dumps(doc(stamp={"label": "yoink-backup.org/restore-run"})), "--run-id", "payload"]
    for turl, target in serve(Store(RESOURCES)):
        report = restore(turl, point, *stamp)
        config = target.objects["", "configmaps", "other", "settings"]
        secret = target.objects["", "secrets", "app", "db"]
        target.objects[bucket]["data"]["default"] = "server"
        config["data"]["maintenance-mode"] = "enabled"
        config["binaryData"] = {"extra": "YQ=="}
        secret["data"]["extra"] = "Yg=="
        with pytest.raises(SystemExit) as failure:
            verify(turl, point, report, tmp_path)
        assert "core/configmaps other/settings: data differs" in str(failure.value)
        assert "core/configmaps other/settings: binaryData differs" in str(failure.value)
        assert "core/secrets app/db: data differs" in str(failure.value)
        assert "Yg==" not in str(failure.value)
        out = io.BytesIO()
        cs.main(["reconcile", "--server", turl, "--qps", "0", *PAUSE, *stamp], io.BytesIO(point), out, {"KUBE_TOKEN": TOKEN})
        assert set(json.loads(out.getvalue())["updated"]) == {"core/configmaps other/settings", "core/secrets app/db"}
        assert target.objects[bucket]["data"] == {"user": "captured", "default": "server"}
        config = target.objects["", "configmaps", "other", "settings"]
        assert "maintenance-mode" not in config["data"]
        assert not config.get("binaryData")
        assert "extra" not in target.objects["", "secrets", "app", "db"]["data"]
        config["binaryData"] = {}  # an empty payload may also be omitted by the API server
        verify(turl, point, report, tmp_path)


def test_reconcile_repairs_owner_references_using_target_uids(server: tuple[str, Store], tmp_path: Path) -> None:
    url, source = server
    seed(source)
    dependent = ("", "configmaps", "app", "ns-owned")
    secret = ("", "secrets", "app", "db")
    source.objects[dependent]["metadata"]["ownerReferences"].append(
        {"apiVersion": "v1", "kind": "Secret", "name": "db", "uid": source.objects[secret]["metadata"]["uid"]}
    )
    point = capture(url)
    stamp = ["--policy-json", json.dumps(doc(stamp={"label": "yoink-backup.org/restore-run"})), "--run-id", "owners"]
    for turl, target in serve(Store(RESOURCES)):
        report = restore(turl, point, *stamp)
        assert not report["failed"]
        meta = target.objects[dependent]["metadata"]
        meta.setdefault("annotations", {})["example.org/assigned"] = "retained"
        expected = meta.pop("ownerReferences")
        assert expected[0]["uid"] == target.objects["", "namespaces", "", "app"]["metadata"]["uid"]
        with pytest.raises(SystemExit, match="core/configmaps app/ns-owned: ownerReferences differ"):
            verify(turl, point, report, tmp_path)
        # The package controller reattached its CRD after its revision was restored in a later phase.
        crd = ("apiextensions.k8s.io", "customresourcedefinitions", "", "configs.example.org")
        adopted = copy.deepcopy(source.objects[crd]["metadata"]["ownerReferences"])
        adopted[0]["uid"] = target.objects["example.org", "revisions", "", "pkg-1"]["metadata"]["uid"]
        target.objects[crd]["metadata"]["ownerReferences"] = adopted
        out = io.BytesIO()
        cs.main(["reconcile", "--server", turl, "--qps", "0", *PAUSE, *stamp], io.BytesIO(point), out, {"KUBE_TOKEN": TOKEN})
        assert json.loads(out.getvalue())["updated"] == ["core/configmaps app/ns-owned"]
        assert target.objects[crd]["metadata"]["ownerReferences"] == adopted
        assert target.objects[dependent]["metadata"]["ownerReferences"] == expected
        assert target.objects[dependent]["metadata"]["annotations"]["example.org/assigned"] == "retained"
        references = target.objects[dependent]["metadata"]["ownerReferences"]
        references.reverse()
        references[0]["controller"] = False
        verify(turl, point, report, tmp_path)
        out = io.BytesIO()
        cs.main(["reconcile", "--server", turl, "--qps", "0", *PAUSE, *stamp], io.BytesIO(point), out, {"KUBE_TOKEN": TOKEN})
        assert json.loads(out.getvalue())["updated"] == []


def test_reconcile_resizes_a_claim_without_changing_its_target_volume_binding(server: tuple[str, Store]) -> None:
    url, source = server
    seed(source)
    claim = ("", "persistentvolumeclaims", "app", "storage")
    node = "volume.kubernetes.io/selected-node"
    source.add(
        "",
        "persistentvolumeclaims",
        {
            "metadata": meta("storage", "app", annotations={node: "source-node"}),
            "spec": {"volumeName": "source-volume", "resources": {"requests": {"storage": "1Gi"}}},
        },
    )
    first = capture(url)
    source.objects[claim]["spec"]["resources"]["requests"]["storage"] = "2Gi"
    second = capture(url)
    stamp = ["--policy-json", json.dumps(doc(stamp={"label": "yoink-backup.org/restore-run"})), "--run-id", "claims"]
    for turl, target in serve(Store(RESOURCES)):
        assert not restore(turl, first, *stamp)["failed"]
        live = target.objects[claim]
        assert "volumeName" not in live["spec"]
        assert node not in live["metadata"].get("annotations", {})
        live["spec"]["volumeName"] = "target-volume"
        live["metadata"]["annotations"] = {node: "target-node", "pv.kubernetes.io/bind-completed": "yes"}
        out = io.BytesIO()
        cs.main(["reconcile", "--server", turl, "--qps", "0", *PAUSE, *stamp], io.BytesIO(second), out, {"KUBE_TOKEN": TOKEN})
        assert json.loads(out.getvalue())["updated"] == ["core/persistentvolumeclaims app/storage"]
        updated = target.objects[claim]
        assert updated["spec"]["resources"]["requests"]["storage"] == "2Gi"
        assert updated["spec"].get("volumeName") == "target-volume"
        assert updated["metadata"]["annotations"] == live["metadata"]["annotations"]


@pytest.mark.parametrize("target_finalizers", [["example.org/target-cleanup"], []])
def test_reconcile_preserves_controller_finalizers_when_replacing_content(
    server: tuple[str, Store], target_finalizers: list[str]
) -> None:
    url, source = server
    seed(source)
    key = ("", "configmaps", "other", "settings")
    source.objects[key]["metadata"]["finalizers"] = ["example.org/source-cleanup"]
    point = capture(url)
    stamp = ["--policy-json", json.dumps(doc(stamp={"label": "yoink-backup.org/restore-run"})), "--run-id", "finalizers"]
    for turl, target in serve(Store(RESOURCES)):
        assert not restore(turl, point, *stamp)["failed"]
        obj = target.objects[key]
        if target_finalizers:
            obj["metadata"]["finalizers"] = target_finalizers.copy()
        else:
            del obj["metadata"]["finalizers"]
        obj["data"]["k"] = "outdated"
        out = io.BytesIO()
        cs.main(["reconcile", "--server", turl, "--qps", "0", *PAUSE, *stamp], io.BytesIO(point), out, {"KUBE_TOKEN": TOKEN})
        assert json.loads(out.getvalue())["updated"] == ["core/configmaps other/settings"]
        assert target.objects[key]["data"] == source.objects[key]["data"]
        assert target.objects[key]["metadata"].get("finalizers", []) == target_finalizers


def test_reconcile_preserves_target_metadata_and_applies_the_points_policy(server: tuple[str, Store]) -> None:
    url, source = server
    seed(source)
    key = ("", "configmaps", "other", "settings")
    meta = source.objects[key]["metadata"]
    meta["labels"] = {"environment": "recovered", "source-only": "drop"}
    meta["annotations"] = {"setting": "captured", "legacy": "drop"}
    point = capture(url)
    transform = {
        "match": {"resource": "core/configmaps", "name": "settings"},
        "dropLabels": ["source-only", "excluded"],
        "patch": [{"op": "remove", "path": "/metadata/annotations/legacy"}],
    }
    guarded = {
        "match": transform["match"],
        "patch": [
            {"op": "test", "path": "/metadata/name", "value": "different"},
            {"op": "remove", "path": "/metadata/annotations/controller"},
        ],
    }
    policy = fresh_document(transforms=[transform, guarded])
    args = ["--policy-json", json.dumps(policy), "--mode", "fresh", "--run-id", "metadata"]
    for turl, target in serve(Store(RESOURCES)):
        assert not restore(turl, point, *args)["failed"]
        obj = target.objects[key]
        obj["data"]["k"] = "outdated"
        obj["metadata"]["labels"].update({"watch": "active", "environment": "outdated", "source-only": "old", "excluded": "old"})
        obj["metadata"]["annotations"].update({"controller": "enabled", "setting": "outdated", "legacy": "old"})
        out = io.BytesIO()
        cs.main(["reconcile", "--server", turl, "--qps", "0", *PAUSE, *args], io.BytesIO(point), out, {"KUBE_TOKEN": TOKEN})
        assert json.loads(out.getvalue())["updated"] == ["core/configmaps other/settings"]
        updated = target.objects[key]
        assert updated["data"] == source.objects[key]["data"]
        assert updated["metadata"]["labels"] == {
            "yoink-backup.org/restore-run": "metadata",
            "environment": "recovered",
            "watch": "active",
        }
        assert updated["metadata"]["annotations"] == {"setting": "captured", "controller": "enabled"}


def test_a_restore_that_takes_nothing_says_so_and_writes_its_count(
    server: tuple[str, Store], tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    """A restore whose mode takes none of the point's objects says so loudly, naming each class with its count and what
    the mode restores, and writes the count it restored (--count) for the procedure's restoredCount; its verify says
    it verified nothing instead of a plain count."""
    url, store = server
    seed(store)
    archive = capture(url)
    # a fresh restore takes carried objects only, of which this policy declares none
    empty = tmp_path / "none.json"
    empty.write_text(
        json.dumps(doc(classes=[{"name": "carried", "match": [{"resource": "core/secrets", "name": "nothing-matches"}]}]))
    )
    count = tmp_path / "restored"
    for turl, _ in serve(Store(RESOURCES)):
        report = restore(turl, archive, "--policy", str(empty), "--mode", "fresh", "--unmatched", "skip", "--count", str(count))
        assert report["counts"] == {"created": 0, "existing": 0, "failed": 0}
        assert count.read_text() == "0"
        err = capsys.readouterr().err
        assert "0 objects restored: every object of the point was " in err
        assert "under mode fresh; mode fresh restores only carried objects" in err
        assert "declared " in err
        verify_count = tmp_path / "verified"
        path = tmp_path / "report.json"
        path.write_text(json.dumps(report))
        cs.main(
            [
                "verify",
                "--server",
                turl,
                "--qps",
                "0",
                "--report",
                str(path),
                *PAUSE,
                "--policy",
                str(empty),
                "--mode",
                "fresh",
                "--unmatched",
                "skip",
                "--count",
                str(verify_count),
            ],
            io.BytesIO(archive),
            io.BytesIO(),
            {"KUBE_TOKEN": TOKEN},
        )
        assert verify_count.read_text() == "0"
        assert "verified nothing: the restore restored 0 objects" in capsys.readouterr().err
    # a restore that takes objects writes how many it created or found
    for turl, _ in serve(Store(RESOURCES)):
        report = restore(turl, archive, "--count", str(count))
        assert int(count.read_text()) == report["counts"]["created"] + report["counts"]["existing"] > 0
        assert "0 objects restored" not in capsys.readouterr().err


def test_a_verify_of_a_restore_that_found_its_objects_existing_counts_them(
    server: tuple[str, Store], tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    """A restore into the cluster its point came from finds its objects existing: its verify counts them as restored,
    never as a restore that restored nothing."""
    url, store = server
    seed(store)
    archive = capture(url)
    report = {"created": [], "existing": ["core/secrets app/db"], "failed": {}}
    path, count = tmp_path / "report.json", tmp_path / "verified"
    path.write_text(json.dumps(report))
    cs.main(
        ["verify", "--server", url, "--qps", "0", "--report", str(path), *PAUSE, "--count", str(count)],
        io.BytesIO(archive),
        io.BytesIO(),
        {"KUBE_TOKEN": TOKEN},
    )
    assert count.read_text() == "1"
    assert "verified objects: 1 (0 created, 1 existing)" in capsys.readouterr().err


def test_covered_by_data_set_matches_a_data_sets_subject_and_its_statefulsets_claims() -> None:
    """coveredByDataSet: true matches an object a DataSet of the point names as its subject, and each claim of a
    subject StatefulSet's volumeClaimTemplates (<template>-<StatefulSet>-<ordinal>): the data set restores their data,
    so a policy can class them like any object their controller makes again; a claim of a StatefulSet no DataSet
    covers keeps its own class (exercise: the claims of two StatefulSets a data set covered had no class but by
    name)."""
    data_set = item(
        "backup.yoink-backup.org",
        "datasets",
        "DataSet",
        {
            "metadata": {"name": "repositories", "namespace": "git"},
            "spec": {"subjectRef": {"apiVersion": "apps/v1", "kind": "StatefulSet", "name": "store"}},
        },
    )
    covered = item(
        "apps",
        "statefulsets",
        "StatefulSet",
        {"metadata": {"name": "store", "namespace": "git"}, "spec": {"volumeClaimTemplates": [{"metadata": {"name": "data"}}]}},
    )
    other = item(
        "apps",
        "statefulsets",
        "StatefulSet",
        {"metadata": {"name": "cache", "namespace": "git"}, "spec": {"volumeClaimTemplates": [{"metadata": {"name": "data"}}]}},
    )

    def claim(name: str, namespace: str = "git") -> Any:
        return item("", "persistentvolumeclaims", "PersistentVolumeClaim", {"metadata": {"name": name, "namespace": namespace}})

    claims = {
        "data-store-0": True,
        "data-store-12": True,
        "data-cache-0": False,
        "data-store-x": False,
        "other-store-0": False,
    }
    pvcs = {name: claim(name) for name in claims}
    elsewhere = claim("data-store-0", "other")
    items = [data_set, covered, other, *pvcs.values(), elsewhere]
    cs.mark_covered(items)
    assert [i.covered for i in (covered, other, data_set, elsewhere)] == [True, False, False, False]
    assert {name: pvc.covered for name, pvc in pvcs.items()} == claims
    policy = cs.Policy.load(
        [doc(classes=[{"name": "derived", "match": [{"resource": "core/persistentvolumeclaims", "coveredByDataSet": True}]}])]
    )
    assert policy.classify(pvcs["data-store-0"], {}) == "derived"
    assert policy.classify(pvcs["data-cache-0"], {}) == cs.UNMATCHED
    uncovered = cs.Policy.load([doc(classes=[{"name": "carried", "match": [{"coveredByDataSet": False}]}])])
    assert uncovered.classify(other, {}) == "carried"
    assert uncovered.classify(covered, {}) == cs.UNMATCHED
    with pytest.raises(SystemExit, match="coveredByDataSet"):
        cs.Policy.load([doc(classes=[{"name": "derived", "match": [{"coveredByDataSet": "yes"}]}])])


def test_private_restore_service_is_omitted_from_new_and_historical_points(
    server: tuple[str, Store], tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    url, store = server
    seed(store)
    labels = {cs.RUN_LABEL: "uid", "yoink-backup.org/target": "raft", "app.kubernetes.io/name": "yoink-target"}
    owner = {
        "apiVersion": "backup.yoink-backup.org/v1alpha2",
        "kind": "Restore",
        "name": "restore",
        "uid": "uid",
        "controller": True,
    }
    for name, owners, markers in (
        ("target", [owner], labels),
        ("application", [], labels),
        ("unlabelled", [owner], {}),
        ("wrong-run", [dict(owner, uid="other")], labels),
    ):
        store.add("", "services", {"metadata": meta(name, "app", labels=markers, ownerReferences=owners)})
    prefix = "objects/core/services/app/"
    current = members(capture(url))
    assert prefix + "target.json" not in current
    assert all(prefix + name + ".json" in current for name in ("application", "unlabelled", "wrong-run"))
    with monkeypatch.context() as patch:
        patch.setattr(cs, "regenerated", lambda *_: False)
        historical = capture(url)
    assert prefix + "target.json" in members(historical)
    report = classify(historical, *fresh_policy(tmp_path), "--mode", "fresh", "--unmatched", "fail")
    assert "core/services app/target" not in report["unmatched"]
    assert "core/services app/application" in report["unmatched"]
    for target, restored in serve(Store(RESOURCES)):
        restore(target, historical, *PAUSE)
        assert ("", "services", "app", "target") not in restored.objects
        assert ("", "services", "app", "application") in restored.objects


def test_an_owner_selector_is_a_glob_pattern() -> None:
    """A rule can class every object a controller owns, whichever kind owns it, without listing the kinds."""
    policy = cs.Policy.load(
        [
            doc(
                classes=[
                    {"name": "binding", "match": [{"owner": "example.org/*"}]},
                    {"name": "derived", "match": [{"owner": "*"}]},
                    {"name": "carried", "match": [{"resource": "*"}]},
                ]
            )
        ]
    )

    def owned_by(api_version: str, kind: str) -> Any:
        refs = [{"apiVersion": api_version, "kind": kind, "name": "o", "uid": "u"}]
        return item("", "configmaps", "ConfigMap", {"metadata": {"name": kind, "namespace": "app", "ownerReferences": refs}})

    loose = item("", "configmaps", "ConfigMap", {"metadata": {"name": "loose", "namespace": "app"}})
    assert policy.classify(owned_by("example.org/v1", "Bucket"), {}) == "binding"
    assert policy.classify(owned_by("v1", "Pod"), {}) == "derived"
    assert policy.classify(owned_by("apps/v1", "Deployment"), {}) == "derived"
    assert policy.classify(loose, {}) == "carried"
    # an exact owner matches as before
    exact = cs.Policy.load([doc(classes=[{"name": "derived", "match": [{"owner": "core/Pod"}]}])])
    assert exact.classify(owned_by("v1", "Pod"), {}) == "derived"
    assert exact.classify(owned_by("apps/v1", "Deployment"), {}) == cs.UNMATCHED


def test_verify_expect_classified_names_every_object_no_policy_rule_classes(
    server: tuple[str, Store], tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    """A restore carries the objects no rule classes; a restore test with --expect-classified fails on them and names
    each one, so that a rule for it is written before a real restore needs one."""
    url, store = server
    seed(store)
    archive = capture(url)
    policy = [*fresh_policy(tmp_path), "--mode", "fresh"]
    for turl, _ in serve(Store(RESOURCES)):
        report = restore(turl, archive, *policy)
        assert "core/configmaps other/settings" in report["created"]
        verify(turl, archive, report, tmp_path, *policy)
        capsys.readouterr()
        with pytest.raises(SystemExit, match=r"unmatched objects, which no rule of the policy classes"):
            verify(turl, archive, report, tmp_path, *policy, "--expect-classified")
        named = capsys.readouterr().err.splitlines()
        assert "unmatched: core/configmaps other/settings" in named
        assert "unmatched: core/namespaces other" in named
        every = ["--policy-json", json.dumps(doc(classes=[{"name": "carried", "match": [{"resource": "*"}]}]))]
        verify(turl, archive, report, tmp_path, *policy, *every, "--expect-classified")
