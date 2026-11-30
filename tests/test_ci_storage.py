"""The Go jobs request the ephemeral storage they use (.gitlab-ci.yml): without it four of them share one node's root disk
and fail with "no space left on device" or are evicted while saving their cache. A rebase once dropped these lines
silently, so they are pinned here."""

from __future__ import annotations

import re
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
CI = (ROOT / ".gitlab-ci.yml").read_text(encoding="utf-8")


def job(name: str) -> str:
    """The text of one top-level job or template of the CI file, up to the next top-level key."""
    match = re.search(rf"^{re.escape(name)}:\n(.*?)(?=^\S)", CI, re.MULTILINE | re.DOTALL)
    assert match, f"{name} is no job of .gitlab-ci.yml"
    return match.group(1)


def test_go_jobs_may_use_more_disk_than_the_runners_default() -> None:
    template = job(".go")
    assert "KUBERNETES_EPHEMERAL_STORAGE_REQUEST: 3Gi" in template
    assert "KUBERNETES_EPHEMERAL_STORAGE_LIMIT: 16Gi" in template


def test_the_largest_go_jobs_request_their_measured_peak() -> None:
    for name, request in (("unit", "11Gi"), ("staticcheck", "10Gi"), ("vet", "7Gi")):
        assert f"KUBERNETES_EPHEMERAL_STORAGE_REQUEST: {request}" in job(name), name


def test_staticcheck_may_archive_its_three_caches() -> None:
    assert "KUBERNETES_EPHEMERAL_STORAGE_LIMIT: 20Gi" in job("staticcheck")


def test_unit_may_hold_the_race_detectors_build() -> None:
    assert "KUBERNETES_EPHEMERAL_STORAGE_LIMIT: 20Gi" in job("unit")


def test_staticcheck_caches_no_go_build_cache() -> None:
    assert ".cache/go-build" not in job("staticcheck").split("cache:")[1].split("script:")[0]


def test_unit_caches_no_go_build_cache() -> None:
    """The race detector's build cache (about 62,000 files) made unit's cache archive outgrow the runner's 20Gi, and
    the job was evicted while saving it, with every test passed."""
    assert "cache:" in job("unit")
    assert ".cache/go-build" not in job("unit").split("cache:")[1].split("script:")[0]


def test_a_saved_build_cache_holds_only_what_the_job_used() -> None:
    # vet's build cache grew with every main commit until archiving it outgrew the pod's 16Gi (2026-11-30): before the
    # runner saves a job's cache, the entries this job neither used nor wrote leave it
    template = job(".go")
    assert "after_script:" in template
    assert "python3 scripts/trim_go_cache.py" in template


def test_unit_may_hold_the_race_detectors_links_in_memory() -> None:
    # four parallel links of race-instrumented test binaries outgrew the runner's default 2Gi and were OOM-killed
    assert "KUBERNETES_MEMORY_LIMIT: 8Gi" in job("unit")
