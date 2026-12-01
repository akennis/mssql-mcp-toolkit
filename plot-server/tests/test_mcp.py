"""The MCP server over real loopback HTTP: the bearer token, the rebinding
guard, the user header reaching the data fetch, and the reply's content
items. Rendering is faked, so this needs mcp, uvicorn, starlette and httpx,
not matplotlib."""

import asyncio
import socket
import threading
import time
import unittest

from tests.helpers import HAVE_MCP, FakeDataServer, TempDir, class_data, make_config
from tests.test_tool import FakePool


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


@unittest.skipUnless(HAVE_MCP, "needs mcp, uvicorn, starlette and httpx")
class McpTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        import uvicorn

        from plotserver.tool import App, BearerAuth, build_mcp

        cls.td = TempDir()
        cls.srv = FakeDataServer().__enter__()
        cls.port = free_port()
        cls.cfg = make_config(cls.td, prefix=cls.srv.prefix, listen="127.0.0.1:%d" % cls.port)
        cls.pool = FakePool()
        server = build_mcp(App(cfg=cls.cfg, pool=cls.pool))
        app = BearerAuth(server.streamable_http_app(), cls.cfg.token)
        cls.uv = uvicorn.Server(uvicorn.Config(app, host="127.0.0.1", port=cls.port, log_level="error", lifespan="on", ws="none"))
        cls.thread = threading.Thread(target=cls.uv.run, daemon=True)
        cls.thread.start()
        deadline = time.time() + 20
        while not cls.uv.started:
            if time.time() > deadline:
                raise RuntimeError("uvicorn did not start")
            time.sleep(0.05)
        cls.url = "http://127.0.0.1:%d/mcp" % cls.port

    @classmethod
    def tearDownClass(cls):
        cls.uv.should_exit = True
        cls.thread.join(10)
        cls.srv.__exit__()
        cls.td.cleanup()

    def session(self, fn, headers):
        import httpx
        from mcp import ClientSession
        from mcp.client.streamable_http import streamable_http_client

        async def go():
            async with httpx.AsyncClient(headers=headers, trust_env=False, timeout=30) as client:
                async with streamable_http_client(self.url, http_client=client) as (r, w, _):
                    async with ClientSession(r, w) as s:
                        init = await s.initialize()
                        return await fn(s, init)
        return asyncio.run(go())

    HEADERS = {"Authorization": "Bearer mcp-token", "X-OpenWebUI-User-Id": "user-7"}

    def test_bearer_token_required(self):
        import httpx
        for headers in ({}, {"Authorization": "Bearer wrong"}, {"Authorization": "Bearer data-token"}):
            with self.subTest(headers=headers):
                r = httpx.post(self.url, json={}, headers=headers, trust_env=False)
                self.assertEqual(r.status_code, 401)
                self.assertIn("Bearer", r.headers["www-authenticate"])

    def test_rebinding_guard(self):
        import httpx
        r = httpx.post(self.url, headers={"Authorization": "Bearer mcp-token", "Host": "evil.example",
                                          "Content-Type": "application/json", "Accept": "application/json, text/event-stream"},
                       json={"jsonrpc": "2.0", "id": 1, "method": "ping"}, trust_env=False)
        self.assertIn(r.status_code, (403, 421))

    def test_list_tools_and_instructions(self):
        async def fn(s, init):
            tools = await s.list_tools()
            return init, tools.tools
        init, tools = self.session(fn, self.HEADERS)
        self.assertIn("data_url", init.instructions)
        self.assertEqual([t.name for t in tools], ["plot"])
        schema = tools[0].inputSchema
        self.assertEqual(schema["required"], ["DataURL", "Plot"])
        self.assertIn("figsize", schema["properties"]["Plot"]["properties"])
        self.assertTrue(tools[0].annotations.readOnlyHint)

    def test_plot_round_trip(self):
        self.srv.routes["/data/cap1"] = class_data()

        async def fn(s, init):
            return await s.call_tool("plot", {"DataURL": self.srv.url("cap1"), "Plot": {"kind": "bar", "x": "CourseName", "y": "EnrolledCount"}})
        res = self.session(fn, self.HEADERS)
        self.assertFalse(res.isError, res.content)
        self.assertEqual([c.type for c in res.content], ["image", "text", "resource_link"])
        self.assertEqual(res.content[0].mimeType, "image/png")
        self.assertIn("write this markdown image", res.content[1].text)
        self.assertEqual(str(res.content[2].uri), res.structuredContent["url"])
        # The caller's user id reached the data route, with the data token.
        req = self.srv.requests[-1]
        self.assertEqual(req["headers"]["X-OpenWebUI-User-Id"], "user-7")
        self.assertEqual(req["headers"]["Authorization"], "Bearer data-token")

    def test_missing_user_header(self):
        self.srv.routes["/data/cap1"] = class_data()
        n = len(self.srv.requests)

        async def fn(s, init):
            return await s.call_tool("plot", {"DataURL": self.srv.url("cap1"), "Plot": {"kind": "bar", "y": "Score"}})
        res = self.session(fn, {"Authorization": "Bearer mcp-token"})
        self.assertTrue(res.isError)
        self.assertIn("did not carry the X-OpenWebUI-User-Id header", res.content[0].text)
        self.assertEqual(len(self.srv.requests), n)

    def test_unknown_argument_refused(self):
        async def fn(s, init):
            return await s.call_tool("plot", {"DataURL": "x", "Plot": {}, "Code": "plt.show()"})
        res = self.session(fn, self.HEADERS)
        self.assertTrue(res.isError)
        self.assertIn("Code", res.content[0].text)

    def test_return_image_off(self):
        from plotserver.tool import Reply, to_result
        r = to_result(Reply(text="t", png=b"\x89PNG", url="https://x/a.png", chart_id="a", title="T", structured={}), False)
        self.assertEqual([c.type for c in r.content], ["text", "resource_link"])


