"""The URL policy (standard library only) and the fetch (needs httpx)."""

import asyncio
import json
import unittest

from plotserver.sources import DataError, UrlRefused, columns_query, fetch, match_source
from tests.helpers import HAVE_HTTPX, FakeDataServer, TempDir, class_data, make_config, raw_config


class UrlPolicyTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.td = TempDir()
        good = raw_config(cls.td)["sources"][0]
        cls.td.write("d2", "sis-token")
        cls.cfg = make_config(cls.td, sources=[good, dict(good, name="sis", prefix="http://127.0.0.1:8093/data/", token_file="d2")])

    @classmethod
    def tearDownClass(cls):
        cls.td.cleanup()

    def test_accepts(self):
        for url, source, fetched in [
            ("http://127.0.0.1:8091/data/q3Vt0n6bX1kL8m2Zr7yWcA", "wincap", "http://127.0.0.1:8091/data/q3Vt0n6bX1kL8m2Zr7yWcA"),
            ("  HTTP://127.0.0.1:8091/data/abc  ", "wincap", "http://127.0.0.1:8091/data/abc"),
            ("http://127.0.0.1:8091/data/abc#src=wincap", "wincap", "http://127.0.0.1:8091/data/abc"),
            ("http://127.0.0.1:8091/data/abc#", "wincap", "http://127.0.0.1:8091/data/abc"),
            ("http://127.0.0.1:8093/data/abc", "sis", "http://127.0.0.1:8093/data/abc"),
        ]:
            with self.subTest(url):
                t = match_source(url, self.cfg.sources)
                self.assertEqual((t.source.name, t.url), (source, fetched))

    def test_refuses(self):
        for url, why in [
            ("https://127.0.0.1:8091/data/abc", "not under any data source"),
            ("http://localhost:8091/data/abc", "not under any data source"),
            ("http://127.0.0.1:8092/data/abc", "not under any data source"),
            ("http://127.0.0.1:8091/other/abc", "not under any data source"),
            ("http://127.0.0.1:8091/data/", "not under any data source"),
            ("http://127.0.0.1:8091/datax/abc", "not under any data source"),
            ("http://127.0.0.1/data/abc", "not under any data source"),
            ("https://evil.example/data/abc#src=wincap", "not under any data source"),
            ("ftp://127.0.0.1:8091/data/abc", "only http and https"),
            ("file:///etc/passwd", "only http and https"),
            ("http://user@127.0.0.1:8091/data/abc", "user name or password"),
            ("http://evil.example@127.0.0.1:8091/data/abc", "user name or password"),
            ("http://127.0.0.1:8091/data/../admin", ". or .. segments"),
            ("http://127.0.0.1:8091/data/./abc", ". or .. segments"),
            ("http://127.0.0.1:8091/data/%2e%2e/admin", "percent-encoded"),
            ("http://127.0.0.1:8091/data/a%2fb", "percent-encoded"),
            ("http://127.0.0.1:8091/data\\..\\admin", "backslash"),
            ("http://127.0.0.1:8091/data/abc?columns=x", "query string"),
            ("http://127.0.0.1:8091/data/abc#src=sis", "names a source the URL is not under"),
            ("http://127.0.0.1:8091/data/abc#token=x", "fragment must be empty or src="),
            ("http://127.0.0.1:8091/data/a b", "spaces"),
            ("http://127.0.0.1:notaport/data/abc", "port is not a number"),
            ("http://127.0.0.1:8091/data/" + "a" * 3000, "longer than"),
        ]:
            with self.subTest(url):
                with self.assertRaises(UrlRefused) as cm:
                    match_source(url, self.cfg.sources)
                msg = str(cm.exception)
                self.assertIn(why, msg)
                # A refusal names no token and no source.
                for secret in ("data-token", "sis-token", "wincap", "8093"):
                    if secret not in url:
                        self.assertNotIn(secret, msg)

    def test_missing(self):
        with self.assertRaisesRegex(Exception, 'missing required parameter "DataURL"'):
            match_source(None, self.cfg.sources)

    def test_columns_query(self):
        self.assertEqual(columns_query(None), "")
        self.assertEqual(columns_query(["Course Name", "Score"]), "?columns=Course%20Name,Score")


