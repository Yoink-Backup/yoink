"""What the switchover actions that read or write a Kubernetes API share (procedures/switchover/README.md): the API server
of a binding of the format kubernetes-api, resources by <group>/<resource>, field paths, durations, waiting with a
deadline, and the files an action leaves for the switchover: its summary (/work/out/summary.json) and the record its
undo reads (/work/record.json). Standard library only; every runtime of procedures/switchover that drives a
Kubernetes API carries a copy of this file beside its own script."""

# the API server is a binding's https URL
# ruff: noqa: S310
# a script of a runtime, not a package
# ruff: noqa: INP001

from __future__ import annotations

import fnmatch
import json
import re
import ssl
import sys
import time
import urllib.error
import urllib.request
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any
from urllib.parse import quote, urlencode

if TYPE_CHECKING:
    from collections.abc import Callable, Iterator

CORE = "core"
TIMEOUT = 60
SUMMARY = Path("/work/out/summary.json")
RECORD = Path("/work/record.json")
UNAUTHORIZED, NOT_FOUND, CONFLICT = 401, 404, 409
# how long a step waits after a 401 for the switchover to renew an expiring token, and how often it looks
RENEWAL_WAIT, RENEWAL_POLL = 180, 1.0


class APIError(Exception):
    def __init__(self, status: int, reason: str) -> None:
        super().__init__(f"{status} {reason}")
        self.status, self.reason = status, reason


@dataclass
class Resource:
    group: str
    version: str
    resource: str
    kind: str
    namespaced: bool
    categories: list[str] = field(default_factory=list)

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


class Token:
    """A binding's bearer token: its file, read again for every request, since the switchover renews the token of a
    binding given as a kubeconfig while a step runs, and writes the key expires beside it then; or a fixed value."""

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
    """A Kubernetes API server, signed in to with a bearer token."""

    def __init__(self, server: str, token: str | Token, ca_file: str | None) -> None:
        self.server, self.token = server.rstrip("/"), token if isinstance(token, Token) else Token(token)
        self.context = ssl.create_default_context(cafile=ca_file) if ca_file else ssl.create_default_context()
        self.resources: list[Resource] | None = None

    @classmethod
    def from_binding(cls, directory: str) -> API:
        """The API server of a binding's directory: the files server, token and optionally ca.crt."""
        d = Path(directory)
        server = (d / "server").read_text(encoding="utf-8").strip()
        ca = d / "ca.crt"
        return cls(server, Token(path=d / "token"), str(ca) if ca.is_file() else None)

    def request(self, method: str, path: str, body: Any = None, content_type: str = "application/json") -> Any:
        data = json.dumps(body).encode() if body is not None else None
        token = self.token.current()
        renewal_deadline: float | None = None
        while True:
            headers = {"Authorization": f"Bearer {token}", "Accept": "application/json"}
            if data is not None:
                headers["Content-Type"] = content_type
            req = urllib.request.Request(self.server + path, data=data, headers=headers, method=method)
            try:
                with urllib.request.urlopen(req, timeout=TIMEOUT, context=self.context) as answer:
                    return json.loads(answer.read() or b"{}")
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

    def find(self, path: str) -> dict[str, Any] | None:
        """The object at path, None when it does not exist."""
        try:
            obj: dict[str, Any] = self.get(path)
        except APIError as e:
            if e.status == NOT_FOUND:
                return None
            raise
        return obj

    def list_objects(self, res: Resource, namespace: str = "", selector: str = "") -> list[dict[str, Any]]:
        """Every object of a resource, in one namespace or all, paginated, matching a label selector."""
        items: list[dict[str, Any]] = []
        token = ""
        while True:
            query = {"limit": "500"} | ({"continue": token} if token else {}) | ({"labelSelector": selector} if selector else {})
            page = self.get(res.path(namespace) + "?" + urlencode(query))
            for item in page.get("items") or []:
                item.setdefault("apiVersion", res.api_version)
                item.setdefault("kind", res.kind)
                items.append(item)
            token = (page.get("metadata") or {}).get("continue") or ""
            if not token:
                return items

    def discover(self) -> list[Resource]:
        """The resources the API server serves, in each group's preferred version."""
        if self.resources is not None:
            return self.resources
        versions = [("", "v1")]
        versions += [(g["name"], g["preferredVersion"]["version"]) for g in self.get("/apis").get("groups") or []]
        found: list[Resource] = []
        for group, version in versions:
            path = f"/apis/{group}/{version}" if group else "/api/v1"
            try:
                listing = self.get(path)
            except APIError:
                continue  # an aggregated API whose server is down serves nothing
            for r in listing.get("resources") or []:
                if "/" in r["name"]:
                    continue
                found.append(Resource(group, version, r["name"], r["kind"], r["namespaced"], list(r.get("categories") or [])))
        self.resources = found
        return found

    def resource(self, spec: str) -> Resource:
        """A resource by <group>/<resource> (core/<resource> for the core group), by <group>/<Kind>, or by a bare
        resource or kind of the core group."""
        group, _, name = spec.rpartition("/")
        group = "" if group in {"", CORE} else group
        for r in self.discover():
            if r.group == group and name in {r.resource, r.kind}:
                return r
        raise SystemExit(f"the API server serves no resource {spec}")

    def resource_of(self, api_version: str, kind: str) -> Resource:
        """The resource of an object's apiVersion and kind, in that version."""
        group, _, version = api_version.rpartition("/")
        for r in self.discover():
            if r.group == group and r.kind == kind:
                return Resource(group, version, r.resource, kind, r.namespaced, r.categories)
        raise SystemExit(f"the API server serves no kind {kind} of {api_version}")


