"""Shared test fixtures: what is installed, data-route payloads, a fake data
server, and configs."""

from __future__ import annotations

import importlib.util
import json
import os
import struct
import tempfile
import threading
import zlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


def have(*mods: str) -> bool:
    return all(importlib.util.find_spec(m) is not None for m in mods)


HAVE_HTTPX = have("httpx")
HAVE_PANDAS = have("pandas", "numpy")
HAVE_MPL = HAVE_PANDAS and have("matplotlib")
HAVE_YAML = have("yaml")
HAVE_MCP = have("mcp", "uvicorn", "starlette", "httpx")


# --- payloads as the data route sends them ---

def data_payload(handle, columns, rows, truncated=False, trunc_note="", notes=None):
    """columns: [(name, sql_type, kind)]."""
    return {
        "handle": handle,
        "label": "test",
        "columns": [{"name": n, "sql_type": t, "kind": k} for n, t, k in columns],
        "rows": rows,
        "row_count": len(rows),
        "truncated": truncated,
        "trunc_note": trunc_note,
        "notes": notes or [],
        "expires": "2026-12-01T15:42:07Z",
    }


CLASS_COLUMNS = [
    ("CourseName", "NVARCHAR", "string"), ("Section", "NVARCHAR", "string"), ("EnrolledCount", "INT", "integer"),
    ("AvgGrade", "DECIMAL", "decimal"), ("StartDate", "DATE", "date"), ("Active", "BIT", "boolean"), ("Score", "FLOAT", "float"),
]
CLASS_ROWS = [
    ["Algebra", "Sec 1", 20, "81.50", "2026-09-01", True, 1.5],
    ["Algebra", "Sec 2", 25, "77.25", "2026-09-02", True, 2.5],
    ["Biology", "Sec 1", 31, "90.00", "2026-09-03", False, 3.5],
    ["Chemistry", "Sec 2", 12, "68.75", "2026-09-04", True, 4.5],
]


def class_schema():
    return [(n, k) for n, _, k in CLASS_COLUMNS]


def class_data(handle="rs13", **kw):
    return data_payload(handle, CLASS_COLUMNS, [list(r) for r in CLASS_ROWS], **kw)


SALES_COLUMNS = [("Month", "DATE", "date"), ("Region", "NVARCHAR", "string"), ("Amount", "DECIMAL", "decimal"),
                 ("Units", "INT", "integer"), ("Price", "FLOAT", "float")]


def sales_data(n=12, handle="qx4"):
    regions = ["North", "South", "East"]
    rows = []
    for i in range(n):
        month = 1 + i // len(regions)
        rows.append(["2026-%02d-01" % month, regions[i % 3], "%d.25" % (100 + i), 10 + i % 7, float(i % 5) + 0.5])
    return data_payload(handle, SALES_COLUMNS, rows)


def subset(payload, columns):
    """The payload cut to the named columns (case-insensitive), as the data
    route answers ?columns=, or None if a name is unknown."""
    if columns is None:
        return payload
    names = [c["name"] for c in payload["columns"]]
    fold = {n.casefold(): i for i, n in enumerate(names)}
    idx = []
    for c in columns:
        i = fold.get(c.casefold())
        if i is None:
            return None
        idx.append(i)
    out = dict(payload)
    out["columns"] = [payload["columns"][i] for i in idx]
    out["rows"] = [[r[i] for i in idx] for r in payload["rows"]]
    return out


def tiny_png(width=1000, height=600) -> bytes:
    """A valid PNG header claiming width x height (one grey row of data is
    enough for the checks, which read only the IHDR)."""
    def chunk(t, d):
        return struct.pack(">I", len(d)) + t + d + struct.pack(">I", zlib.crc32(t + d) & 0xFFFFFFFF)
    raw = b"\x00" + b"\x80" * 1
    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", width, height, 8, 0, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(raw)) + chunk(b"IEND", b""))


