"""End to end against the real mssql-mcp-toolkit binary: mint a data URL
through its MCP endpoint, then plot it through this server's plot_call.

Skipped unless MSSQL_MCP_BINARY names a built binary. The binary needs a
database, so the run is described by environment variables:

  MSSQL_MCP_BINARY          path to mssql-mcp-toolkit(.exe)
  MSSQL_MCP_E2E_ARGS        extra arguments (shell-quoted), e.g. the connection
                            string and --tool-prefix; the test adds the
                            --transport, --http-addr, --data-addr, token and
                            --user-header flags itself
  MSSQL_MCP_E2E_QUERY_TOOL  a tool that stores a result under a handle
  MSSQL_MCP_E2E_QUERY_ARGS  its arguments, as JSON (default {})
  MSSQL_MCP_E2E_DATA_TOOL   the data URL tool's name (default <prefix>_data_url
                            is not guessable, so this is required)
  MSSQL_MCP_E2E_PLOT        the Plot argument, as JSON (default {"kind": "bar"})

Needs mcp and httpx; rendering is real when pandas and matplotlib are there,
faked otherwise.
"""

import asyncio
import json
import os
import re
import shlex
import socket
import subprocess
import time
import unittest

from tests.helpers import HAVE_MCP, HAVE_MPL, TempDir, make_config

BINARY = os.environ.get("MSSQL_MCP_BINARY", "")


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


@unittest.skipUnless(BINARY, "set MSSQL_MCP_BINARY (and the MSSQL_MCP_E2E_* variables) to run against the Go server")
@unittest.skipUnless(HAVE_MCP, "needs mcp and httpx")
class GoEndToEndTest(unittest.TestCase):
    def test_mint_and_plot(self):
        from tests.test_tool import FakePool, InProcessPool

        from plotserver.tool import App, plot_call

        td = TempDir()
        self.addCleanup(td.cleanup)
        mcp_port, data_port = free_port(), free_port()
        mcp_token = td.write("mcp-token-go", "go-mcp-token")
        data_token = td.write("data-token", "data-token")
        args = [BINARY, "--transport=http", "--http-addr=127.0.0.1:%d" % mcp_port, "--http-auth-token-file=" + mcp_token,
                "--user-header=X-OpenWebUI-User-Id", "--data-addr=127.0.0.1:%d" % data_port,
                "--data-auth-token-file=" + data_token] + shlex.split(os.environ.get("MSSQL_MCP_E2E_ARGS", ""))
        proc = subprocess.Popen(args, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
        self.addCleanup(proc.kill)
        deadline = time.time() + 30
        while True:
            try:
                socket.create_connection(("127.0.0.1", mcp_port), 0.5).close()
                break
            except OSError:
                if proc.poll() is not None or time.time() > deadline:
                    self.fail("the Go server did not start: %s" % proc.stderr.read().decode(errors="replace"))
                time.sleep(0.2)

        headers = {"Authorization": "Bearer go-mcp-token", "X-OpenWebUI-User-Id": "e2e-user"}
        query_tool = os.environ["MSSQL_MCP_E2E_QUERY_TOOL"]
        data_tool = os.environ["MSSQL_MCP_E2E_DATA_TOOL"]

        async def mint():
            import httpx
            from mcp import ClientSession
            from mcp.client.streamable_http import streamable_http_client
            async with httpx.AsyncClient(headers=headers, trust_env=False, timeout=60) as client:
                async with streamable_http_client("http://127.0.0.1:%d/mcp" % mcp_port, http_client=client) as (r, w, _):
                    async with ClientSession(r, w) as s:
                        await s.initialize()
                        res = await s.call_tool(query_tool, json.loads(os.environ.get("MSSQL_MCP_E2E_QUERY_ARGS", "{}")))
                        text = " ".join(getattr(c, "text", "") for c in res.content)
                        handle = (res.structuredContent or {}).get("handle") or re.search(r"\b([a-z]{1,3}\d+)\b", text).group(1)
                        res = await s.call_tool(data_tool, {"Handle": handle})
                        return (res.structuredContent or {}).get("url") or re.search(r"https?://\S+/data/\S+", " ".join(c.text for c in res.content)).group(0)

        url = asyncio.run(mint())
        cfg = make_config(td, prefix="http://127.0.0.1:%d/data/" % data_port)
        pool = InProcessPool() if HAVE_MPL else FakePool()
        plot = json.loads(os.environ.get("MSSQL_MCP_E2E_PLOT", '{"kind": "bar"}'))
        reply = asyncio.run(plot_call(App(cfg=cfg, pool=pool), {"DataURL": url, "Plot": plot}, "e2e-user"))
        self.assertEqual(reply.error, "", reply.error)
        self.assertTrue(os.path.exists(os.path.join(cfg.charts_dir, reply.chart_id + ".png")))
        # Another user cannot use the same URL.
        other = asyncio.run(plot_call(App(cfg=cfg, pool=pool), {"DataURL": url, "Plot": plot}, "someone-else"))
        self.assertIn("unknown or expired", other.error)


if __name__ == "__main__":
    unittest.main()
