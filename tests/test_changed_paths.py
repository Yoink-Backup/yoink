"""scripts/changed_paths.py: whether a change touches the paths a costly CI job covers."""

from __future__ import annotations

import subprocess
from typing import TYPE_CHECKING

import pytest

import changed_paths

if TYPE_CHECKING:
    from pathlib import Path


def git(cwd: Path, *arguments: str) -> str:
    return subprocess.run(["git", *arguments], cwd=cwd, capture_output=True, check=True, text=True).stdout.strip()


def commit(root: Path, path: str) -> str:
    file = root / path
    file.parent.mkdir(parents=True, exist_ok=True)
    file.write_text(path, encoding="utf-8")
    git(root, "add", path)
    git(
        root,
        "-c",
        "user.name=Jane Doe",
        "-c",
        "user.email=jane@example.org",
        "-c",
        "commit.gpgsign=false",
        "commit",
        "-q",
        "-m",
        path,
    )
    return git(root, "rev-parse", "HEAD")


@pytest.fixture
def root(tmp_path: Path) -> Path:
    git(tmp_path, "init", "-q")
    commit(tmp_path, "README.md")
    return tmp_path


def test_a_change_below_a_prefix_runs(root: Path, tmp_path_factory: pytest.TempPathFactory) -> None:
    base = git(root, "rev-parse", "HEAD")
    commit(root, "internal/switchover/engine.go")
    output = tmp_path_factory.mktemp("out") / "github-output"
    assert changed_paths.main(["--root", str(root), "--output", str(output), base, "internal/switchover/", "procedures/"]) == 0
    assert output.read_text(encoding="utf-8") == "run=true\n"


def test_changed_paths_preserve_git_filenames(root: Path) -> None:
    base = git(root, "rev-parse", "HEAD")
    paths = ["procedures/café.txt", "docs/two\nlines.md"]
    for path in paths:
        commit(root, path)
    assert changed_paths.changed(root, base) == sorted(paths)


def test_a_change_elsewhere_does_not_run(root: Path, capsys: pytest.CaptureFixture[str]) -> None:
    base = git(root, "rev-parse", "HEAD")
    commit(root, "internal/switchoverlike.go")
    commit(root, "docs/switchover.md")
    assert changed_paths.main(["--root", str(root), base, "internal/switchover/"]) == 0
    captured = capsys.readouterr()
    assert captured.out == "run=false\n"
    assert "0 of 2 changed files" in captured.err


def test_only_the_change_counts_not_what_its_base_gained_since(root: Path, capsys: pytest.CaptureFixture[str]) -> None:
    fork = git(root, "rev-parse", "HEAD")
    git(root, "checkout", "-q", "-b", "change")
    commit(root, "docs/a.md")
    git(root, "checkout", "-q", "-")
    base = commit(root, "internal/switchover/engine.go")
    git(root, "checkout", "-q", "change")
    assert fork != base
    assert changed_paths.main(["--root", str(root), base, "internal/switchover/"]) == 0
    assert capsys.readouterr().out == "run=false\n"


@pytest.mark.parametrize("base", ["", "0000000000000000000000000000000000000000", "1234567890abcdef1234567890abcdef12345678"])
def test_without_a_known_base_it_runs(root: Path, capsys: pytest.CaptureFixture[str], base: str) -> None:
    assert changed_paths.main(["--root", str(root), base, "internal/switchover/"]) == 0
    assert capsys.readouterr().out == "run=true\n"
