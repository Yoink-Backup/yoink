"""The switchover actions of procedures/switchover/argo-cd (manifests.yaml), which read Argo CD's Applications and register
clusters with it through the Kubernetes API of the cluster Argo CD runs in, signed in to with a binding of the format
kubernetes-api (--credentials <directory>).

  await-synced --credentials <dir> --namespace <ns> [--application <name>...] [--selector <s>] [--revision <sha>]
               [--health <status>] [--fail-on pendingPrune] --timeout <duration>
      waits until every named or selected Application is synced (at the revision, when one is given), has the health
      and runs no operation; with --fail-on pendingPrune it fails at once when an Application would prune a resource
  diff-gate --credentials <dir> --namespace <ns> [--application <name>...] [--selector <s>] --stamp-label <key>
            [--protected-category <c>...] [--protected-kind <group>/<Kind>...]
      Argo CD's own diff of each Application against the live cluster (status.resources): fails on any resource of a
      protected class that a sync would prune, delete or recreate, and prints every other difference
  register-cluster run|check|undo --credentials <dir> --cluster <dir> --namespace <ns> --name <name>
                   [--secret <name>] [--project <p>] [--label <key>=<value>...]
      registers the cluster of the binding --cluster names as a destination of Argo CD: a Secret of type cluster in
      Argo CD's namespace with the cluster's server, token and CA; undo deletes it or puts back what it replaced

Each writes its summary to /work/out/summary.json and exits 1 when what it checks or waits for did not hold."""

# a script of a runtime, not a package
# ruff: noqa: INP001

from __future__ import annotations

import argparse
import base64
import fnmatch
import json
import sys
from pathlib import Path
from typing import Any

from kube import API, NOT_FOUND, APIError, Resource, duration, finish, read_record, wait, write_record

APPLICATIONS = "argoproj.io/applications"
CLUSTER_SECRET = "argocd.argoproj.io/secret-type"  # noqa: S105 (a label key)
RECREATING_OPTIONS = ("Replace=true", "Force=true")
MANAGED_KEYS = ("argocd.argoproj.io/tracking-id", "argocd.argoproj.io/instance", "kustomize.toolkit.fluxcd.io/name")


def applications(api: API, args: argparse.Namespace) -> list[dict[str, Any]]:
    res = api.resource(APPLICATIONS)
    if not args.application:
        return api.list_objects(res, args.namespace, args.selector)
    found = []
    for name in args.application:
        app = api.find(res.path(args.namespace, name))
        found.append(app or {"metadata": {"name": name, "namespace": args.namespace}, "missing": True})
    return found


# ---- await-synced ----


def app_state(app: dict[str, Any], revision: str, health: str) -> str | None:
    """Why an Application is not synced and healthy yet, None when it is."""
    if app.get("missing"):
        return "no such Application"
    status = app.get("status") or {}
    sync, operation = status.get("sync") or {}, status.get("operationState") or {}
    if operation.get("phase") == "Running":
        return "an operation is running"
    if sync.get("status") != "Synced":
        return f"sync status {sync.get('status', 'unknown')}"
    if revision and not str(sync.get("revision", "")).startswith(revision):
        return f"synced to {sync.get('revision')}, not {revision}"
    got = (status.get("health") or {}).get("status", "Unknown")
    if health and got != health:
        return f"health {got}"
    return None


def pruning(app: dict[str, Any]) -> list[str]:
    return [resource_name(r) for r in (app.get("status") or {}).get("resources") or [] if r.get("requiresPruning")]


def resource_name(r: dict[str, Any]) -> str:
    ns = r.get("namespace")
    return f"{r.get('group') or 'core'}/{r.get('kind')} " + (f"{ns}/" if ns else "") + str(r.get("name"))


def await_synced(api: API, args: argparse.Namespace) -> int:
    prune_fails = "pendingPrune" in args.fail_on

    def attempt() -> tuple[bool, tuple[dict[str, str], dict[str, list[str]]]]:
        apps = applications(api, args)
        states = {a["metadata"]["name"]: app_state(a, args.revision, args.health) or "synced" for a in apps}
        prunes = {a["metadata"]["name"]: p for a in apps if prune_fails and (p := pruning(a))}
        done = bool(states) and all(s == "synced" for s in states.values())
        return done or bool(prunes), (states, prunes)

    done, (states, prunes) = wait(duration(args.timeout), attempt)
    summary = {"action": "argo-await-synced", "applications": states or {"(none)": "no Application matches"}}
    if prunes:
        summary["pendingPrune"] = prunes
    return finish(summary, ok=done and not prunes)