@unittest.skipUnless(HAVE_HTTPX, "httpx is not installed")
class FetchTest(unittest.TestCase):
    def setUp(self):
        self.td = TempDir()
        self.srv = FakeDataServer().__enter__()
        self.cfg = make_config(self.td, prefix=self.srv.prefix, fetch={"max_response_bytes": 4096, "read_timeout": "2s"})

    def tearDown(self):
        self.srv.__exit__()
        self.td.cleanup()

    def get(self, cap, columns=None, user="u1"):
        t = match_source(self.srv.url(cap), self.cfg.sources)
        return asyncio.run(fetch(self.cfg, t, columns, user))

    def err(self, cap, columns=None, user="u1") -> DataError:
        with self.assertRaises(DataError) as cm:
            self.get(cap, columns, user)
        return cm.exception

    def test_ok_with_token_and_user_and_columns(self):
        self.srv.routes["/data/cap1"] = class_data()
        got = self.get("cap1", ["coursename", "Score"])
        self.assertEqual([c["name"] for c in got["columns"]], ["CourseName", "Score"])
        req = self.srv.requests[-1]
        self.assertEqual(req["query"], "columns=coursename,Score")
        self.assertEqual(req["headers"]["Authorization"], "Bearer data-token")
        self.assertEqual(req["headers"]["X-OpenWebUI-User-Id"], "u1")
        self.assertNotIn("Cookie", req["headers"])

    def test_400_carries_columns(self):
        self.srv.routes["/data/cap1"] = class_data()
        e = self.err("cap1", ["Teacher"])
        self.assertEqual(e.status, 400)
        self.assertIn("the data URL refused the request: unknown column", str(e))
        self.assertIn("CourseName", e.columns)

    def test_404(self):
        e = self.err("nope")
        self.assertEqual(e.status, 404)
        self.assertIn("this data URL is unknown or expired", str(e))
        self.assertIn("call the data_url tool again", str(e))

    def test_401(self):
        self.srv.token = "something-else"
        self.srv.routes["/data/cap1"] = class_data()
        self.assertIn("refused this plot server's token (401)", str(self.err("cap1")))

    def test_redirect_not_followed(self):
        self.srv.routes["/data/r"] = lambda h: (302, {"Location": "http://127.0.0.1:1/x"}, b"")
        self.assertIn("redirect (302), which is not followed", str(self.err("r")))
        self.assertEqual(len(self.srv.requests), 1)

    def test_wrong_content_type(self):
        self.srv.routes["/data/h"] = lambda h: (200, {"Content-Type": "text/html"}, b"<html></html>")
        self.assertIn("answered with text/html, not JSON", str(self.err("h")))

    def test_not_a_result(self):
        self.srv.routes["/data/j"] = lambda h: (200, {"Content-Type": "application/json"}, b'{"a": 1}')
        self.assertIn("not a data result", str(self.err("j")))

    def test_oversized_with_content_length(self):
        self.srv.routes["/data/big"] = lambda h: (200, {"Content-Type": "application/json"}, json.dumps({"columns": [], "rows": ["x" * 5000]}).encode())
        self.assertIn("more than the 4096 allowed", str(self.err("big")))

    def test_oversized_without_content_length(self):
        def chunked(h):
            # HTTP/1.0 with no Content-Length: the body runs until the
            # connection closes, so only counting while reading can cap it.
            body = json.dumps({"columns": [], "rows": ["x" * 5000]}).encode()
            h.send_response(200)
            h.send_header("Content-Type", "application/json")
            h.end_headers()
            for i in range(0, len(body), 1000):
                h.wfile.write(body[i:i + 1000])
            return None
        self.srv.routes["/data/chunked"] = chunked
        self.assertIn("more than the 4096 bytes allowed", str(self.err("chunked")))

    def test_timeout(self):
        import time

        def slow(h):
            time.sleep(3)
            return 200, {"Content-Type": "application/json"}, b"{}"
        self.srv.routes["/data/slow"] = slow
        self.assertIn("did not answer in time", str(self.err("slow")))

    def test_unreachable(self):
        self.srv.__exit__()
        self.assertIn("could not reach data source wincap", str(self.err("x")))

    def test_needs_a_user(self):
        self.srv.routes["/data/cap1"] = class_data()
        with self.assertRaisesRegex(Exception, "did not carry the X-OpenWebUI-User-Id header"):
            self.get("cap1", user=None)
        self.assertEqual(self.srv.requests, [])


if __name__ == "__main__":
    unittest.main()
