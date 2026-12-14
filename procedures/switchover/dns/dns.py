"""The switchover actions of procedures/switchover/dns (its recipe): DNS over UDP and TCP from the standard library, so
that they run in the upstream Python image of the other actions.

  await --name <name> --type A|AAAA|CNAME|TXT --expect <value>... --resolver <address>[:<port>]... --timeout <duration>
      waits until every resolver answers the name and type with exactly the expected values
  alias run|check|undo --server <address>[:<port>] --zone <zone> --name <name> --type <type> [--value <value>]
                       [--ttl <seconds>] --key <dir>
      run replaces the record set of the name and type by the one value, with one RFC 2136 update to the zone's
      primary, signed with the TSIG key of the binding --key names (the files name, algorithm and secret); the update
      holds only if the record set is still what run read before (a prerequisite), which run records first at
      /work/record.json. check exits 0 when the primary answers the value; undo puts the earlier record set back, on
      the same condition that it still holds the value run set.

Each writes its summary to /work/out/summary.json and exits 1 when what it waits for or changes did not happen."""

# a script of a runtime, not a package; a message's parts are packed and parsed in place
# ruff: noqa: INP001, PLR2004

from __future__ import annotations

import argparse
import base64
import hashlib
import hmac
import ipaddress
import json
import secrets
import socket
import struct
import sys
import time
from dataclasses import dataclass
from pathlib import Path
from typing import Any

SUMMARY = Path("/work/out/summary.json")
RECORD = Path("/work/record.json")
TYPES = {"A": 1, "CNAME": 5, "TXT": 16, "AAAA": 28}
NAMES = {v: k for k, v in TYPES.items()}
SOA, TSIG, ANY, NONE, IN = 6, 250, 255, 254, 1
UPDATE, QUERY = 5, 0
RCODES = {
    0: "NOERROR",
    1: "FORMERR",
    2: "SERVFAIL",
    3: "NXDOMAIN",
    4: "NOTIMP",
    5: "REFUSED",
    6: "YXDOMAIN",
    7: "YXRRSET",
    8: "NXRRSET",
    9: "NOTAUTH",
    10: "NOTZONE",
}
ALGORITHMS = {
    "hmac-sha256": hashlib.sha256,
    "hmac-sha512": hashlib.sha512,
    "hmac-sha384": hashlib.sha384,
    "hmac-sha224": hashlib.sha224,
}
FUDGE = 300


class DNSError(Exception):
    pass


# ---- names and records ----


def absolute(name: str) -> str:
    return name.rstrip(".").lower() + "."


def encode_name(name: str) -> bytes:
    out = b""
    for label in absolute(name).rstrip(".").split("."):
        if label:
            raw = label.encode("idna") if not label.isascii() else label.encode()
            if len(raw) > 63:
                raise DNSError(f"the label {label!r} is longer than 63 octets")
            out += bytes([len(raw)]) + raw
    return out + b"\0"


def decode_name(msg: bytes, pos: int) -> tuple[str, int]:
    """A name at pos, following compression pointers; returns it and the position after it."""
    labels: list[str] = []
    end, jumps = 0, 0
    while True:
        length = msg[pos]
        if length & 0xC0 == 0xC0:
            if not end:
                end = pos + 2
            pos = ((length & 0x3F) << 8) | msg[pos + 1]
            jumps += 1
            if jumps > 64:
                raise DNSError("a name's compression pointers loop")
            continue
        if length == 0:
            return ".".join(labels).lower() + ".", end or pos + 1
        labels.append(msg[pos + 1 : pos + 1 + length].decode("ascii", "replace"))
        pos += 1 + length


def encode_rdata(rtype: int, value: str) -> bytes:
    if rtype == TYPES["A"]:
        return ipaddress.IPv4Address(value).packed
    if rtype == TYPES["AAAA"]:
        return ipaddress.IPv6Address(value).packed
    if rtype == TYPES["CNAME"]:
        return encode_name(value)
    if rtype == TYPES["TXT"]:
        raw = value.encode()
        return b"".join(bytes([len(raw[i : i + 255])]) + raw[i : i + 255] for i in range(0, max(len(raw), 1), 255))
    raise DNSError(f"type {rtype} is not supported")


