"""The browser tests' fixtures: the real console binary, as a fleet console of two clusters (east and west) whose Kubernetes
APIs are fake_kube's servers with the fixtures of tests/browser/fixtures, and a headless Chromium driven by Playwright.

The binary is the linux/amd64 one in YOINK_DIST (CI: the job build's dist/), or a `go build` of the checkout when it is unset.
The browser is the Playwright release's own Chromium (CI: the Playwright image's), or CHROMIUM_EXECUTABLE.
"""

from __future__ import annotations

import base64
import json
import os
import re
import socket
import subprocess
import time
import urllib.error
import urllib.request
from dataclasses import dataclass
from datetime import UTC, datetime
from pathlib import Path
from typing import TYPE_CHECKING

import pytest
from fake_kube import Cluster, FakeKube
from playwright.sync_api import Browser, BrowserContext, Locator, Page, Playwright, Route, expect, sync_playwright

if TYPE_CHECKING:
    from collections.abc import Callable, Iterator

ROOT = Path(__file__).resolve().parents[2]
FIXTURES = Path(__file__).resolve().parent / "fixtures"
# an operator who may read every namespace, and one whose role covers the idp namespace alone
OPERATOR = "operator-token"
KEYCLOAK_ONLY = "idp-token"
# an operator whose role reads DataSets and Restores but neither Backups nor BackupTiers
NO_BACKUPS = "no-backups-token"
# a backup operator, who may also start backups and restores: they may create Backups and Restores, and update and
# create the stores a restore is of, which the cluster's admission asks of whoever restores
BACKUP_OPERATOR = "backup-operator-token"
# a person who may create Backups and Restores but has no right on the stores: they test restores, and admission
# refuses every other restore of theirs
RUN_CREATOR = "run-creator-token"
# a person who may also update the stores, but create none: no separate copy
STORE_UPDATER = "store-updater-token"
STORES = frozenset({"postgresqldatabases", "externalsecrets"})
TOKENS: dict[str, frozenset[str] | None] = {
    OPERATOR: None,
    KEYCLOAK_ONLY: frozenset({"idp"}),
    NO_BACKUPS: None,
    BACKUP_OPERATOR: None,
    RUN_CREATOR: None,
    STORE_UPDATER: None,
}
DENIED = {NO_BACKUPS: frozenset({"backups", "backuptiers"})}
CREATORS = {
    BACKUP_OPERATOR: frozenset({"backups", "restores"}) | STORES,
    RUN_CREATOR: frozenset({"backups", "restores"}),
    STORE_UPDATER: frozenset({"backups", "restores"}),
}
# who may update a store without the right to create one
UPDATERS = {STORE_UPDATER: STORES}
# the origin the console accepts job forms from (--job-origin); the tests' browser sends it (see submitting)
JOB_ORIGIN = "https://yoink.test"
# who holds the rights the actions need, as the chart mounts it (web.rightHolders)
RIGHT_HOLDERS = {
    "create backups.backup.yoink-backup.org": "backup-operators",
    "create restores.backup.yoink-backup.org": "backup-operators",
    "patch backups.backup.yoink-backup.org": "backup-operators",
    "patch restores.backup.yoink-backup.org": "backup-operators",
}


@dataclass
class Console:
    """The running console and the fake clusters behind it. stop and start end and restart its process on the same
    address, as a redeployment does."""

    url: str
    clusters: dict[str, Cluster]
    command: list[str]
    log: Path
    process: subprocess.Popen[bytes] | None = None

    def start(self) -> None:
        with self.log.open("ab") as log:
            self.process = subprocess.Popen(self.command, stderr=log)
        try:
            wait_until_serving(self.url + "/", self.process)
        except RuntimeError as e:
            self.stop()
            output = self.log.read_text(encoding="utf-8", errors="replace")
            if "address already in use" in output:
                raise PortInUseError(f"{e}: its address was in use") from None
            raise RuntimeError(f"{e}:\n{output[-4000:]}") from None

    def stop(self) -> None:
        if self.process is not None:
            self.process.terminate()
            self.process.wait(timeout=10)
            self.process = None


