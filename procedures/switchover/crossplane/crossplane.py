"""The switchover actions of procedures/switchover/crossplane (manifests.yaml), which read crossplane.io's managed
resources, composites and claims through the Kubernetes API of their cluster, signed in to with a binding of the format
kubernetes-api (--credentials <directory>). A selection is every object of the resources in the categories --category
names (managed by default), or of the resources --resource names, in --namespace (all when empty) that matches
--selector.

  await-ready --credentials <dir> [selection] --timeout <duration>
      waits until every selected object is Synced and Ready
  external-names --credentials <dir> [selection]
      writes the selection's external names (crossplane.io/external-name) to /work/out/external-names.json, as
      {"<group>/<Kind> [<namespace>/]<name>": "<external name>"}, for the gates that compare them later
  observe-check --credentials <dir> [selection] --expected <JSON>
      checks that every selected object is Synced, has exactly the external name the expected map (the output of
      external-names) gives it, carries no crossplane.io/external-create-pending annotation, and has no event of its
      provider creating an external resource: no object of the selection made a cloud resource anew

Each writes its summary to /work/out/summary.json and exits 1 when what it checks or waits for did not hold."""

# a script of a runtime, not a package
# ruff: noqa: INP001

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path
from typing import Any

from kube import API, condition, duration, finish, object_name, wait, write_json

EXTERNAL_NAME = "crossplane.io/external-name"
CREATE_PENDING = "crossplane.io/external-create-pending"
# the reason crossplane.io's managed reconciler records when it created an external resource
CREATED = "CreatedExternalResource"
NAMES = Path("/work/out/external-names.json")


def selection(api: API, args: argparse.Namespace) -> list[dict[str, Any]]:
    if args.resource:
        resources = [api.resource(r) for r in args.resource]
    else:
        wanted = set(args.category or ["managed"])
        resources = [r for r in api.discover() if wanted & set(r.categories)]
    objects: list[dict[str, Any]] = []
    for res in resources:
        objects += api.list_objects(res, args.namespace if res.namespaced else "", args.selector)
    return objects


def external_name(obj: dict[str, Any]) -> str | None:
    value = ((obj.get("metadata") or {}).get("annotations") or {}).get(EXTERNAL_NAME)
    return value if isinstance(value, str) else None


def not_true(obj: dict[str, Any], *kinds: str) -> str | None:
    """The first condition of the kinds that is not True, with its reason, None when all are True."""
    for kind in kinds:
        c = condition(obj, kind)
        if c is None or c.get("status") != "True":
            reason = f": {c.get('reason', '')} {c.get('message', '')}".rstrip() if c else ""
            return f"not {kind}{reason}"
    return None


def await_ready(api: API, args: argparse.Namespace) -> int:
    def attempt() -> tuple[bool, dict[str, str]]:
        states = {object_name(o): not_true(o, "Synced", "Ready") or "ready" for o in selection(api, args)}
        return bool(states) and all(s == "ready" for s in states.values()), states

    done, states = wait(duration(args.timeout), attempt)
    return finish({"action": "crossplane-await-ready", "objects": states or {"(none)": "nothing selected"}}, ok=done)


def external_names(api: API, args: argparse.Namespace) -> int:
    names = {object_name(o): external_name(o) for o in selection(api, args)}
    write_json(NAMES, names)
    unnamed = sorted(k for k, v in names.items() if v is None)
    return finish({"action": "crossplane-external-names", "count": len(names), "unnamed": unnamed, "file": str(NAMES)}, ok=True)


def created_events(api: API) -> set[tuple[str, str, str]]:
    """(kind, namespace, name) of every object an event says its provider created an external resource for."""
    out = set()
    for e in api.list_objects(api.resource("core/events")):
        if e.get("reason") == CREATED:
            o = e.get("involvedObject") or {}
            out.add((o.get("kind", ""), o.get("namespace", ""), o.get("name", "")))
    return out


def observe_check(api: API, args: argparse.Namespace) -> int:
    try:
        expected = json.loads(args.expected)
    except ValueError as e:
        raise SystemExit(f"--expected is not a JSON object: {e}") from None
    if not isinstance(expected, dict):
        raise SystemExit("--expected is a JSON object of external names")
    created = created_events(api)
    problems: dict[str, list[str]] = {}
    objects = selection(api, args)
    for obj in objects:
        name, meta, found = object_name(obj), obj.get("metadata") or {}, []
        if why := not_true(obj, "Synced"):
            found.append(why)
        if name not in expected:
            found.append("not in the expected list: a new object")
        elif external_name(obj) != expected[name]:
            found.append(f"external name {external_name(obj)!r}, expected {expected[name]!r}")
        if CREATE_PENDING in (meta.get("annotations") or {}):
            found.append(f"annotation {CREATE_PENDING}: its provider started a create")
        if (obj.get("kind", ""), meta.get("namespace", ""), meta.get("name", "")) in created:
            found.append("an event says its provider created an external resource")
        if found:
            problems[name] = found
    seen = {object_name(o) for o in objects}
    missing = sorted(k for k in expected if k not in seen)
    summary = {"action": "crossplane-observe-check", "checked": len(objects), "problems": problems, "missing": missing}
    return finish(summary, ok=not problems and not missing)


def command_line() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="crossplane.py", description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    commands = parser.add_subparsers(dest="command", required=True)
    for name in ("await-ready", "external-names", "observe-check"):
        c = commands.add_parser(name)
        c.add_argument("--credentials", required=True)
        c.add_argument("--category", nargs="*", action="extend", default=[])
        c.add_argument("--resource", nargs="*", action="extend", default=[])
        c.add_argument("--namespace", default="")
        c.add_argument("--selector", default="")
        if name == "await-ready":
            c.add_argument("--timeout", default="10m")
        if name == "observe-check":
            c.add_argument("--expected", required=True)
    return parser


def main(argv: list[str]) -> int:
    args = command_line().parse_args(argv)
    api = API.from_binding(args.credentials)
    run = {"await-ready": await_ready, "external-names": external_names, "observe-check": observe_check}[args.command]
    return run(api, args)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
