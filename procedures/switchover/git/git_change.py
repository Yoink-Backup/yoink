"""The switchover action git-commit-and-wait of procedures/switchover/git (its recipe): asks a configuration manager
for a change where it reads its desired state, as a commit to its Git repository, and waits until the manager reports
it applied. It runs git in the upstream Python image that ships it, reaches the repository over HTTPS with a binding of
the format git-https (--repository <directory>: the files url, username and password) and the cluster with a binding
of the format kubernetes-api (--credentials <directory>).

  run|check|undo --repository <dir> --credentials <dir> --branch <branch> --path <path> [--template <text>]
                 [--value <name>=<value>...] [--message <text>] [--review-branch <branch>]
                 [--review-request gitlab|github [--review-label <label>...] [--review-description <text>]
                  [--review-project <path>] [--forge-api <url>]]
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

With --review-request it also opens a merge request (GitLab) or pull request (GitHub) of --review-branch into --branch
with the --review-label labels and the description --review-description (string.Template with the --value values, as
the template), or finds the open one a run before opened and sets that description on it when it differs, through the
forge's API (--forge-api, by
default the clone URL's host's) and the repository binding's key apiToken, else its password. While it waits it prints
where it is to standard error, at once and then every minute: the request to merge, or what the cluster reports.

A configuration manager looks at its repository only every few minutes. Once --branch holds the change, and again every
minute while it waits, the action asks the manager to look now, with the annotation the manager's own CLI sets: an Argo
CD Application gets argocd.argoproj.io/refresh=normal (argocd app get --refresh), a Flux Kustomization and the source
its spec.sourceRef names get reconcile.fluxcd.io/requestedAt (flux reconcile kustomization --with-source). A request
the cluster refuses is printed to standard error and changes nothing else; the object of any other --wait-resource is
only read.

It writes its summary to /work/out/summary.json and exits 1 when the change was not applied in time."""

# a script of a runtime, not a package, which runs the image's git
# ruff: noqa: INP001, S603, S607

from __future__ import annotations

import argparse
import base64
import json
import os
import re
import shutil
import subprocess
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path
from string import Template
from typing import TYPE_CHECKING, Any
from urllib.parse import quote, urlencode, urlparse

from kube import API, APIError, duration, finish, lookup, read_record, record_entry, recorded, wait, write_record

if TYPE_CHECKING:
    from collections.abc import Callable

CHECKOUT = Path("/tmp/repository")  # noqa: S108 (the step's own scratch directory)
SHA = re.compile(r"\b[0-9a-f]{40}\b")
# an Argo CD Application's applied commit, and with several sources (spec.sources) the list of them, one per source
SINGLE_SOURCE, MULTI_SOURCE = "status.sync.revision", "status.sync.revisions"
PUSH_ATTEMPTS = 5
# how often a wait prints where it is, in seconds
PROGRESS_INTERVAL = 60
FORGE_TIMEOUT = 30
# how often, in seconds, the wait for the cluster asks the configuration manager to look at the repository again
REFRESH_INTERVAL = 60
ARGO_CD_APPLICATIONS = "argoproj.io/applications"
FLUX_KUSTOMIZATIONS = "kustomize.toolkit.fluxcd.io/kustomizations"
# the resource of each kind of source a Flux Kustomization's spec.sourceRef names
FLUX_SOURCES = {
    "GitRepository": "source.toolkit.fluxcd.io/gitrepositories",
    "OCIRepository": "source.toolkit.fluxcd.io/ocirepositories",
    "Bucket": "source.toolkit.fluxcd.io/buckets",
}
# a forge records a push only after the push answered, so a review request of a branch just pushed may find no such
# branch yet: it is asked for again every BRANCH_RETRY_INTERVAL seconds, BRANCH_ATTEMPTS times in all
BRANCH_RETRY_INTERVAL = 5
BRANCH_ATTEMPTS = 24
# the HTTP statuses with which GitLab and GitHub refuse a review request of a source branch they do not know
GITLAB_INVALID, GITHUB_UNPROCESSABLE = 400, 422


class ForgeError(SystemExit):
    """A forge's refusal: its HTTP status and the start of its answer."""

    def __init__(self, method: str, path: str, status: int, detail: str) -> None:
        super().__init__(f"the forge answered {method} {path} with {status}: {detail}")
        self.status, self.detail = status, detail


