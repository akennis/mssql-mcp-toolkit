"""Chart files and the chart listener. Standard library only (the listener is
called as an ASGI app directly)."""

import asyncio
import os
import stat
import sys
import time
import unittest

from plotserver import charts
from tests.helpers import TempDir, tiny_png


class FilesTest(unittest.TestCase):
    def setUp(self):
        self.td = TempDir()

    def tearDown(self):
        self.td.cleanup()

    def test_new_id_is_a_v4_uuid(self):
        seen = set()
        for _ in range(200):
            i = charts.new_id()
            self.assertRegex(i + ".png", charts.CHART_NAME)
            seen.add(i)
        self.assertEqual(len(seen), 200)

    def test_save(self):
        png = tiny_png()
        cid = charts.save_png(self.td.path, png)
        p = os.path.join(self.td.path, cid + ".png")
        with open(p, "rb") as f:
            self.assertEqual(f.read(), png)
        self.assertEqual([n for n in os.listdir(self.td.path) if n.endswith(".tmp")], [])
        if sys.platform != "win32":
            self.assertEqual(stat.S_IMODE(os.stat(p).st_mode), 0o644)

    def test_url(self):
        self.assertEqual(charts.chart_url("https://x/charts/{file}", "abc"), "https://x/charts/abc.png")
        self.assertEqual(charts.chart_url("https://x/c?id={id}", "abc"), "https://x/c?id=abc")
        with self.assertRaises(ValueError):
            charts.check_url_template("https://x/chart.png")
        with self.assertRaises(ValueError):
            charts.check_url_template("javascript:alert(1)//{file}")

    def test_check_dir(self):
        self.assertEqual(charts.check_dir(self.td.path), os.path.abspath(self.td.path))
        with self.assertRaisesRegex(ValueError, "does not exist"):
            charts.check_dir(os.path.join(self.td.path, "nope"))
        with self.assertRaisesRegex(ValueError, "required"):
            charts.check_dir("")

    def test_sweep(self):
        old = charts.save_png(self.td.path, tiny_png())
        new = charts.save_png(self.td.path, tiny_png())
        other = self.td.write("notes.txt", "keep")
        past = time.time() - 10 * 86400
        os.utime(os.path.join(self.td.path, old + ".png"), (past, past))
        os.utime(other, (past, past))
        self.assertEqual(charts.sweep(self.td.path, 0), 0)
        self.assertEqual(charts.sweep(self.td.path, 86400), 1)
        names = sorted(os.listdir(self.td.path))
        self.assertEqual(names, sorted([new + ".png", "notes.txt"]))


def asgi_get(app, path, method="GET", raw_path=None):
    """Calls an ASGI app with one request; returns (status, headers, body)."""
    sent = []

    async def receive():
        return {"type": "http.request", "body": b"", "more_body": False}

    async def send(msg):
        sent.append(msg)

    scope = {"type": "http", "method": method, "path": path, "raw_path": raw_path if raw_path is not None else path.encode(),
             "headers": [], "query_string": b""}
    asyncio.run(app(scope, receive, send))
    start = next(m for m in sent if m["type"] == "http.response.start")
    body = b"".join(m.get("body", b"") for m in sent if m["type"] == "http.response.body")
    return start["status"], {k.decode(): v.decode() for k, v in start["headers"]}, body


class ChartAppTest(unittest.TestCase):
    def setUp(self):
        self.td = TempDir()
        self.app = charts.ChartApp(self.td.path)
        self.png = tiny_png()
        self.cid = charts.save_png(self.td.path, self.png)

    def tearDown(self):
        self.td.cleanup()

    def test_serves_a_chart(self):
        status, headers, body = asgi_get(self.app, "/charts/%s.png" % self.cid)
        self.assertEqual(status, 200)
        self.assertEqual(body, self.png)
        self.assertEqual(headers["content-type"], "image/png")
        self.assertEqual(headers["x-content-type-options"], "nosniff")
        self.assertEqual(headers["content-security-policy"], "default-src 'none'")
        self.assertIn("immutable", headers["cache-control"])
        status, headers, body = asgi_get(self.app, "/charts/%s.png" % self.cid, method="HEAD")
        self.assertEqual((status, body, headers["content-length"]), (200, b"", str(len(self.png))))

    def test_refuses(self):
        self.td.write("secret.png", "x")
        self.td.write("0f8fad5b-d9cb-469f-a165-70867728950e.txt", "x")
        upper = self.cid.upper() + ".png"
        for path, raw in [
            ("/charts/secret.png", None),
            ("/charts/0f8fad5b-d9cb-469f-a165-70867728950e.txt", None),
            ("/charts/" + upper, None),
            ("/charts/../charts/%s.png" % self.cid, None),
            ("/charts/%s.png" % self.cid, b"/charts/%2e/" + self.cid.encode() + b".png"),
            ("/charts/%s.png/" % self.cid, None),
            ("/%s.png" % self.cid, None),
            ("/charts/", None),
            ("/charts/0f8fad5b-d9cb-469f-a165-70867728950e.png", None),  # well formed, not there
        ]:
            with self.subTest(path):
                status, _, body = asgi_get(self.app, path, raw_path=raw)
                self.assertEqual(status, 404)
                self.assertNotEqual(body, self.png)
        status, headers, _ = asgi_get(self.app, "/charts/%s.png" % self.cid, method="POST")
        self.assertEqual((status, headers["allow"]), (405, "GET, HEAD"))


if __name__ == "__main__":
    unittest.main()
