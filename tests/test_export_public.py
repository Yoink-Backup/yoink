"""scripts/export_public.py: one commit's tracked tree becomes a fresh repository with exactly one commit, made by the
given identity, and only when every public gate passes."""

from __future__ import annotations

import shutil
import subprocess
from typing import TYPE_CHECKING

import pytest

import export_public

if TYPE_CHECKING:
    from pathlib import Path

AUTHOR = "Jane Doe <jane@example.org>"


def git(cwd: Path, *arguments: str) -> str:
    return subprocess.run(["git", *arguments], cwd=cwd, capture_output=True, check=True, text=True).stdout.strip()


def source(tmp_path: Path, files: dict[str, str]) -> Path:
    root = tmp_path / "source"
    root.mkdir()
    git(root, "init", "-q", "-b", "trunk")
    git(root, "config", "user.name", "Someone Else")
    git(root, "config", "user.email", "someone@example.com")
    git(root, "config", "commit.gpgsign", "false")
    for name, content in files.items():
        path = root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")
    git(root, "add", "-A")
    git(root, "commit", "-q", "-m", "first")
    (root / "later.md").write_text("a second commit\n", encoding="utf-8")
    git(root, "add", "-A")
    git(root, "commit", "-q", "-m", "second, with history the export leaves behind")
    (root / "untracked.md").write_text("never exported\n", encoding="utf-8")
    return root


def terms(tmp_path: Path, text: str = "acme\n") -> Path:
    path = tmp_path / "terms.txt"
    path.write_text(text, encoding="utf-8")
    return path


def run(tmp_path: Path, root: Path, *extra: str) -> int:
    return export_public.main(
        [
            "--source", str(root), "--target", str(tmp_path / "public"), "--author", AUTHOR,
            "--terms-file", str(terms(tmp_path)), "--no-sign", "--no-gitleaks", *extra,
        ]
    )  # fmt: skip


