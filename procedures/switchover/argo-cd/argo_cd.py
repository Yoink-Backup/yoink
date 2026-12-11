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
       [--destination-namespace <ns>...] [--revision <sha>] [--health <status>] [--attempts <n>]
       [--stale-after <duration>] [--check] --timeout <duration>
      requests a sync, as `argocd app sync` does with each Application's own sync options and retry, of every named,
      selected or destination namespace's Application that is not synced and healthy or whose last operation failed
      (a terminated one included), and waits until the sync it requested has run and each is; a requested sync that
      failed is requested again, up to --attempts syncs of an Application in all, and the action gives up at once on
      the last one's failure and says why; an operation of another revision than the one Argo CD targets that has run
      for --stale-after (an automated sync's retries of a revision from before) is terminated, so that the target
      revision can be synced; --check requests and terminates nothing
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
import time
import uuid
from dataclasses import dataclass, field
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

from kube import (
    API,
    CONFLICT,
    NOT_FOUND,
    APIError,
    Protection,
    duration,
    finish,
    read_record,
    record_entry,
    recorded,
    wait,
    write_record,
)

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
RUNNING_PHASES = ("Running", "Terminating")
# how often sync looks at the Applications it waits for, and how long, in seconds, it waits after a requested sync
# failed before it requests the next one (what failed may pass: an admission webhook that did not answer in time)
POLL = 2.0
RESYNC_PAUSE = 15.0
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


def sync_operation(app: dict[str, Any], request: str, revision: str) -> dict[str, Any]:
    """The operation a sync of the Application requests, as `argocd app sync` sets it: the Application's own sync
    options, its automated sync's prune and its retry, with the request's identity as an info item, and the revision
    when one is given (Argo CD syncs the revision it targets otherwise)."""
    policy = (app.get("spec") or {}).get("syncPolicy") or {}
    operation: dict[str, Any] = {
        "initiatedBy": {"username": INITIATOR},
        "info": [{"name": REQUEST_INFO, "value": request}],
        "sync": {
            "syncOptions": list(policy.get("syncOptions") or []),
            "prune": bool((policy.get("automated") or {}).get("prune")),
        },
    }
    if revision:
        operation["sync"]["revision"] = revision
    if policy.get("retry"):
        operation["retry"] = policy["retry"]
    return operation


def requested_sync(app: dict[str, Any], request: str, state: str | None) -> tuple[str, bool]:
    """How the sync requested as request stands, and whether it failed: the Application's status counts only once that
    very operation has finished, never an operation state or a sync status from before it ran."""
    last = (app.get("status") or {}).get("operationState") or {}
    if not ran(app, request):
        return "the requested sync has not run yet", False
    phase = last.get("phase")
    if phase in FAILED_PHASES:
        return f"the requested sync failed: {last.get('message', phase)}", True
    if phase != SUCCEEDED:
        return f"the requested sync is {phase or 'starting'}", False
    return state or "synced", False


def ran(app: dict[str, Any], request: str) -> bool:
    """Whether the Application's last operation is the one requested as request."""
    info = ((((app.get("status") or {}).get("operationState") or {}).get("operation") or {}).get("info")) or []
    return any(i.get("name") == REQUEST_INFO and i.get("value") == request for i in info)


def busy(app: dict[str, Any]) -> bool:
    """Whether an operation of the Application is set, runs or is being terminated."""
    return bool(app.get("operation")) or ((app.get("status") or {}).get("operationState") or {}).get("phase") in RUNNING_PHASES


def revisions(sync: dict[str, Any]) -> list[str]:
    """The revision, or with several sources the revisions, of a sync status or a sync operation."""
    return [str(r) for r in sync.get("revisions") or []] or ([str(sync["revision"])] if sync.get("revision") else [])


def stale(app: dict[str, Any], after: float) -> str | None:
    """Why the Application's running operation keeps the revision Argo CD targets from being synced, None when it does
    not: it syncs another revision and has run for after seconds or longer (its start is Argo CD's startedAt, which
    stays across the operation's retries). An operation without a revision or a start, or of the target revision, is
    waited for."""
    status = app.get("status") or {}
    state = status.get("operationState") or {}
    if state.get("phase") != "Running":
        return None
    operation = state.get("operation") or app.get("operation") or {}
    running = revisions(operation.get("sync") or {}) or revisions(state.get("syncResult") or {})
    target = revisions(status.get("sync") or {})
    started = str(state.get("startedAt") or "")
    if not running or not target or running == target or not started:
        return None
    try:
        since = datetime.fromisoformat(started)
    except ValueError:
        return None
    if (datetime.now(UTC) - since).total_seconds() < after:
        return None
    return f"an operation of {', '.join(running)}, running since {started}, while Argo CD targets {', '.join(target)}"


@dataclass
class Tracked:
    """What sync did to one Application: the identity of the sync it requested last (REQUEST_INFO), how many syncs it
    requested, when the last one failed (time.monotonic), the operation it terminated and why each requested sync
    failed."""

    request: str = ""
    attempts: int = 0
    failed_at: float | None = None
    terminated: str = ""
    failures: list[str] = field(default_factory=list)


class Sync:
    """The command sync: requests a sync of each selected Application that is not synced and healthy, or whose last
    operation failed, when it runs none, and waits until that sync has run and every Application is synced and healthy.
    A requested sync that failed is requested again after RESYNC_PAUSE, up to args.attempts syncs per Application; the
    last one's failure fails the action at once. A request that another operation replaced before Argo CD took it
    (someone else set operation too) is let go: the Application counts by its own state again. An operation of another
    revision than the one Argo CD targets that runs for args.stale_after or longer is terminated, as
    `argocd app terminate-op` does, and asked again at each look while it still runs."""

    def __init__(self, api: API, args: argparse.Namespace) -> None:
        self.api, self.args = api, args
        self.res = api.resource(APPLICATIONS)
        self.tracked: dict[str, Tracked] = {}
        self.stale_after = duration(args.stale_after)

    def run(self) -> int:
        done, (states, gave_up) = wait(duration(self.args.timeout), self.look, POLL)
        tracked = self.tracked
        summary: dict[str, Any] = {
            "action": "argo-sync",
            "applications": states or {"(none)": "no Application matches"},
            "requested": sorted(n for n, t in tracked.items() if t.attempts),
            "attempts": {n: t.attempts for n, t in tracked.items() if t.attempts},
        }
        if terminated := {n: t.terminated for n, t in tracked.items() if t.terminated}:
            summary["terminated"] = terminated
        if gave_up:
            summary["gaveUp"] = gave_up
        return finish(summary, ok=done and not gave_up)

    def look(self) -> tuple[bool, tuple[dict[str, str], dict[str, str]]]:
        states: dict[str, str] = {}
        gave_up: dict[str, str] = {}
        for a in applications(self.api, self.args):
            name = a["metadata"]["name"]
            t = self.tracked.setdefault(name, Tracked())
            state = app_state(a, self.args.revision, self.args.health)
            if a.get("missing"):
                states[name] = state or "no such Application"
                continue
            if t.request:
                states[name], why = self.follow(a, t, state)
                if why:
                    gave_up[name] = why
                if t.request:
                    continue
            states[name] = self.act(a, t, state)
        done = bool(states) and not gave_up and all(s == "synced" for s in states.values())
        return done or bool(gave_up), (states, gave_up)

    def follow(self, a: dict[str, Any], t: Tracked, state: str | None) -> tuple[str, str]:
        """How the requested sync stands, and why the action gives up on the Application ("" when it does not). Lets go
        of the request (t.request "") when it failed with attempts left and the pause passed, or when another
        operation replaced it."""
        now, failed = requested_sync(a, t.request, state)
        if failed:
            last = (a.get("status") or {}).get("operationState") or {}
            if t.failed_at is None:
                t.failed_at = time.monotonic()
                t.failures.append(str(last.get("message") or last.get("phase")))
            if t.attempts >= self.args.attempts:
                plural = "s" if t.attempts > 1 else ""
                return now, f"{t.attempts} requested sync{plural} failed, the last: {t.failures[-1]}"
            if time.monotonic() - t.failed_at >= RESYNC_PAUSE:
                t.request = ""
        elif not ran(a, t.request) and not busy(a):
            t.request = ""
        return now, ""

    def act(self, a: dict[str, Any], t: Tracked, state: str | None) -> str:
        """Requests a sync of an Application that needs one and runs no operation, terminates a stale operation, and
        returns the Application's state."""
        name = a["metadata"]["name"]
        last = (a.get("status") or {}).get("operationState") or {}
        if state is None and last.get("phase") not in FAILED_PHASES:
            return "synced"
        why = stale(a, self.stale_after) if busy(a) and not self.args.check else None
        if why:
            # asked again at each look while it still runs: a controller's write of the operation's state may undo it
            try:
                self.patch(
                    name,
                    {
                        "metadata": {"resourceVersion": a["metadata"]["resourceVersion"]},
                        "status": {"operationState": {"phase": "Terminating"}},
                    },
                )
            except APIError as e:
                if e.status != CONFLICT:
                    raise
                # A replacement operation may already be running. Reclassify on the next look.
                return "Application changed before termination; checking again"
            t.terminated = t.terminated or why
            return f"terminating {why}"
        if self.args.check or busy(a):
            return state or f"its last operation {last.get('phase')}"
        request = uuid.uuid4().hex
        self.patch(name, {"operation": sync_operation(a, request, self.args.revision)})
        t.request, t.failed_at = request, None
        t.attempts += 1
        return "sync requested"

    def patch(self, name: str, body: dict[str, Any]) -> None:
        self.api.request("PATCH", self.res.path(self.args.namespace, name), body, "application/merge-patch+json")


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
    entry = record_entry(earlier, before, want["data"], lambda now, data: now is not None and now.get("data") == data)
    write_record({"path": path} | entry)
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
    sync_.add_argument("--attempts", type=int, default=3)
    sync_.add_argument("--stale-after", default="10m")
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
        return Sync(api, args).run()
    if args.mode == "undo":
        return unregister(api)
    if not args.cluster or not args.name:
        raise SystemExit("register-cluster run and check need --cluster and --name")
    return register(api, args)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
