"""scripts/changelog.py and scripts/check_release.py: a merge request's changelog fragment, the release merge request that moves
the fragments into CHANGELOG.md, and what a merge request's and a release tag's pipeline accept."""

from __future__ import annotations

from pathlib import Path

import pytest

import changelog
import check_release

ROOT = Path(__file__).resolve().parent.parent

RELEASED = """# Changelog

## [1.2.0] - 2026-11-20

- The newest release's entry.

## [1.1.0] - 2026-11-10

- An older release's entry.
"""
ONE_LINE = "changelog.d/ok.md: an entry is one line that starts with `- `, as in CHANGELOG.md"
SLUG = "a fragment is named <short-slug>.md, lowercase letters, digits and hyphens"


def repository(tmp_path: Path, fragments: dict[str, str], text: str = RELEASED) -> Path:
    (tmp_path / "CHANGELOG.md").write_text(text, encoding="utf-8")
    if fragments:
        (tmp_path / changelog.FRAGMENTS).mkdir()
    for name, entry in fragments.items():
        (tmp_path / changelog.FRAGMENTS / name).write_text(entry, encoding="utf-8")
    return tmp_path


def test_a_release_moves_every_fragment_into_a_new_top_section_and_deletes_it(tmp_path: Path) -> None:
    root = repository(tmp_path, {"step-logs.md": "- Kept step logs.\n", "a-console.md": "- A console fix."})
    assert changelog.release("1.3.0", "2026-11-28", root) == 2
    assert (root / "CHANGELOG.md").read_text(encoding="utf-8") == RELEASED.replace(
        "## [1.2.0]", "## [1.3.0] - 2026-11-28\n\n- A console fix.\n- Kept step logs.\n\n## [1.2.0]"
    )
    assert changelog.fragments(root) == []
    assert check_release.problems(root, "v1.3.0") == []
    assert check_release.notes("1.3.0", root) == "- A console fix.\n- Kept step logs."


def test_a_first_release_starts_the_changelog(tmp_path: Path) -> None:
    root = repository(tmp_path, {"first.md": "- The first entry.\n"}, "# Changelog\n")
    changelog.release("0.1.0", "2026-11-28", root)
    assert (root / "CHANGELOG.md").read_text(encoding="utf-8") == "# Changelog\n\n## [0.1.0] - 2026-11-28\n\n- The first entry.\n"


@pytest.mark.parametrize(
    ("version", "fragments", "error"),
    [
        ("1.3.0", {}, "no fragment in changelog.d"),
        ("1.3", {"a.md": "- A."}, "'1.3' is no X.Y.Z version"),
        ("01.3.0", {"a.md": "- A."}, "'01.3.0' is no X.Y.Z version"),
        ("1.2.0", {"a.md": "- A."}, "1.2.0 is not newer than CHANGELOG.md's top entry 1.2.0"),
        ("1.1.9", {"a.md": "- A."}, "1.1.9 is not newer than CHANGELOG.md's top entry 1.2.0"),
        ("1.3.0", {"a.md": "- A.", "b.md": "- B.\n- C.\n"}, "changelog.d/b.md: an entry is one line"),
    ],
)
def test_a_release_that_would_be_wrong_changes_nothing(
    tmp_path: Path, version: str, fragments: dict[str, str], error: str
) -> None:
    root = repository(tmp_path, fragments)
    with pytest.raises(changelog.ReleaseError, match=error):
        changelog.release(version, "2026-11-28", root)
    assert (root / "CHANGELOG.md").read_text(encoding="utf-8") == RELEASED
    assert sorted(path.name for path in changelog.fragments(root)) == sorted(fragments)


@pytest.mark.parametrize(
    ("name", "entry", "error"),
    [
        ("ok.md", "", ONE_LINE),
        ("ok.md", "A change.\n", ONE_LINE),
        ("ok.md", "- \n", ONE_LINE),
        ("ok.md", "- One.\n\n- Two.\n", ONE_LINE),
        ("ok.md", "## [1.3.0] - 2026-11-28\n", ONE_LINE),
        ("Step_Logs.md", "- A.", "changelog.d/Step_Logs.md: " + SLUG),
        ("step-logs.txt", "- A.", "changelog.d/step-logs.txt: " + SLUG),
    ],
)
def test_a_fragment_is_one_bullet_in_a_file_named_by_a_slug(tmp_path: Path, name: str, entry: str, error: str) -> None:
    root = repository(tmp_path, {name: entry})
    assert changelog.problems(root) == [error]
    assert check_release.problems(root, None) == [error]


