#!/usr/bin/env python3
"""Export the tracked tree of one commit as a fresh repository with a single commit, ready to publish.

The public repository starts without this repository's history: its first commit holds the tree of one commit here
(`git archive`) and nothing else, made by the identity given with --author, which is set in the new clone only, with
SSH signing (user.signingkey, gpg.format ssh, commit.gpgsign) unless --no-sign. Before it commits, every public gate runs
on the exported tree and any failure refuses the export: check_public_tree.py, check_terms.py with the hosting's
forbidden terms (--terms-file) and gitleaks over the files (refused when gitleaks is not installed, unless
--no-gitleaks). Nothing is left out silently: a file that must not be public fails a gate. The one change the export
makes is the start of the public history: CHANGELOG.md holds only the heading `## [Unreleased]`, and the changelog
fragments of changelog.d are left out, since this repository's releases and pending entries are its own history. The script never pushes; it
prints the commands that do.

Usage: scripts/export_public.py --target <dir> --author "<name> <<email>>" --terms-file <file>
       [--commit <commit>] (--signing-key <key> [--ssh-program <program>] | --no-sign) [--no-gitleaks]
       [--remote <url>]
"""

from __future__ import annotations

import argparse
import io
import re
import shutil
import subprocess
import sys
import tarfile
from dataclasses import dataclass
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_public_tree
import check_terms
from changelog import UNRELEASED

ROOT = Path(__file__).resolve().parent.parent
BRANCH = "main"
MESSAGE = "Initial commit"
REMOTE = "git@github.com:Yoink-Backup/yoink.git"
IDENTITY = re.compile(r"^(?P<name>[^<>]+?)\s*<(?P<email>[^<>\s]+@[^<>\s]+)>$")


class ExportError(Exception):
    """A refused export."""


@dataclass(frozen=True)
class Options:
    """How to export: the commit's identity (`Name <email>`), the hosting's forbidden terms, the SSH key that signs (None:
    unsigned), the program that signs with it, and whether gitleaks must run."""

    author: str
    terms_file: Path
    signing_key: str | None
    ssh_program: str | None = None
    gitleaks: bool = True


def git(*arguments: str, cwd: Path, data: bytes | None = None) -> bytes:
    executable = shutil.which("git")
    if executable is None:
        msg = "git is not installed"
        raise ExportError(msg)
    result = subprocess.run([executable, *arguments], cwd=cwd, input=data, capture_output=True, check=False)
    if result.returncode != 0:
        msg = f"git {' '.join(arguments)}: {result.stderr.decode(errors='replace').strip()}"
        raise ExportError(msg)
    return result.stdout


def identity(author: str) -> tuple[str, str]:
    """The name and e-mail address of `Name <email>`."""
    match = IDENTITY.match(author.strip())
    if not match:
        msg = f"--author {author!r} is not of the form 'Name <email>'"
        raise ExportError(msg)
    return match.group("name"), match.group("email")


def extract(source: Path, commit: str, target: Path) -> None:
    """The commit's tracked tree, written into target."""
    archive = git("archive", "--format=tar", commit, cwd=source)
    with tarfile.open(fileobj=io.BytesIO(archive)) as tar:
        tar.extractall(target, filter="data")


def configure(target: Path, name: str, email: str, signing_key: str | None, ssh_program: str | None) -> None:
    """The new clone's own identity and, with a key, its SSH signing; nothing global is touched."""
    git("config", "user.name", name, cwd=target)
    git("config", "user.email", email, cwd=target)
    if signing_key is None:
        git("config", "commit.gpgsign", "false", cwd=target)
        return
    git("config", "user.signingkey", signing_key, cwd=target)
    git("config", "gpg.format", "ssh", cwd=target)
    git("config", "commit.gpgsign", "true", cwd=target)
    if ssh_program:
        git("config", "gpg.ssh.program", ssh_program, cwd=target)


