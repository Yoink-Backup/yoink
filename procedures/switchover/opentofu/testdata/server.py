"""The test's HTTP server for the OpenTofu actions: the archive of the module at /module.tar.gz from the directory it
serves, and an HTTP state backend at /state that takes the state only with basic credentials user:secret.

Usage: python3 server.py <directory> <port>"""

# a fixture of a Go test, not a package
# ruff: noqa: INP001

from __future__ import annotations

import base64
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

ROOT = Path(sys.argv[1])
CREDENTIALS = "Basic " + base64.b64encode(b"user:secret").decode()
state: list[bytes] = []


class Handler(BaseHTTPRequestHandler):
    def answer(self, code: int, body: bytes = b"") -> None:
        self.send_response(code)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self) -> None:
        if self.path == "/module.tar.gz":
            self.answer(200, (ROOT / "module.tar.gz").read_bytes())
        elif self.path == "/state" and self.headers.get("Authorization") == CREDENTIALS:
            self.answer(200, state[-1]) if state else self.answer(404)
        else:
            self.answer(403 if self.path == "/state" else 404)

    def do_POST(self) -> None:
        if self.path != "/state" or self.headers.get("Authorization") != CREDENTIALS:
            self.answer(403)
            return
        state.append(self.rfile.read(int(self.headers.get("Content-Length", "0"))))
        self.answer(200)


ThreadingHTTPServer(("", int(sys.argv[2])), Handler).serve_forever()
