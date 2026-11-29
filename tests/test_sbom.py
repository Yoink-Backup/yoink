"""scripts/sbom.py: the CycloneDX bill of a binary lists exactly its embedded modules, with purls, hashes and licences."""

from __future__ import annotations

import shutil
import subprocess
from typing import TYPE_CHECKING

import pytest

import sbom

if TYPE_CHECKING:
    from pathlib import Path

BUILD_INFO = (
    "/dist/yoink_1.0.0_linux_amd64: go1.27.4\n"
    "\tpath\texample.com/Owner/prog\n"
    "\tmod\texample.com/Owner/prog\t(devel)\t\n"
    "\tdep\texample.com/Lib/a\tv1.2.3\th1:r6RSZLFSMm6rzKepZ7ZAYkKCu14f3/Me8c7uKYh7C8c=\n"
    "\tdep\texample.com/old\tv0.1.0\th1:p575VVQ6ted4pL+it6M00V/f2qTZITO0zgmdKCkd5+A=\n"
    "\t=>\texample.com/new\tv0.2.0\th1:U9qPSI2PIWSS1VwoXQT9A3Wy9MM3WgvqSxFWenqJduM=\n"
    "\tbuild\t-buildmode=exe\n"
    "\tbuild\tCGO_ENABLED=0\n"
)


def test_the_build_information_lists_the_modules_with_their_replacements() -> None:
    info = sbom.parse_build_info(BUILD_INFO)
    assert info.go == "go1.27.4"
    assert info.main == "example.com/Owner/prog"
    assert [(path, version) for path, version, _ in info.deps] == [("example.com/Lib/a", "v1.2.3"), ("example.com/new", "v0.2.0")]


def test_no_build_information_is_refused() -> None:
    with pytest.raises(ValueError, match="no build information"):
        sbom.parse_build_info("")


def test_the_module_cache_spells_upper_case_letters_escaped() -> None:
    assert sbom.escape("github.com/Owner/Repo") == "github.com/!owner/!repo"


def test_the_document_has_the_binary_as_subject_and_every_module_with_purl_hash_and_licence(tmp_path: Path) -> None:
    (tmp_path / "example.com" / "!lib" / "a@v1.2.3").mkdir(parents=True)
    (tmp_path / "example.com" / "!lib" / "a@v1.2.3" / "LICENSE").write_text(
        "Permission is hereby granted, free of charge, to any person\n", encoding="utf-8"
    )
    bom = sbom.document(sbom.parse_build_info(BUILD_INFO), "ab" * 32, "prog", "0.0.0-main.abc1234", tmp_path)
    assert bom["bomFormat"] == "CycloneDX"
    assert bom["specVersion"] == "1.6"
    subject = bom["metadata"]["component"]  # type: ignore[index]
    assert subject["purl"] == "pkg:golang/example.com/Owner/prog@0.0.0-main.abc1234"
    assert subject["hashes"] == [{"alg": "SHA-256", "content": "ab" * 32}]
    components = {c["name"]: c for c in bom["components"]}  # type: ignore[attr-defined]
    assert components["example.com/Lib/a"]["purl"] == "pkg:golang/example.com/Lib/a@v1.2.3"
    assert components["example.com/Lib/a"]["licenses"] == [{"license": {"id": "MIT"}}]
    # go.sum's h1 is the SHA-256 of the module's file-hash summary, no hash of its content: a property, never a hash
    assert "hashes" not in components["example.com/Lib/a"]
    assert components["example.com/Lib/a"]["properties"] == [
        {"name": "go:h1", "value": "h1:r6RSZLFSMm6rzKepZ7ZAYkKCu14f3/Me8c7uKYh7C8c="}
    ]
    assert "licenses" not in components["example.com/new"]
    assert components["std"]["version"] == "1.27.4"
    assert bom["dependencies"][0]["ref"] == subject["purl"]  # type: ignore[index]


def test_the_same_binary_always_gets_the_same_serial_number() -> None:
    info = sbom.parse_build_info(BUILD_INFO)
    first = sbom.document(info, "ab" * 32, "prog", "1", None)
    assert first == sbom.document(info, "ab" * 32, "prog", "1", None)
    assert first["serialNumber"] != sbom.document(info, "cd" * 32, "prog", "1", None)["serialNumber"]


@pytest.mark.skipif(shutil.which("go") is None, reason="needs go")
def test_a_real_binary_gets_its_bill(tmp_path: Path) -> None:
    (tmp_path / "go.mod").write_text("module example.com/hello\n\ngo 1.22\n", encoding="utf-8")
    (tmp_path / "main.go").write_text('package main\n\nfunc main() { println("hi") }\n', encoding="utf-8")
    binary = tmp_path / "hello_0.1.0_linux_amd64"
    subprocess.run(["go", "build", "-buildvcs=false", "-o", str(binary), "."], cwd=tmp_path, check=True, capture_output=True)
    output = tmp_path / "out" / "sbom.json"
    assert sbom.main([str(binary), "--output", str(output), "--version", "0.1.0"]) == 0
    text = output.read_text(encoding="utf-8")
    assert '"pkg:golang/example.com/hello@0.1.0"' in text
    assert '"name": "hello"' in text
