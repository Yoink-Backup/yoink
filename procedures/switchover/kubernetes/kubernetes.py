"""The switchover actions of procedures/switchover/kubernetes (its recipe), which read and write a cluster through its
Kubernetes API, signed in to with a binding of the format kubernetes-api (--credentials <directory>).

  wait-rollouts --credentials <dir> --timeout <duration> [<namespace>...]
      waits until every Deployment, StatefulSet and DaemonSet of the namespaces (all, when none is named) is rolled out:
      its controller observed its generation, every replica runs the current revision and is available
  wait-condition --credentials <dir> --resource <group>/<resource> [--namespace <ns>] [--name <name>] [--selector <s>]
                 [--condition <type>=<status>] [--field <path>=<value>] [--observed-generation <path>] --timeout <duration>
      waits until each named or selected object (at least one) has the condition, current for its generation, and the
      field value
  apply-manifest run|check|undo --credentials <dir> [--manifest <JSON>] [--namespace <ns>] [--field-manager <name>]
                 [--force true|false]                  [--refuse-managed <key>...]
      run applies the manifest's objects (server-side apply; a field another manager owns is a conflict that changes
      nothing, unless --force true takes it) and records,
      before it changes anything, which objects existed and what they held; it refuses an object that a configuration
      manager tracks (an annotation or label --refuse-managed names), since that manager would revert it. check exits 0
      when every object holds the manifest's fields; undo deletes what run created and puts back what it changed.
  smoke-http --url <url> [--status <code>...] [--contains <text>] [--method <m>] [--header '<name>: <value>'...]
             [--resolve <host>:<port>:<address>...] [--successes <n>] --timeout <duration>
      requests the URL until it answered as expected n times in a row; --resolve sends the request for the URL's host to
      another address, to test a target before a name moves to it

Each writes its summary to /work/out/summary.json and exits 1 when what it waits for did not happen in time."""

# a script of a runtime, not a package; a workload's state has one return per reason
# ruff: noqa: INP001, C901, PLR0911, PLR0912

from __future__ import annotations

import argparse
import http.client
import socket
import ssl
import sys
from typing import Any
from urllib.parse import urlsplit

from kube import (
    API,
    CONFLICT,
    NOT_FOUND,
    APIError,
    as_text,
    condition,
    duration,
    finish,
    lookup,
    manifests,
    object_name,
    read_record,
    record_entry,
    recorded,
    wait,
    write_record,
)

WORKLOADS = ("apps/deployments", "apps/statefulsets", "apps/daemonsets")
# what configuration managers mark the objects they track with: Argo CD, Flux and Helm
MANAGED_KEYS = (
    "argocd.argoproj.io/tracking-id",
    "argocd.argoproj.io/instance",
    "kustomize.toolkit.fluxcd.io/name",
    "helm.toolkit.fluxcd.io/name",
    "meta.helm.sh/release-name",
)
SERVER_SET = ("managedFields", "resourceVersion", "uid", "creationTimestamp", "generation", "selfLink")


# ---- wait-rollouts ----


def pending(obj: dict[str, Any]) -> str | None:
    """Why a workload is not rolled out yet, None when it is; kubectl rollout status decides alike."""
    spec, status = obj.get("spec") or {}, obj.get("status") or {}
    generation = (obj.get("metadata") or {}).get("generation", 0)
    if status.get("observedGeneration", 0) < generation:
        return f"its controller has not observed generation {generation} yet"
    kind = obj.get("kind")
    if kind == "DaemonSet":
        desired = status.get("desiredNumberScheduled", 0)
        if status.get("updatedNumberScheduled", 0) < desired:
            return f"{status.get('updatedNumberScheduled', 0)} of {desired} pods updated"
        if status.get("numberAvailable", 0) < desired:
            return f"{status.get('numberAvailable', 0)} of {desired} pods available"
        return None
    replicas = spec.get("replicas", 1)
    updated, ready = status.get("updatedReplicas", 0), status.get("readyReplicas", 0)
    if kind == "Deployment":
        progressing = condition(obj, "Progressing")
        if progressing and progressing.get("reason") == "ProgressDeadlineExceeded":
            return "its progress deadline was exceeded"
        if updated < replicas:
            return f"{updated} of {replicas} replicas updated"
        if status.get("replicas", 0) > updated:
            return f"{status.get('replicas', 0) - updated} old replicas are still terminating"
        if status.get("availableReplicas", 0) < updated:
            return f"{status.get('availableReplicas', 0)} of {updated} updated replicas available"
        return None
    # a StatefulSet
    strategy = spec.get("updateStrategy") or {}
    if ready < replicas:
        return f"{ready} of {replicas} replicas ready"
    if strategy.get("type", "RollingUpdate") == "OnDelete":
        return None
    partition = (strategy.get("rollingUpdate") or {}).get("partition", 0)
    if partition:
        return None if updated >= replicas - partition else f"{updated} of {replicas - partition} replicas updated"
    if status.get("updateRevision") != status.get("currentRevision"):
        return f"{updated} of {replicas} replicas run revision {status.get('updateRevision')}"
    return None


