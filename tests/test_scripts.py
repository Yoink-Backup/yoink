"""The pipeline's scripts: what they refuse, what they publish and what they leave out of an output."""

from __future__ import annotations

import hashlib
import json
from pathlib import Path
from typing import Any

import pytest

import build_release
import check_lock
import check_public_binary
import check_public_tree
import gitlab_release
import publish_release

ROOT = Path(__file__).resolve().parent.parent


def test_the_locks_and_the_python_they_are_for_agree() -> None:
    assert check_lock.problems() == []
    assert check_lock.python_problems() == []


def test_the_browser_lock_is_for_the_python_of_the_playwright_image(tmp_path: Path) -> None:
    for name in ("uv.toml", "pyproject.toml"):
        (tmp_path / name).write_text((ROOT / name).read_text(encoding="utf-8"), encoding="utf-8")
    ci = (ROOT / ".gitlab-ci.yml").read_text(encoding="utf-8")
    (tmp_path / ".gitlab-ci.yml").write_text(ci.replace("-noble@sha256:", "-jammy@sha256:"), encoding="utf-8")
    assert check_lock.python_problems(tmp_path) == [
        ".gitlab-ci.yml: the Playwright image's Ubuntu jammy runs Python 3.10, but requirements-browser.txt is locked for 3.12"
    ]
    (tmp_path / ".gitlab-ci.yml").write_text(ci.replace("-noble@sha256:", "-plucky@sha256:"), encoding="utf-8")
    assert check_lock.python_problems(tmp_path) == [
        ".gitlab-ci.yml: the Playwright image's Ubuntu plucky has no known Python: add it to scripts/check_lock.py"
    ]


@pytest.mark.parametrize(
    ("tag", "explicit", "want"),
    [
        ("v1.2.3", None, "1.2.3"),
        (None, None, "0.0.0-ci"),
        (None, "2.0.0", "2.0.0"),
        ("v1.2.3", "9.9.9", "9.9.9"),
        (None, "0.0.0-main.g0a1b2c3", "0.0.0-main.g0a1b2c3"),
        (None, "0.0.0-main.g0123456", "0.0.0-main.g0123456"),
    ],
)
def test_the_version_of_a_build(tag: str | None, explicit: str | None, want: str) -> None:
    assert build_release.release_version(tag, explicit) == want


@pytest.mark.parametrize(
    ("tag", "explicit", "commit", "want"),
    [
        # a build of a commit names it, whichever pipeline builds it, so that every pipeline builds the same bytes
        (None, None, "0a1b2c3d4e5f60718293a4b5c6d7e8f901234567", "0.0.0-main.g0a1b2c3"),
        ("v1.2.3", None, "0a1b2c3d4e5f60718293a4b5c6d7e8f901234567", "1.2.3"),
        (None, "0.0.0-main.g0a1b2c3", "0a1b2c3d4e5f60718293a4b5c6d7e8f901234567", "0.0.0-main.g0a1b2c3"),
        (None, None, "", "0.0.0-ci"),
    ],
)
def test_a_build_of_a_commit_is_named_by_the_commit(tag: str | None, explicit: str | None, commit: str, want: str) -> None:
    assert build_release.release_version(tag, explicit, commit) == want


@pytest.mark.parametrize("commit", ["0A1B2C3", "xyz1234", "0a1b2c"])
def test_a_commit_that_is_none_is_refused(commit: str) -> None:
    with pytest.raises(ValueError, match="commit"):
        build_release.release_version(None, None, commit)


@pytest.mark.parametrize("tag", ["v1.2", "1.2.3.4", "vx", "v01.2.3", "v1.2.3-main.0a1b2c3", "v0.0.0-main.xyz"])
def test_a_version_that_is_none_is_refused(tag: str) -> None:
    with pytest.raises(ValueError, match=r"no X\.Y\.Z"):
        build_release.release_version(tag, None)


