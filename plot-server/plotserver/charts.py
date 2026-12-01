"""Where a drawn chart goes, and the listener that serves it to browsers.

Each chart is written to ``charts.dir`` as ``<uuid4>.png`` and the reply
carries ``charts.url`` with the name filled in. A browser that renders the
markdown image sends no bearer token and no user header, so the unguessable
name is the only thing protecting a chart: anyone with the link can load it.

The chart listener is a separate loopback listener from the MCP one, so that
only it is put behind a reverse proxy. It serves names matching CHART_NAME
from the directory and nothing else. Ported from plotfile.go on the `plot`
branch; the listener is new.
"""

from __future__ import annotations

import asyncio
import logging
import os
import re
import secrets
import tempfile
import time

log = logging.getLogger("plotserver.charts")

URL_FILE = "{file}"
URL_ID = "{id}"

# The mode a chart file gets: readable by a web server running as another
# user. tempfile would leave it 0600.
FILE_MODE = 0o644

CHART_NAME = re.compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\.png$")

CHART_HEADERS = [
    (b"content-type", b"image/png"),
    (b"x-content-type-options", b"nosniff"),
    (b"cache-control", b"private, max-age=31536000, immutable"),
    (b"content-security-policy", b"default-src 'none'"),
]


def new_id() -> str:
    """A random (version 4) UUID, in lower-case canonical form."""
    b = bytearray(secrets.token_bytes(16))
    b[6] = (b[6] & 0x0F) | 0x40
    b[8] = (b[8] & 0x3F) | 0x80
    h = b.hex()
    return "%s-%s-%s-%s-%s" % (h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])


def check_dir(d: str) -> str:
    """d made absolute, after writing and removing a probe file. Startup is
    when the operator is watching; the first plot call is not."""
    if not d or not str(d).strip():
        raise ValueError("charts.dir is required: the folder each chart is written to as <uuid>.png")
    abs_dir = os.path.abspath(d)
    if not os.path.isdir(abs_dir):
        raise ValueError("charts.dir %s does not exist or is not a folder" % abs_dir)
    try:
        fd, probe = tempfile.mkstemp(prefix=".plot-probe-", suffix=".tmp", dir=abs_dir)
        os.close(fd)
        os.remove(probe)
    except OSError as e:
        raise ValueError("charts.dir %s is not writable: %s" % (abs_dir, e)) from None
    return abs_dir


def check_url_template(url: str) -> str:
    from urllib.parse import urlsplit

    if not url or (URL_FILE not in url and URL_ID not in url):
        raise ValueError("charts.url must contain {file} (<uuid>.png) or {id} (<uuid>), e.g. https://myapp.example.com/charts/{file}")
    probe = url.replace(URL_FILE, "x.png").replace(URL_ID, "x")
    parts = urlsplit(probe)
    if parts.scheme not in ("http", "https") or not parts.netloc:
        raise ValueError("charts.url must be an absolute http(s):// URL, got %s" % url)
    return url


def chart_url(template: str, chart_id: str) -> str:
    return template.replace(URL_FILE, chart_id + ".png").replace(URL_ID, chart_id)


def save_png(d: str, png: bytes) -> str:
    """Writes png to d as <uuid>.png, through a temporary file renamed into
    place so a reader never sees half a PNG. Returns the UUID."""
    chart_id = new_id()
    fd, tmp = tempfile.mkstemp(prefix=".plot-", suffix=".tmp", dir=d)
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(png)
        os.chmod(tmp, FILE_MODE)
        os.replace(tmp, os.path.join(d, chart_id + ".png"))
    except BaseException:
        try:
            os.remove(tmp)
        except OSError:
            pass
        raise
    return chart_id


def sweep(d: str, retention_seconds: float, now: float | None = None) -> int:
    """Removes charts older than retention_seconds; 0 keeps them forever.
    Only files named like a chart are touched. Returns how many went."""
    if retention_seconds <= 0:
        return 0
    cutoff = (now if now is not None else time.time()) - retention_seconds
    gone = 0
    for name in os.listdir(d):
        if not CHART_NAME.match(name):
            continue
        p = os.path.join(d, name)
        try:
            if os.stat(p).st_mtime < cutoff:
                os.remove(p)
                gone += 1
        except OSError:
            continue
    return gone


async def sweep_forever(d: str, retention_seconds: float, every: float = 3600.0):
    while True:
        try:
            n = await asyncio.to_thread(sweep, d, retention_seconds)
            if n:
                log.info("removed %d chart(s) older than the retention period", n)
        except Exception as e:  # noqa: BLE001 - keep sweeping
            log.warning("chart retention sweep failed: %s", e)
        await asyncio.sleep(every)


class ChartApp:
    """A pure ASGI app serving GET/HEAD /charts/<uuid>.png from a folder.
    The path prefix is fixed so the reverse proxy can forward /charts/ as is."""

    def __init__(self, d: str, prefix: str = "/charts/"):
        self.dir = d
        self.prefix = prefix

    async def __call__(self, scope, receive, send):
        if scope["type"] == "lifespan":
            while True:
                msg = await receive()
                if msg["type"] == "lifespan.startup":
                    await send({"type": "lifespan.startup.complete"})
                elif msg["type"] == "lifespan.shutdown":
                    await send({"type": "lifespan.shutdown.complete"})
                    return
        if scope["type"] != "http":
            return
        method = scope["method"]
        path = scope.get("path", "")
        if method not in ("GET", "HEAD"):
            await _plain(send, 405, b"method not allowed", [(b"allow", b"GET, HEAD")])
            return
        # The raw path is checked too, so an encoded slash or dot never
        # reaches the name check in decoded form.
        raw = scope.get("raw_path") or path.encode()
        name = path[len(self.prefix):] if path.startswith(self.prefix) else ""
        if not CHART_NAME.match(name) or raw.decode("latin-1") != self.prefix + name:
            await _plain(send, 404, b"not found")
            return
        p = os.path.join(self.dir, name)
        try:
            data = await asyncio.to_thread(_read, p)
        except OSError:
            await _plain(send, 404, b"not found")
            return
        headers = CHART_HEADERS + [(b"content-length", str(len(data)).encode())]
        await send({"type": "http.response.start", "status": 200, "headers": headers})
        await send({"type": "http.response.body", "body": b"" if method == "HEAD" else data})


def _read(p: str) -> bytes:
    with open(p, "rb") as f:
        return f.read()


async def _plain(send, status: int, body: bytes, extra=None):
    headers = [(b"content-type", b"text/plain; charset=utf-8"), (b"x-content-type-options", b"nosniff"),
               (b"content-length", str(len(body)).encode())] + (extra or [])
    await send({"type": "http.response.start", "status": status, "headers": headers})
    await send({"type": "http.response.body", "body": body})
