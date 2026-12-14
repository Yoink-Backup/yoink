"""The switchover actions of procedures/switchover/dns (dns.py): names and record data packed and parsed (compression
pointers included), answers that follow CNAMEs, TSIG signatures (RFC 8945) made and checked, the update's
prerequisites, and dns-await against a small in-process server.

Usage: pytest tests/test_switchover_dns.py"""

from __future__ import annotations

import base64
import json
import socket
import struct
import threading
from typing import TYPE_CHECKING, Any

import pytest

from kube_fake import load_script

if TYPE_CHECKING:
    from collections.abc import Iterator
    from pathlib import Path

dns = load_script("procedures/switchover/dns/dns.py", "switchover_dns")
A, CNAME, TXT, AAAA = 1, 5, 16, 28


def test_names_pack_and_parse_with_compression() -> None:
    packed = dns.encode_name("WWW.Example.Test")
    assert packed == b"\x03www\x07example\x04test\x00"
    # a second name that points into the first: mail + pointer to example.test at offset 4
    msg = packed + b"\x04mail\xc0\x04"
    assert dns.decode_name(msg, 0) == ("www.example.test.", len(packed))
    assert dns.decode_name(msg, len(packed)) == ("mail.example.test.", len(msg))


def test_a_compression_loop_is_refused() -> None:
    with pytest.raises(dns.DNSError, match="loop"):
        dns.decode_name(b"\xc0\x00", 0)


@pytest.mark.parametrize(
    ("rtype", "value", "want"),
    [
        (A, "192.0.2.1", "192.0.2.1"),
        (AAAA, "2001:db8::1", "2001:db8::1"),
        (CNAME, "Target.Example.Test", "target.example.test."),
        (TXT, "x" * 300, "x" * 300),
    ],
)
def test_record_data_round_trips(rtype: int, value: str, want: str) -> None:
    data = dns.encode_rdata(rtype, value)
    assert dns.decode_rdata(data, rtype, 0, len(data)) == want


def test_a_query_for_an_address_follows_cnames() -> None:
    answer = dns.Answer(0, [("www.example.test.", CNAME, "edge.example.test."), ("edge.example.test.", A, "192.0.2.9")], b"")
    assert dns.values(answer, "www.example.test", A) == ["192.0.2.9"]
    assert dns.values(answer, "www.example.test", CNAME) == ["edge.example.test."]
    assert dns.values(answer, "absent.example.test", A) == []


KEY = dns.Key("switchover.", "hmac-sha256", b"0123456789abcdef0123456789abcdef")


def server_answer(request: bytes, request_mac: bytes, key: Any, *, rcode: int = 0) -> bytes:
    """The answer a server signs to a signed request, as RFC 8945 section 5.3 says."""
    body = request[:2] + struct.pack("!HHHHH", 0xA800 | rcode, 0, 0, 0, 0)
    signed = 1_700_000_000
    mac = key.mac(struct.pack("!H", len(request_mac)) + request_mac + body + key.variables(signed))
    rdata = (
        dns.encode_name(key.algorithm)
        + struct.pack("!HIHH", 0, signed, dns.FUDGE, len(mac))
        + mac
        + request[:2]
        + struct.pack("!HH", 0, 0)
    )
    record: bytes = dns.RR(key.name, dns.TSIG, dns.ANY, 0, rdata).pack()
    return body[:10] + struct.pack("!H", 1) + body[12:] + record


def test_a_signed_update_verifies_and_a_forged_answer_does_not() -> None:
    msg = dns.header(dns.UPDATE, 0, (1, 0, 0, 0)) + dns.encode_name("example.test") + struct.pack("!HH", 6, 1)
    signed, mac = KEY.sign(msg)
    assert struct.unpack("!H", signed[10:12])[0] == 1
    assert signed.startswith(msg[:10])
    KEY.verify(server_answer(signed, mac, KEY), mac)
    other = dns.Key("switchover.", "hmac-sha256", b"another secret of thirty-two....")
    with pytest.raises(dns.DNSError, match="does not verify"):
        KEY.verify(server_answer(signed, mac, other), mac)
    with pytest.raises(dns.DNSError, match="not signed"):
        KEY.verify(signed[:2] + struct.pack("!HHHHH", 0xA800, 0, 0, 0, 0), mac)


def test_the_key_is_read_from_its_binding(tmp_path: Path) -> None:
    (tmp_path / "name").write_text("switchover\n")
    (tmp_path / "secret").write_text(base64.b64encode(b"s").decode())
    key = dns.Key.read(str(tmp_path))
    assert (key.name, key.algorithm, key.secret) == ("switchover.", "hmac-sha256", b"s")
    (tmp_path / "algorithm").write_text("hmac-md5")
    with pytest.raises(SystemExit, match="not supported"):
        dns.Key.read(str(tmp_path))


def test_an_update_holds_only_on_the_record_set_it_read(monkeypatch: pytest.MonkeyPatch) -> None:
    sent: list[bytes] = []

    def exchange(_server: str, msg: bytes, **_: object) -> bytes:
        sent.append(msg)
        return server_answer(msg, KEY.mac(b""), KEY, rcode=8)

    monkeypatch.setattr(dns, "exchange", exchange)
    monkeypatch.setattr(dns.Key, "verify", lambda *_: None)
    rs = dns.RecordSet("example.test", "www.example.test", CNAME, 300)
    with pytest.raises(dns.DNSError, match="changed since it was read"):
        dns.update("primary", KEY, rs, ["source.example.test."], ["target.example.test."])
    _, flags, zo, pr, up, ad = struct.unpack("!HHHHHH", sent[0][:12])
    assert (flags >> 11, zo, pr, up, ad) == (dns.UPDATE, 1, 1, 2, 1)
    sent.clear()
    with pytest.raises(dns.DNSError):
        dns.update("primary", KEY, rs, [], ["target.example.test."])
    assert struct.unpack("!H", sent[0][6:8])[0] == 1  # the record set does not exist