@pytest.mark.parametrize("version", ["0.0.0-main.0123456", "0.0.0-main.0a1b2c3"])
def test_a_snapshot_names_its_commit_after_a_letter(version: str) -> None:
    # an identifier of digits alone may not start with 0 (SemVer), which a short commit can: g keeps it alphanumeric
    with pytest.raises(ValueError, match=r"no X\.Y\.Z"):
        build_release.release_version(None, version)


def test_a_release_has_six_binaries_named_for_their_platform() -> None:
    names = [build_release.binary_name("1.0.0", goos, goarch) for goos, goarch in build_release.PLATFORMS]
    assert names == [
        "yoink_1.0.0_linux_amd64",
        "yoink_1.0.0_linux_arm64",
        "yoink_1.0.0_darwin_amd64",
        "yoink_1.0.0_darwin_arm64",
        "yoink_1.0.0_windows_amd64.exe",
        "yoink_1.0.0_windows_arm64.exe",
    ]
    assert build_release.sums_name("1.0.0") == "yoink_1.0.0_SHA256SUMS"


def test_one_platform_can_be_chosen_and_an_unknown_one_is_refused() -> None:
    assert build_release.platforms("linux/amd64") == (("linux", "amd64"),)
    assert build_release.platforms(None) == build_release.PLATFORMS
    with pytest.raises(ValueError, match="plan9"):
        build_release.platforms("plan9/amd64")


def test_the_checksum_line_is_the_one_sha256sum_checks(tmp_path: Path) -> None:
    binary = tmp_path / "yoink_1.0.0_linux_amd64"
    binary.write_bytes(b"binary")
    assert build_release.checksum_line(binary) == f"{hashlib.sha256(b'binary').hexdigest()}  {binary.name}"


# the hosting's lists, as its variables give them: its internal domain and a former one, and below the domain the API group a
# binary may name, and one name below that group
NAMES = {
    "BINARY_FORBIDDEN_NAMES": "internal.example\n# a former domain\nold.example\n",
    "BINARY_ALLOWED_NAMES": "backup.internal.example\narchive.backup.internal.example\n",
}


def binary(directory: Path, platform: str = "linux_amd64") -> Path:
    return directory / f"{build_release.PROGRAM}_1.0.0_{platform}"


