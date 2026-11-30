"""scripts/trim_go_cache.py: a job's Go build cache keeps only the entries the job used or wrote."""

from __future__ import annotations

import os
import sys
import time
from pathlib import Path
from typing import TYPE_CHECKING

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT / "scripts"))

import trim_go_cache  # noqa: E402

if TYPE_CHECKING:
    import pytest


def entry(cache: Path, name: str, age_minutes: float) -> Path:
    path = cache / name[:2] / name
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(b"x" * 10)
    stamp = time.time() - age_minutes * 60
    os.utime(path, (stamp, stamp))
    return path


def test_entries_the_job_left_untouched_leave_the_cache(tmp_path: Path) -> None:
    # Go refreshes an entry's mtime when it uses it and the mtime is more than an hour old, so an entry used in this job
    # is at most an hour and a bit old; one older than the keep window was neither used nor written
    used = entry(tmp_path, "aa-used-d", 5)
    recent = entry(tmp_path, "bb-recent-d", 80)
    stale = entry(tmp_path, "cc-stale-d", 300)
    (tmp_path / "README").write_text("This directory holds cached build artifacts from the Go build system.\n")
    (tmp_path / "trim.txt").write_text("1\n")
    removed, kept = trim_go_cache.trim(tmp_path, keep_minutes=90)
    assert (removed, kept) == (1, 2)
    assert used.exists()
    assert recent.exists()
    assert not stale.exists()
    # Go's own files of the cache stay
    assert (tmp_path / "README").exists()
    assert (tmp_path / "trim.txt").exists()


def test_a_missing_cache_is_no_error(tmp_path: Path) -> None:
    assert trim_go_cache.trim(tmp_path / "absent", keep_minutes=90) == (0, 0)


def test_the_command_trims_gocache(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    entry(tmp_path, "dd-stale-d", 300)
    monkeypatch.setenv("GOCACHE", str(tmp_path))
    assert trim_go_cache.main([]) == 0
    assert not any(p.is_file() for p in tmp_path.rglob("*-d"))
