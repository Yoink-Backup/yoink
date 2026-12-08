#!/usr/bin/env python3
"""Check that no tracked file carries what belongs to one operator's history rather than to the project: a reference to a
ticket or a decision record (a key in capitals, a dash and a number), a forge's change or issue (an exclamation mark or
a hash and a number), the hosting's provisioning repository or its tools named as such, a merge's leftover (a .orig or .rej file, a
conflict marker), an e-mail address outside the
example domains, or a host that is neither
an example, a cluster-internal name nor a public reference the project links to; and no file names, in its path or its
content, the organisations the project came from.

Those names are held only as the SHA-256 digests of their lower-case spelling (NAME_DIGESTS), so that the check names
them nowhere either: every word of a line or a path (a run of letters and digits) is hashed and compared.

The project's own counterpart of check_terms.py: that check refuses the hosting's list of names, which the repository
does not know; this one needs no list. Examples use the reserved names of RFC 2606 and RFC 6761 (`example.com`,
`*.example`, `*.test`, `*.invalid`, `localhost`); public references are the hosts in PUBLIC_HOSTS, and a new one is
added there in review. A test's fixture line that must hold such a reference, address or host carries the marker
`public-tree: fixture`; the names are checked on it all the same. Standard names with a number (`SHA-256`, `UTF-8`, `RFC-6761`) are no references.

Every finding is printed as <path>:<line>: <kind> <text>. The exit code is 1 when something was found, 0 otherwise.

A repository whose public copy is an export (scripts/export_public.py) checks with --skip-history: its changelog and
fragments are its own history, which the export replaces; the export itself and the public repository check everything.

Usage: scripts/check_public_tree.py [--root <dir>] [--skip-history]
"""

from __future__ import annotations

import argparse
import hashlib
import ipaddress
import re
import shutil
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent

# the public sites the project's documentation and code refer to; a host is public if it is one of them or below one
PUBLIC_HOSTS = (
    "age-encryption.org",
    "apache.org",
    "contributor-covenant.org",
    "developercertificate.org",
    "docs.aws.amazon.com",
    "docs.renovatebot.com",
    "ghcr.io",
    "github.com",
    "yoink-backup.github.io",
    "go.dev",
    "golang.org",
    "helm.sh",
    "k8s.io",
    "kubernetes.io",
    "pypi.org",
    "s3.amazonaws.com",
    "semver.org",
    "spdx.org",
    "cyclonedx.org",
    "keepachangelog.com",
    # the SVG namespace of the documentation's figures (docs/figures), a name and no request
    "www.w3.org",
    # the Azure Blob driver's specifications, Entra ID's token endpoint and the storage service's token audience
    "learn.microsoft.com",
    "login.microsoftonline.com",
    "storage.azure.com",
    # the Google Cloud Storage driver's specifications and its XML API's endpoint
    "cloud.google.com",
    "storage.googleapis.com",
    # the real-service runs' sign-in (docs/real-service-ci.md): GitHub's OIDC issuer, Azure Resource Manager and Blob
    # Storage, and Google Cloud's token exchange, service account credentials and OAuth scopes
    "token.actions.githubusercontent.com",
    "management.azure.com",
    "blob.core.windows.net",
    "sts.googleapis.com",
    "iamcredentials.googleapis.com",
    "iam.googleapis.com",
    "iam.gserviceaccount.com",
    "www.googleapis.com",
    # S3-compatible backends whose stores the chart warns of (storageCatalog.unverifiedBackends)
    "backblazeb2.com",
    "wasabisys.com",
    # the Git project's documentation, which the vendored Flux definitions of the switchover actions' tests link
    "git-scm.com",
)
# names with a number that are standards, not references: algorithms, encodings, curves, standards' own numbers
STANDARD_PREFIXES = frozenset(
    {"AES", "BIP", "BSD", "CVE", "GHSA", "GPL", "ISO", "LGPL", "LICENSE", "MPL", "P", "RFC", "SHA", "UTF", "X"}
)
# the marker of a test fixture's line, whose references, addresses and hosts are examples
FIXTURE = "public-tree: fixture"
# reserved for examples and tests (RFC 2606, RFC 6761)
EXAMPLE_SUFFIXES = ("example", "example.com", "example.org", "example.net", "test", "invalid", "localhost")

# the SHA-256 digests of the names (lower case) of the organisations the project came from
NAME_DIGESTS = frozenset(
    {
        "4dd9e938c7dd145e1cb4eec1abeb524f8e29cc30e464ebca7de8f50b47779bec",
        "24b91c56d91a761c281259ccb4113940253dd69d9ee1bb735e0a625b5d74f31e",
    }
)

# a merge or pull request (!123) or an issue (#123) of some forge, outside code spans
CHANGE = re.compile(r"(?<![\w!=&#/\[(])([!#]\d{1,5})\b(?![\w-])")
CODE_SPAN = re.compile(r"`[^`]*`")
# the hosting's provisioning repository named as such: its possessive, a directory of it or a change of it
HOSTING = re.compile(r"\bprovisioning(?:'s\b|\s+(?=!\d)|\s+[a-z]+/)")
# the tools of one hosting, which the project names nowhere: it works with any (case-sensitive, as products are spelled)
HOSTING_TOOLS = re.compile(r"\b(?:Artifact Keeper|Kargo|OpenBao|HAPTIC|Crossplane|Uptimeify|Vector)\b")  # public-tree: fixture
# what a merge or a patch leaves behind: its backup and reject files, and conflict markers
LEFTOVER_FILE = re.compile(r"\.(orig|rej)$")
CONFLICT = re.compile(r"^(<{7}|={7}|>{7})( |$)")
WORD = re.compile(r"[A-Za-z0-9]+")
# a key in capitals, a dash and a number; not the last part of a dotted identifier, such as a framework's subcategory
# (NIST CSF's PR.DS-11)
REFERENCE = re.compile(r"(?<![-\w.])([A-Z][A-Z0-9]{0,9})-\d+\b")
EMAIL = re.compile(r"(?<![\w.%+-])[\w.%+-]+@((?:[A-Za-z0-9-]+\.)+[A-Za-z]{2,})\b(?![.\w-])")
URL = re.compile(r"\b[a-z][a-z0-9+.-]*://([^\s/\"'`)<>\\,?#]+)")