class Repository:
    """A partial clone of the repository's branch, every git command authenticated by an HTTP header."""

    def __init__(self, binding: str, branch: str) -> None:
        d = Path(binding)
        self.url = (d / "url").read_text(encoding="utf-8").strip()
        user = (d / "username").read_text(encoding="utf-8").strip()
        password = (d / "password").read_text(encoding="utf-8").strip()
        api_token = d / "apiToken"
        # the forge API's token: the binding's apiToken, else the password that pushes
        self.api_token = api_token.read_text(encoding="utf-8").strip() if api_token.is_file() else password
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


def project_of(url: str) -> str:
    """The repository's path on its forge, from its clone URL: group/project without .git."""
    path = urlparse(url).path.strip("/")
    return path.removesuffix(".git")


def forge_api(forge: str, url: str) -> str:
    """The forge's API base URL for a clone URL: GitLab's /api/v4, github.com's api.github.com, and a GitHub Enterprise
    server's /api/v3."""
    parsed = urlparse(url)
    base = f"{parsed.scheme}://{parsed.netloc.rpartition('@')[2]}"
    if forge == "gitlab":
        return base + "/api/v4"
    if parsed.hostname == "github.com":
        return "https://api.github.com"
    return base + "/api/v3"


class Forge:
    """The forge's API, signed in with a bearer token, which opens a review request of one branch into another: a
    GitLab merge request or a GitHub pull request."""

    def __init__(self, kind: str, api: str, project: str, token: str) -> None:
        self.kind, self.api, self.project, self.token = kind, api.rstrip("/"), project, token

    def call(self, method: str, path: str, body: Any = None) -> Any:
        data = None if body is None else json.dumps(body).encode()
        request = urllib.request.Request(self.api + path, data=data, method=method)  # noqa: S310 (the forge's URL)
        request.add_header("Authorization", f"Bearer {self.token}")
        request.add_header("Accept", "application/vnd.github+json" if self.kind == "github" else "application/json")
        if data is not None:
            request.add_header("Content-Type", "application/json")
        try:
            with urllib.request.urlopen(request, timeout=FORGE_TIMEOUT) as response:  # noqa: S310
                return json.loads(response.read() or b"null")
        except urllib.error.HTTPError as e:
            raise ForgeError(method, path, e.code, e.read(2048).decode(errors="replace")) from None
        except OSError as e:
            raise SystemExit(f"the forge did not answer {method} {path}: {e}") from None

    def request(self, source: str, target: str, title: str, labels: list[str], description: str) -> str:
        """Opens the review request of source into target with labels and description, or finds the open one and adds
        the labels it lacks and the description when it differs (none is set when description is empty); returns its
        web URL."""
        if self.kind == "gitlab":
            base = f"/projects/{quote(self.project, safe='')}/merge_requests"
            query = urlencode({"source_branch": source, "target_branch": target, "state": "opened"})
            found = self.call("GET", f"{base}?{query}")
            if found:
                mr = found[0]
                change: dict[str, str] = {}
                if set(labels) - set(mr.get("labels") or []):
                    change["add_labels"] = ",".join(labels)
                if description and mr.get("description") != description:
                    change["description"] = description
                if change:
                    mr = self.call("PUT", f"{base}/{mr['iid']}", change)
                return str(mr["web_url"])
            body = {"source_branch": source, "target_branch": target, "title": title, "labels": ",".join(labels)}
            if description:
                body["description"] = description
            return str(self.opened(source, lambda: self.call("POST", base, body))["web_url"])
        base = f"/repos/{self.project}"
        owner = self.project.split("/", 1)[0]
        query = urlencode({"head": f"{owner}:{source}", "base": target, "state": "open"})
        found = self.call("GET", f"{base}/pulls?{query}")
        body = {"head": source, "base": target, "title": title}
        if description:
            body["body"] = description
        pr = found[0] if found else self.opened(source, lambda: self.call("POST", f"{base}/pulls", body))
        if description and pr.get("body") != description:
            pr = self.call("PATCH", f"{base}/pulls/{pr['number']}", {"body": description})
        have = {label["name"] if isinstance(label, dict) else label for label in pr.get("labels") or []}
        if set(labels) - have:
            self.call("POST", f"{base}/issues/{pr['number']}/labels", {"labels": labels})
        return str(pr["html_url"])

    def opened(self, source: str, create: Callable[[], Any]) -> Any:
        """Opens a review request with create, asking again while the forge does not know the source branch yet."""
        for attempt in range(1, BRANCH_ATTEMPTS + 1):
            try:
                return create()
            except ForgeError as e:
                if not self.unknown_branch(e):
                    raise
                if attempt == BRANCH_ATTEMPTS:
                    raise SystemExit(
                        f"the forge does not know the branch {source} {BRANCH_ATTEMPTS} times after its push: {e}"
                    ) from None
                sys.stderr.write(f"the forge does not know the branch {source} yet, asking again\n")
                time.sleep(BRANCH_RETRY_INTERVAL)
        raise AssertionError("unreachable")

    def unknown_branch(self, e: ForgeError) -> bool:
        """Whether the forge refused a review request for a source branch it does not know: GitLab's 400 on
        source_branch, GitHub's 422 on the field head."""
        if self.kind == "gitlab":
            return e.status == GITLAB_INVALID and "source_branch" in e.detail
        return e.status == GITHUB_UNPROCESSABLE and '"head"' in e.detail


