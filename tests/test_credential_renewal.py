"""A refused replacement token must not stop a request while further renewals remain possible."""

from __future__ import annotations

import importlib.util
import io
import sys
import urllib.error
import urllib.request
from email.message import Message
from pathlib import Path
from types import SimpleNamespace
from typing import TYPE_CHECKING, Any

import pytest

if TYPE_CHECKING:
    from types import ModuleType

SCRIPT = Path(__file__).resolve().parents[1] / "procedures/cluster-state/cluster_state.py"


@pytest.fixture
def reader() -> ModuleType:
    """cluster_state.py as a module, as python3 runs it."""
    spec = importlib.util.spec_from_file_location("credential_renewal_cluster_state", SCRIPT)
    assert spec is not None
    assert spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


@pytest.mark.parametrize(
    ("statuses", "expiring", "advance", "expected"),
    [
        ([401, 401, 200], True, True, 200),
        ([401], False, True, 401),
        ([403], True, True, 403),
        ([401], True, False, 401),
        ([401, 401], True, True, 401),  # the total renewal budget is exhausted on the second refusal
    ],
)
def test_renewal_retries_share_a_deadline(
    reader: ModuleType,
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    statuses: list[int],
    expiring: bool,
    advance: bool,
    expected: int,
) -> None:
    path = tmp_path / "token"
    path.write_text("token-0", encoding="utf-8")
    if expiring:
        (tmp_path / "expires").write_text("2030-01-01T00:00:00Z", encoding="utf-8")
    now = 100.0

    def sleep(seconds: float) -> None:
        nonlocal now
        now += seconds

    monkeypatch.setattr(reader, "time", SimpleNamespace(monotonic=lambda: now, sleep=sleep))
    monkeypatch.setattr(reader, "RENEWAL_WAIT", 2)
    monkeypatch.setattr(reader, "RENEWAL_POLL", 1)
    calls: list[str] = []
    response_bodies: list[io.BytesIO] = []

    def answer(req: urllib.request.Request, **_kwargs: Any) -> io.BytesIO:
        nonlocal now
        i = len(calls)
        assert i < len(statuses)
        assert req.get_header("Authorization") == f"Bearer token-{i}"
        assert req.data == b'{"example": true}'
        assert req.get_method() == "POST"
        calls.append(str(i))
        code = statuses[i]
        if code == 200:
            return io.BytesIO(b'{"ok": true}')
        if advance:
            path.write_text(f"token-{i + 1}", encoding="utf-8")
        if len(statuses) == 2 and i == 1:
            now += 2  # the second HTTP request itself consumes the remaining renewal budget
        response = io.BytesIO(b'{"message": "refused"}')
        response_bodies.append(response)
        raise urllib.error.HTTPError(req.full_url, code, "refused", Message(), response)

    monkeypatch.setattr(urllib.request, "urlopen", answer)
    client = reader.API("https://example.invalid", reader.Token(path=path), None)
    if expected == 200:
        assert client.request("POST", "/objects", {"example": True}) == {"ok": True}
    else:
        with pytest.raises(reader.APIError, match=str(expected)):
            client.request("POST", "/objects", {"example": True})
    assert len(calls) == len(statuses)
    assert all(response.closed for response in response_bodies)
    assert now == (102 if not advance or len(statuses) == 2 else 100)