def wait_rollouts(api: API, namespaces: list[str], timeout: float) -> int:
    resources = [api.resource(r) for r in WORKLOADS]

    def attempt() -> tuple[bool, dict[str, str]]:
        states: dict[str, str] = {}
        for res in resources:
            for ns in namespaces or [""]:
                for obj in api.list_objects(res, ns):
                    states[object_name(obj)] = pending(obj) or "rolled out"
        return all(s == "rolled out" for s in states.values()), states

    done, states = wait(timeout, attempt)
    return finish({"action": "wait-rollouts", "namespaces": namespaces, "workloads": states}, ok=done)


# ---- wait-condition ----


def split_pair(text: str, what: str) -> tuple[str, str]:
    key, sep, value = text.partition("=")
    if not sep or not key:
        raise SystemExit(f"--{what} takes <key>=<value>, not {text!r}")
    return key, value


def unmet(obj: dict[str, Any], cond: str, fld: str, observed_generation: str = "") -> str | None:
    """Why an object does not meet the wanted condition and field, None when it does."""
    if cond:
        kind, want = split_pair(cond, "condition")
        c = condition(obj, kind)
        if c is None:
            return f"no condition {kind}"
        generation = (obj.get("metadata") or {}).get("generation")
        if generation and c.get("observedGeneration", generation) < generation:
            return f"condition {kind} is for generation {c['observedGeneration']}, not {generation}"
        if c.get("status") != want:
            return f"condition {kind} is {c.get('status')}: {c.get('reason', '')} {c.get('message', '')}".rstrip()
    if observed_generation:
        generation = (obj.get("metadata") or {}).get("generation")
        found, value = lookup(obj, observed_generation)
        if type(generation) is not int:
            return "no integer metadata.generation"
        if not found or type(value) is not int or value != generation:
            return f"{observed_generation} is {value}, waiting for generation {generation}"
    if fld:
        path, want = split_pair(fld, "field")
        found, value = lookup(obj, path)
        if not found:
            return f"no field {path}"
        if as_text(value) != want:
            return f"{path} is {as_text(value)}"
    return None


def wait_condition(api: API, args: argparse.Namespace) -> int:
    res = api.resource(args.resource)
    if not args.condition and not args.field and not args.observed_generation:
        raise SystemExit("name a --condition, --field or --observed-generation")

    def attempt() -> tuple[bool, dict[str, str]]:
        if args.name:
            obj = api.find(res.path(args.namespace, args.name))
            objects = [obj | {"apiVersion": res.api_version, "kind": res.kind}] if obj else []
        else:
            objects = api.list_objects(res, args.namespace, args.selector)
        states = {object_name(o): unmet(o, args.condition, args.field, args.observed_generation) or "met" for o in objects}
        return bool(states) and all(s == "met" for s in states.values()), states

    done, states = wait(duration(args.timeout), attempt)
    summary = {"action": "wait-condition", "resource": res.key, "condition": args.condition, "field": args.field}
    if args.observed_generation:
        summary["observedGeneration"] = args.observed_generation
    return finish(summary | {"objects": states or {"(none)": "no object matches yet"}}, ok=done)


# ---- apply-manifest ----


def cleaned(obj: dict[str, Any]) -> dict[str, Any]:
    """An object as it can be written back: without status and what the API server sets."""
    out = {k: v for k, v in obj.items() if k != "status"}
    out["metadata"] = {k: v for k, v in (obj.get("metadata") or {}).items() if k not in SERVER_SET}
    return out


def contains(live: Any, want: Any) -> bool:
    """Whether the live value holds every field of the wanted one, lists element by element."""
    if isinstance(want, dict):
        return isinstance(live, dict) and all(k in live and contains(live[k], v) for k, v in want.items())
    if isinstance(want, list):
        return isinstance(live, list) and len(live) == len(want) and all(contains(a, b) for a, b in zip(live, want, strict=True))
    return bool(live == want)


def targets(api: API, args: argparse.Namespace) -> list[tuple[Any, dict[str, Any], str]]:
    """Each manifest object with its resource and path, in the namespace --namespace names where it names none."""
    out = []
    for obj in manifests(args.manifest):
        res = api.resource_of(obj.get("apiVersion", ""), obj.get("kind", ""))
        meta = obj.setdefault("metadata", {})
        if res.namespaced:
            meta.setdefault("namespace", args.namespace or "default")
        else:
            meta.pop("namespace", None)
        out.append((res, obj, res.path(meta.get("namespace", ""), meta["name"])))
    return out


