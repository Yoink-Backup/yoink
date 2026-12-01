"""The fixture's console starts although another process takes the port the fixture picked for it."""

from __future__ import annotations

import socket
from typing import TYPE_CHECKING

from conftest import FIXTURES, TOKENS, console_command, free_port, start_console
from fake_kube import Cluster, FakeKube

if TYPE_CHECKING:
    from pathlib import Path


def test_the_console_starts_when_another_takes_its_port_first(binary: Path, tmp_path: Path) -> None:
    clusters = {name: Cluster.load(FIXTURES / f"{name}.json", TOKENS) for name in ("east", "west")}
    with FakeKube(clusters["east"]) as east, FakeKube(clusters["west"]) as west, socket.socket() as taken:
        taken.bind(("127.0.0.1", 0))
        taken.listen()
        picks = iter([int(taken.getsockname()[1])])
        running = start_console(
            clusters,
            console_command(binary, tmp_path, east, west),
            tmp_path / "console.log",
            lambda: next(picks, 0) or free_port(),
        )
        try:
            assert running.url != f"http://127.0.0.1:{taken.getsockname()[1]}"
        finally:
            running.stop()
