"""scripts/check_public_tree.py: no tracked file carries a ticket or decision number, an e-mail address or a host that is
neither an example nor a public reference."""

from __future__ import annotations

import re
import subprocess
from typing import TYPE_CHECKING

import pytest

import check_public_tree

if TYPE_CHECKING:
    from pathlib import Path


def repository(tmp_path: Path, files: dict[str, bytes]) -> Path:
    subprocess.run(["git", "init", "-q", str(tmp_path)], check=True)
    for name, content in files.items():
        path = tmp_path / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(content)
    subprocess.run(["git", "-C", str(tmp_path), "add", "--", *files], check=True)
    return tmp_path


def kinds(line: str) -> list[tuple[str, str]]:
    return [(finding.kind, finding.text) for finding in check_public_tree.line_findings(line)]


@pytest.mark.parametrize(
    ("line", "expected"),
    [
        ("fixes OPS-412 and DEC-7", [("reference", "OPS-412"), ("reference", "DEC-7")]),  # public-tree: fixture
        ("see (PLAT-1)", [("reference", "PLAT-1")]),  # public-tree: fixture
        ("a SHA-256 digest of UTF-8 text, BIP-173 and RFC-6761", []),
        ("the key AGE-SECRET-KEY-1QQQ", []),
        ("P-256 and ISO-8601 and CVE-2024-1234", []),
        ("NIST CSF 2.0 PR.DS-11", []),
    ],
)
def test_references_to_tickets_and_decisions_are_found(line: str, expected: list[tuple[str, str]]) -> None:
    assert kinds(line) == expected


@pytest.mark.parametrize(
    ("line", "expected"),
    [
        ("mail ops@corp.internal now", [("email", "ops@corp.internal")]),  # public-tree: fixture
        ("alice@example.org and bob@mail.example.com and c@x.test", []),
        ("https://user@s3.example.com/bucket", []),
        ("pkg:golang/example.com/a@v1.2.3 and pkg:golang/prog@0.0.0-main.abc1234", []),
    ],
)
def test_email_addresses_outside_the_example_domains_are_found(line: str, expected: list[tuple[str, str]]) -> None:
    assert kinds(line) == expected


@pytest.mark.parametrize(
    ("line", "expected"),
    [
        ("https://git.corp.internal/group/repo", [("host", "git.corp.internal")]),  # public-tree: fixture
        ("s3://bucket.storage.acme.net/key", [("host", "bucket.storage.acme.net")]),  # public-tree: fixture
        ("https://s3.region-a.example.com and http://fakes3.lab.svc:9000/x", []),
        ("https://kubernetes.default.svc.cluster.local and http://broker and https://127.0.0.1:8443", []),
        ("https://git.k8s.io/x https://kubernetes.io/docs https://github.com/yoink-backup/yoink", []),
        ("https://www.apache.org/licenses/ https://pkg.go.dev/x https://docs.example/a", []),
        ('"https://s3." + region + ".example.com" and https://{host}/x and https://[::1]:80', []),
        ("https://registry.example and https://x.invalid and https://localhost:5000", []),
        ("pattern: '^https://([a-zA-Z0-9.-]+|\\[[0-9a-fA-F:.]+\\])(:[0-9]+)?$'", []),
    ],
)
def test_hosts_that_are_neither_examples_nor_public_references_are_found(line: str, expected: list[tuple[str, str]]) -> None:
    assert kinds(line) == expected


ACME = check_public_tree.digest("acme")


@pytest.mark.parametrize(
    ("line", "expected"),
    [
        ("built for ACME", [("name", "ACME")]),
        ("the acme-backup chart, acme.example and Acme_x", [("name", "acme"), ("name", "acme"), ("name", "Acme")]),
        ("acmes, macme and acme2", []),
    ],
)
def test_names_are_found_as_whole_words_by_their_digest(line: str, expected: list[tuple[str, str]]) -> None:
    assert [(f.kind, f.text) for f in check_public_tree.line_findings(line, frozenset({ACME}))] == expected


def test_the_origin_names_are_two_and_held_only_as_digests() -> None:
    assert len(check_public_tree.NAME_DIGESTS) == 2
    assert all(re.fullmatch(r"[0-9a-f]{64}", d) for d in check_public_tree.NAME_DIGESTS)


def test_a_name_in_a_path_is_found(tmp_path: Path) -> None:
    root = repository(tmp_path, {"docs/acme-notes.md": b"clean\n"})
    found = check_public_tree.findings(root, frozenset({ACME}))
    assert [(f.path, f.line, f.kind) for f in found] == [("docs/acme-notes.md", 0, "name")]