if __name__ == "__main__":
    unittest.main()


@unittest.skipUnless(HAVE_MCP, "needs mcp, uvicorn, starlette and httpx")
class ServeTest(unittest.TestCase):
    """__main__._serve: the MCP and chart listeners together."""

    def test_both_listeners(self):
        import httpx

        from plotserver import charts
        from plotserver.__main__ import _serve
        from tests.helpers import tiny_png

        td = TempDir()
        self.addCleanup(td.cleanup)
        mport, cport = free_port(), free_port()
        cfg = make_config(td, listen="127.0.0.1:%d" % mport,
                          charts={"dir": "charts", "url": "https://x/charts/{file}", "listen": "127.0.0.1:%d" % cport, "retention": "1d"})
        cid = charts.save_png(cfg.charts_dir, tiny_png())
        loop = asyncio.new_event_loop()
        task = loop.create_task(_serve(cfg, FakePool(), False))
        def run():
            try:
                loop.run_until_complete(task)
            except asyncio.CancelledError:
                pass  # how the test stops it
        thread = threading.Thread(target=run, daemon=True)
        thread.start()
        try:
            deadline = time.time() + 20
            while True:
                try:
                    r = httpx.get("http://127.0.0.1:%d/charts/%s.png" % (cport, cid), trust_env=False)
                    break
                except httpx.HTTPError:
                    if time.time() > deadline:
                        raise
                    time.sleep(0.1)
            self.assertEqual((r.status_code, r.headers["content-type"]), (200, "image/png"))
            self.assertEqual(httpx.get("http://127.0.0.1:%d/mcp" % cport, trust_env=False).status_code, 404)
            self.assertEqual(httpx.post("http://127.0.0.1:%d/mcp" % mport, json={}, trust_env=False).status_code, 401)
        finally:
            loop.call_soon_threadsafe(task.cancel)
            thread.join(15)
            self.assertFalse(thread.is_alive(), "the listeners did not stop")
