"""scripts/check_dco.py: every commit of a range carries a Signed-off-by line of its author."""

from __future__ import annotations

import subprocess
from typing import TYPE_CHECKING

import pytest

import check_dco

if TYPE_CHECKING:
    from pathlib import Path


def git(cwd: Path, *arguments: str) -> str:
    return subprocess.run(["git", *arguments], cwd=cwd, capture_output=True, check=True, text=True).stdout.strip()


def commit(root: Path, message: str, email: str = "jane@example.org") -> str:
    (root / "f").write_text(message, encoding="utf-8")
    git(root, "add", "f")
    git(
        root, "-c", "user.name=Jane Doe", "-c", f"user.email={email}", "-c", "commit.gpgsign=false", "commit", "-q", "-m", message
    )
    return git(root, "rev-parse", "HEAD")


@pytest.fixture
def root(tmp_path: Path) -> Path:
    git(tmp_path, "init", "-q")
    commit(tmp_path, "base")
    return tmp_path


def test_signed_off_commits_pass(root: Path, capsys: pytest.CaptureFixture[str]) -> None:
    base = git(root, "rev-parse", "HEAD")
    commit(root, "a change\n\nSigned-off-by: Jane Doe <jane@example.org>")
    assert check_dco.main(["--root", str(root), f"{base}..HEAD"]) == 0
    assert "1 commits signed off" in capsys.readouterr().out


@pytest.mark.parametrize(
    "message",
    [
        "a change",
        "a change\n\nSigned-off-by: Someone Else <else@example.org>",
        "Signed-off-by: Jane Doe <jane@example.org>\n\nnot a trailer",
    ],
)
def test_a_commit_without_its_authors_sign_off_fails(root: Path, capsys: pytest.CaptureFixture[str], message: str) -> None:
    base = git(root, "rev-parse", "HEAD")
    sha = commit(root, message)
    assert check_dco.main(["--root", str(root), f"{base}..HEAD"]) == 1
    assert sha[:12] in capsys.readouterr().err


def test_an_empty_range_passes(root: Path) -> None:
    assert check_dco.main(["--root", str(root), "HEAD..HEAD"]) == 0