class PortInUseError(RuntimeError):
    """The console exited because its address was in use."""


# how often start_console picks a new port when the console finds its port taken
PORT_ATTEMPTS = 5


def start_console(
    clusters: dict[str, Cluster], command_for: Callable[[str], list[str]], log: Path, port: Callable[[], int] | None = None
) -> Console:
    """Starts the console on a port picked free. Another test's server or any process's outgoing connection, whose local
    ports come from the same range, can take the port before the console binds it: the console then starts on a new one."""
    for attempt in range(1, PORT_ATTEMPTS + 1):
        url = f"http://127.0.0.1:{(port or free_port)()}"
        running = Console(url, clusters, command_for(url), log)
        try:
            running.start()
        except PortInUseError:
            if attempt == PORT_ATTEMPTS:
                raise
            continue
        return running
    raise AssertionError("unreachable")


def console_command(binary: Path, directory: Path, east: FakeKube, west: FakeKube) -> Callable[[str], list[str]]:
    """The console's command for a URL, a fleet of the two fake clusters."""
    fleet = [
        # the kubeconfig context people name east by, which the commands to copy use; west keeps its name
        {"name": name, "server": api.url, "caData": base64.b64encode(api.ca_pem).decode()}
        | ({"kubeContext": "east-admin"} if name == "east" else {})
        for name, api in (("east", east), ("west", west))
    ]
    inventory = directory / "fleet.json"
    inventory.write_text(json.dumps(fleet), encoding="utf-8")
    holders = directory / "holders.json"
    holders.write_text(json.dumps(RIGHT_HOLDERS), encoding="utf-8")

    def command(url: str) -> list[str]:
        # no Service sends it connections: it stops at once instead of serving on for the platform's stop delay
        out = [str(binary), "web", "--fleet", str(inventory), "--listen", url.removeprefix("http://"), "--stop-delay=0s"]
        return [*out, "--enable-jobs", "--job-origin", JOB_ORIGIN, "--right-holders", str(holders)]

    return command


def free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def wait_until_serving(url: str, process: subprocess.Popen[bytes]) -> None:
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        if process.poll() is not None:
            raise RuntimeError(f"the console exited with {process.returncode}")
        try:
            urllib.request.urlopen(url, timeout=2)  # noqa: S310 - the test's own console
        except urllib.error.HTTPError:
            return  # it answers: 401 without a token
        except OSError:
            time.sleep(0.1)
            continue
        return
    raise RuntimeError("the console did not start within 30 s")


@pytest.fixture(scope="session")
def binary(tmp_path_factory: pytest.TempPathFactory) -> Path:
    dist = os.environ.get("YOINK_DIST")
    if dist:
        found = sorted(Path(dist).resolve().glob("yoink_*_linux_amd64"))
        if len(found) != 1:
            raise RuntimeError(f"{dist} holds {len(found)} linux/amd64 binaries, not one")
        return found[0]
    built = tmp_path_factory.mktemp("bin") / "yoink"
    subprocess.run(["go", "build", "-o", str(built), "./cmd/yoink"], cwd=ROOT, check=True, env={**os.environ, "CGO_ENABLED": "0"})
    return built


@pytest.fixture
def console(binary: Path, tmp_path: Path) -> Iterator[Console]:
    """A fresh console per test, so that a test's changes to the fake clusters never reach another test."""
    clusters = {
        name: Cluster.load(FIXTURES / f"{name}.json", TOKENS, DENIED, creators=CREATORS, updaters=UPDATERS)
        for name in ("east", "west")
    }
    with FakeKube(clusters["east"]) as east, FakeKube(clusters["west"]) as west:
        running = start_console(clusters, console_command(binary, tmp_path, east, west), tmp_path / "console.log")
        try:
            yield running
        finally:
            running.stop()


