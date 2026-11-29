"""scripts/bundle_crds.py: the generated CRDs as one plain manifest, unchanged."""

from __future__ import annotations

from typing import TYPE_CHECKING

import bundle_crds

if TYPE_CHECKING:
    from pathlib import Path

    import pytest


def test_every_crd_is_one_document_in_name_order(tmp_path: Path) -> None:
    (tmp_path / "b_two.yaml").write_text(
        "---\napiVersion: v1\nkind: CustomResourceDefinition\nmetadata: {name: two}\n", encoding="utf-8"
    )
    (tmp_path / "a_one.yaml").write_text(
        "apiVersion: v1\nkind: CustomResourceDefinition\nmetadata: {name: one}\n\n", encoding="utf-8"
    )
    assert bundle_crds.bundle(tmp_path) == (
        "---\napiVersion: v1\nkind: CustomResourceDefinition\nmetadata: {name: one}\n"
        "---\napiVersion: v1\nkind: CustomResourceDefinition\nmetadata: {name: two}\n"
    )


def test_the_repositorys_crds_are_bundled(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    output = tmp_path / "out" / "crds.yaml"
    assert bundle_crds.main(["--output", str(output)]) == 0
    files = sorted(bundle_crds.CRDS.glob("*.yaml"))
    assert len(files) >= 19
    assert output.read_text(encoding="utf-8").count("\nkind: CustomResourceDefinition\n") == len(files)
    assert f"{len(files)} CRDs" in capsys.readouterr().out


def test_no_crd_fails(tmp_path: Path) -> None:
    assert bundle_crds.main(["--crds", str(tmp_path), "--output", str(tmp_path / "crds.yaml")]) == 1
