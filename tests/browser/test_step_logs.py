"""A step's log shows the step program's records apart from the tool's output: each record a row with its time, its
level's pill, its message and its fields, the tool's consecutive lines one block under its step and program, and a
kept log's cut a divider. The raw log stays exact: a toggle the URL keeps shows it, and copy and download take it. A
live log's new lines join the same view."""

from __future__ import annotations

import json
import re
from datetime import UTC, datetime
from pathlib import Path
from typing import TYPE_CHECKING, Any
from urllib.parse import parse_qs, urlsplit

from conftest import ROOT, following
from playwright.sync_api import Page, expect

if TYPE_CHECKING:
    from conftest import Console

KEPT = "/clusters/east/namespaces/shop/runs/payments-20261127t0800z"
FAILED = "/clusters/east/namespaces/shop/runs/payments-20261127t1100z"
VECTORS: list[dict[str, Any]] = json.loads(
    (Path(ROOT) / "internal" / "web" / "testdata" / "step-logs.json").read_text(encoding="utf-8")
)


def open_step(page: Page) -> None:
    """Opens step 1, which a run that succeeded shows closed."""
    step = page.locator("#step-1")
    if step.get_attribute("open") is None:
        step.locator("summary").first.click()
    expect(step).to_have_attribute("open", "")


def test_the_page_classifies_a_line_as_the_console_does(page: Page) -> None:
    page.goto(KEPT)
    for vector in VECTORS:
        got = page.evaluate("line => yoinkStepLog.classify(line)", vector["line"])
        assert got["kind"] == vector["kind"], vector["name"]
        if vector["kind"] == "record":
            assert got["level"] == vector["level"], vector["name"]
            assert got["message"] == vector["message"], vector["name"]
            assert got["fields"] == vector["fields"], vector["name"]
            assert datetime.fromisoformat(got["time"]) == datetime.fromisoformat(vector["time"]), vector["name"]
        elif vector["kind"] == "cut":
            assert got["cut"] == vector["cut"], vector["name"]
        else:
            assert got["text"] == vector["line"], vector["name"]


def test_a_kept_log_shows_records_tool_blocks_and_its_cut(page: Page) -> None:
    page.goto(KEPT)
    open_step(page)
    view = page.locator("#step-1").get_by_role("log", name="Log of step 1, as records and tool output")
    records = view.locator(".log-record")
    expect(records).to_have_count(2)
    expect(records.first.locator(".log-msg")).to_have_text("native command started")
    expect(records.first.locator(".badge")).to_have_text("Info")
    expect(records.first.locator(".log-field", has_text="program")).to_have_text("program pg_dump")
    expect(records.first.locator("time[data-rel]")).to_have_attribute("datetime", "2026-11-27T08:00:31Z")
    blocks = view.locator("figure.log-tool")
    expect(blocks).to_have_count(2)
    expect(blocks.first.locator("figcaption")).to_have_text("Step 1 · pg_dump")
    # the tool's whitespace stays
    assert blocks.first.locator("pre").text_content() == (
        "pg_dump: last built-in OID is 16383\npg_dump: reading extensions\n    pg_dump: identifying extension members"
    )
    expect(view.get_by_role("separator")).to_have_text("18 kB cut")
    # the raw log is in the page as it is stored, hidden while the view shows
    raw = page.locator("#step-1 pre.log")
    expect(raw).to_be_hidden()
    assert '"msg":"native command started"' in (raw.text_content() or "")


def test_the_raw_toggle_is_kept_in_the_url_and_shows_the_exact_text(page: Page) -> None:
    page.goto(KEPT)
    open_step(page)
    page.locator("#step-1").get_by_role("link", name="Show the raw log").click()
    page.wait_for_url(re.compile(r"\?logs=raw#step-1$"))
    open_step(page)
    raw = page.locator("#step-1 pre.log")
    expect(raw).to_be_visible()
    expect(page.locator("#step-1 [data-log-view]")).to_have_count(0)
    assert (raw.text_content() or "").startswith('{"time":"2026-11-27T08:00:31.204Z"')
    page.locator("#step-1").get_by_role("link", name="Show as records and tool output").click()
    page.wait_for_url(re.compile(r"/payments-20261127t0800z#step-1$"))
    open_step(page)
    expect(page.locator("#step-1 [data-log-view]")).to_be_visible()