@pytest.fixture(scope="session")
def playwright() -> Iterator[Playwright]:
    with sync_playwright() as p:
        yield p


@pytest.fixture(scope="session")
def browser(playwright: Playwright) -> Iterator[Browser]:
    executable = os.environ.get("CHROMIUM_EXECUTABLE")
    # a Nix shell's library path breaks a system Chromium
    env: dict[str, str | float | bool] = {key: value for key, value in os.environ.items() if not key.startswith("LD_")}
    launched = playwright.chromium.launch(executable_path=executable or None, env=env)
    yield launched
    launched.close()


def open_context(
    browser: Browser,
    console: Console,
    token: str,
    width: int = 1280,
    height: int = 900,
    *,
    dark: bool = False,
    scripts: bool = True,
) -> BrowserContext:
    context = browser.new_context(
        base_url=console.url,
        extra_http_headers={"Authorization": f"Bearer {token}"},
        viewport={"width": width, "height": height},
        color_scheme="dark" if dark else "light",
        java_script_enabled=scripts,
    )
    context.set_default_timeout(10000)
    return context


@pytest.fixture
def page(browser: Browser, console: Console) -> Iterator[Page]:
    """A desktop page signed in as the operator who may read every namespace."""
    context = open_context(browser, console, OPERATOR)
    view = context.new_page()
    errors: list[str] = []
    view.on("pageerror", lambda error: errors.append(str(error)))
    yield view
    context.close()
    assert errors == [], "the page's scripts failed"


@pytest.fixture
def phone(browser: Browser, console: Console) -> Iterator[Page]:
    """A page 390 px wide, a phone's."""
    context = open_context(browser, console, OPERATOR, 390, 844)
    yield context.new_page()
    context.close()


@pytest.fixture
def dark(browser: Browser, console: Console) -> Iterator[Page]:
    """A desktop page whose browser prefers a dark color scheme."""
    context = open_context(browser, console, OPERATOR, dark=True)
    yield context.new_page()
    context.close()


def pick(select: Locator, value: str) -> None:
    """Choose with the pointer, as a mouse or a finger does: open the select, then pick an option. The scope bar's
    namespace select first loads the choices of the wider scope (navigation.js), which a focused select defers until it
    loses focus: wait until they are final, as a person waits until they see them."""
    if select.get_attribute("data-namespace-picker") is not None:
        expect(select).to_have_attribute("data-widened", "")
    select.click()
    select.select_option(value)


def submitting(page: Page) -> None:
    """Send the page's job forms with the console's job origin, as its HTTPS address does; the tests serve it over HTTP."""

    def send(route: Route) -> None:
        # the browser keeps its own Origin header; Playwright's request sends the form with the console's
        route.fulfill(response=route.fetch(headers={**route.request.headers, "origin": JOB_ORIGIN}, max_redirects=0))

    page.route(re.compile(r"/jobs(\?|$)"), send)


def following(page: Page) -> None:
    """Wait until the page's live stream is open (live.js marks the document), so that a change made now reaches it."""
    expect(page.locator("html")).to_have_attribute("data-live", "open")


def set_backup_phase(cluster: Cluster, namespace: str, data_set: str, phase: str) -> None:
    """Moves the newest Backup of a data set to a phase, as the coordinator does when its run goes on or ends."""
    backups = [
        o
        for o in cluster.objects
        if o["kind"] == "Backup"
        and o["metadata"].get("namespace") == namespace
        and o["spec"].get("dataSetRef", {}).get("name") == data_set
    ]
    newest = max(backups, key=lambda o: o["metadata"].get("creationTimestamp", ""))
    status = {k: v for k, v in newest.get("status", {}).items() if k != "message"}
    status["phase"] = phase
    if phase in ("Succeeded", "Failed"):
        status["finishedAt"] = datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")
    if phase == "Failed":
        status["message"] = "the step capture failed"
    cluster.update("Backup", namespace, newest["metadata"]["name"], {"status": status})