def object_name(obj: dict[str, Any]) -> str:
    """<group>/<Kind> <namespace>/<name>, the name an action's summary gives an object."""
    group = obj.get("apiVersion", "").rpartition("/")[0] or CORE
    meta = obj.get("metadata") or {}
    ns = meta.get("namespace")
    return f"{group}/{obj.get('kind', '')} " + (f"{ns}/" if ns else "") + str(meta.get("name", ""))


class Protection:
    """What a diff gate protects from being pruned, deleted or recreated: kinds by <group>/<Kind> glob (core/<Kind> for
    the core group), the kinds of resources in protected categories (the binding class), and live objects that carry
    the restore's stamp label."""

    def __init__(self, api: API, stamp: str, kinds: list[str], categories: list[str]) -> None:
        self.api, self.stamp, self.kinds, self.categories = api, stamp, kinds, set(categories)
        self.by_kind = {(r.group, r.kind): r for r in api.discover()}

    def live(self, group: str, kind: str, namespace: str, name: str) -> dict[str, Any] | None:
        """The live object, None when it is gone or its kind is not served."""
        res = self.by_kind.get((group, kind))
        return self.api.find(res.path(namespace, name)) if res else None

    def why(self, group: str, kind: str, live: dict[str, Any] | None) -> str | None:
        """Why an object is protected, None when it is not."""
        spec = f"{group or CORE}/{kind}"
        if any(fnmatch.fnmatchcase(spec, k) for k in self.kinds):
            return f"kind {spec}"
        res = self.by_kind.get((group, kind))
        if res and self.categories & set(res.categories):
            return "category " + ",".join(sorted(self.categories & set(res.categories)))
        if live and self.stamp in ((live.get("metadata") or {}).get("labels") or {}):
            return f"stamped {self.stamp}"
        return None


# ---- field paths ----

_STEP = re.compile(r"\[([^\]]*)\]|([^.\[\]]+)")


def split_path(path: str) -> list[str]:
    """A field path's keys: dots separate them, and a key that holds dots goes in brackets, as in
    metadata.annotations[example.org/name]; an index of a list is a number."""
    return [m.group(1) if m.group(1) is not None else m.group(2) for m in _STEP.finditer(path)]


def lookup(obj: Any, path: str) -> tuple[bool, Any]:
    """Whether the field exists, and its value."""
    for key in split_path(path):
        if isinstance(obj, dict) and key in obj:
            obj = obj[key]
        elif isinstance(obj, list) and key.isdigit() and int(key) < len(obj):
            obj = obj[int(key)]
        else:
            return False, None
    return True, obj


def as_text(value: Any) -> str:
    """A field's value as a parameter compares it: a string as it is, anything else as JSON."""
    return value if isinstance(value, str) else json.dumps(value, sort_keys=True)


def condition(obj: dict[str, Any], kind: str) -> dict[str, Any] | None:
    """The condition of a type in status.conditions."""
    for c in (obj.get("status") or {}).get("conditions") or []:
        if isinstance(c, dict) and c.get("type") == kind:
            return c
    return None


