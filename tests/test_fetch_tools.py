"""scripts/fetch_tools.py: the chart tests' tools come pinned by checksum, from their sites or the hosting's mirrors."""

from __future__ import annotations

import hashlib
import io
import tarfile
from dataclasses import replace
from typing import TYPE_CHECKING

import pytest

import fetch_tools

if TYPE_CHECKING:
    from pathlib import Path


def archive(members: dict[str, bytes]) -> bytes:
    out = io.BytesIO()
    with tarfile.open(fileobj=out, mode="w:gz") as tar:
        for name, data in members.items():
            info = tarfile.TarInfo(name)
            info.size = len(data)
            tar.addfile(info, io.BytesIO(data))
    return out.getvalue()


DATA = archive({"bin/tool": b"#!/bin/sh\n", "README": b"x"})
TOOL = fetch_tools.Tool(
    "TOOL_BASE_URL", "https://tools.example", "v1/tool.tar.gz", "sha256", hashlib.sha256(DATA).hexdigest(), {"bin/tool": "tool"}
)


def test_a_tool_comes_from_its_site_or_the_mirror_its_variable_names() -> None:
    assert fetch_tools.url(TOOL, {}) == "https://tools.example/v1/tool.tar.gz"
    assert (
        fetch_tools.url(TOOL, {"TOOL_BASE_URL": "https://mirror.example/tools/"}) == "https://mirror.example/tools/v1/tool.tar.gz"
    )


def test_a_pinned_archive_is_unpacked_executable(tmp_path: Path) -> None:
    asked: list[str] = []

    def get(address: str) -> bytes:
        asked.append(address)
        return DATA

    [path] = fetch_tools.fetch(TOOL, tmp_path, {}, get)
    assert path == tmp_path / "tool"
    assert path.read_bytes() == b"#!/bin/sh\n"
    assert path.stat().st_mode & 0o111
    assert asked == ["https://tools.example/v1/tool.tar.gz"]


def test_an_archive_of_another_checksum_is_refused_before_it_is_unpacked(tmp_path: Path) -> None:
    with pytest.raises(fetch_tools.FetchError, match="pinned"):
        fetch_tools.fetch(TOOL, tmp_path, {}, lambda _: DATA + b"tampered")
    assert not (tmp_path / "tool").exists()


def test_a_missing_member_is_refused(tmp_path: Path) -> None:
    with pytest.raises(fetch_tools.FetchError, match="no file bin/other"):
        fetch_tools.fetch(replace(TOOL, members={"bin/other": "other"}), tmp_path, {}, lambda _: DATA)


def test_every_pinned_tool_names_its_checksum_and_members() -> None:
    for tool in fetch_tools.TOOLS:
        assert len(tool.digest) == hashlib.new(tool.algorithm).digest_size * 2
        assert tool.members