# ---- diff-gate ----


class Protection:
    """What the gate protects: kinds by <group>/<Kind> glob, kinds of protected categories, and stamped objects."""

    def __init__(self, api: API, args: argparse.Namespace) -> None:
        self.api, self.stamp, self.kinds = api, args.stamp_label, args.protected_kind
        self.categories = set(args.protected_category)
        self.by_kind: dict[tuple[str, str], Resource] = {(r.group, r.kind): r for r in api.discover()}

    def resource(self, r: dict[str, Any]) -> Resource | None:
        return self.by_kind.get((r.get("group") or "", r.get("kind") or ""))

    def live(self, r: dict[str, Any]) -> dict[str, Any] | None:
        res = self.resource(r)
        return self.api.find(res.path(r.get("namespace") or "", r.get("name") or "")) if res else None

    def why(self, r: dict[str, Any]) -> str | None:
        """Why a resource is protected, None when it is not."""
        kind = f"{r.get('group') or 'core'}/{r.get('kind')}"
        if any(fnmatch.fnmatchcase(kind, k) for k in self.kinds):
            return f"kind {kind}"
        res = self.resource(r)
        if res and self.categories & set(res.categories):
            return "category " + ",".join(sorted(self.categories & set(res.categories)))
        live = self.live(r)
        if live and self.stamp in ((live.get("metadata") or {}).get("labels") or {}):
            return f"stamped {self.stamp}"
        return None


def sync_options(app: dict[str, Any], live: dict[str, Any] | None) -> list[str]:
    options = list(((app.get("spec") or {}).get("syncPolicy") or {}).get("syncOptions") or [])
    annotation = ((live or {}).get("metadata") or {}).get("annotations", {}).get("argocd.argoproj.io/sync-options", "")
    return options + [o.strip() for o in annotation.split(",") if o.strip()]


def change(app: dict[str, Any], r: dict[str, Any], protection: Protection) -> str | None:
    """What a sync would do to a resource that destroys it or makes it anew, None for anything else."""
    if r.get("requiresPruning"):
        return "pruned"
    if r.get("status") != "OutOfSync":
        return None
    if (r.get("health") or {}).get("status") == "Missing":
        return "created anew"
    if any(o in sync_options(app, protection.live(r)) for o in RECREATING_OPTIONS):
        return "recreated (Replace or Force)"
    return None


def diff_gate(api: API, args: argparse.Namespace) -> int:
    protection = Protection(api, args)
    blocked: dict[str, dict[str, str]] = {}
    differences: dict[str, dict[str, str]] = {}
    for app in applications(api, args):
        name = app["metadata"]["name"]
        if app.get("missing"):
            blocked.setdefault(name, {})["(Application)"] = "no such Application"
            continue
        for r in (app.get("status") or {}).get("resources") or []:
            what = change(app, r, protection)
            reason = protection.why(r) if what else None
            if what and reason:
                blocked.setdefault(name, {})[resource_name(r)] = f"would be {what}, protected by {reason}"
            elif what or r.get("status") == "OutOfSync":
                differences.setdefault(name, {})[resource_name(r)] = f"would be {what}" if what else "out of sync"
    summary = {"action": "argo-diff-gate", "blocked": blocked, "differences": differences}
    return finish(summary, ok=not blocked)


# ---- register-cluster ----


def cluster_secret(args: argparse.Namespace) -> dict[str, Any]:
    binding = Path(args.cluster)
    server = (binding / "server").read_text(encoding="utf-8").strip()
    token = (binding / "token").read_text(encoding="utf-8").strip()
    ca = binding / "ca.crt"
    tls = {"caData": base64.b64encode(ca.read_bytes()).decode()} if ca.is_file() else {}
    labels = {CLUSTER_SECRET: "cluster"}
    for pair in args.label:
        key, _, value = pair.partition("=")
        labels[key] = value
    data = {"name": args.name, "server": server, "config": json.dumps({"bearerToken": token, "tlsClientConfig": tls})}
    if args.project:
        data["project"] = args.project
    return {
        "apiVersion": "v1",
        "kind": "Secret",
        "metadata": {"name": args.secret or f"cluster-{args.name}", "namespace": args.namespace, "labels": labels},
        "type": "Opaque",
        "data": {k: base64.b64encode(v.encode()).decode() for k, v in data.items()},
    }