def decode_rdata(msg: bytes, rtype: int, pos: int, length: int) -> str:
    data = msg[pos : pos + length]
    if rtype == TYPES["A"]:
        return str(ipaddress.IPv4Address(data))
    if rtype == TYPES["AAAA"]:
        return str(ipaddress.IPv6Address(data))
    if rtype == TYPES["CNAME"]:
        return decode_name(msg, pos)[0]
    if rtype == TYPES["TXT"]:
        out, i = b"", 0
        while i < len(data):
            out += data[i + 1 : i + 1 + data[i]]
            i += 1 + data[i]
        return out.decode("utf-8", "replace")
    return data.hex()


def normal(rtype: int, value: str) -> str:
    """A value as answers carry it: a name absolute and in lower case, an address in its canonical form."""
    if rtype == TYPES["CNAME"]:
        return absolute(value)
    if rtype in {TYPES["A"], TYPES["AAAA"]}:
        return str(ipaddress.ip_address(value))
    return value


@dataclass
class RR:
    name: str
    rtype: int
    rclass: int
    ttl: int
    rdata: bytes

    def pack(self) -> bytes:
        return encode_name(self.name) + struct.pack("!HHIH", self.rtype, self.rclass, self.ttl, len(self.rdata)) + self.rdata


@dataclass
class Answer:
    rcode: int
    records: list[tuple[str, int, str]]  # (owner, type, value) of the answer section
    raw: bytes


def parse(msg: bytes) -> tuple[int, int, list[tuple[str, int, int, int, int, int]]]:
    """The ID, the flags, and every record of the answer, authority and additional sections as
    (owner, type, class, ttl, rdata position, rdata length)."""
    ident, flags, qd, an, ns, ar = struct.unpack("!HHHHHH", msg[:12])
    pos = 12
    for _ in range(qd):
        _, pos = decode_name(msg, pos)
        pos += 4
    rrs = []
    for _ in range(an + ns + ar):
        owner, pos = decode_name(msg, pos)
        rtype, rclass, ttl, length = struct.unpack("!HHIH", msg[pos : pos + 10])
        pos += 10
        rrs.append((owner, rtype, rclass, ttl, pos, length))
        pos += length
    return ident, flags, rrs[:an] if an else []


# ---- TSIG (RFC 8945) ----