def managed_by(obj: dict[str, Any], keys: list[str]) -> list[str]:
    meta = obj.get("metadata") or {}
    marks = (meta.get("annotations") or {}) | (meta.get("labels") or {})
    return [k for k in keys if k in marks]


def apply_run(api: API, args: argparse.Namespace) -> int:
    found = [(res, obj, path, api.find(path)) for res, obj, path in targets(api, args)]
    refused = {object_name(obj): managed_by(live, args.refuse_managed) for _, obj, _, live in found if live}
    refused = {name: keys for name, keys in refused.items() if keys}
    if refused:
        summary = {"action": "apply-manifest", "refused": refused, "reason": "a configuration manager tracks these objects"}
        return finish(summary, ok=False)
    # the record comes first, so that an undo after an interruption knows what existed; a repeated run (its manifest
    # changed) finds the objects an earlier run wrote, whose entries stay, as do those of objects it no longer applies
    earlier = {e["path"]: e for e in (recorded() or {}).get("objects", [])}
    paths = {path for _, _, path, _ in found}

    def entry(obj: dict[str, Any], path: str, live: dict[str, Any] | None) -> dict[str, Any]:
        kept = record_entry(
            earlier.get(path),
            cleaned(live) if live else None,
            obj,
            lambda _, applied: live is not None and contains(live, applied),
        )
        return {"apiVersion": obj["apiVersion"], "kind": obj["kind"], "path": path} | kept

    record = {
        "fieldManager": args.field_manager,
        "objects": [e for p, e in earlier.items() if p not in paths] + [entry(obj, path, live) for _, obj, path, live in found],
    }
    query = f"fieldManager={args.field_manager}" + ("&force=true" if args.force == "true" else "")
    # a dry run of every object first, so that a conflict with another manager's fields changes nothing
    conflicts: dict[str, str] = {}
    for _, obj, path, _ in found:
        try:
            api.request("PATCH", f"{path}?{query}&dryRun=All", obj, "application/apply-patch+yaml")
        except APIError as e:
            if e.status != CONFLICT:
                raise
            conflicts[object_name(obj)] = e.reason
    if conflicts:
        summary = {
            "action": "apply-manifest",
            "conflicts": conflicts,
            "reason": "other managers own these fields (force takes them)",
        }
        return finish(summary, ok=False)
    write_record(record)
    applied: dict[str, str] = {}
    for _, obj, path, live in found:
        api.request("PATCH", f"{path}?{query}", obj, "application/apply-patch+yaml")
        applied[object_name(obj)] = "updated" if live else "created"
    return finish({"action": "apply-manifest", "applied": applied}, ok=True)


def apply_check(api: API, args: argparse.Namespace) -> int:
    states = {}
    for _, obj, path in targets(api, args):
        live = api.find(path)
        states[object_name(obj)] = "missing" if live is None else "applied" if contains(live, obj) else "differs"
    return finish({"action": "apply-manifest", "check": states}, ok=all(s == "applied" for s in states.values()))


def apply_undo(api: API) -> int:
    undone: dict[str, str] = {}
    for entry in reversed(read_record()["objects"]):
        path, before = entry["path"], entry["before"]
        if before is None:
            try:
                api.request("DELETE", path)
                undone[path] = "deleted"
            except APIError as e:
                if e.status != NOT_FOUND:
                    raise
                undone[path] = "already gone"
            continue
        for _ in range(5):  # a controller may update the object between the read and the write
            live = api.find(path)
            if live is None:
                api.request("POST", path.rsplit("/", 1)[0], before)
                undone[path] = "created again"
                break
            body = before | {"metadata": before["metadata"] | {"resourceVersion": live["metadata"]["resourceVersion"]}}
            try:
                api.request("PUT", path, body)
            except APIError as e:
                if e.status != CONFLICT:
                    raise
                continue
            undone[path] = "put back"
            break
        else:
            raise SystemExit(f"{path} kept changing; it was not put back")
    return finish({"action": "apply-manifest", "undone": undone}, ok=True)


# ---- smoke-http ----


class PinnedHTTPSConnection(http.client.HTTPSConnection):
    """An HTTPS connection to another address than the host's, which checks the certificate for the host."""

    def __init__(self, host: str, address: str, port: int, context: ssl.SSLContext, timeout: float) -> None:
        super().__init__(host, port, context=context, timeout=timeout)
        self.address, self.tls = address, context

    def connect(self) -> None:
        sock = socket.create_connection((self.address, self.port or 443), self.timeout)
        self.sock = self.tls.wrap_socket(sock, server_hostname=self.host)


