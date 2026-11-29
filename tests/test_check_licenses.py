"""scripts/check_licenses.py: every module the programs are built from carries an allowed licence, and the notices hold
each module's licence and NOTICE texts."""

from __future__ import annotations

import json
from typing import TYPE_CHECKING

import pytest

import check_licenses

if TYPE_CHECKING:
    from pathlib import Path

APACHE = "                                 Apache License\n                           Version 2.0, January 2004\n"
MIT = "MIT License\n\nPermission is hereby granted, free of charge, to any person obtaining a copy\n"
BSD3 = (
    "Redistribution and use in source and binary forms, with or without\nmodification, are permitted ...\n"
    "Neither the name of Google Inc. nor the names of its contributors may be used to endorse or promote products\n"
)
BSD2 = "Redistribution and use in source and binary forms, with or without\nmodification, are permitted ...\n"
ISC = "ISC License\n\nPermission to use, copy, modify, and/or distribute this software for any\npurpose\n"
GPL = "GNU GENERAL PUBLIC LICENSE\nVersion 3\n... the GNU General Public License ...\n"


@pytest.mark.parametrize(
    ("text", "kind"),
    [
        (APACHE, "Apache-2.0"),
        (MIT, "MIT"),
        (BSD3, "BSD-3-Clause"),
        (BSD2, "BSD-2-Clause"),
        (ISC, "ISC"),
        (GPL, "GPL-family"),
        ("All rights reserved.\n", "unknown"),
    ],
)
def test_licence_texts_are_told_apart(text: str, kind: str) -> None:
    assert check_licenses.classify(text) == kind


def module(tmp_path: Path, name: str, files: dict[str, str]) -> dict[str, object]:
    directory = tmp_path / name.replace("/", "_")
    directory.mkdir()
    for file, text in files.items():
        (directory / file).write_text(text, encoding="utf-8")
    return {"Path": name, "Version": "v1.0.0", "Dir": str(directory)}


def listing(*modules: dict[str, object]) -> str:
    packages = [{"ImportPath": "fmt", "Standard": True}, {"ImportPath": "yoink", "Module": {"Path": "yoink", "Main": True}}]
    packages += [{"ImportPath": m["Path"], "Module": m} for m in modules]
    packages += [{"ImportPath": f"{modules[0]['Path']}/sub", "Module": modules[0]}] if modules else []
    return "\n".join(json.dumps(p, indent=1) for p in packages)


def test_the_main_module_and_the_standard_library_are_no_dependencies(tmp_path: Path) -> None:
    a = module(tmp_path, "example.com/a", {"LICENSE": APACHE})
    found = check_licenses.parse_go_list(listing(a))
    assert [(m.path, m.version) for m in found] == [("example.com/a", "v1.0.0")]


def test_allowed_licences_pass_and_the_notices_carry_licence_and_notice_texts(tmp_path: Path) -> None:
    a = module(tmp_path, "example.com/a", {"LICENSE": APACHE, "NOTICE": "Copyright A\n"})
    b = module(tmp_path, "example.com/b", {"LICENSE.md": MIT})
    notices = tmp_path / "out" / "THIRD_PARTY_NOTICES"
    assert check_licenses.main(["--notices", str(notices)], listing(a, b)) == 0
    text = notices.read_text(encoding="utf-8")
    assert "example.com/a v1.0.0 (Apache-2.0)" in text
    assert "Copyright A" in text
    assert "example.com/b v1.0.0 (MIT)" in text
    assert "Permission is hereby granted" in text


def test_a_module_under_several_allowed_licences_carries_all_of_them(tmp_path: Path) -> None:
    a = module(tmp_path, "example.com/a", {"LICENSE": APACHE, "LICENSE.ported": MIT})
    notices = tmp_path / "THIRD_PARTY_NOTICES"
    assert check_licenses.main(["--notices", str(notices)], listing(a)) == 0
    text = notices.read_text(encoding="utf-8")
    assert "example.com/a v1.0.0 (Apache-2.0 AND MIT)" in text
    assert "--- LICENSE.ported ---" in text


@pytest.mark.parametrize(
    "files", [{}, {"LICENSE": GPL}, {"LICENSE": "All rights reserved.\n"}, {"LICENSE": APACHE, "COPYING": GPL}]
)
def test_a_missing_unknown_or_copyleft_licence_fails(
    tmp_path: Path, capsys: pytest.CaptureFixture[str], files: dict[str, str]
) -> None:
    bad = module(tmp_path, "example.com/bad", files)
    notices = tmp_path / "THIRD_PARTY_NOTICES"
    assert check_licenses.main(["--notices", str(notices)], listing(bad)) == 1
    assert "example.com/bad v1.0.0  REFUSED" in capsys.readouterr().out
    assert not notices.exists()


def test_the_packages_to_list_are_the_arguments(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    a = module(tmp_path, "example.com/a", {"LICENSE": APACHE})
    asked: list[list[str]] = []

    def go_list(_root: Path, packages: list[str]) -> str:
        asked.append(packages)
        return listing(a)

    monkeypatch.setattr(check_licenses, "go_list", go_list)
    assert check_licenses.main(["--root", str(tmp_path), "--packages", ".", "./cmd/x"]) == 0
    assert check_licenses.main(["--root", str(tmp_path)]) == 0
    assert asked == [[".", "./cmd/x"], ["./..."]]
