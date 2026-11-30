"""scripts/check_reproducible.py: every pipeline that builds a commit builds the same binary."""

from __future__ import annotations

import re
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT / "scripts"))

import check_reproducible  # noqa: E402


def test_the_rebuilds_use_the_go_image_the_dockerfile_pins() -> None:
    image = check_reproducible.go_image((ROOT / "Dockerfile").read_text(encoding="utf-8"))
    assert re.fullmatch(r"docker\.io/library/golang:\S+@sha256:[0-9a-f]{64}", image)


def test_the_image_build_names_the_commit_so_its_binary_is_the_attested_one() -> None:
    # without the commit the image's binary called itself 0.0.0-ci and differed from the snapshot build of the same commit
    dockerfile = (ROOT / "Dockerfile").read_text(encoding="utf-8")
    build_stage = dockerfile.split("FROM scratch")[0]
    assert "ARG SOURCE_COMMIT" in build_stage
    assert '--commit "${SOURCE_COMMIT}"' in build_stage


def test_same_bytes_pass_and_different_bytes_fail(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    a, b, c = tmp_path / "a", tmp_path / "b", tmp_path / "c"
    a.write_bytes(b"binary")
    b.write_bytes(b"binary")
    c.write_bytes(b"other")
    assert check_reproducible.main(["--binary", str(a), "--binary", str(b)]) == 0
    assert check_reproducible.main(["--binary", str(a), "--binary", str(c)]) == 1
    assert "not reproducible" in capsys.readouterr().err


def test_one_binary_compares_nothing(tmp_path: Path) -> None:
    (tmp_path / "a").write_bytes(b"binary")
    with pytest.raises(SystemExit):
        check_reproducible.main(["--binary", str(tmp_path / "a")])


def test_the_checkout_holds_what_the_dockerfile_copies() -> None:
    dockerfile = (ROOT / "Dockerfile").read_text(encoding="utf-8")
    copied: set[str] = set()
    for line in dockerfile.split("FROM scratch")[0].splitlines():
        if line.startswith("COPY "):
            copied.update(part.rstrip("/") for part in line.split()[1:-1])
    copied -= {"*.go", "scripts/check_licenses.py"}  # the *.go files are copied by glob; the notices check is no build input
    assert copied <= {*check_reproducible.SOURCES, "scripts/build_release.py"}
