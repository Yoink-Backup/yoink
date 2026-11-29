"""The chart's check of a snapshot repository's restore test (deploy/charts/yoink/files/snapshot_restore_check.py): it
finds the one fetched index and the newest snapshot that holds it, restores it through the engine's snapshot API under a
new name and writes its checks, counts and short words only. Usage: pytest tests/test_snapshot_restore_check.py"""

from __future__ import annotations

import importlib.util
import json
import struct
from pathlib import Path
from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:
    from types import ModuleType

SCRIPT = Path(__file__).resolve().parents[1] / "deploy/charts/yoink/files/snapshot_restore_check.py"


def load() -> ModuleType:
    spec = importlib.util.spec_from_file_location("snapshot_restore_check", SCRIPT)
    assert spec is not None
    assert spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def repository(tmp_path: Path) -> Path:
    """A repository at generation 3 with two snapshots, both holding index logs, whose files were fetched."""
    (tmp_path / "index.latest").write_bytes(struct.pack(">q", 3))
    data = {
        "snapshots": [{"uuid": "s1", "name": "daily-1"}, {"uuid": "s2", "name": "daily-2"}],
        "indices": {"logs": {"id": "i1", "snapshots": ["s1", "s2"]}, "other": {"id": "i2", "snapshots": ["s1"]}},
    }
    (tmp_path / "index-3").write_text(json.dumps(data))
    (tmp_path / "indices" / "i1").mkdir(parents=True)
    return tmp_path


class FakeEngine:
    """Answers the calls the check makes, recording them."""

    def __init__(self, failed: int = 0) -> None:
        self.calls: list[tuple[str, str]] = []
        self.failed = failed

    def wait(self, deadline: float) -> None:
        pass

    def call(self, method: str, path: str, body: object | None = None, timeout: float = 60) -> Any:  # noqa: ARG002
        self.calls.append((method, path))
        if path.endswith("_restore?wait_for_completion=true"):
            return {"snapshot": {"shards": {"failed": self.failed, "successful": 1}}}
        if path.startswith("/_cluster/health/"):
            return {"status": "green"}
        if path.endswith("/_count"):
            return {"count": 42}
        return {}


def test_a_restored_index_passes_every_check(tmp_path: Path) -> None:
    check = load()
    engine = FakeEngine()
    checks = check.check(engine, repository(tmp_path), 0)
    assert [(c["name"], c["result"], c["detail"]) for c in checks] == [
        ("repository", "PASS", "2 snapshots"),
        ("restore", "PASS", "1 shards"),
        ("health", "PASS", "green"),
        ("documents", "PASS", "42"),
    ]
    assert ("POST", "/_snapshot/drill/daily-2/_restore?wait_for_completion=true") in engine.calls


def test_a_failed_shard_fails_the_restore_check(tmp_path: Path) -> None:
    checks = load().check(FakeEngine(failed=1), repository(tmp_path), 0)
    assert checks[-1] == {"name": "restore", "result": "FAIL", "detail": "1 shards failed"}


def test_two_fetched_indices_fail_the_repository_check(tmp_path: Path) -> None:
    repo = repository(tmp_path)
    (repo / "indices" / "i2").mkdir()
    assert load().check(FakeEngine(), repo, 0) == [{"name": "repository", "result": "FAIL", "detail": "2 indices fetched"}]