class Progress:
    """Prints where a wait is to standard error, which reaches the person who runs the switchover: at the first look,
    then at most every PROGRESS_INTERVAL seconds."""

    def __init__(self, timeout: float) -> None:
        self.start, self.timeout, self.last = time.monotonic(), timeout, None

    def note(self, what: str) -> None:
        now = time.monotonic()
        if self.last is not None and now - self.last < PROGRESS_INTERVAL:
            return
        self.last = now
        waited = int(now - self.start)
        sys.stderr.write(f"{what}: {waited // 60}m{waited % 60:02d}s of {int(self.timeout) // 60}m\n")
        sys.stderr.flush()


class Refresh:
    """Asks the configuration manager of the object the wait reads to look at its repository now (see the module's
    docstring): at the first call, then at most every REFRESH_INTERVAL seconds."""

    def __init__(self, api: API, args: argparse.Namespace) -> None:
        self.api, self.args, self.last = api, args, None

    def __call__(self) -> None:
        now = time.monotonic()
        if self.last is not None and now - self.last < REFRESH_INTERVAL:
            return
        self.last = now
        try:
            self.ask()
        except (APIError, SystemExit) as e:
            target = f"{self.args.wait_resource} {self.args.wait_namespace}/{self.args.wait_name}"
            sys.stderr.write(f"could not ask for a refresh of {target}, waiting on: {e}\n")
            sys.stderr.flush()

    def ask(self) -> None:
        resource, namespace, name = self.args.wait_resource, self.args.wait_namespace, self.args.wait_name
        if resource == ARGO_CD_APPLICATIONS:
            self.annotate(resource, namespace, name, {"argocd.argoproj.io/refresh": "normal"})
        elif resource == FLUX_KUSTOMIZATIONS:
            requested = {"reconcile.fluxcd.io/requestedAt": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}
            obj = self.api.find(self.api.resource(resource).path(namespace, name)) or {}
            ref = (obj.get("spec") or {}).get("sourceRef") or {}
            if ref.get("kind") in FLUX_SOURCES and ref.get("name"):
                self.annotate(FLUX_SOURCES[ref["kind"]], ref.get("namespace") or namespace, ref["name"], requested)
            self.annotate(resource, namespace, name, requested)

    def annotate(self, resource: str, namespace: str, name: str, annotations: dict[str, str]) -> None:
        path = self.api.resource(resource).path(namespace, name)
        self.api.request("PATCH", path, {"metadata": {"annotations": annotations}}, "application/merge-patch+json")


def render(args: argparse.Namespace) -> str:
    """The file's new content: the template with the values."""
    return substitute(args.template, args, "template")


def substitute(text: str, args: argparse.Namespace, what: str) -> str:
    """text (string.Template) with the --value values; what names it in the refusal of a value not given."""
    values = {}
    for pair in args.value:
        name, sep, value = pair.partition("=")
        if not sep:
            raise SystemExit(f"--value takes <name>=<value>, not {pair!r}")
        values[name] = value
    try:
        return Template(text).substitute(values)
    except (KeyError, ValueError) as e:
        raise SystemExit(f"the {what} names a value that is not given or is malformed: {e}") from None