@dataclass
class Key:
    name: str
    algorithm: str
    secret: bytes

    @classmethod
    def read(cls, directory: str) -> Key:
        d = Path(directory)
        algorithm = (d / "algorithm").read_text().strip().lower().rstrip(".") if (d / "algorithm").is_file() else "hmac-sha256"
        if algorithm not in ALGORITHMS:
            raise SystemExit(f"the TSIG algorithm {algorithm} is not supported: {', '.join(ALGORITHMS)}")
        return cls(absolute((d / "name").read_text().strip()), algorithm, base64.b64decode((d / "secret").read_text().strip()))

    def variables(self, signed: int, error: int = 0, other: bytes = b"", fudge: int = FUDGE) -> bytes:
        return (
            encode_name(self.name)
            + struct.pack("!HI", ANY, 0)
            + encode_name(self.algorithm)
            + struct.pack("!HIHHH", signed >> 32, signed & 0xFFFFFFFF, fudge, error, len(other))
            + other
        )

    def mac(self, data: bytes) -> bytes:
        return hmac.new(self.secret, data, ALGORITHMS[self.algorithm]).digest()

    def sign(self, msg: bytes) -> tuple[bytes, bytes]:
        """The message with its TSIG record, and the MAC (which the answer's MAC covers)."""
        signed = int(time.time())
        mac = self.mac(msg + self.variables(signed))
        ident = msg[:2]
        rdata = encode_name(self.algorithm) + struct.pack("!HIHH", signed >> 32, signed & 0xFFFFFFFF, FUDGE, len(mac)) + mac
        rdata += ident + struct.pack("!HH", 0, 0)
        arcount = struct.unpack("!H", msg[10:12])[0] + 1
        return msg[:10] + struct.pack("!H", arcount) + msg[12:] + RR(self.name, TSIG, ANY, 0, rdata).pack(), mac

    def verify(self, answer: bytes, request_mac: bytes) -> None:
        """Checks the answer's TSIG record against the key and the request's MAC."""
        qd, an, ns, ar = struct.unpack("!HHHH", answer[4:12])
        pos = 12
        for _ in range(qd):
            _, pos = decode_name(answer, pos)
            pos += 4
        start = None
        for i in range(an + ns + ar):
            begin = pos
            _, pos = decode_name(answer, pos)
            rtype, _, _, length = struct.unpack("!HHIH", answer[pos : pos + 10])
            pos += 10 + length
            if rtype == TSIG and i == an + ns + ar - 1:
                start = begin
        if start is None:
            raise DNSError("the answer is not signed")
        owner, p = decode_name(answer, start)
        p += 10
        algorithm, p = decode_name(answer, p)
        high, low, fudge, size = struct.unpack("!HIHH", answer[p : p + 10])
        mac = answer[p + 10 : p + 10 + size]
        p += 10 + size
        _, error, other_len = struct.unpack("!HHH", answer[p : p + 6])
        other = answer[p + 6 : p + 6 + other_len]
        if error:
            raise DNSError(f"the server refused the signature: TSIG error {error}")
        unsigned = answer[:10] + struct.pack("!H", ar - 1) + answer[12:start]
        signed = (high << 32) | low
        want = self.mac(
            struct.pack("!H", len(request_mac)) + request_mac + unsigned + self.variables(signed, error, other, fudge)
        )
        if owner != self.name or algorithm.rstrip(".") != self.algorithm or not hmac.compare_digest(mac, want):
            raise DNSError("the answer's signature does not verify")


# ---- transport ----


def address(text: str) -> tuple[str, int]:
    if text.startswith("["):
        host, _, port = text[1:].partition("]:")
        return host, int(port or 53)
    if text.count(":") == 1:
        host, port = text.split(":")
        return host, int(port)
    return text, 53


def exchange(server: str, msg: bytes, *, tcp: bool = False, timeout: float = 5.0) -> bytes:
    host, port = address(server)
    family = socket.AF_INET6 if ":" in host else socket.AF_INET
    if not tcp:
        with socket.socket(family, socket.SOCK_DGRAM) as s:
            s.settimeout(timeout)
            s.sendto(msg, (host, port))
            while True:
                data, _ = s.recvfrom(65535)
                if data[:2] == msg[:2]:
                    break
        if struct.unpack("!H", data[2:4])[0] & 0x0200:  # truncated: ask again over TCP
            return exchange(server, msg, tcp=True, timeout=timeout)
        return data
    with socket.create_connection((host, port), timeout) as s:
        s.sendall(struct.pack("!H", len(msg)) + msg)
        size = struct.unpack("!H", recv(s, 2))[0]
        return recv(s, size)


def recv(s: socket.socket, n: int) -> bytes:
    data = b""
    while len(data) < n:
        chunk = s.recv(n - len(data))
        if not chunk:
            raise DNSError("the server closed the connection")
        data += chunk
    return data


def header(opcode: int, flags: int, counts: tuple[int, int, int, int]) -> bytes:
    return struct.pack("!HHHHHH", secrets.randbits(16), (opcode << 11) | flags, *counts)


def query(server: str, name: str, rtype: int, *, tcp: bool = False) -> Answer:
    """The answer of a server to one question, recursion desired."""
    msg = header(QUERY, 0x0100, (1, 0, 0, 0)) + encode_name(name) + struct.pack("!HH", rtype, IN)
    raw = exchange(server, msg, tcp=tcp)
    _, flags, rrs = parse(raw)
    records = [(owner, t, decode_rdata(raw, t, pos, length)) for owner, t, _, _, pos, length in rrs]
    return Answer(flags & 0xF, records, raw)