# ---- durations and waiting ----

_DURATION = re.compile(r"(\d+(?:\.\d+)?)(ms|s|m|h)")
_UNITS = {"ms": 0.001, "s": 1.0, "m": 60.0, "h": 3600.0}


def duration(text: str) -> float:
    """Seconds of a duration as Kubernetes and Go write it: 90s, 15m, 1h30m, 0s."""
    if text in {"0", ""}:
        return 0.0
    parts = _DURATION.findall(text)
    if not parts or "".join(n + u for n, u in parts) != text:
        raise SystemExit(f"not a duration: {text!r} (write it as 30s, 15m or 1h30m)")
    return sum(float(n) * _UNITS[u] for n, u in parts)


def wait[T](timeout: float, attempt: Callable[[], tuple[bool, T]], interval: float = 2.0) -> tuple[bool, T]:
    """Runs attempt until it reports done or the timeout passes, at least once; returns whether it was done and its
    last result. An API that does not answer counts as not done until the deadline."""
    deadline = time.monotonic() + timeout
    while True:
        try:
            done, result = attempt()
        except (APIError, OSError) as e:  # an API server that restarts: urllib's URLError and timeouts are OSErrors
            if time.monotonic() >= deadline:
                raise SystemExit(f"the API did not answer: {e}") from None
            time.sleep(min(interval, max(deadline - time.monotonic(), 0.0)))
            continue
        if done or time.monotonic() >= deadline:
            return done, result
        time.sleep(min(interval, max(deadline - time.monotonic(), 0.0)))


# ---- the files an action leaves ----


def write_json(path: Path, value: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(value, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def write_record(value: Any) -> None:
    """The record of what a run is about to change, for its undo."""
    write_json(RECORD, value)


def recorded() -> dict[str, Any] | None:
    """The record an earlier run left, None when there is none."""
    if not RECORD.is_file():
        return None
    record: dict[str, Any] = json.loads(RECORD.read_text(encoding="utf-8"))
    return record


def read_record() -> dict[str, Any]:
    """The record a run left for its undo."""
    record = recorded()
    if record is None:
        raise SystemExit(f"no record at {RECORD}: the run did not get as far as changing anything")
    return record


def record_entry(earlier: dict[str, Any] | None, now: Any, write: Any, holds: Callable[[Any, Any], bool]) -> dict[str, Any]:
    """What a run records of a target it is about to write: its state before ("before") and every write the runs
    recorded since ("writes"). An earlier run's entry (earlier) stays, with this write added, while the target holds
    any of its writes (holds(now, write)): a repeated run never records as the state before its own earlier change,
    nor one a run that failed partway left, and the undo puts back the state before the first run. Otherwise (after an
    undo, or a change by someone else) the target's state now is its before."""
    writes = list((earlier or {}).get("writes") or [])
    if earlier is not None and any(holds(now, w) for w in writes):
        return {"before": earlier["before"], "writes": writes if write in writes else [*writes, write]}
    return {"before": now, "writes": [write]}


def finish(summary: dict[str, Any], *, ok: bool) -> int:
    """Writes the summary, prints it and returns the exit code: 0 when ok. A failed action also prints it on one line of
    standard error, which the switchover passes on to its own, so that the run's log says why without the step's."""
    summary["ok"] = ok
    write_json(SUMMARY, summary)
    json.dump(summary, sys.stdout, indent=2, sort_keys=True)
    sys.stdout.write("\n")
    if not ok:
        sys.stderr.write(json.dumps(summary, sort_keys=True) + "\n")
    return 0 if ok else 1


def manifests(text: str) -> Iterator[dict[str, Any]]:
    """The objects of a manifest in JSON: one object, an array of objects or a List."""
    try:
        doc = json.loads(text)
    except ValueError as e:
        raise SystemExit(f"the manifest is not JSON (write YAML as JSON): {e}") from None
    docs = doc if isinstance(doc, list) else [doc]
    for d in docs:
        if not isinstance(d, dict):
            raise SystemExit("every object of the manifest is a JSON object")
        if d.get("kind", "").endswith("List") and isinstance(d.get("items"), list):
            yield from manifests(json.dumps(d["items"]))
        elif d:
            yield d