def register(api: API, args: argparse.Namespace) -> int:
    secrets = api.resource("core/secrets")
    want = cluster_secret(args)
    path = secrets.path(args.namespace, want["metadata"]["name"])
    live = api.find(path)
    if args.mode == "check":
        ok = live is not None and live.get("data") == want["data"]
        return finish({"action": "argo-register-cluster", "secret": path, "registered": ok}, ok=ok)
    if live is not None and live.get("data") == want["data"]:
        # registered already, by an earlier run whose record stays the one an undo reads
        return finish({"action": "argo-register-cluster", "secret": path, "registered": True}, ok=True)
    if live is not None:
        marks = ((live["metadata"].get("annotations") or {}) | (live["metadata"].get("labels") or {})).keys()
        if managed := sorted(set(marks) & set(MANAGED_KEYS)):
            return finish({"action": "argo-register-cluster", "refused": path, "trackedBy": managed}, ok=False)
    before = None
    if live is not None:
        before = {k: v for k, v in live.items() if k != "status"}
        before["metadata"] = {k: v for k, v in live["metadata"].items() if k in {"name", "namespace", "labels", "annotations"}}
    write_record({"path": path, "before": before})
    if live is None:
        api.request("POST", secrets.path(args.namespace), want)
    else:
        api.request("PUT", path, want | {"metadata": want["metadata"] | {"resourceVersion": live["metadata"]["resourceVersion"]}})
    summary = {"action": "argo-register-cluster", "secret": path, "server": base64.b64decode(want["data"]["server"]).decode()}
    return finish(summary | {"replaced": live is not None}, ok=True)


def unregister(api: API) -> int:
    record = read_record()
    path, before = record["path"], record["before"]
    if before is None:
        try:
            api.request("DELETE", path)
        except APIError as e:
            if e.status != NOT_FOUND:
                raise
        return finish({"action": "argo-register-cluster", "deleted": path}, ok=True)
    live = api.find(path)
    if live is None:
        api.request("POST", path.rsplit("/", 1)[0], before)
    else:
        api.request(
            "PUT", path, before | {"metadata": before["metadata"] | {"resourceVersion": live["metadata"]["resourceVersion"]}}
        )
    return finish({"action": "argo-register-cluster", "putBack": path}, ok=True)


# ---- command line ----


def command_line() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(prog="argo_cd.py", description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest="command", required=True)
    synced, gate = commands.add_parser("await-synced"), commands.add_parser("diff-gate")
    for c in (synced, gate):
        c.add_argument("--credentials", required=True)
        c.add_argument("--namespace", default="argocd")
        c.add_argument("--application", nargs="*", action="extend", default=[])
        c.add_argument("--selector", default="")
    synced.add_argument("--revision", default="")
    synced.add_argument("--health", default="Healthy")
    synced.add_argument("--fail-on", nargs="*", action="extend", default=[], choices=("pendingPrune",))
    synced.add_argument("--timeout", default="10m")
    gate.add_argument("--stamp-label", required=True)
    gate.add_argument("--protected-category", nargs="*", action="extend", default=[])
    gate.add_argument("--protected-kind", nargs="*", action="extend", default=[])
    reg = commands.add_parser("register-cluster")
    reg.add_argument("mode", choices=("run", "check", "undo"))
    reg.add_argument("--credentials", required=True)
    reg.add_argument("--cluster", default="")
    reg.add_argument("--namespace", default="argocd")
    reg.add_argument("--name", default="")
    reg.add_argument("--secret", default="")
    reg.add_argument("--project", default="")
    reg.add_argument("--label", nargs="*", action="extend", default=[])
    return parser


def main(argv: list[str]) -> int:
    args = command_line().parse_args(argv)
    api = API.from_binding(args.credentials)
    if args.command == "await-synced":
        return await_synced(api, args)
    if args.command == "diff-gate":
        return diff_gate(api, args)
    if args.mode == "undo":
        return unregister(api)
    if not args.cluster or not args.name:
        raise SystemExit("register-cluster run and check need --cluster and --name")
    return register(api, args)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
