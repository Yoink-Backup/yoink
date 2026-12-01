"""The switchover action git-commit-and-wait of procedures/switchover/git (manifests.yaml): asks a configuration manager
for a change where it reads its desired state, as a commit to its Git repository, and waits until the manager reports
it applied. It runs git in the upstream Python image that ships it, reaches the repository over HTTPS with a binding of
the format git-https (--repository <directory>: the files url, username and password) and the cluster with a binding
of the format kubernetes-api (--credentials <directory>).

  run|check|undo --repository <dir> --credentials <dir> --branch <branch> --path <path> [--template <text>]
                 [--value <name>=<value>...] [--message <text>] [--review-branch <branch>]
                 [--wait-resource <group>/<resource> --wait-namespace <ns> --wait-name <name> --revision-field <path>]
                 --timeout <duration>

run renders the template (string.Template: ${name} takes a --value) into the file at --path, and commits and pushes it
to --branch, or to --review-branch for a person to merge (by any merge method) into --branch, and then waits until
--branch holds the content. It records the file's content before, ahead of the push, at /work/record.json. Then it
waits until the cluster object --wait-resource names reports, in --revision-field, a commit of --branch that holds the
change (the commit itself or a later one): an Argo CD Application's status.sync.revision, a Flux Kustomization's
status.lastAppliedRevision. A field that holds a list counts when any of its commits does; an Application with several
sources reports status.sync.revisions instead, which status.sync.revision then reads. check exits 0 when --branch holds
the content and the cluster reports it applied. undo puts the content before back the same way, unless someone changed
the file since run.

It writes its summary to /work/out/summary.json and exits 1 when the change was not applied in time."""

# a script of a runtime, not a package, which runs the image's git
# ruff: noqa: INP001, S603, S607

from __future__ import annotations

import argparse
import base64
import os
import re
import shutil
import subprocess
import sys
import time
from pathlib import Path
from string import Template

from kube import API, duration, finish, lookup, read_record, wait, write_record

CHECKOUT = Path("/tmp/repository")  # noqa: S108 (the step's own scratch directory)
SHA = re.compile(r"\b[0-9a-f]{40}\b")
# an Argo CD Application's applied commit, and with several sources (spec.sources) the list of them, one per source
SINGLE_SOURCE, MULTI_SOURCE = "status.sync.revision", "status.sync.revisions"
PUSH_ATTEMPTS = 5


class Repository:
    """A partial clone of the repository's branch, every git command authenticated by an HTTP header."""

    def __init__(self, binding: str, branch: str) -> None:
        d = Path(binding)
        self.url = (d / "url").read_text(encoding="utf-8").strip()
        user = (d / "username").read_text(encoding="utf-8").strip()
        password = (d / "password").read_text(encoding="utf-8").strip()
        token = base64.b64encode(f"{user}:{password}".encode()).decode()
        self.header = f"http.extraHeader=Authorization: Basic {token}"
        self.branch = branch
        self.env = os.environ | {"HOME": "/tmp", "GIT_TERMINAL_PROMPT": "0"}  # noqa: S108
        shutil.rmtree(CHECKOUT, ignore_errors=True)
        self.git("clone", "--quiet", "--filter=blob:none", "--branch", branch, self.url, str(CHECKOUT), cwd=Path("/tmp"))  # noqa: S108
        self.git("config", "user.name", "Yoink switchover")
        self.git("config", "user.email", "switchover@yoink.invalid")

    def git(self, *args: str, cwd: Path | None = None, check: bool = True) -> subprocess.CompletedProcess[str]:
        done = subprocess.run(
            ["git", "-c", self.header, *args], cwd=cwd or CHECKOUT, env=self.env, capture_output=True, text=True, check=False
        )
        if check and done.returncode:
            # git's own message only: the header never reaches standard error
            raise SystemExit(f"git {args[0]}: {done.stderr.strip()}")
        return done

    def fetch(self, branch: str) -> str:
        """Fetches a branch and returns its head."""
        self.git("fetch", "--quiet", "origin", f"+refs/heads/{branch}:refs/remotes/origin/{branch}")
        return self.git("rev-parse", f"origin/{branch}").stdout.strip()

    def content(self, rev: str, path: str) -> str | None:
        done = self.git("show", f"{rev}:{path}", check=False)
        return done.stdout if done.returncode == 0 else None

    def contains(self, ancestor: str, rev: str) -> bool:
        """Whether rev is ancestor or a later commit of it, fetching rev when the clone lacks it."""
        if self.git("cat-file", "-e", f"{rev}^{{commit}}", check=False).returncode:
            self.git("fetch", "--quiet", "origin", rev, check=False)
        return self.git("merge-base", "--is-ancestor", ancestor, rev, check=False).returncode == 0

    def commit_and_push(self, path: str, content: str | None, message: str, to: str) -> str:
        """Commits the file's new content (None removes it) on top of the branch and pushes it to the branch to,
        rebasing onto a branch that moved meanwhile; returns the commit."""
        for _ in range(PUSH_ATTEMPTS):
            base = self.fetch(self.branch)
            self.git("checkout", "--quiet", "--force", "-B", "switchover", base)
            file = CHECKOUT / path
            if content is None:
                self.git("rm", "--quiet", "--", path)
            else:
                file.parent.mkdir(parents=True, exist_ok=True)
                file.write_text(content, encoding="utf-8")
                self.git("add", "--", path)
            self.git("commit", "--quiet", "--message", message)
            commit = self.git("rev-parse", "HEAD").stdout.strip()
            force = ["--force"] if to != self.branch else []
            if self.git("push", "--quiet", *force, "origin", f"HEAD:refs/heads/{to}", check=False).returncode == 0:
                return commit
            time.sleep(2)
        raise SystemExit(f"the push to {to} was rejected {PUSH_ATTEMPTS} times")


