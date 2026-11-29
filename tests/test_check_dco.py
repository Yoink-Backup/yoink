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


def test_a_merge_commit_needs_no_sign_off(root: Path) -> None:
    # syncing a branch with its base ("Update branch", git merge) adds no authored content
    base = git(root, "rev-parse", "HEAD")
    git(root, "checkout", "-q", "-b", "side")
    (root / "g").write_text("side", encoding="utf-8")
    git(root, "add", "g")
    git(root, "-c", "user.name=Jane Doe", "-c", "user.email=jane@example.org", "-c", "commit.gpgsign=false",
        "commit", "-q", "-m", "a change\n\nSigned-off-by: Jane Doe <jane@example.org>")  # fmt: skip
    git(root, "checkout", "-q", "-")
    commit(root, "on the base\n\nSigned-off-by: Jane Doe <jane@example.org>")
    git(root, "-c", "user.name=Jane Doe", "-c", "user.email=jane@example.org", "-c", "commit.gpgsign=false",
        "merge", "-q", "--no-edit", "side")  # fmt: skip
    assert check_dco.main(["--root", str(root), f"{base}..HEAD"]) == 0


def test_the_sign_off_matches_the_authors_address(root: Path) -> None:
    # the address identifies the author; a name written another way in the trailer still signs off
    base = git(root, "rev-parse", "HEAD")
    commit(root, "a change\n\nSigned-off-by: J. Doe <jane@example.org>")
    assert check_dco.main(["--root", str(root), f"{base}..HEAD"]) == 0


def bot_commit(root: Path, name: str, email: str) -> str:
    base = git(root, "rev-parse", "HEAD")
    (root / "f").write_text(name, encoding="utf-8")
    git(root, "add", "f")
    git(root, "-c", f"user.name={name}", "-c", f"user.email={email}", "-c", "commit.gpgsign=false",
        "commit", "-q", "-m", "Bump a dependency")  # fmt: skip
    return base


@pytest.mark.parametrize(
    ("name", "email"),
    [
        ("dependabot[bot]", "49699333+dependabot[bot]@users.noreply.github.com"),
        ("github-actions[bot]", "41898282+github-actions[bot]@users.noreply.github.com"),
    ],
)
def test_the_forges_automation_accounts_need_no_sign_off(root: Path, name: str, email: str) -> None:
    # their commits (dependency updates, workflow commits) are no contribution of a person who could certify the DCO
    base = bot_commit(root, name, email)
    assert check_dco.main(["--root", str(root), f"{base}..HEAD"]) == 0


def test_another_account_named_like_a_bot_needs_a_sign_off(root: Path) -> None:
    base = bot_commit(root, "helper[bot]", "1+helper[bot]@users.noreply.github.com")
    assert check_dco.main(["--root", str(root), f"{base}..HEAD"]) == 1