# --- the fake data server ---

class FakeDataServer:
    """A data listener stand-in on 127.0.0.1. Each path maps to a payload
    (served with ?columns= applied) or to a callable(handler) -> (status,
    headers, body). Every request is recorded."""

    def __init__(self, token="data-token", user_header="X-OpenWebUI-User-Id"):
        self.token, self.user_header = token, user_header
        self.routes: dict = {}
        self.requests: list = []
        outer = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def _go(self):
                from urllib.parse import parse_qs, urlsplit
                parts = urlsplit(self.path)
                outer.requests.append({"method": self.command, "path": parts.path, "query": parts.query,
                                       "headers": {k: v for k, v in self.headers.items()}})
                if self.headers.get("Authorization") != "Bearer " + outer.token:
                    return self._send(401, {"Content-Type": "text/plain"}, b"missing or wrong bearer token")
                route = outer.routes.get(parts.path)
                if route is None:
                    return self._json(404, {"error": "unknown or expired data URL"})
                if callable(route):
                    res = route(self)
                    if res is not None:  # None: the route wrote the response itself
                        self._send(*res)
                    return
                q = parse_qs(parts.query)
                cols = q["columns"][0].split(",") if "columns" in q else None
                body = subset(route, cols)
                if body is None:
                    visible = [c["name"] for c in route["columns"]]
                    return self._json(400, {"error": "unknown column in columns=%s; visible columns: %s" % (",".join(cols), ", ".join(visible)), "columns": visible})
                return self._json(200, body)

            def _json(self, status, obj):
                self._send(status, {"Content-Type": "application/json"}, json.dumps(obj).encode())

            def _send(self, status, headers, body):
                self.send_response(status)
                for k, v in headers.items():
                    self.send_header(k, v)
                if not any(k.lower() == "content-length" for k in headers):
                    self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                if self.command != "HEAD":
                    self.wfile.write(body)

            do_GET = _go
            do_HEAD = _go

        class Quiet(ThreadingHTTPServer):
            daemon_threads = True

            def handle_error(self, request, client_address):
                pass  # a client that hangs up early (a size cap) is expected

        self.httpd = Quiet(("127.0.0.1", 0), H)
        self.closed = False
        self.port = self.httpd.server_address[1]
        self.thread = threading.Thread(target=self.httpd.serve_forever, daemon=True)

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *exc):
        if not self.closed:
            self.closed = True
            self.httpd.shutdown()
            self.httpd.server_close()

    @property
    def prefix(self):
        return "http://127.0.0.1:%d/data/" % self.port

    def url(self, cap):
        return self.prefix + cap


# --- configs ---

class TempDir:
    def __init__(self):
        self.td = tempfile.TemporaryDirectory()
        self.path = self.td.name

    def write(self, name, text):
        p = os.path.join(self.path, name)
        with open(p, "w", encoding="utf-8") as f:
            f.write(text)
        return p

    def cleanup(self):
        self.td.cleanup()


def raw_config(td: TempDir, prefix="http://127.0.0.1:8091/data/", **over):
    td.write("mcp-token", "mcp-token\n")
    td.write("data-token", "data-token\n")
    os.makedirs(os.path.join(td.path, "charts"), exist_ok=True)
    raw = {
        "listen": "127.0.0.1:8095",
        "auth_token_file": "mcp-token",
        "user_header": "X-OpenWebUI-User-Id",
        "sources": [{"name": "wincap", "prefix": prefix, "token_file": "data-token",
                     "forward_user_header": "X-OpenWebUI-User-Id"}],
        "charts": {"dir": "charts", "url": "https://charts.example.com/charts/{file}"},
    }
    raw.update(over)
    return raw


def make_config(td: TempDir, prefix="http://127.0.0.1:8091/data/", **over):
    from plotserver.config import parse_config
    return parse_config(raw_config(td, prefix, **over), base=td.path)