def holding(repo: Repository, path: str, content: str | None, timeout: float, note: Callable[[], None]) -> tuple[bool, str]:
    """Waits until the branch holds the content at path; returns whether it did and the branch's head then. Each look
    that finds it not yet held calls note, which says where the wait is. A look whose fetch fails (the Git server did not
    answer for a moment) says why and counts as not held yet: the wait lasts until its timeout, not its first error."""
    failed: list[str] = []

    def attempt() -> tuple[bool, str]:
        try:
            head = repo.fetch(repo.branch)
        except SystemExit as e:
            if not failed or failed[-1] != str(e):
                sys.stderr.write(f"could not fetch {repo.branch}, looking again: {e}\n")
                sys.stderr.flush()
            failed.append(str(e))
            note()
            return False, ""
        failed.clear()
        held = repo.content(head, path) == content
        if not held:
            note()
        return held, head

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
    """Asks for the file's new content, opens the review request when asked, and waits until the branch holds it and
    the cluster applied it, noting where it is meanwhile."""
    repo = Repository(args.repository, args.branch)
    head = repo.fetch(args.branch)
    summary = {"branch": args.branch, "path": args.path}
    progress = Progress(max(deadline - time.monotonic(), 0))
    merge = args.review_branch
    if repo.content(head, args.path) != content:
        to = args.review_branch or args.branch
        summary["commit"] = repo.commit_and_push(args.path, content, args.message, to)
        summary["pushedTo"] = to
        if args.review_request:
            project = args.review_project or project_of(repo.url)
            forge = Forge(
                args.review_request, args.forge_api or forge_api(args.review_request, repo.url), project, repo.api_token
            )
            title = args.message.splitlines()[0]
            summary["request"] = forge.request(args.review_branch, args.branch, title, args.review_label, args.description)
            merge = f"{args.review_branch} ({summary['request']})"
            sys.stderr.write(f"opened {summary['request']}: merge {args.review_branch} into {args.branch}\n")
    what = f"waiting for {args.branch} to hold {args.path} from {merge}"
    held, head = holding(repo, args.path, content, max(deadline - time.monotonic(), 0), lambda: progress.note(what))
    if not held:
        return False, summary | {"waiting": f"{args.branch} does not hold the change yet (merge {merge})"}
    summary["revision"] = head
    refresh = Refresh(api, args) if api is not None and args.wait_resource else None

    def attempt() -> tuple[bool, str]:
        if refresh is not None:
            refresh()
        applied, seen = reported(api, repo, head, args)
        if not applied:
            target = f"{args.wait_resource} {args.wait_namespace}/{args.wait_name}"
            progress.note(f"waiting for {target} to report {head} or later (reports {seen})")
        return applied, seen

    applied, seen = wait(max(deadline - time.monotonic(), 0), attempt, interval=5)
    summary["reported"] = seen
    if not applied:
        summary["waiting"] = f"{args.wait_resource} {args.wait_namespace}/{args.wait_name} reports {seen}, not {head} or later"
    return applied, summary


def main(argv: list[str]) -> int:
    args = command_line().parse_args(argv)
    if args.mode != "undo" and not args.path:
        raise SystemExit("run and check need --path")
    if args.review_request and not args.review_branch:
        raise SystemExit("--review-request needs --review-branch, the branch the request merges")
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
        args.description = substitute(args.review_description, args, "review description")
        repo = Repository(args.repository, args.branch)
        before = repo.content(repo.fetch(args.branch), args.path)
        if before != content:
            # a repeated run with other content finds an earlier run's change on the branch: its record stays
            earlier = recorded()
            if earlier is None or (earlier.get("branch"), earlier.get("path")) != (args.branch, args.path):
                earlier = None
            entry = record_entry(earlier, before, content, lambda now, written: now == written)
            write_record({"branch": args.branch, "path": args.path} | entry)
        ok, summary = change(api, args, content, deadline)
        return finish({"action": "git-commit-and-wait"} | summary, ok=ok)
    record = read_record()
    repo = Repository(args.repository, record["branch"])
    now = repo.content(repo.fetch(record["branch"]), record["path"])
    if now not in [*record["writes"], record["before"]]:
        summary = {"action": "git-commit-and-wait", "refused": f"{record['path']} changed since the run; put it back by hand"}
        return finish(summary, ok=False)
    message = args.message or f"Switchover: change {record['path']}"
    args.branch, args.path, args.message = record["branch"], record["path"], f"Undo: {message}"
    args.description = ""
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
    parser.add_argument("--review-request", default="", choices=("", "gitlab", "github"))
    parser.add_argument("--review-label", nargs="*", action="extend", default=[])
    parser.add_argument("--review-description", default="")
    parser.add_argument("--review-project", default="")
    parser.add_argument("--forge-api", default="")
    parser.add_argument("--wait-resource", default="")
    parser.add_argument("--wait-namespace", default="")
    parser.add_argument("--wait-name", default="")
    parser.add_argument("--revision-field", default="")
    parser.add_argument("--timeout", default="15m")
    return parser


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