def gates(target: Path, terms_file: Path, *, gitleaks: bool) -> list[str]:
    """The failures of the public gates on the exported, staged tree; empty when every gate passes."""
    failures = [f"{f.path}:{f.line}: {f.kind} {f.text}" for f in check_public_tree.findings(target)]
    try:
        terms = check_terms.read_terms(terms_file, {}, check_terms.VARIABLE)
    except ValueError as error:
        return [*failures, f"{terms_file}: {error}"]
    if not terms:
        failures.append(f"no forbidden terms in {terms_file}")
    failures += [f"{f.path}:{f.line}: forbidden term {f.term}" for f in check_terms.findings(target, terms)]
    if gitleaks:
        executable = shutil.which("gitleaks")
        if executable is None:
            failures.append("gitleaks is not installed (pass --no-gitleaks only where it cannot run)")
        else:
            result = subprocess.run(
                [executable, "dir", "--redact", "--no-banner", str(target)], capture_output=True, text=True, check=False
            )
            if result.returncode != 0:
                failures.append(f"gitleaks found secrets: {result.stdout.strip()} {result.stderr.strip()}".strip())
    return failures


def start_history(target: Path) -> None:
    """Start the public history: CHANGELOG.md holds only the heading of no release (changelog.UNRELEASED), and the
    changelog fragments go, since this repository's releases and pending entries are its own history."""
    (target / "CHANGELOG.md").write_text(f"# Changelog\n\n{UNRELEASED}\n", encoding="utf-8")
    fragments = target / "changelog.d"
    if fragments.is_dir():
        shutil.rmtree(fragments)
    git("add", "-A", cwd=target)
    print(f"the public history starts: CHANGELOG.md holds only {UNRELEASED!r}, changelog.d is left out")


def export(source: Path, commit: str, target: Path, options: Options) -> str:
    """The exported repository's one commit; raises ExportError when the export is refused."""
    name, email = identity(options.author)
    if target.exists() and any(target.iterdir()):
        msg = f"{target} exists and is not empty"
        raise ExportError(msg)
    target.mkdir(parents=True, exist_ok=True)
    resolved = git("rev-parse", "--verify", f"{commit}^{{commit}}", cwd=source).decode().strip()
    git("init", "-q", "-b", BRANCH, str(target), cwd=source)
    extract(source, resolved, target)
    git("add", "-A", cwd=target)
    tracked = git("ls-tree", "-r", "-z", "--name-only", resolved, cwd=source).split(b"\0")
    exported = git("ls-files", "-z", cwd=target).split(b"\0")
    if sorted(tracked) != sorted(exported):
        msg = "the archive differs from the commit's tree (export-ignore or export-subst attributes?)"
        raise ExportError(msg)
    start_history(target)
    failures = gates(target, options.terms_file, gitleaks=options.gitleaks)
    if failures:
        msg = "the public gates refuse the export:\n" + "\n".join(failures)
        raise ExportError(msg)
    configure(target, name, email, options.signing_key, options.ssh_program)
    git("commit", "-q", "-s", "-m", MESSAGE, cwd=target)
    head = git("rev-parse", "HEAD", cwd=target).decode().strip()
    if git("rev-list", "--count", "HEAD", cwd=target).decode().strip() != "1":
        msg = "the export holds more than one commit"
        raise ExportError(msg)
    return head


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0] if __doc__ else None)
    parser.add_argument("--target", type=Path, required=True)
    parser.add_argument("--author", required=True, help="the identity of the commit: 'Name <email>'")
    parser.add_argument("--terms-file", type=Path, required=True, help="the hosting's forbidden terms (check_terms.py)")
    parser.add_argument("--commit", default="HEAD")
    parser.add_argument("--source", type=Path, default=ROOT)
    signing = parser.add_mutually_exclusive_group(required=True)
    signing.add_argument("--signing-key", help="the SSH public key (or its file) that signs the commit")
    signing.add_argument("--no-sign", action="store_true", help="an unsigned commit, for tests only")
    parser.add_argument("--ssh-program", help="the program that signs with the key (gpg.ssh.program)")
    parser.add_argument("--no-gitleaks", action="store_true")
    parser.add_argument("--remote", default=REMOTE)
    arguments = parser.parse_args(argv)
    try:
        options = Options(
            arguments.author,
            arguments.terms_file,
            None if arguments.no_sign else arguments.signing_key,
            arguments.ssh_program,
            gitleaks=not arguments.no_gitleaks,
        )
        head = export(arguments.source, arguments.commit, arguments.target, options)
    except ExportError as error:
        print(f"ERROR {error}", file=sys.stderr)
        return 1
    print(f"exported {arguments.commit} as the single commit {head} on {BRANCH} in {arguments.target}")
    print("publish it with:")
    print(
        f"  git -C {arguments.target} remote add origin {arguments.remote} && git -C {arguments.target} push -u origin {BRANCH}"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