def test_the_export_is_one_commit_of_the_tracked_tree_by_the_given_identity(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    root = source(tmp_path, {"README.md": "hello\n", "scripts/a.py": "print(1)\n"})
    assert run(tmp_path, root) == 0
    public = tmp_path / "public"
    assert git(public, "rev-list", "--count", "HEAD") == "1"
    assert git(public, "rev-parse", "--abbrev-ref", "HEAD") == "main"
    assert git(public, "log", "-1", "--format=%an <%ae>|%cn <%ce>|%P") == f"{AUTHOR}|{AUTHOR}|"
    assert git(public, "log", "-1", "--format=%B") == f"Initial commit\n\nSigned-off-by: {AUTHOR}"
    assert git(public, "ls-files").splitlines() == ["CHANGELOG.md", "README.md", "later.md", "scripts/a.py"]
    assert git(public, "config", "user.email") == "jane@example.org"
    assert "git@github.com:Yoink-Backup/yoink.git" in capsys.readouterr().out


def test_the_public_history_starts_with_a_changelog_of_no_release(tmp_path: Path) -> None:
    # the releases and fragments of this repository are its own history, which the public one starts without
    root = source(
        tmp_path, {"CHANGELOG.md": "# Changelog\n\n## [0.9.0] - 2026-11-01\n\n- An old entry.\n", "changelog.d/x.md": "- Next.\n"}
    )
    assert run(tmp_path, root) == 0
    public = tmp_path / "public"
    assert (public / "CHANGELOG.md").read_text(encoding="utf-8") == "# Changelog\n\n## [Unreleased]\n"
    assert not (public / "changelog.d").exists()
    assert "changelog.d/x.md" not in git(public, "ls-files").splitlines()


def test_an_older_commit_can_be_exported(tmp_path: Path) -> None:
    root = source(tmp_path, {"README.md": "hello\n"})
    assert run(tmp_path, root, "--commit", "HEAD~1") == 0
    assert git(tmp_path / "public", "ls-files").splitlines() == ["CHANGELOG.md", "README.md"]


@pytest.mark.parametrize(
    ("files", "reason"),
    [
        ({"a.md": "see OPS-12\n"}, "a.md:1: reference OPS-12"),  # public-tree: fixture
        ({"b.md": "built for ACME\n"}, "forbidden term acme"),
        ({"c.md": "https://git.corp.internal/x\n"}, "host git.corp.internal"),  # public-tree: fixture
        ({"templates/crds.yaml.orig": "x\n"}, "templates/crds.yaml.orig:0: leftover"),
        ({"templates/crds.yaml.rej": "x\n"}, "templates/crds.yaml.rej:0: leftover"),
        ({"d.go": "<" * 7 + " HEAD\n"}, "d.go:1: leftover"),
    ],
)
def test_a_failed_gate_refuses_the_export_and_commits_nothing(
    tmp_path: Path, capsys: pytest.CaptureFixture[str], files: dict[str, str], reason: str
) -> None:
    root = source(tmp_path, {"README.md": "hello\n", **files})
    assert run(tmp_path, root) == 1
    assert reason in capsys.readouterr().err
    result = subprocess.run(["git", "rev-parse", "HEAD"], cwd=tmp_path / "public", capture_output=True, check=False)
    assert result.returncode != 0


def test_a_target_that_is_not_empty_is_refused(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    root = source(tmp_path, {"README.md": "hello\n"})
    (tmp_path / "public").mkdir()
    (tmp_path / "public" / "x").write_text("", encoding="utf-8")
    assert run(tmp_path, root) == 1
    assert "not empty" in capsys.readouterr().err


def test_an_identity_must_name_a_person_and_an_address() -> None:
    assert export_public.identity("Jane Doe <jane@example.org>") == ("Jane Doe", "jane@example.org")
    with pytest.raises(export_public.ExportError, match="not of the form"):
        export_public.identity("jane@example.org")


def test_without_gitleaks_the_export_is_refused_unless_allowed(
    tmp_path: Path, capsys: pytest.CaptureFixture[str], monkeypatch: pytest.MonkeyPatch
) -> None:
    root = source(tmp_path, {"README.md": "hello\n"})
    real = shutil.which
    monkeypatch.setattr(shutil, "which", lambda name: None if name == "gitleaks" else real(name))
    arguments = ["--source", str(root), "--target", str(tmp_path / "public"), "--author", AUTHOR]
    arguments += ["--terms-file", str(terms(tmp_path)), "--no-sign"]
    assert export_public.main(arguments) == 1
    assert "gitleaks is not installed" in capsys.readouterr().err


def test_without_terms_the_export_is_refused(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    root = source(tmp_path, {"README.md": "hello\n"})
    arguments = ["--source", str(root), "--target", str(tmp_path / "public"), "--author", AUTHOR]
    arguments += ["--terms-file", str(terms(tmp_path, "# none\n")), "--no-sign", "--no-gitleaks"]
    assert export_public.main(arguments) == 1
    assert "no forbidden terms" in capsys.readouterr().err


def test_signing_is_configured_in_the_clone_only(tmp_path: Path) -> None:
    clone = tmp_path / "clone"
    git(tmp_path, "init", "-q", str(clone))
    export_public.configure(clone, "Jane Doe", "jane@example.org", "ssh-ed25519 AAAAexample", "/opt/sign")
    assert git(clone, "config", "--local", "user.signingkey") == "ssh-ed25519 AAAAexample"
    assert git(clone, "config", "--local", "gpg.format") == "ssh"
    assert git(clone, "config", "--local", "commit.gpgsign") == "true"
    assert git(clone, "config", "--local", "gpg.ssh.program") == "/opt/sign"


def test_signing_is_required_unless_refused_explicitly(tmp_path: Path) -> None:
    root = source(tmp_path, {"README.md": "hello\n"})
    arguments = ["--source", str(root), "--target", str(tmp_path / "public"), "--author", AUTHOR]
    arguments += ["--terms-file", str(terms(tmp_path)), "--no-gitleaks"]
    with pytest.raises(SystemExit):
        export_public.main(arguments)


def test_a_file_the_archive_would_leave_out_refuses_the_export(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    root = source(tmp_path, {"README.md": "hello\n", "hidden.md": "x\n", ".gitattributes": "hidden.md export-ignore\n"})
    assert run(tmp_path, root) == 1
    assert "differs from the commit's tree" in capsys.readouterr().err