def test_a_merge_request_adds_a_fragment_and_leaves_the_changelog_as_it_is(tmp_path: Path) -> None:
    assert check_release.problems(repository(tmp_path, {}), None) == []
    assert check_release.problems(repository(tmp_path, {"step-logs.md": "- Kept step logs.\n"}, RELEASED), None) == []


def test_a_release_tag_needs_its_section_and_leaves_later_fragments_to_the_next(tmp_path: Path) -> None:
    """The tag names a release section of CHANGELOG.md. A fragment merged after the release merge request moved the
    others is the next release's: the tag's pipeline passes with it (v0.27.0 failed on one)."""
    root = repository(tmp_path, {"step-logs.md": "- Kept step logs.\n"})
    assert check_release.problems(root, "v1.2.0") == []
    (root / changelog.FRAGMENTS / "step-logs.md").unlink()
    assert check_release.problems(root, "v1.2.0") == []
    assert check_release.problems(root, "v1.3.0") == ["the tag v1.3.0 names no release section of CHANGELOG.md"]
    # a section below the top is the tag's too: a later release merged before its pipeline ran
    assert check_release.problems(root, "v1.1.0") == []


@pytest.mark.parametrize("heading", ["## [Unreleased]", "## [01.2.0] - 2026-11-20", "## 1.2.0"])
def test_the_top_entry_is_a_dated_version(tmp_path: Path, heading: str) -> None:
    root = repository(tmp_path, {}, RELEASED.replace("## [1.2.0] - 2026-11-20", heading, 1))
    assert len(check_release.problems(root, None)) == 1
    assert "not a dated `## [X.Y.Z] - YYYY-MM-DD`" in check_release.problems(root, None)[0]


def test_the_release_merge_request_runs_the_script(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    root = repository(tmp_path, {"a.md": "- A."})
    assert changelog.main(["1.3.0", "--date", "2026-11-28"], root) == 0
    assert "## [1.3.0] - 2026-11-28" in (root / "CHANGELOG.md").read_text(encoding="utf-8")
    assert "1 fragment" in capsys.readouterr().out
    assert changelog.main(["1.4.0"], root) == 1
    assert "ERROR no fragment in changelog.d" in capsys.readouterr().err


def test_this_repositorys_changelog_and_fragments_pass_a_merge_requests_check() -> None:
    assert check_release.problems(ROOT, None) == []
    # a changelog that has no release yet holds only its Unreleased heading; one that has holds the newest's notes
    if changelog.top_version(ROOT):
        assert check_release.notes(changelog.top_version(ROOT), ROOT)
    else:
        assert changelog.top_heading(ROOT).group() == changelog.UNRELEASED  # type: ignore[union-attr]


def test_a_release_merge_request_fails_while_a_fragment_is_left(tmp_path: Path) -> None:
    """A fragment merged while a release merge request waits stays behind once it rebases: its pipeline fails, as the
    tag's would, before the release merges (v0.27.0 was tagged with one left)."""
    left = repository(tmp_path, {"late.md": "- A late change.\n"})
    assert check_release.problems(left, None, release=True) == [
        "changelog.d holds late.md: a release merge request moves every fragment into CHANGELOG.md (scripts/changelog.py)"
    ]
    assert check_release.problems(left, None) == []


def test_a_release_merge_request_without_fragments_passes(tmp_path: Path) -> None:
    assert check_release.problems(repository(tmp_path, {}), None, release=True) == []


UNRELEASED = "# Changelog\n\n## [Unreleased]\n"


def test_a_changelog_without_a_release_passes_with_its_unreleased_heading(tmp_path: Path) -> None:
    root = repository(tmp_path, {"first.md": "- The first entry.\n"}, UNRELEASED)
    assert check_release.problems(root, None) == []
    assert check_release.problems(root, "v0.1.0") != []


def test_the_first_release_takes_the_unreleased_headings_place(tmp_path: Path) -> None:
    root = repository(tmp_path, {"first.md": "- The first entry.\n"}, UNRELEASED)
    changelog.release("0.1.0", "2026-12-01", root)
    assert (root / "CHANGELOG.md").read_text(encoding="utf-8") == "# Changelog\n\n## [0.1.0] - 2026-12-01\n\n- The first entry.\n"