@dataclass(frozen=True)
class Finding:
    """One finding: the file, its line, what kind it is (reference, email, host) and the text found."""

    path: str
    line: int
    kind: str
    text: str


def below(host: str, domains: tuple[str, ...]) -> bool:
    """Whether host is one of domains or a name below one."""
    return any(host == domain or host.endswith("." + domain) for domain in domains)


def internal_host(host: str) -> bool:
    """Whether host names a site of its own: not an example, not cluster-internal, not a public reference."""
    host = host.rsplit("@", 1)[-1].lower()
    host = re.sub(r":[^:\]]*$", "", host) if not host.startswith("[") else host
    if not re.fullmatch(r"[a-z0-9.-]+", host) or host.endswith(".") or "." not in host:
        return False
    try:
        ipaddress.ip_address(host)
    except ValueError:
        pass
    else:
        return False
    if below(host, EXAMPLE_SUFFIXES) or below(host, PUBLIC_HOSTS):
        return False
    return not (host.endswith((".svc", ".local")) or ".svc." in host)


def digest(word: str) -> str:
    """The digest a name is held as: SHA-256 of its lower-case spelling, in hex."""
    return hashlib.sha256(word.lower().encode()).hexdigest()


def names(text: str, digests: frozenset[str]) -> list[Finding]:
    """The words of text that are one of the names, path and line left empty."""
    return [Finding("", 0, "name", m.group(0)) for m in WORD.finditer(text) if digest(m.group(0)) in digests]


def line_findings(line: str, digests: frozenset[str] = NAME_DIGESTS) -> list[Finding]:
    """The line's findings, path and line left empty."""
    found = names(line, digests)
    if FIXTURE in line:
        return found
    found += [Finding("", 0, "reference", m.group(0)) for m in REFERENCE.finditer(line) if m.group(1) not in STANDARD_PREFIXES]
    found += [Finding("", 0, "change", m.group(1)) for m in CHANGE.finditer(CODE_SPAN.sub("", line))]
    found += [Finding("", 0, "hosting", m.group(0).rstrip()) for m in HOSTING.finditer(line)]
    found += [Finding("", 0, "tool", m.group(0)) for m in HOSTING_TOOLS.finditer(line)]
    found += [Finding("", 0, "email", m.group(0)) for m in EMAIL.finditer(line) if internal_host(m.group(1))]
    found += [Finding("", 0, "host", m.group(1).rsplit("@", 1)[-1]) for m in URL.finditer(line) if internal_host(m.group(1))]
    return found


def tracked(root: Path) -> list[str]:
    """The files Git tracks below root, as paths relative to it."""
    git = shutil.which("git")
    if git is None:
        msg = "git is not installed"
        raise FileNotFoundError(msg)
    out = subprocess.run([git, "-C", str(root), "ls-files", "-z"], capture_output=True, check=True).stdout
    return [name.decode() for name in out.split(b"\0") if name]


# the repository's own history, which its export replaces (export_public.py start_history): the changelog and its fragments
HISTORY = ("CHANGELOG.md", "changelog.d/")


def findings(root: Path, digests: frozenset[str] = NAME_DIGESTS, *, skip_history: bool = False) -> list[Finding]:
    """Every finding in the tracked files' paths and text files below root, in path and line order (line 0: the path);
    the content of binary files is skipped, and with skip_history the changelog and its fragments."""
    found = []
    for name in sorted(tracked(root)):
        if skip_history and name.startswith(HISTORY):
            continue
        found += [Finding(name, 0, f.kind, f.text) for f in names(name, digests)]
        if LEFTOVER_FILE.search(name):
            found.append(Finding(name, 0, "leftover", name))
        path = root / name
        if not path.is_file():
            continue
        data = path.read_bytes()
        if b"\0" in data:
            continue
        for number, line in enumerate(data.decode("utf-8", errors="replace").splitlines(), start=1):
            found += [Finding(name, number, f.kind, f.text) for f in line_findings(line, digests)]
            if CONFLICT.match(line):
                found.append(Finding(name, number, "leftover", line[:7]))
    return found


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0] if __doc__ else None)
    parser.add_argument("--root", type=Path, default=ROOT)
    parser.add_argument(
        "--skip-history",
        action="store_true",
        help="leave out the changelog and its fragments, which the export replaces (a repository that is exported, not public)",
    )
    arguments = parser.parse_args(argv)
    found = findings(arguments.root, skip_history=arguments.skip_history)
    for finding in found:
        print(f"{finding.path}:{finding.line}: {finding.kind} {finding.text}", file=sys.stderr)
    if found:
        print(f"{len(found)} findings: the repository is public, see CONTRIBUTING.md", file=sys.stderr)
        return 1
    print(f"nothing internal in {len(tracked(arguments.root))} files")
    return 0


if __name__ == "__main__":
    sys.exit(main())
