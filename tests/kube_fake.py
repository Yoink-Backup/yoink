"""A small in-memory Kubernetes API server for the tests of the switchover actions' scripts (procedures/switchover): discovery
of the resources it is given, get, list with an equality label selector, create, replace, merge and apply patches
(dryRun=All changes nothing) and delete, signed in to with a bearer token. A test reaches it through a binding
directory of the format kubernetes-api that binding() writes."""

# The stand-in API server answers each request with one return statement per route.
# ruff: noqa: PLR0911, C901, PLR0912

from __future__ import annotations

import copy
import importlib.util
import json
import sys
import threading
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import TYPE_CHECKING, Any
from urllib.parse import parse_qs, unquote, urlparse

if TYPE_CHECKING:
    from collections.abc import Iterator
    from types import ModuleType

TOKEN = "test-token"
ROOT = Path(__file__).resolve().parents[1]

# each resource's group, version, plural, kind, whether it is namespaced, and its categories
Resource = tuple[str, str, str, str, bool, list[str]]
CORE_RESOURCES: list[Resource] = [
    ("", "v1", "namespaces", "Namespace", False, []),
    ("", "v1", "configmaps", "ConfigMap", True, []),
    ("", "v1", "secrets", "Secret", True, []),
    ("", "v1", "events", "Event", True, []),
    ("", "v1", "persistentvolumes", "PersistentVolume", False, []),
    ("apps", "v1", "deployments", "Deployment", True, ["all"]),
    ("apps", "v1", "statefulsets", "StatefulSet", True, ["all"]),
    ("apps", "v1", "daemonsets", "DaemonSet", True, ["all"]),
]


def load_script(relative: str, name: str) -> ModuleType:
    """A script of procedures/switchover as a module, with its directory first on the path, as python3 runs it, and the
    shared kube.py, of which each runtime carries a copy beside its script."""
    path = ROOT / relative
    sys.path[:0] = [str(path.parent), str(ROOT / "procedures/switchover/kubernetes")]
    spec = importlib.util.spec_from_file_location(name, path)
    assert spec is not None
    assert spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


def merge(a: Any, b: Any) -> Any:
    if not isinstance(a, dict) or not isinstance(b, dict):
        return copy.deepcopy(b)
    out = dict(a)
    for k, v in b.items():
        if v is None:
            out.pop(k, None)
        else:
            out[k] = merge(out.get(k), v)
    return out


class Store:
    def __init__(self, resources: list[Resource]) -> None:
        self.resources = {(g, r): (g, v, r, k, n, c) for g, v, r, k, n, c in resources}
        self.objects: dict[tuple[str, str, str, str], dict[str, Any]] = {}
        self.calls: list[str] = []
        self.version = 1
        # fields another manager owns: an apply without force that sets one is a conflict
        self.owned: set[tuple[str, str, str, str, str]] = set()

    def add(self, obj: dict[str, Any]) -> dict[str, Any]:
        group, _, version = obj["apiVersion"].rpartition("/")
        for (g, r), (_, v, _, k, _, _) in self.resources.items():
            if g == group and k == obj["kind"] and v == version:
                obj = copy.deepcopy(obj)
                meta = obj.setdefault("metadata", {})
                meta.setdefault("uid", str(uuid.uuid4()))
                self.version += 1
                meta["resourceVersion"] = str(self.version)
                self.objects[g, r, meta.get("namespace", ""), meta["name"]] = obj
                return obj
        raise KeyError(obj["kind"])

    def get(self, group: str, resource: str, namespace: str, name: str) -> dict[str, Any] | None:
        return self.objects.get((group, resource, namespace, name))


