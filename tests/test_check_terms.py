"""scripts/check_terms.py: every term of the forbidden list, in a tracked file's content or path, is found and named."""

from __future__ import annotations

import subprocess
from typing import TYPE_CHECKING

import pytest

import check_terms

if TYPE_CHECKING:
    from pathlib import Path


def repository(tmp_path: Path, files: dict[str, bytes]) -> Path:
    subprocess.run(["git", "init", "-q", str(tmp_path)], check=True)
    for name, content in files.items():
        path = tmp_path / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(content)
    subprocess.run(["git", "-C", str(tmp_path), "add", "--", *files], check=True)
    return tmp_path


def test_the_terms_are_one_pattern_per_line_without_blanks_and_comments() -> None:
    terms = check_terms.parse_terms("acme\n\n# a comment\n  \\bfoo-\\d+\\b  \n")
    assert [term.pattern for term in terms] == [b"acme", b"\\bfoo-\\d+\\b"]


def test_a_term_that_is_no_pattern_is_refused() -> None:
    with pytest.raises(ValueError, match=r"line 2: 'a\(' is no regular expression"):
        check_terms.parse_terms("acme\na(\n")


def test_terms_match_regardless_of_case_in_content_and_paths(tmp_path: Path) -> None:
    root = repository(
        tmp_path,
        {
            "README.md": b"Run it\nagainst ACME's store\n",
            "docs/acme-store.md": b"neutral\n",
            "clean.go": b"package clean\n",
        },
    )
    found = check_terms.findings(root, check_terms.parse_terms("acme"))
    assert [(f.path, f.line, f.term) for f in found] == [
        ("README.md", 2, "acme"),
        ("docs/acme-store.md", 0, "acme"),
    ]


def test_every_occurrence_counts_and_binary_files_are_read_as_bytes(tmp_path: Path) -> None:
    root = repository(tmp_path, {"a.txt": b"acme acme\nacme\n", "logo.png": b"\x89PNG\x00\xffacme\x00"})
    found = check_terms.findings(root, check_terms.parse_terms("acme"))
    assert [(f.path, f.line) for f in found] == [("a.txt", 1), ("a.txt", 1), ("a.txt", 2), ("logo.png", 1)]


def test_untracked_files_are_not_read(tmp_path: Path) -> None:
    root = repository(tmp_path, {"a.txt": b"neutral\n"})
    (root / "notes.txt").write_text("acme\n", encoding="utf-8")
    assert check_terms.findings(root, check_terms.parse_terms("acme")) == []


def test_the_report_counts_per_term_and_fails_on_a_finding(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    root = repository(tmp_path, {"a.txt": b"acme\nexample-12 acme\n"})
    assert check_terms.main(["--root", str(root)], {"FORBIDDEN_TERMS": "acme\n\\bexample-\\d+"}) == 1
    out = capsys.readouterr()
    assert "a.txt:1: acme" in out.err
    assert "a.txt:2: \\bexample-\\d+" in out.err
    assert "2 acme" in out.out
    assert "1 \\bexample-\\d+" in out.out


def test_a_clean_repository_passes(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    root = repository(tmp_path, {"a.txt": b"neutral\n"})
    assert check_terms.main(["--root", str(root)], {"FORBIDDEN_TERMS": "acme"}) == 0
    assert "no forbidden term in 1 files" in capsys.readouterr().out


def test_without_terms_the_check_fails_instead_of_passing(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    root = repository(tmp_path, {"a.txt": b"neutral\n"})
    assert check_terms.main(["--root", str(root)], {}) == 2
    assert "FORBIDDEN_TERMS" in capsys.readouterr().err


def test_the_terms_can_come_from_a_file(tmp_path: Path) -> None:
    root = repository(tmp_path / "repo", {"a.txt": b"acme\n"})
    terms = tmp_path / "terms.txt"
    terms.write_text("acme\n", encoding="utf-8")
    assert check_terms.main(["--root", str(root), "--terms-file", str(terms)], {}) == 1


def test_reported_terms_are_listed_without_failing(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    root = repository(tmp_path, {"a.txt": b"legacy\nlegacy\n"})
    assert check_terms.main(["--root", str(root)], {"FORBIDDEN_TERMS": "acme", "REPORTED_TERMS": "legacy"}) == 0
    out = capsys.readouterr()
    assert "a.txt:1: legacy (reported)" in out.err
    assert "no forbidden term in 1 files" in out.out
    assert "2 occurrences of reported terms in 1 files:" in out.out
    assert "2 legacy" in out.out


def test_a_forbidden_term_fails_beside_reported_ones(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    root = repository(tmp_path, {"a.txt": b"legacy acme\n"})
    assert check_terms.main(["--root", str(root)], {"FORBIDDEN_TERMS": "acme", "REPORTED_TERMS": "legacy"}) == 1
    out = capsys.readouterr()
    assert "a.txt:1: acme\n" in out.err
    assert "a.txt:1: legacy (reported)" in out.err


def test_reported_terms_alone_are_no_list(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    root = repository(tmp_path, {"a.txt": b"neutral\n"})
    assert check_terms.main(["--root", str(root)], {"REPORTED_TERMS": "legacy"}) == 2
    assert "FORBIDDEN_TERMS" in capsys.readouterr().err


def test_a_reported_term_that_is_no_pattern_is_refused(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    root = repository(tmp_path, {"a.txt": b"neutral\n"})
    assert check_terms.main(["--root", str(root)], {"FORBIDDEN_TERMS": "acme", "REPORTED_TERMS": "a("}) == 2
    assert "REPORTED_TERMS" in capsys.readouterr().err


def test_the_reported_terms_can_come_from_a_file(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    root = repository(tmp_path / "repo", {"a.txt": b"legacy\n"})
    terms = tmp_path / "reported.txt"
    terms.write_text("legacy\n", encoding="utf-8")
    assert check_terms.main(["--root", str(root), "--reported-terms-file", str(terms)], {"FORBIDDEN_TERMS": "acme"}) == 0
    assert "a.txt:1: legacy (reported)" in capsys.readouterr().err