@pytest.mark.parametrize(
    ("text", "want"), [("192.0.2.1", ("192.0.2.1", 53)), ("dns:5353", ("dns", 5353)), ("[2001:db8::1]:53", ("2001:db8::1", 53))]
)
def test_server_addresses(text: str, want: tuple[str, int]) -> None:
    assert dns.address(text) == want


@pytest.fixture
def resolver() -> Iterator[str]:
    """A UDP server that answers www.example.test CNAME edge, edge A 192.0.2.9, and NXDOMAIN to anything else."""
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    sock.bind(("127.0.0.1", 0))

    def serve() -> None:
        while True:
            try:
                data, peer = sock.recvfrom(512)
            except OSError:
                return
            name, pos = dns.decode_name(data, 12)
            question = data[12 : pos + 4]
            records = []
            if name == "www.example.test.":
                records = [
                    dns.RR(name, CNAME, 1, 60, dns.encode_rdata(CNAME, "edge.example.test")),
                    dns.RR("edge.example.test", A, 1, 60, dns.encode_rdata(A, "192.0.2.9")),
                ]
            rcode = 0 if records else 3
            head = data[:2] + struct.pack("!HHHHH", 0x8400 | rcode, 1, len(records), 0, 0)
            sock.sendto(head + question + b"".join(r.pack() for r in records), peer)

    threading.Thread(target=serve, daemon=True).start()
    yield f"127.0.0.1:{sock.getsockname()[1]}"
    sock.close()


def test_dns_await_compares_every_resolvers_answer(resolver: str, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(dns, "SUMMARY", tmp_path / "summary.json")
    base = ["await", "--name", "www.example.test", "--resolver", resolver, "--timeout", "0s"]
    assert dns.main([*base, "--type", "A", "--expect", "192.0.2.9"]) == 0
    assert dns.main([*base, "--type", "CNAME", "--expect", "edge.example.test"]) == 0
    assert dns.main([*base, "--type", "A", "--expect", "192.0.2.1"]) == 1
    assert json.loads((tmp_path / "summary.json").read_text())["answers"] == {resolver: ["192.0.2.9"]}
    assert (
        dns.main(["await", "--name", "absent.example.test", "--resolver", resolver, "--expect", "192.0.2.1", "--timeout", "0s"])
        == 1
    )
    assert json.loads((tmp_path / "summary.json").read_text())["answers"] == {resolver: "NXDOMAIN"}


def test_a_failed_action_reports_its_summary_on_one_line_of_standard_error(
    resolver: str, tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    monkeypatch.setattr(dns, "SUMMARY", tmp_path / "summary.json")
    base = ["await", "--name", "www.example.test", "--resolver", resolver, "--type", "A", "--timeout", "0s"]
    assert dns.main([*base, "--expect", "192.0.2.9"]) == 0
    assert capsys.readouterr().err == ""
    assert dns.main([*base, "--expect", "192.0.2.1"]) == 1
    [line] = capsys.readouterr().err.splitlines()
    assert json.loads(line) == json.loads((tmp_path / "summary.json").read_text())


class Primary:
    """A primary in memory for dns-alias: current answers its record set, update applies it unless refused is set."""

    def __init__(self, held: list[str]) -> None:
        self.held, self.refused = held, False

    def current(self, _server: str, _name: str, _rtype: int) -> tuple[list[str], int]:
        return list(self.held), 300 if self.held else 0

    def update(self, _server: str, _key: Any, _rs: Any, before: list[str], after: list[str]) -> None:
        if self.refused or before != self.held:
            raise dns.DNSError("the primary refused the update")
        self.held = list(after)


@pytest.fixture
def primary(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Primary:
    p = Primary(["source.example.test."])
    monkeypatch.setattr(dns, "RECORD", tmp_path / "record.json")
    monkeypatch.setattr(dns, "SUMMARY", tmp_path / "out/summary.json")
    monkeypatch.setattr(dns, "current", p.current)
    monkeypatch.setattr(dns, "update", p.update)
    monkeypatch.setattr(dns.Key, "read", staticmethod(lambda _: KEY))
    return p


def alias(mode: str, value: str = "") -> int:
    args = ["alias", mode, "--server", "primary", "--zone", "example.test", "--name", "www.example.test", "--key", "k"]
    code: int = dns.main(args + (["--value", value] if value else []))
    return code


def test_a_repeated_alias_keeps_the_first_record(primary: Primary) -> None:
    """A run repeated with another value, also after a run whose update failed, keeps the first run's record: the undo
    puts back the record set before the first run."""
    assert alias("run", "first.example.test") == 0
    primary.refused = True
    with pytest.raises(SystemExit, match="refused"):
        alias("run", "second.example.test")
    primary.refused = False
    assert alias("run", "second.example.test") == 0
    assert alias("run", "third.example.test") == 0
    assert alias("undo") == 0
    assert primary.held == ["source.example.test."]


def test_an_alias_run_after_an_undo_records_anew(primary: Primary) -> None:
    assert alias("run", "first.example.test") == 0
    assert alias("undo") == 0
    primary.held = ["other.example.test."]
    assert alias("run", "first.example.test") == 0
    assert alias("undo") == 0
    assert primary.held == ["other.example.test."]