def selected(obj: dict[str, Any], selector: str) -> bool:
    labels = (obj.get("metadata") or {}).get("labels") or {}
    for term in filter(None, selector.split(",")):
        key, _, value = term.partition("=")
        if labels.get(key) != value:
            return False
    return True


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

    def body(self) -> Any:
        return json.loads(self.rfile.read(int(self.headers.get("Content-Length", "0"))) or b"null")

    def route(self) -> tuple[str, str, str, str, dict[str, list[str]]] | None:
        url = urlparse(self.path)
        parts = [unquote(p) for p in url.path.strip("/").split("/")]
        if parts[0] == "api":
            group, rest = "", parts[2:]
        elif parts[0] == "apis" and len(parts) >= 3:
            group, rest = parts[1], parts[3:]
        else:
            return None
        namespace = ""
        if len(rest) >= 3 and rest[0] == "namespaces":
            namespace, rest = rest[1], rest[2:]
        if not rest or (group, rest[0]) not in self.store.resources:
            return None
        return group, rest[0], namespace, rest[1] if len(rest) > 1 else "", parse_qs(url.query)

    def handle_one(self) -> None:
        self.store.calls.append(f"{self.command} {self.path}")
        if self.headers.get("Authorization") != f"Bearer {TOKEN}":
            return self.status(401, "Unauthorized")
        path = urlparse(self.path).path
        if self.command == "GET" and path == "/apis":
            groups = sorted({(g, v) for g, v, *_ in self.store.resources.values() if g})
            return self.answer(200, {"groups": [{"name": g, "preferredVersion": {"version": v}} for g, v in groups]})
        if self.command == "GET" and (path == "/api/v1" or (path.count("/") == 3 and path.startswith("/apis/"))):
            group = "" if path == "/api/v1" else path.split("/")[2]
            listing = [
                {"name": r, "kind": k, "namespaced": n, "categories": c}
                for g, _, r, k, n, c in self.store.resources.values()
                if g == group
            ]
            return self.answer(200, {"resources": listing})
        route = self.route()
        if route is None:
            return self.status(404, f"no route {path}")
        group, resource, namespace, name, query = route
        key = (group, resource, namespace, name)
        live = self.store.objects.get(key)
        if self.command == "GET" and name:
            return self.answer(200, live) if live else self.status(404, f"{resource} {name} not found")
        if self.command == "GET":
            selector = query.get("labelSelector", [""])[0]
            items = [
                o
                for (g, r, ns, _), o in sorted(self.store.objects.items())
                if (g, r) == (group, resource) and (not namespace or ns == namespace) and selected(o, selector)
            ]
            return self.answer(200, {"items": items, "metadata": {}})
        if self.command == "DELETE":
            if not live:
                return self.status(404, f"{resource} {name} not found")
            del self.store.objects[key]
            return self.answer(200, {"kind": "Status", "status": "Success"})
        body = self.body()
        dry = query.get("dryRun") == ["All"]
        if self.command == "POST":
            name = body["metadata"]["name"]
            if (group, resource, namespace, name) in self.store.objects:
                return self.status(409, f"{resource} {name} already exists")
            return self.answer(201, body if dry else self.store.add(body))
        if self.command == "PUT":
            if not live:
                return self.status(404, f"{resource} {name} not found")
            if body["metadata"].get("resourceVersion") != live["metadata"]["resourceVersion"]:
                return self.status(409, "the object has been modified")
            body["metadata"]["uid"] = live["metadata"]["uid"]
            return self.answer(200, body if dry else self.store.add(body))
        if self.command == "PATCH":
            apply = self.headers.get("Content-Type") == "application/apply-patch+yaml"
            if apply and query.get("force") != ["true"]:
                for owned in self.store.owned:
                    if owned[:4] == key and owned[4] in json.dumps(body):
                        return self.status(409, f"Apply failed with 1 conflict: conflict with another manager: {owned[4]}")
            if not live and not apply:
                return self.status(404, f"{resource} {name} not found")
            version = (body.get("metadata") or {}).get("resourceVersion")
            if live and version is not None and version != live["metadata"]["resourceVersion"]:
                return self.status(409, "the object has been modified")
            result = merge(live or {}, body)
            return self.answer(200, result if dry else self.store.add(result))
        return self.status(405, "method not allowed")

    do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = handle_one  # noqa: N815


class FakeAPI:
    """The server, its store, and a binding directory to reach it."""

    def __init__(self, resources: list[Resource], directory: Path) -> None:
        self.store = Store(resources)
        handler = type("BoundHandler", (Handler,), {"store": self.store})
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), handler)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.binding = directory
        directory.mkdir(parents=True, exist_ok=True)
        (directory / "server").write_text(f"http://127.0.0.1:{self.server.server_address[1]}\n")
        (directory / "token").write_text(TOKEN)

    def close(self) -> None:
        self.server.shutdown()


def serve(resources: list[Resource], directory: Path) -> Iterator[FakeAPI]:
    """A fixture's body: the server for the test's duration."""
    api = FakeAPI(resources, directory)
    try:
        yield api
    finally:
        api.close()