def values(answer: Answer, name: str, rtype: int) -> list[str]:
    """The values of the record set of name and type in an answer; a query for another type follows CNAMEs."""
    owner = absolute(name)
    for _ in range(16):
        found = sorted(v for o, t, v in answer.records if o == owner and t == rtype)
        if found or rtype == TYPES["CNAME"]:
            return found
        alias = [v for o, t, v in answer.records if o == owner and t == TYPES["CNAME"]]
        if not alias:
            return []
        owner = alias[0]
    return []


# ---- the files an action leaves ----


def finish(summary: dict[str, Any], *, ok: bool) -> int:
    """Writes the summary, prints it and returns the exit code: 0 when ok. A failed action also prints it on one line of
    standard error, which the switchover passes on to its own, so that the run's log says why without the step's."""
    summary["ok"] = ok
    SUMMARY.parent.mkdir(parents=True, exist_ok=True)
    SUMMARY.write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n")
    print(json.dumps(summary, indent=2, sort_keys=True))
    if not ok:
        print(json.dumps(summary, sort_keys=True), file=sys.stderr)
    return 0 if ok else 1


def seconds(text: str) -> float:
    units = {"s": 1, "m": 60, "h": 3600}
    if text and text[-1] in units and text[:-1].isdigit():
        return int(text[:-1]) * units[text[-1]]
    if text.isdigit():
        return float(text)
    raise SystemExit(f"not a duration: {text!r} (write it as 30s, 15m or 1h)")


# ---- dns-await ----


def await_values(args: argparse.Namespace) -> int:
    rtype = TYPES[args.type]
    want = sorted(normal(rtype, v) for v in args.expect)
    deadline = time.monotonic() + seconds(args.timeout)
    while True:
        seen: dict[str, Any] = {}
        for resolver in args.resolver:
            try:
                answer = query(resolver, args.name, rtype)
                seen[resolver] = values(answer, args.name, rtype) if answer.rcode == 0 else RCODES.get(answer.rcode, answer.rcode)
            except (OSError, DNSError) as e:
                seen[resolver] = f"no answer: {e}"
        done = all(v == want for v in seen.values())
        if done or time.monotonic() >= deadline:
            return finish(
                {"action": "dns-await", "name": absolute(args.name), "type": args.type, "expect": want, "answers": seen}, ok=done
            )
        time.sleep(2)


# ---- dns-alias ----


def current(server: str, name: str, rtype: int) -> tuple[list[str], int]:
    """The record set the primary holds, and its TTL (0 when there is none)."""
    answer = query(server, name, rtype, tcp=True)
    if answer.rcode not in {0, 3}:
        raise DNSError(f"the primary answered {RCODES.get(answer.rcode, answer.rcode)} for {name}")
    _, _, rrs = parse(answer.raw)
    ttls = [ttl for owner, t, _, ttl, _, _ in rrs if owner == absolute(name) and t == rtype]
    return sorted(v for o, t, v in answer.records if o == absolute(name) and t == rtype), (ttls[0] if ttls else 0)


@dataclass
class RecordSet:
    """The record set of one name and type in a zone, and the TTL it is written with."""

    zone: str
    name: str
    rtype: int
    ttl: int


def update(server: str, key: Key, rs: RecordSet, before: list[str], after: list[str]) -> None:
    """One RFC 2136 update: the record set is after, provided it is before (or absent, when before is empty)."""
    name, rtype = rs.name, rs.rtype
    # the record set exists with exactly these values, or does not exist
    prereqs = [RR(name, rtype, IN, 0, encode_rdata(rtype, v)) for v in before] if before else [RR(name, rtype, NONE, 0, b"")]
    changes = [RR(name, rtype, ANY, 0, b"")] + [RR(name, rtype, IN, rs.ttl, encode_rdata(rtype, v)) for v in after]
    msg = header(UPDATE, 0, (1, len(prereqs), len(changes), 0)) + encode_name(absolute(rs.zone)) + struct.pack("!HH", SOA, IN)
    msg += b"".join(r.pack() for r in prereqs + changes)
    signed, mac = key.sign(msg)
    answer = exchange(server, signed, tcp=True)
    key.verify(answer, mac)
    rcode = struct.unpack("!H", answer[2:4])[0] & 0xF
    if rcode:
        reason = {8: "the record set changed since it was read", 7: "the record set changed since it was read"}.get(rcode, "")
        raise DNSError(f"the primary refused the update: {RCODES.get(rcode, rcode)} {reason}".rstrip())