def probe(args: argparse.Namespace) -> tuple[bool, str]:
    url = urlsplit(args.url)
    host, port = url.hostname or "", url.port or (443 if url.scheme == "https" else 80)
    address = host
    for spec in args.resolve:
        h, p, a = spec.split(":", 2)
        if h == host and int(p) == port:
            address = a.strip("[]")
    where = f"{address}:{port}"
    if address == host:
        # the name's addresses, so that an answer that does not come names where it was asked for
        try:
            found = sorted({str(info[4][0]) for info in socket.getaddrinfo(host, port, type=socket.SOCK_STREAM)})
        except socket.gaierror as e:
            return False, f"{host} does not resolve: {e.strerror or e}"
        if found != [host]:
            where += f" ({', '.join(found)})"
    target = (url.path or "/") + (f"?{url.query}" if url.query else "")
    conn: http.client.HTTPConnection
    if url.scheme == "https":
        conn = PinnedHTTPSConnection(host, address, port, ssl.create_default_context(), 10)
    else:
        conn = http.client.HTTPConnection(address, port, timeout=10)
    headers = {"Host": url.netloc, "User-Agent": "yoink-switchover"}
    for h in args.header:
        name, _, value = h.partition(":")
        headers[name.strip()] = value.strip()
    try:
        conn.request(args.method, target, headers=headers)
        answer = conn.getresponse()
        body = answer.read(1 << 20).decode("utf-8", "replace")
    except (OSError, http.client.HTTPException) as e:
        return False, f"no answer from {where}: {e}"
    finally:
        conn.close()
    if str(answer.status) not in (args.status or ["200"]):
        return False, f"status {answer.status}"
    if args.contains and args.contains not in body:
        return False, f"status {answer.status}, but the body lacks {args.contains!r}"
    return True, f"status {answer.status}"


def smoke_http(args: argparse.Namespace) -> int:
    log: list[str] = []
    streak = 0

    def attempt() -> tuple[bool, int]:
        nonlocal streak
        ok, what = probe(args)
        streak = streak + 1 if ok else 0
        log.append(what)
        return streak >= args.successes, streak

    done, _ = wait(duration(args.timeout), attempt, interval=args.interval)
    summary = {"action": "smoke-http", "url": args.url, "attempts": len(log), "last": log[-1], "successesInARow": streak}
    return finish(summary, ok=done)


# ---- command line ----


def command_line() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="kubernetes.py", description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    commands = parser.add_subparsers(dest="command", required=True)
    rollouts = commands.add_parser("wait-rollouts")
    rollouts.add_argument("--credentials", required=True)
    rollouts.add_argument("--timeout", default="15m")
    rollouts.add_argument("namespaces", nargs="*")
    cond = commands.add_parser("wait-condition")
    cond.add_argument("--credentials", required=True)
    cond.add_argument("--resource", required=True)
    cond.add_argument("--namespace", default="")
    cond.add_argument("--name", default="")
    cond.add_argument("--selector", default="")
    cond.add_argument("--condition", default="")
    cond.add_argument("--field", default="")
    cond.add_argument("--observed-generation", default="")
    cond.add_argument("--timeout", default="5m")
    apply = commands.add_parser("apply-manifest")
    apply.add_argument("mode", choices=("run", "check", "undo"))
    apply.add_argument("--credentials", required=True)
    apply.add_argument("--manifest", default="")
    apply.add_argument("--namespace", default="")
    apply.add_argument("--field-manager", default="yoink-switchover")
    apply.add_argument("--force", choices=("true", "false"), default="false")
    apply.add_argument("--refuse-managed", nargs="*", action="extend", default=[])
    smoke = commands.add_parser("smoke-http")
    smoke.add_argument("--url", required=True)
    smoke.add_argument("--status", nargs="*", action="extend", default=[])
    smoke.add_argument("--contains", default="")
    smoke.add_argument("--method", default="GET")
    smoke.add_argument("--header", nargs="*", action="extend", default=[])
    smoke.add_argument("--resolve", nargs="*", action="extend", default=[])
    smoke.add_argument("--successes", type=int, default=3)
    smoke.add_argument("--interval", type=float, default=2.0)
    smoke.add_argument("--timeout", default="2m")
    return parser


def main(argv: list[str]) -> int:
    args = command_line().parse_args(argv)
    if args.command == "smoke-http":
        return smoke_http(args)
    api = API.from_binding(args.credentials)
    if args.command == "wait-rollouts":
        return wait_rollouts(api, args.namespaces, duration(args.timeout))
    if args.command == "wait-condition":
        return wait_condition(api, args)
    if args.mode == "undo":
        return apply_undo(api)
    if not args.manifest:
        raise SystemExit("apply-manifest run and check need --manifest")
    args.refuse_managed = args.refuse_managed or list(MANAGED_KEYS)
    return apply_run(api, args) if args.mode == "run" else apply_check(api, args)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