HOSTING_LINE = "provisioning's charts/backup and provisioning docs/renovate.md"  # public-tree: fixture
HOSTING_FOUND = [("hosting", "provisioning's"), ("hosting", "provisioning docs/")]  # public-tree: fixture
TOOLS_LINE = "a Kargo stage, OpenBao, Artifact Keeper and HAPTIC"  # public-tree: fixture
TOOLS_FOUND = [("tool", "Kargo"), ("tool", "OpenBao"), ("tool", "Artifact Keeper"), ("tool", "HAPTIC")]  # public-tree: fixture


@pytest.mark.parametrize(
    ("line", "expected"),
    [
        ("Needs the hosting's !6299 deployed first", [("change", "!6299")]),  # public-tree: fixture
        ("see issue #412 and PR #7", [("change", "#412"), ("change", "#7")]),  # public-tree: fixture
        ("if a != b && !ok { x := ids[!0] }", []),
        ("`#123` in code and color: #fff", []),
        (HOSTING_LINE, HOSTING_FOUND),
        ("your provisioning tool and provisioning a store", []),
        (TOOLS_LINE, TOOLS_FOUND),
        ("Vector ships logs", [("tool", "Vector")]),  # public-tree: fixture
        ("a fixed test vector", []),
    ],
)
def test_change_references_the_hostings_repository_and_tools_are_found(line: str, expected: list[tuple[str, str]]) -> None:
    assert kinds(line) == expected


def test_findings_name_the_file_and_line_of_tracked_files_only(tmp_path: Path) -> None:
    root = repository(tmp_path, {"a.md": b"clean\nsee OPS-1\n", "b.go": b"// ok\n"})  # public-tree: fixture
    (root / "untracked.md").write_text("OPS-2\n", encoding="utf-8")  # public-tree: fixture
    found = check_public_tree.findings(root)
    assert [(f.path, f.line, f.kind, f.text) for f in found] == [("a.md", 2, "reference", "OPS-1")]  # public-tree: fixture


def test_binary_files_are_skipped(tmp_path: Path) -> None:
    root = repository(tmp_path, {"logo.png": b"\x89PNG\x00OPS-1\x00"})
    assert check_public_tree.findings(root) == []


def test_the_check_fails_on_a_finding_and_passes_a_clean_tree(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    dirty = repository(tmp_path / "dirty", {"a.md": b"https://git.corp.internal\n"})  # public-tree: fixture
    assert check_public_tree.main(["--root", str(dirty)]) == 1
    assert "a.md:1: host git.corp.internal" in capsys.readouterr().err
    clean = repository(tmp_path / "clean", {"a.md": b"https://s3.example.com\n"})
    assert check_public_tree.main(["--root", str(clean)]) == 0
    assert "nothing internal in 1 files" in capsys.readouterr().out


def test_merge_leftovers_are_found(tmp_path: Path) -> None:
    marker = "<" * 7 + " HEAD\n"
    root = repository(tmp_path, {"a.yaml.orig": b"x\n", "b.go.rej": b"x\n", "c.go": marker.encode(), "d.md": b"<<<< not one\n"})
    found = [(f.path, f.line, f.kind) for f in check_public_tree.findings(root)]
    assert found == [("a.yaml.orig", 0, "leftover"), ("b.go.rej", 0, "leftover"), ("c.go", 1, "leftover")]


def test_this_repository_is_clean() -> None:
    assert check_public_tree.findings(check_public_tree.ROOT, skip_history=True) == []


def test_the_history_is_skipped_only_when_asked(tmp_path: Path) -> None:
    files = {"CHANGELOG.md": b"- for acme\n", "changelog.d/a.md": b"- acme\n", "a.md": b"acme\n"}
    root = repository(tmp_path, files)
    assert [f.path for f in check_public_tree.findings(root, frozenset({ACME}))] == ["CHANGELOG.md", "a.md", "changelog.d/a.md"]
    assert [f.path for f in check_public_tree.findings(root, frozenset({ACME}), skip_history=True)] == ["a.md"]


def test_a_fixture_line_is_exempt_from_everything_but_the_names() -> None:
    marker = check_public_tree.FIXTURE
    line = f"https://git.corp.internal OPS-9 a@corp.internal  # {marker}"  # public-tree: fixture
    assert check_public_tree.line_findings(line) == []
    acme = frozenset({ACME})
    assert [f.kind for f in check_public_tree.line_findings(f"ACME  # {marker}", acme)] == ["name"]