def alias(args: argparse.Namespace) -> int:
    rtype = TYPES[args.type]
    summary: dict[str, Any] = {"action": "dns-alias", "name": absolute(args.name), "type": args.type}
    if args.mode == "check":
        held, _ = current(args.server, args.name, rtype)
        return finish(summary | {"holds": held}, ok=held == [normal(rtype, args.value)])
    key = Key.read(args.key)
    if args.mode == "run":
        want = [normal(rtype, args.value)]
        before, ttl = current(args.server, args.name, rtype)
        if before == want:
            return finish(summary | {"holds": want, "changed": False}, ok=True)
        # a repeated run (its value changed, or a run before it failed) finds a record set an earlier run wrote: that
        # run's record stays, with this value added, so that the undo puts back the record set before the first run
        target = {"zone": args.zone, "name": args.name, "type": args.type}
        earlier = json.loads(RECORD.read_text()) if RECORD.is_file() else {}
        writes = earlier.get("writes") or []
        if {k: earlier.get(k) for k in target} == target and before in writes:
            record = earlier | {"writes": writes if want in writes else [*writes, want]}
        else:
            record = target | {"before": before, "ttl": ttl or args.ttl, "writes": [want]}
        RECORD.parent.mkdir(parents=True, exist_ok=True)
        RECORD.write_text(json.dumps(record))
        update(args.server, key, RecordSet(args.zone, args.name, rtype, args.ttl), before, want)
        return finish(summary | {"before": before, "holds": want, "changed": True}, ok=True)
    if not RECORD.is_file():
        raise SystemExit(f"no record at {RECORD}: the run changed nothing")
    record = json.loads(RECORD.read_text())
    rtype = TYPES[record["type"]]
    held, _ = current(args.server, record["name"], rtype)
    if held == record["before"]:
        return finish(summary | {"holds": held, "changed": False}, ok=True)
    # the update holds only on a record set a run wrote: one changed by someone else since is refused by the primary
    written = held if held in record["writes"] else record["writes"][-1]
    update(args.server, key, RecordSet(record["zone"], record["name"], rtype, record["ttl"]), written, record["before"])
    return finish(summary | {"holds": record["before"], "changed": True, "undo": True}, ok=True)


def command_line() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(prog="dns.py", description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest="command", required=True)
    wait = commands.add_parser("await")
    wait.add_argument("--name", required=True)
    wait.add_argument("--type", choices=sorted(TYPES), default="A")
    wait.add_argument("--expect", nargs="*", action="extend", default=[])
    wait.add_argument("--resolver", nargs="*", action="extend", default=[])
    wait.add_argument("--timeout", default="10m")
    upd = commands.add_parser("alias")
    upd.add_argument("mode", choices=("run", "check", "undo"))
    upd.add_argument("--server", required=True)
    upd.add_argument("--zone", default="")
    upd.add_argument("--name", default="")
    upd.add_argument("--type", choices=sorted(TYPES), default="CNAME")
    upd.add_argument("--value", default="")
    upd.add_argument("--ttl", type=int, default=300)
    upd.add_argument("--key", default="")
    return parser


def main(argv: list[str]) -> int:
    args = command_line().parse_args(argv)
    try:
        if args.command == "await":
            if not args.resolver:
                raise SystemExit("name at least one --resolver")
            return await_values(args)
        if args.mode != "undo" and not (args.name and args.value and (args.zone or args.mode == "check")):
            raise SystemExit("alias run needs --zone, --name and --value; check needs --name and --value")
        return alias(args)
    except DNSError as e:
        raise SystemExit(str(e)) from None


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