def test_a_binary_with_a_forbidden_name_or_a_private_key_is_refused(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    binary(tmp_path).write_bytes(b"\x7fELF program 1.0.0")
    assert check_public_binary.main([str(tmp_path)], NAMES) == 0
    for leak in (b"registry.internal.example", b"git.old.example", b"-----BEGIN OPENSSH PRIVATE KEY-----"):
        binary(tmp_path, "darwin_arm64").write_bytes(b"\x7fELF " + leak)
        assert check_public_binary.main([str(tmp_path)], NAMES) == 1
        assert "darwin_arm64 contains" in capsys.readouterr().err
    assert check_public_binary.main([str(tmp_path / "empty")], NAMES) == 1


def test_without_the_hostings_names_the_origin_names_are_still_checked(
    tmp_path: Path, capsys: pytest.CaptureFixture[str], monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(check_public_binary, "NAME_DIGESTS", frozenset({check_public_tree.digest("acme")}))
    binary(tmp_path).write_bytes(b"\x7fELF program 1.0.0 acmes")
    assert check_public_binary.main([str(tmp_path)], {}) == 0
    binary(tmp_path).write_bytes(b"\x7fELF program 1.0.0 /src/Acme/x")
    assert check_public_binary.main([str(tmp_path)], {}) == 1
    assert "linux_amd64 contains the name 'Acme'" in capsys.readouterr().err


def test_a_name_counts_only_in_text_not_in_the_bytes_of_machine_code(
    tmp_path: Path, capsys: pytest.CaptureFixture[str], monkeypatch: pytest.MonkeyPatch
) -> None:
    """Machine code holds every short run of letters somewhere, such as a call's offset that reads as a name between two
    bytes that are no text; a name counts where it stands in text, as the program's strings hold it."""
    monkeypatch.setattr(check_public_binary, "NAME_DIGESTS", frozenset({check_public_tree.digest("acm")}))
    binary(tmp_path).write_bytes(b"\x7fELF \x00\xe8aCm\xfeH\x8b")
    assert check_public_binary.main([str(tmp_path)], {}) == 0
    binary(tmp_path).write_bytes(b"\x7fELF \x00\xe8acm\x00")
    assert check_public_binary.main([str(tmp_path)], {}) == 0
    for text in (b"\x00registry.acm.example\x00", b"\xfe/src/acm/x.go\xfe", b"\x00acm-project\x00"):
        binary(tmp_path).write_bytes(b"\x7fELF " + text)
        assert check_public_binary.main([str(tmp_path)], {}) == 1, text
        assert "contains the name 'acm'" in capsys.readouterr().err


def test_an_allowed_name_counts_only_while_no_name_stands_below_it(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    """The API group is no host, and neither is the one name below it that the hosting allows; any other name below either
    of them, or the domain itself, is still refused."""
    binary(tmp_path).write_bytes(b"\x7fELF backup.internal.example/v1alpha1 archive.backup.internal.example/v1alpha1")
    assert check_public_binary.main([str(tmp_path)], NAMES) == 0
    for leak in (
        b"login.internal.example",
        b"git.backup.internal.example",
        b"s3.archive.backup.internal.example",
        b"internal.example",
    ):
        binary(tmp_path).write_bytes(b"\x7fELF backup.internal.example/v1alpha1 " + leak)
        assert check_public_binary.main([str(tmp_path)], NAMES) == 1, leak
        assert "linux_amd64 contains" in capsys.readouterr().err


def test_only_a_protected_release_tag_publishes() -> None:
    assert publish_release.check_ref("v1.2.3", "true") == "1.2.3"
    for tag, protected in [(None, "true"), ("main", "true"), ("v1.2", "true"), ("v1.2.3", "false"), ("v1.2.3", None)]:
        with pytest.raises(publish_release.PublishError):
            publish_release.check_ref(tag, protected)


def test_the_files_of_another_version_or_without_checksums_are_refused(tmp_path: Path) -> None:
    (tmp_path / "yoink_1.0.0_linux_amd64").write_bytes(b"x")
    with pytest.raises(publish_release.PublishError, match="no checksum"):
        publish_release.files_of(tmp_path, "1.0.0")
    (tmp_path / "yoink_1.0.0_SHA256SUMS").write_text("sums")
    assert [path.name for path in publish_release.files_of(tmp_path, "1.0.0")] == [
        "yoink_1.0.0_SHA256SUMS",
        "yoink_1.0.0_linux_amd64",
    ]
    with pytest.raises(publish_release.PublishError, match=r"not files of version 2\.0\.0"):
        publish_release.files_of(tmp_path, "2.0.0")


TOKEN_URL = "https://files.example/token"
FILES_URL = "https://files.example/upload"


class Registry:
    """A file repository that answers as a generic file repository does and keeps what it is sent."""

    def __init__(self, held: dict[str, bytes] | None = None) -> None:
        self.held = held or {}
        self.calls: list[tuple[str, str, dict[str, str]]] = []

    def __call__(self, url: str, *, method: str, headers: dict[str, str], data: bytes | None = None) -> tuple[int, bytes]:
        self.calls.append((method, url, headers))
        if url == TOKEN_URL:
            return (200, json.dumps({"username": "ci", "access_token": "registry-secret"}).encode())
        name = url.rsplit("/", maxsplit=1)[-1]
        if method == "PUT":
            if name in self.held:
                return 409, b"exists"
            self.held[name] = data or b""
            return 201, b"{}"
        return (200, self.held[name]) if name in self.held else (404, b"")


def release_files(directory: Path, content: bytes = b"binary") -> None:
    (directory / "yoink_1.0.0_linux_amd64").write_bytes(content)
    (directory / "yoink_1.0.0_SHA256SUMS").write_bytes(b"sums")


def release_environment(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("CI_COMMIT_TAG", "v1.0.0")
    monkeypatch.setenv("CI_COMMIT_REF_PROTECTED", "true")
    monkeypatch.setenv("RELEASE_ID_TOKEN", "id-token-secret")
    monkeypatch.setenv("RELEASE_TOKEN_URL", TOKEN_URL)
    monkeypatch.setenv("RELEASE_FILES_URL", FILES_URL)
    monkeypatch.setenv("RELEASE_DOWNLOAD_URL", "https://files.example/releases")


def test_the_files_are_uploaded_with_the_registry_token_and_a_retry_publishes_nothing_twice(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    release_files(tmp_path)
    registry = Registry()
    monkeypatch.setattr(publish_release, "request", registry)
    release_environment(monkeypatch)
    assert publish_release.main(["--dist", str(tmp_path)]) == 0
    assert publish_release.main(["--dist", str(tmp_path)]) == 0  # the same files again: as published
    output = capsys.readouterr()
    assert "yoink_1.0.0_linux_amd64: published" in output.out
    assert "yoink_1.0.0_linux_amd64: exists" in output.out
    put = next(call for call in registry.calls if call[0] == "PUT")
    assert put[1].startswith(f"{FILES_URL}/{build_release.PROGRAM}/1.0.0/")
    assert put[2]["Authorization"] == "Bearer registry-secret"
    assert "id-token-secret" not in output.out + output.err
    assert "registry-secret" not in output.out + output.err


def test_other_bytes_of_a_published_version_are_never_overwritten(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    release_files(tmp_path, b"another binary")
    monkeypatch.setattr(publish_release, "request", Registry({"yoink_1.0.0_linux_amd64": b"the published binary"}))
    release_environment(monkeypatch)
    assert publish_release.main(["--dist", str(tmp_path)]) == 1
    assert "immutable" in capsys.readouterr().err


def test_a_job_without_an_id_token_or_on_a_branch_publishes_nothing(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    release_files(tmp_path)
    registry = Registry()
    monkeypatch.setattr(publish_release, "request", registry)
    monkeypatch.delenv("CI_COMMIT_TAG", raising=False)
    monkeypatch.setenv("CI_COMMIT_REF_PROTECTED", "true")
    monkeypatch.delenv("RELEASE_ID_TOKEN", raising=False)
    assert publish_release.main(["--dist", str(tmp_path)]) == 1
    monkeypatch.setenv("CI_COMMIT_TAG", "v1.0.0")
    assert publish_release.main(["--dist", str(tmp_path)]) == 1
    assert registry.calls == []


def test_the_registry_is_reached_over_https_only() -> None:
    with pytest.raises(publish_release.PublishError, match="https"):
        publish_release.request("http://files.example/x", method="GET", headers={})


def test_the_release_links_its_files_and_names_the_image_with_its_digest() -> None:
    links = gitlab_release.asset_links("https://git.example/p", 7, ["a", "SUMS"])
    assert links[0] == {"name": "a", "url": "https://git.example/p/-/jobs/7/artifacts/raw/dist/a", "link_type": "package"}
    digest = "sha256:" + "ab" * 32
    install = "Operators get it from the collection."
    payload: dict[str, Any] = gitlab_release.body(
        "v1.2.3", "notes", links, gitlab_release.pinned("registry.example/program", "v1.2.3", digest), install
    )
    assert payload["tag_name"] == "v1.2.3"
    assert f"`registry.example/program:v1.2.3@{digest}`" in payload["description"]
    assert install in payload["description"]
    assert payload["assets"]["links"] == links
    without = gitlab_release.body("v1.2.3", "notes", links, gitlab_release.pinned("registry.example/program", "v1.2.3", None))
    assert "build-image-release job's log" in without["description"]


def test_an_image_digest_is_none_without_an_id_token_or_a_registry_that_answers() -> None:
    assert gitlab_release.image_digest("registry.example/g/p/p", "v1.0.0", None, "https://registry.example/token") is None
    assert gitlab_release.image_digest("registry.example/g/p/p", "v1.0.0", "token", None) is None
    assert gitlab_release.image_digest("noslash", "v1.0.0", "token", "https://registry.example/token") is None
