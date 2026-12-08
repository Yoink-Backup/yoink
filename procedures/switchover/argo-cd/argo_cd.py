"""The switchover actions of procedures/switchover/argo-cd (its recipe), which read Argo CD's Applications and register
clusters with it through the Kubernetes API of the cluster Argo CD runs in, signed in to with a binding of the format
kubernetes-api (--credentials <directory>).

  await-synced --credentials <dir> --namespace <ns> [--application <name>...] [--selector <s>] [--revision <sha>]
               [--health <status>] [--fail-on pendingPrune|outOfSync...] [--except-namespace <ns>...] --timeout <duration>
      waits until every named or selected Application is synced (at the revision, when one is given), has the health
      and runs no operation; with --fail-on pendingPrune it fails at once when an Application would prune a resource,
      with --fail-on outOfSync when an Application reports OutOfSync while no sync of it runs or is requested (a
      precheck after a restore waits for no drift; a rollout in progress is waited for);
      the Applications of an excepted destination namespace (held for a data restore) are not awaited
  diff-gate --credentials <dir> --namespace <ns> [--application <name>...] [--selector <s>] --stamp-label <key>
            [--protected-category <c>...] [--protected-kind <group>/<Kind>...]
      Argo CD's own diff of each Application against the live cluster (status.resources): fails on any resource of a
      protected class that a sync would prune, delete or recreate, and prints every other difference
  sync --credentials <dir> --namespace <ns> [--application <name>...] [--selector <s>]
       [--destination-namespace <ns>...] [--revision <sha>] [--health <status>] [--check] --timeout <duration>
      requests a sync, as `argocd app sync` does with each Application's own sync options and retry, of every named,
      selected or destination namespace's Application that is not synced and healthy or whose last operation failed,
      and waits until the sync it requested has run and each is; fails at once when a requested sync failed; --check
      requests none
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
import json
import sys
import uuid
from pathlib import Path
from typing import Any

from kube import API, NOT_FOUND, APIError, Protection, before_of, duration, finish, read_record, recorded, wait, write_record

APPLICATIONS = "argoproj.io/applications"
CLUSTER_SECRET = "argocd.argoproj.io/secret-type"  # noqa: S105 (a label key)
RECREATING_OPTIONS = ("Replace=true", "Force=true")
# who Argo CD records as having started a sync the switchover requests, the name of the operation's info item that tells
# one request from any other operation (Argo CD keeps the operation in status.operationState), and the phases of a
# finished operation
INITIATOR = "yoink-switchover"
REQUEST_INFO = "yoink-switchover-request"
SUCCEEDED = "Succeeded"
FAILED_PHASES = ("Failed", "Error")
# how often sync looks at the Applications it waits for
POLL = 2.0
MANAGED_KEYS = ("argocd.argoproj.io/tracking-id", "argocd.argoproj.io/instance", "kustomize.toolkit.fluxcd.io/name")


def destination(app: dict[str, Any]) -> str:
    return str(((app.get("spec") or {}).get("destination") or {}).get("namespace") or "")


def applications(api: API, args: argparse.Namespace) -> list[dict[str, Any]]:
    """The named Applications (or the selected ones, all of the namespace when neither is given), those of the
    destination namespaces when any are given, without those of the excepted ones."""
    res = api.resource(APPLICATIONS)
    if not args.application:
        found = api.list_objects(res, args.namespace, args.selector)
    else:
        found = []
        for name in args.application:
            app = api.find(res.path(args.namespace, name))
            found.append(app or {"metadata": {"name": name, "namespace": args.namespace}, "missing": True})
    only, skip = set(getattr(args, "destination_namespace", [])), set(getattr(args, "except_namespace", []))
    return [a for a in found if (not only or destination(a) in only) and destination(a) not in skip]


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


def prunes(r: dict[str, Any]) -> bool:
    """Whether a sync would prune the resource: Argo CD also flags a finished hook, which only its delete policy removes."""
    return bool(r.get("requiresPruning")) and not r.get("hook")


def pruning(app: dict[str, Any]) -> list[str]:
    return [resource_name(r) for r in (app.get("status") or {}).get("resources") or [] if prunes(r)]


def resource_name(r: dict[str, Any]) -> str:
    ns = r.get("namespace")
    return f"{r.get('group') or 'core'}/{r.get('kind')} " + (f"{ns}/" if ns else "") + str(r.get("name"))


def await_synced(api: API, args: argparse.Namespace) -> int:
    prune_fails, drift_fails = "pendingPrune" in args.fail_on, "outOfSync" in args.fail_on

    def attempt() -> tuple[bool, tuple[dict[str, str], dict[str, list[str]], list[str]]]:
        apps = applications(api, args)
        states = {a["metadata"]["name"]: app_state(a, args.revision, args.health) or "synced" for a in apps}
        prunes = {a["metadata"]["name"]: p for a in apps if prune_fails and (p := pruning(a))}
        # an Application whose sync runs rolls out a change of its source: no drift, it is waited for as any other
        drifted = sorted(a["metadata"]["name"] for a in apps if drift_fails and sync_status(a) == "OutOfSync" and not syncing(a))
        done = bool(states) and all(s == "synced" for s in states.values())
        return done or bool(prunes) or bool(drifted), (states, prunes, drifted)

    done, (states, prunes, drifted) = wait(duration(args.timeout), attempt)
    summary: dict[str, Any] = {"action": "argo-await-synced", "applications": states or {"(none)": "no Application matches"}}
    if prunes:
        summary["pendingPrune"] = prunes
    if drifted:
        summary["outOfSync"] = drifted
    return finish(summary, ok=done and not prunes and not drifted)


def syncing(app: dict[str, Any]) -> bool:
    """Whether a sync operation of the Application runs or is requested."""
    return bool(app.get("operation")) or ((app.get("status") or {}).get("operationState") or {}).get("phase") == "Running"


def sync_status(app: dict[str, Any]) -> str:
    return str(((app.get("status") or {}).get("sync") or {}).get("status") or "")


# ---- sync ----


def sync_operation(app: dict[str, Any], request: str) -> dict[str, Any]:
    """The operation a sync of the Application requests, as `argocd app sync` sets it: the Application's own sync
    options, its automated sync's prune and its retry, with the request's identity as an info item."""
    policy = (app.get("spec") or {}).get("syncPolicy") or {}
    operation: dict[str, Any] = {
        "initiatedBy": {"username": INITIATOR},
        "info": [{"name": REQUEST_INFO, "value": request}],
        "sync": {
            "syncOptions": list(policy.get("syncOptions") or []),
            "prune": bool((policy.get("automated") or {}).get("prune")),
        },
    }
    if policy.get("retry"):
        operation["retry"] = policy["retry"]
    return operation


def requested_sync(app: dict[str, Any], request: str, state: str | None) -> tuple[str, bool]:
    """How the sync requested as request stands, and whether it failed: the Application's status counts only once that
    very operation has finished, never an operation state or a sync status from before it ran."""
    last = (app.get("status") or {}).get("operationState") or {}
    info = (last.get("operation") or {}).get("info") or []
    if not any(i.get("name") == REQUEST_INFO and i.get("value") == request for i in info):
        return "the requested sync has not run yet", False
    phase = last.get("phase")
    if phase in FAILED_PHASES:
        return f"the requested sync failed: {last.get('message', phase)}", True
    if phase != SUCCEEDED:
        return f"the requested sync is {phase or 'starting'}", False
    return state or "synced", False


def sync(api: API, args: argparse.Namespace) -> int:
    """Requests a sync of each selected Application that is not synced and healthy, or whose last operation failed,
    once, when it runs none, and waits until that sync has run and every Application is synced and healthy; an
    Application whose requested sync failed (after its retries) fails the action at once."""
    res = api.resource(APPLICATIONS)
    requested: dict[str, str] = {}  # each requested Application's request identity (REQUEST_INFO)

    def attempt() -> tuple[bool, tuple[dict[str, str], bool]]:
        states: dict[str, str] = {}
        failed = False
        for a in applications(api, args):
            name = a["metadata"]["name"]
            state = app_state(a, args.revision, args.health)
            last = (a.get("status") or {}).get("operationState") or {}
            if a.get("missing"):
                states[name] = state or "no such Application"
            elif name in requested:
                states[name], refused = requested_sync(a, requested[name], state)
                failed = failed or refused
            elif state is None and last.get("phase") not in FAILED_PHASES:
                states[name] = "synced"
            elif args.check or a.get("operation") or last.get("phase") == "Running":
                states[name] = state or f"its last operation {last.get('phase')}"
            else:
                request = uuid.uuid4().hex
                api.request(
                    "PATCH",
                    res.path(args.namespace, name),
                    {"operation": sync_operation(a, request)},
                    "application/merge-patch+json",
                )
                requested[name], states[name] = request, "sync requested"
        done = bool(states) and all(s == "synced" for s in states.values())
        return done or failed, (states, failed)

    done, (states, failed) = wait(duration(args.timeout), attempt, POLL)
    summary = {
        "action": "argo-sync",
        "applications": states or {"(none)": "no Application matches"},
        "requested": sorted(requested),
    }
    return finish(summary, ok=done and not failed)


# ---- diff-gate ----


def live(protection: Protection, r: dict[str, Any]) -> dict[str, Any] | None:
    return protection.live(r.get("group") or "", r.get("kind") or "", r.get("namespace") or "", r.get("name") or "")


def sync_options(app: dict[str, Any], live: dict[str, Any] | None) -> list[str]:
    options = list(((app.get("spec") or {}).get("syncPolicy") or {}).get("syncOptions") or [])
    annotation = ((live or {}).get("metadata") or {}).get("annotations", {}).get("argocd.argoproj.io/sync-options", "")
    return options + [o.strip() for o in annotation.split(",") if o.strip()]


def change(app: dict[str, Any], r: dict[str, Any], protection: Protection) -> str | None:
    """What a sync would do to a resource that destroys it or makes it anew, None for anything else."""
    if prunes(r):
        return "pruned"
    if r.get("status") != "OutOfSync":
        return None
    if (r.get("health") or {}).get("status") == "Missing":
        return "created anew"
    if any(o in sync_options(app, live(protection, r)) for o in RECREATING_OPTIONS):
        return "recreated (Replace or Force)"
    return None


def diff_gate(api: API, args: argparse.Namespace) -> int:
    protection = Protection(api, args.stamp_label, args.protected_kind, args.protected_category)
    blocked: dict[str, dict[str, str]] = {}
    differences: dict[str, dict[str, str]] = {}
    for app in applications(api, args):
        name = app["metadata"]["name"]
        if app.get("missing"):
            blocked.setdefault(name, {})["(Application)"] = "no such Application"
            continue
        for r in (app.get("status") or {}).get("resources") or []:
            what = change(app, r, protection)
            reason = protection.why(r.get("group") or "", r.get("kind") or "", live(protection, r)) if what else None
            if what and reason:
                blocked.setdefault(name, {})[resource_name(r)] = f"would be {what}, protected by {reason}"
            elif what or r.get("status") == "OutOfSync":
                differences.setdefault(name, {})[resource_name(r)] = f"would be {what}" if what else "out of sync"
    summary = {"action": "argo-diff-gate", "blocked": blocked, "differences": differences}
    return finish(summary, ok=not blocked)


# ---- register-cluster ----


def cluster_secret(args: argparse.Namespace) -> dict[str, Any]:
    binding = Path(args.cluster)
    if (binding / "expires").is_file():
        # Argo CD keeps the token for as long as the cluster stays registered
        raise SystemExit("the binding cluster's token expires (a kubeconfig): give the static keys of a lasting token")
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
    # a repeated run (the binding's token or CA changed) finds the Secret an earlier run wrote: its record stays
    earlier = recorded()
    earlier = earlier if earlier is not None and earlier.get("path") == path else None
    before = before_of(earlier, before, lambda _: live is not None and live.get("data") == (earlier or {}).get("after"))
    write_record({"path": path, "before": before, "after": want["data"]})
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
    synced, gate, sync_ = commands.add_parser("await-synced"), commands.add_parser("diff-gate"), commands.add_parser("sync")
    for c in (synced, gate, sync_):
        c.add_argument("--credentials", required=True)
        c.add_argument("--namespace", default="argocd")
        c.add_argument("--application", nargs="*", action="extend", default=[])
        c.add_argument("--selector", default="")
    for c in (synced, sync_):
        c.add_argument("--revision", default="")
        c.add_argument("--health", default="Healthy")
        c.add_argument("--timeout", default="10m")
    synced.add_argument("--fail-on", nargs="*", action="extend", default=[], choices=("pendingPrune", "outOfSync"))
    synced.add_argument("--except-namespace", nargs="*", action="extend", default=[])
    sync_.add_argument("--destination-namespace", nargs="*", action="extend", default=[])
    sync_.add_argument("--check", action="store_true")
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
    if args.command == "sync":
        return sync(api, args)
    if args.mode == "undo":
        return unregister(api)
    if not args.cluster or not args.name:
        raise SystemExit("register-cluster run and check need --cluster and --name")
    return register(api, args)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