def render(args: argparse.Namespace) -> str:
    values = {}
    for pair in args.value:
        name, sep, value = pair.partition("=")
        if not sep:
            raise SystemExit(f"--value takes <name>=<value>, not {pair!r}")
        values[name] = value
    try:
        return Template(args.template).substitute(values)
    except (KeyError, ValueError) as e:
        raise SystemExit(f"the template names a value that is not given or is malformed: {e}") from None


def holding(repo: Repository, path: str, content: str | None, timeout: float) -> tuple[bool, str]:
    """Waits until the branch holds the content at path; returns whether it did and the branch's head then."""

    def attempt() -> tuple[bool, str]:
        head = repo.fetch(repo.branch)
        return repo.content(head, path) == content, head

    return wait(timeout, attempt, interval=5)


def reported(api: API | None, repo: Repository, revision: str, args: argparse.Namespace) -> tuple[bool, str]:
    """Whether the cluster object reports a commit that holds revision, and what it reports."""
    if not args.wait_resource:
        return True, "(no wait)"
    if api is None:
        raise SystemExit("--wait-resource needs --credentials")
    res = api.resource(args.wait_resource)
    obj = api.find(res.path(args.wait_namespace, args.wait_name)) or {}
    present, value = lookup(obj, args.revision_field)
    if not present and args.revision_field == SINGLE_SOURCE:
        # an Argo CD Application with several sources reports one revision per source
        _, value = lookup(obj, MULTI_SOURCE)
    if isinstance(value, list):
        # a commit of any source counts; another source's repository holds commits this one lacks
        found = [sha for item in value for sha in SHA.findall(str(item or ""))]
        return any(repo.contains(revision, sha) for sha in found), str(value)
    found = SHA.findall(str(value or ""))
    return bool(found) and repo.contains(revision, found[-1]), str(value)


def change(api: API | None, args: argparse.Namespace, content: str | None, deadline: float) -> tuple[bool, dict[str, str]]:
    """Asks for the file's new content and waits until the branch holds it and the cluster applied it."""
    repo = Repository(args.repository, args.branch)
    head = repo.fetch(args.branch)
    summary = {"branch": args.branch, "path": args.path}
    if repo.content(head, args.path) != content:
        to = args.review_branch or args.branch
        summary["commit"] = repo.commit_and_push(args.path, content, args.message, to)
        summary["pushedTo"] = to
    held, head = holding(repo, args.path, content, max(deadline - time.monotonic(), 0))
    if not held:
        return False, summary | {"waiting": f"{args.branch} does not hold the change yet (merge {args.review_branch})"}
    summary["revision"] = head

    def attempt() -> tuple[bool, str]:
        return reported(api, repo, head, args)

    applied, seen = wait(max(deadline - time.monotonic(), 0), attempt, interval=5)
    summary["reported"] = seen
    if not applied:
        summary["waiting"] = f"{args.wait_resource} {args.wait_namespace}/{args.wait_name} reports {seen}, not {head} or later"
    return applied, summary


def main(argv: list[str]) -> int:
    args = command_line().parse_args(argv)
    if args.mode != "undo" and not args.path:
        raise SystemExit("run and check need --path")
    deadline = time.monotonic() + duration(args.timeout)
    api = API.from_binding(args.credentials) if args.wait_resource else None
    if args.mode == "check":
        repo = Repository(args.repository, args.branch)
        head = repo.fetch(args.branch)
        held = repo.content(head, args.path) == render(args)
        applied, seen = reported(api, repo, head, args) if held else (False, "")
        return finish({"action": "git-commit-and-wait", "holds": held, "reported": seen}, ok=held and applied)
    if args.mode == "run":
        args.message = args.message or f"Switchover: change {args.path}"
        content = render(args)
        repo = Repository(args.repository, args.branch)
        before = repo.content(repo.fetch(args.branch), args.path)
        if before != content:
            write_record({"branch": args.branch, "path": args.path, "before": before, "after": content})
        ok, summary = change(api, args, content, deadline)
        return finish({"action": "git-commit-and-wait"} | summary, ok=ok)
    record = read_record()
    repo = Repository(args.repository, record["branch"])
    now = repo.content(repo.fetch(record["branch"]), record["path"])
    if now not in {record["after"], record["before"]}:
        summary = {"action": "git-commit-and-wait", "refused": f"{record['path']} changed since the run; put it back by hand"}
        return finish(summary, ok=False)
    message = args.message or f"Switchover: change {record['path']}"
    args.branch, args.path, args.message = record["branch"], record["path"], f"Undo: {message}"
    ok, summary = change(api, args, record["before"], deadline)
    return finish({"action": "git-commit-and-wait", "undo": True} | summary, ok=ok)


def command_line() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="git_change.py", description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    parser.add_argument("mode", choices=("run", "check", "undo"))
    parser.add_argument("--repository", required=True)
    parser.add_argument("--credentials", default="")
    parser.add_argument("--branch", default="main")
    parser.add_argument("--path", default="")
    parser.add_argument("--template", default="")
    parser.add_argument("--value", nargs="*", action="extend", default=[])
    parser.add_argument("--message", default="")
    parser.add_argument("--review-branch", default="")
    parser.add_argument("--wait-resource", default="")
    parser.add_argument("--wait-namespace", default="")
    parser.add_argument("--wait-name", default="")
    parser.add_argument("--revision-field", default="")
    parser.add_argument("--timeout", default="15m")
    return parser


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