def test_an_unknown_logs_value_is_refused(page: Page) -> None:
    response = page.goto(KEPT + "?logs=pretty")
    assert response is not None
    assert response.status == 400


def test_the_raw_log_downloads_and_copies(page: Page, console: Console) -> None:
    page.context.grant_permissions(["clipboard-read", "clipboard-write"])
    page.goto(KEPT)
    open_step(page)
    kept = console.clusters["east"].find("StepLog", "shop", "backup-payments-0800.capture-1.yk-backup-p08-c1-a1-k2m4p")
    with page.expect_download() as download:
        page.locator("#step-1").get_by_role("button", name="Download").click()
    assert download.value.suggested_filename == "yk-backup-p08-c1-a1-k2m4p-step.log"
    assert Path(download.value.path()).read_text(encoding="utf-8") == kept["log"]
    page.locator("#step-1").get_by_role("button", name="Copy").click()
    assert page.evaluate("navigator.clipboard.readText()") == kept["log"]


def test_a_live_logs_new_lines_join_its_view(page: Page, console: Console) -> None:
    cluster = console.clusters["east"]
    name = "payments-20261127t1100z"
    step = {"index": 1, "phase": "capture", "state": "Running"}
    cluster.update("Backup", "shop", name, {"status": {"phase": "Running", "steps": [step]}})
    pod = "yk-backup-p11-c1-a1-7xq2z"
    with page.expect_request(lambda r: parse_qs(urlsplit(r.url).query).get("log") == [pod + "/capture"], timeout=10000):
        page.goto(FAILED)
    following(page)
    view = page.locator("#step-1 [data-log-view]")
    # the live log's records and the tool's lines, its own JSON among them, read past the cluster's timestamps
    expect(view.locator(".log-record")).to_have_count(2)
    expect(view.locator("figure.log-tool")).to_have_count(1)
    expect(view.locator("figure.log-tool pre")).to_contain_text('{"level":"error","msg":"the tool\'s own JSON line"}')
    stamp = datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%S.%fZ")
    fields = {
        "time": stamp,
        "level": "WARN",
        "msg": "retrying",
        "stepDigest": "d",
        "phase": "capture",
        "step": 1,
        "program": "psql",
    }
    record = json.dumps(fields, separators=(",", ":"))
    cluster.append_log("shop", pod, "capture", f"{stamp} {record}")
    cluster.append_log("shop", pod, "capture", f"{stamp} copying table orders")
    cluster.append_log("shop", pod, "capture", f"{stamp}   copying table carts")
    expect(view.locator(".log-record")).to_have_count(3)
    expect(view.locator(".log-record").last.locator(".badge")).to_have_text("Warn")
    blocks = view.locator("figure.log-tool")
    expect(blocks).to_have_count(2)
    expect(blocks.last.locator("figcaption")).to_have_text("Step 1 · psql")
    expect(blocks.last.locator("pre")).to_have_text("copying table orders\n  copying table carts")
    # the raw log keeps every line as the cluster sent it
    expect(page.locator("#step-1 pre.log")).to_contain_text(f"{stamp} copying table orders")
    # A tool can overwrite its progress line with a carriage return. EventSource displays it on two lines.
    stamp = datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%S.%fZ")
    cluster.append_log("shop", pod, "capture", f"{stamp} progress 10%\rprogress 100%")
    expect(view.locator("figure.log-tool pre").last).to_contain_text("progress 100%")
    with page.expect_request(lambda r: parse_qs(urlsplit(r.url).query).get("log") == [pod + "/capture"]) as resumed:
        console.stop()
        console.start()
    assert parse_qs(urlsplit(resumed.value.url).query)["after"] == [stamp]
