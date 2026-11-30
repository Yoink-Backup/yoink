"""The switchover actions of procedures/switchover/flux (manifests.yaml), which read Flux's Kustomizations and their sources
through the Kubernetes API of the cluster Flux runs in, signed in to with a binding of the format kubernetes-api
(--credentials <directory>). A selection is the Kustomizations --name names, or those --selector matches, in
--namespace (all of the namespace when neither is given).

  await-ready --credentials <dir> [selection] [--revision <commit>] --timeout <duration>
      waits until every selected Kustomization is Ready for its generation and not suspended, with its last applied
      revision holding the commit when one is given
  diff-gate --credentials <dir> [selection] --stamp-label <key> [--protected-category <c>...]
            [--protected-kind <group>/<Kind>...]
      what releasing a held (suspended) Kustomization would do to the objects of its inventory: fails on a protected one
      that Flux would create anew (it is gone), recreate (spec.force), or might prune (prune is on and the source holds
      a revision Kustomization has not applied, or the Kustomization is being deleted), and lists the rest

Each writes its summary to /work/out/summary.json and exits 1 when what it checks or waits for did not hold."""

# a script of a runtime, not a package
# ruff: noqa: INP001

from __future__ import annotations

import argparse
import sys
from typing import Any

from kube import API, Protection, condition, duration, finish, wait

KUSTOMIZATIONS = "kustomize.toolkit.fluxcd.io/kustomizations"


def kustomizations(api: API, args: argparse.Namespace) -> list[dict[str, Any]]:
    res = api.resource(KUSTOMIZATIONS)
    if not args.name:
        return api.list_objects(res, args.namespace, args.selector)
    found = []
    for name in args.name:
        k = api.find(res.path(args.namespace, name))
        found.append(k or {"metadata": {"name": name, "namespace": args.namespace}, "missing": True})
    return found


def key(k: dict[str, Any]) -> str:
    return f"{k['metadata'].get('namespace', '')}/{k['metadata']['name']}"


# ---- await-ready ----


def not_ready(k: dict[str, Any], revision: str) -> str | None:
    """Why a Kustomization is not ready, None when it is."""
    if k.get("missing"):
        return "no such Kustomization"
    if (k.get("spec") or {}).get("suspend"):
        return "suspended"
    ready = condition(k, "Ready")
    generation = k["metadata"].get("generation", 0)
    status = k.get("status") or {}
    if status.get("observedGeneration", 0) < generation:
        return f"generation {generation} not observed yet"
    if ready is None or ready.get("status") != "True":
        return "not Ready" + (f": {ready.get('reason', '')} {ready.get('message', '')}".rstrip() if ready else "")
    applied = str(status.get("lastAppliedRevision", ""))
    if revision and revision not in applied:
        return f"applied {applied or 'nothing'}, not {revision}"
    return None


def await_ready(api: API, args: argparse.Namespace) -> int:
    def attempt() -> tuple[bool, dict[str, str]]:
        states = {key(k): not_ready(k, args.revision) or "ready" for k in kustomizations(api, args)}
        return bool(states) and all(s == "ready" for s in states.values()), states

    done, states = wait(duration(args.timeout), attempt)
    return finish({"action": "flux-await-ready", "kustomizations": states or {"(none)": "no Kustomization matches"}}, ok=done)


# ---- diff-gate ----


def parse_entry(entry_id: str) -> tuple[str, str, str, str]:
    """(namespace, name, group, kind) of an inventory entry's ID, <namespace>_<name>_<group>_<kind>."""
    ns, rest = entry_id.split("_", 1)
    rest, kind = rest.rsplit("_", 1)
    name, group = rest.rsplit("_", 1)
    return ns, name, group, kind


def pending_revision(api: API, k: dict[str, Any]) -> str | None:
    """The source's revision when the Kustomization has not applied it yet, None when it has."""
    ref = (k.get("spec") or {}).get("sourceRef") or {}
    group = (ref.get("apiVersion") or "source.toolkit.fluxcd.io/v1").rpartition("/")[0]
    try:
        res = api.resource(f"{group}/{ref.get('kind', '')}")
    except SystemExit:
        return None
    source = api.find(res.path(ref.get("namespace") or k["metadata"].get("namespace", ""), ref.get("name", ""))) or {}
    revision = str(((source.get("status") or {}).get("artifact") or {}).get("revision", ""))
    applied = str((k.get("status") or {}).get("lastAppliedRevision", ""))
    return revision if revision and revision != applied else None


def release_effect(live: dict[str, Any] | None, *, prune: bool, force: bool, deleting: bool, pending: str | None) -> str | None:
    """What reconciling a released Kustomization would do to an object of its inventory that destroys it or makes it
    anew, None for an apply that keeps it."""
    if prune and deleting:
        return "pruned with the Kustomization being deleted"
    if live is None:
        return "created anew (it is gone)"
    if force:
        return "recreated where a field it cannot change differs (spec.force)"
    if pending:
        return f"pruned, if revision {pending}, not applied yet, drops it"
    return None


def diff_gate(api: API, args: argparse.Namespace) -> int:
    protection = Protection(api, args.stamp_label, args.protected_kind, args.protected_category)
    blocked: dict[str, dict[str, str]] = {}
    differences: dict[str, dict[str, str]] = {}
    for k in kustomizations(api, args):
        if k.get("missing"):
            blocked[key(k)] = {"(Kustomization)": "no such Kustomization"}
            continue
        spec = k.get("spec") or {}
        prune, force = bool(spec.get("prune")), bool(spec.get("force"))
        deleting = bool(k["metadata"].get("deletionTimestamp"))
        pending = pending_revision(api, k) if prune else None
        for entry in ((k.get("status") or {}).get("inventory") or {}).get("entries") or []:
            ns, name, group, kind = parse_entry(entry["id"])
            live = protection.live(group, kind, ns, name)
            what = release_effect(live, prune=prune, force=force, deleting=deleting, pending=pending)
            label = f"{group or 'core'}/{kind} " + (f"{ns}/" if ns else "") + name
            reason = protection.why(group, kind, live) if what else None
            if what and reason:
                blocked.setdefault(key(k), {})[label] = f"would be {what}, protected by {reason}"
            elif what:
                differences.setdefault(key(k), {})[label] = f"would be {what}"
        if pending:
            differences.setdefault(key(k), {})["(source)"] = f"revision {pending} is not applied yet"
    return finish({"action": "flux-diff-gate", "blocked": blocked, "differences": differences}, ok=not blocked)


def command_line() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(prog="flux.py", description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest="command", required=True)
    ready, gate = commands.add_parser("await-ready"), commands.add_parser("diff-gate")
    for c in (ready, gate):
        c.add_argument("--credentials", required=True)
        c.add_argument("--namespace", default="flux-system")
        c.add_argument("--name", nargs="*", action="extend", default=[])
        c.add_argument("--selector", default="")
    ready.add_argument("--revision", default="")
    ready.add_argument("--timeout", default="10m")
    gate.add_argument("--stamp-label", required=True)
    gate.add_argument("--protected-category", nargs="*", action="extend", default=[])
    gate.add_argument("--protected-kind", nargs="*", action="extend", default=[])
    return parser


def main(argv: list[str]) -> int:
    args = command_line().parse_args(argv)
    api = API.from_binding(args.credentials)
    return await_ready(api, args) if args.command == "await-ready" else diff_gate(api, args)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
