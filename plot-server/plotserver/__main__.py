"""python -m plotserver --config plot-server.yaml [--transport stdio]

Loads and checks the config, starts the render workers (a failed pandas or
matplotlib import is a startup error), then serves MCP, on ``listen`` under
the http transport or over stdin/stdout under stdio, and, when configured,
charts on ``charts.listen``.

Under stdio, stdout carries the protocol and nothing else: logs go to stderr,
uvicorn's access log (which writes to stdout) is off, and render workers
point their stdout at stderr.
"""

from __future__ import annotations

import argparse
import asyncio
import logging
import os
import sys
import tempfile

log = logging.getLogger("plotserver")


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(prog="plotserver", description="An MCP server that charts database rows fetched from data URLs.")
    ap.add_argument("--config", required=True, help="path to plot-server.yaml")
    ap.add_argument("--check-sources", action="store_true",
                    help="at startup, send each source a request without a token and warn unless it answers 401")
    ap.add_argument("--transport", choices=("http", "stdio"), default=None,
                    help="http: listen on the config's loopback address; stdio: talk over standard streams to the client that launched this process. Overrides the config's transport (default http)")
    ap.add_argument("--log-level", default="INFO", help="DEBUG, INFO, WARNING or ERROR")
    ns = ap.parse_args(argv)
    # stderr, never stdout: under stdio, stdout is the protocol stream.
    logging.basicConfig(level=ns.log_level.upper(), format="%(asctime)s %(levelname)s %(name)s: %(message)s", stream=sys.stderr)
    # httpx logs every request's full URL at INFO, and a data URL's path is a
    # live capability: the log is not a place for working secrets.
    for noisy in ("httpx", "httpcore"):
        logging.getLogger(noisy).setLevel(max(logging.WARNING, logging.getLogger().level))

    from .config import ConfigError, load_config
    try:
        cfg = load_config(ns.config, transport=ns.transport)
    except ConfigError as e:
        print("plotserver: %s" % e, file=sys.stderr)
        return 2

    try:
        import mcp  # noqa: F401
        import uvicorn  # noqa: F401
        import httpx  # noqa: F401
    except ImportError as e:
        print("plotserver: %s; install the requirements: pip install -r requirements.txt" % e, file=sys.stderr)
        return 2

    from .render import RenderPool
    mplconfigdir = tempfile.mkdtemp(prefix="plotserver-mpl-")
    pool = RenderPool(cfg.workers, cfg.render_timeout, cfg.max_memory, mplconfigdir)
    try:
        info = pool.start()
    except RuntimeError as e:
        print("plotserver: %s" % e, file=sys.stderr)
        return 2
    log.info("render workers: %d x Python %s, pandas %s, matplotlib %s (%s)", cfg.workers,
             info["python"], info["pandas"], info["matplotlib"], sys.executable)
    try:
        asyncio.run(_serve(cfg, pool, ns.check_sources))
    except KeyboardInterrupt:
        pass
    finally:
        pool.close()
    return 0


async def _serve(cfg, pool, check_sources: bool) -> None:
    import uvicorn

    from . import charts, sources
    from .tool import App, BearerAuth, build_mcp

    if check_sources:
        for w in await sources.probe(cfg):
            log.warning("%s", w)

    server = build_mcp(App(cfg=cfg, pool=pool))
    stdio = cfg.transport == "stdio"

    def uv(app, host, port):
        # No uvicorn logging config and no access log: its access log writes
        # to stdout, which under stdio is the protocol stream.
        return uvicorn.Server(uvicorn.Config(app, host=host, port=port, log_level="warning", lifespan="on",
                                             server_header=False, ws="none", access_log=False, log_config=None))

    servers = []
    main_tasks = []
    if stdio:
        main_tasks.append(asyncio.create_task(server.run_stdio_async()))
        log.info("serving MCP over stdio")
    else:
        servers.append(uv(BearerAuth(server.streamable_http_app(), cfg.token), cfg.listen_host, cfg.listen_port))
        log.info("listening for MCP over HTTP on http://%s:%d/mcp", cfg.listen_host, cfg.listen_port)
    if cfg.charts_listen:
        host, port = cfg.charts_listen
        servers.append(uv(charts.ChartApp(cfg.charts_dir), host, port))
        log.info("serving charts on http://%s:%d/charts/ from %s", host, port, cfg.charts_dir)
    else:
        log.info("charts are written to %s; something else must serve them at %s", cfg.charts_dir, cfg.charts_url)
    server_tasks = [asyncio.create_task(s.serve()) for s in servers]
    main_tasks += server_tasks
    tasks = list(main_tasks)
    if cfg.retention > 0:
        tasks.append(asyncio.create_task(charts.sweep_forever(cfg.charts_dir, cfg.retention)))
    try:
        # One listener stopping, or the stdio client closing stdin, brings
        # the rest down too.
        await asyncio.wait(main_tasks, return_when=asyncio.FIRST_COMPLETED)
    finally:
        for s in servers:
            s.should_exit = True
        # uvicorn stops on should_exit; everything else (the stdio session,
        # the retention sweep) is cancelled.
        for t in tasks:
            if t not in server_tasks:
                t.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)


if __name__ == "__main__":
    # The guard matters: render workers are started with "spawn", which
    # imports this module again in each worker.
    os.environ.setdefault("MPLBACKEND", "Agg")
    sys.exit(main())
