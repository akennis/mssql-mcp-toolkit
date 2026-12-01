"""The stdio transport, end to end: the real entry point as a subprocess
(rendering faked), a client on its stdin/stdout, and the fetch from a fake
data listener over HTTP. Needs mcp, httpx and PyYAML, not matplotlib."""

import asyncio
import json
import os
import subprocess
import sys
import unittest

from tests.helpers import HAVE_MCP, HAVE_YAML, FakeDataServer, TempDir, class_data

HERE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


@unittest.skipUnless(HAVE_MCP and HAVE_YAML, "needs mcp, httpx and PyYAML")
class StdioTest(unittest.TestCase):
    def setUp(self):
        self.td = TempDir()
        self.addCleanup(self.td.cleanup)
        self.srv = FakeDataServer().__enter__()
        self.addCleanup(self.srv.__exit__)
        self.srv.routes["/data/cap1"] = class_data()
        self.td.write("data-token", "data-token\n")
        os.makedirs(os.path.join(self.td.path, "charts"))
        # No transport key: the flag sets it, as a Claude Desktop entry does.
        self.config = self.td.write("plot.yaml", "\n".join([
            "sources:",
            "  - name: test",
            "    prefix: %s" % self.srv.prefix,
            "    token_file: data-token",
            "charts:",
            "  dir: charts",
            "  url: http://127.0.0.1:8096/charts/{file}",
            "",
        ]))
        self.args = ["-m", "tests.stdio_harness", "--config", self.config, "--transport", "stdio"]

    def test_stdout_carries_only_the_protocol(self):
        """The first line on stdout answers initialize: no log line, banner
        or warning got there first."""
        proc = subprocess.Popen([sys.executable] + self.args, cwd=HERE, stdin=subprocess.PIPE,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        try:
            init = {"jsonrpc": "2.0", "id": 1, "method": "initialize",
                    "params": {"protocolVersion": "2025-06-18", "capabilities": {},
                               "clientInfo": {"name": "probe", "version": "1"}}}
            proc.stdin.write((json.dumps(init) + "\n").encode())
            proc.stdin.flush()
            line = proc.stdout.readline()
            msg = json.loads(line)
            self.assertEqual(msg.get("id"), 1)
            self.assertEqual(msg["result"]["serverInfo"]["name"], "plot")
            proc.stdin.close()
            self.assertEqual(proc.wait(30), 0, "closing stdin should end the server cleanly")
            err = proc.stderr.read().decode(errors="replace")
            self.assertIn("serving MCP over stdio", err)
        finally:
            if proc.poll() is None:
                proc.kill()
            for f in (proc.stdout, proc.stderr):
                f.close()

    def test_plot_round_trip(self):
        from mcp import ClientSession, StdioServerParameters
        from mcp.client.stdio import stdio_client

        params = StdioServerParameters(command=sys.executable, args=self.args, cwd=HERE)

        async def go():
            with open(os.devnull, "w") as quiet:
                async with stdio_client(params, errlog=quiet) as (read, write):
                    async with ClientSession(read, write) as s:
                        await s.initialize()
                        tools = await s.list_tools()
                        self.assertEqual([t.name for t in tools.tools], ["plot"])
                        return await s.call_tool("plot", {
                            "DataURL": self.srv.url("cap1"),
                            "Plot": {"kind": "bar", "x": "CourseName", "y": "EnrolledCount"},
                        })

        res = asyncio.run(asyncio.wait_for(go(), 60))
        text = " ".join(getattr(c, "text", "") for c in res.content)
        self.assertFalse(res.isError, text)
        self.assertEqual([c.type for c in res.content][:2], ["image", "text"])
        self.assertIn("http://127.0.0.1:8096/charts/", text)
        self.assertEqual(len(os.listdir(os.path.join(self.td.path, "charts"))), 1)
        # The fetch carried the data token and, with no user header
        # configured, no user header.
        req = self.srv.requests[-1]
        self.assertEqual(req["headers"].get("Authorization"), "Bearer data-token")
        self.assertNotIn("X-OpenWebUI-User-Id", req["headers"])


if __name__ == "__main__":
    unittest.main()
