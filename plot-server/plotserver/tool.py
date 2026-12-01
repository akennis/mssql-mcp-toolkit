"""The ``plot`` tool: its call, its reply, and the MCP server that carries it.

``plot_call`` does the work and returns a ``Reply``; it imports nothing from
mcp, so it is tested without the SDK. ``to_result`` and ``build_mcp`` are the
MCP glue and import the SDK when called.
"""

from __future__ import annotations

import asyncio
import logging
import struct
from dataclasses import dataclass, field
from typing import Any

from . import charts, sources
from .config import Config
from .frame import columns_from_data, schema_of
from .validate import (
    LIMITS, MAX_PNG_BYTES, PlotError, as_bool_arg, decode_kwargs, link_text, plot_schema,
    pivot_schema, plot_title, summary_text, validate_plot,
)

log = logging.getLogger("plotserver.tool")

TOOL_NAME = "plot"
ARGS = ["DataURL", "Plot", "Pivot", "OrderBy", "AllowPartial"]

TOOL_DESCRIPTION = (
    "Draw a chart of database rows and get back the chart as an image and as a link, with a text summary of what it shows. "
    "First get a data URL for a stored result from the database server's data_url tool (it takes the result's handle), then pass it here as DataURL. "
    "In Plot, give the keyword arguments you would pass to pandas DataFrame.plot: kind (line, bar, barh, hist, box, area, pie, scatter, hexbin), x, y, title, xlabel, ylabel and the others listed; column names are the result's. "
    "For one series per group, add Pivot with pandas pivot_table keywords (index, columns, values, aggfunc); the index becomes the x axis. "
    "To show the chart to the user, write the markdown image the reply gives you, ![title](url), exactly, even if you can see the image yourself: the user may not. "
    "The server draws the chart: never write plotting code, and never copy rows into a chart. Aggregate or filter with the database server's operator tools first when the chart needs fewer rows. "
    'Example: DataURL=http://127.0.0.1:8091/data/q3Vt0n6bX1kL8m2Zr7yWcA Pivot={"index": "Grade", "columns": "Building", "values": "Students", "aggfunc": "sum"} Plot={"kind": "bar", "title": "Students per grade", "ylabel": "Students"}.'
)

INSTRUCTIONS = (
    "This server draws charts of database results; it never reaches the database itself.\n"
    "- To chart a result: on the database server, get the result's handle, call its data_url tool with that handle, "
    "then call plot here with the URL it returns as DataURL and pandas DataFrame.plot keywords in Plot.\n"
    "- A data URL lasts about 10 minutes and works only for the user it was made for; if plot says it is unknown or expired, call data_url again.\n"
    "- Show every chart by writing the markdown image the plot reply gives you, exactly, even when you can see the image: the user may not.\n"
    "- Never write plotting code and never copy rows into a chart.\n"
)


def input_schema() -> dict:
    return {
        "type": "object",
        "properties": {
            "DataURL": {"type": "string", "description": "The URL the database server's data_url tool returned for a stored result, unchanged."},
            "Plot": plot_schema(),
            "Pivot": pivot_schema(),
            "OrderBy": {"type": ["string", "null"], "description": "Sort the rows first: Column [DESC], comma-separated. Sets the order of a line's points or a bar chart's bars."},
            "AllowPartial": {"type": ["boolean", "string", "null"], "description": "Chart a truncated result anyway; the summary then says the chart shows only the rows stored."},
        },
        "required": ["DataURL", "Plot"],
        "additionalProperties": False,
    }


@dataclass
class App:
    cfg: Config
    pool: Any  # render.RenderPool, or a stand-in with an async render(req)


@dataclass
class Reply:
    error: str = ""
    text: str = ""
    png: bytes = b""
    url: str = ""
    chart_id: str = ""
    title: str = ""
    structured: dict = field(default_factory=dict)


def png_size(png: bytes) -> tuple[int, int] | None:
    if len(png) < 24 or png[:8] != b"\x89PNG\r\n\x1a\n" or png[12:16] != b"IHDR":
        return None
    return struct.unpack(">II", png[16:24])


async def plot_call(app: App, args: dict, user: str | None) -> Reply:
    try:
        return await _plot(app, args or {}, user)
    except PlotError as e:
        return Reply(error=str(e))


async def _plot(app: App, args: dict, user: str | None) -> Reply:
    cfg = app.cfg
    unknown = sorted(k for k in args if k not in ARGS)
    if unknown:
        raise PlotError("unrecognized parameter(s) %s; the parameters are %s" % (", ".join(unknown), ", ".join(ARGS)))
    plot_arg = decode_kwargs(args.get("Plot"), "Plot")
    if plot_arg is None:
        raise PlotError('missing required parameter "Plot": the DataFrame.plot keywords, for example Plot={"kind": "bar", "x": "Grade", "y": "Students"}')
    pivot_arg = decode_kwargs(args.get("Pivot"), "Pivot")
    order_by = args.get("OrderBy")
    if order_by is not None and not isinstance(order_by, str):
        raise PlotError("OrderBy must be a string: Column [DESC], comma-separated")
    allow_partial = as_bool_arg(args.get("AllowPartial"), "AllowPartial")

    # 1. Keywords and values, with no columns known and no network.
    pre = validate_plot(plot_arg, pivot_arg, order_by)
    # 2. The URL against the configured sources.
    target = sources.match_source(args.get("DataURL"), cfg.sources)
    if cfg.user_header and not user:
        raise PlotError("this call did not carry the %s header, so no data can be fetched for it" % cfg.user_header)
    # 3. Only the columns the call names.
    wanted = pre.wanted_columns()
    try:
        data = await sources.fetch(cfg, target, wanted, user)
    except sources.DataError as e:
        if e.columns is None:
            raise
        # A 400 lists the visible columns. Read the call again knowing them:
        # that either names the bad column plainly, or, where the first read
        # guessed wrong (a column whose name holds a comma, or looks like a
        # colour), asks for the right ones.
        again = validate_plot(plot_arg, pivot_arg, order_by, [(c, None) for c in e.columns], "the data")
        wanted2 = again.wanted_columns()
        if wanted2 == wanted:
            raise
        data = await sources.fetch(cfg, target, wanted2, user)

    handle = str(data.get("handle") or "the data")
    # 4. A truncated result needs AllowPartial.
    if data.get("truncated") and not allow_partial:
        raise PlotError("%s is truncated (%s), so a chart of it would show only part of the result; narrow the query or aggregate first, or pass AllowPartial=true to chart the rows stored"
                        % (handle, data.get("trunc_note") or "stopped at a store limit"))
    # 5. Columns resolved and kinds enforced, against what came back.
    call = validate_plot(plot_arg, pivot_arg, order_by, schema_of(data), handle)
    if not data["rows"]:
        raise PlotError("%s has 0 rows, so there is nothing to chart; find out why that result is empty" % handle)
    send = list(call.cols) if not call.all_numeric else []
    for c, _ in call.order:
        if c not in send:
            send.append(c)
    req = {
        "columns": columns_from_data(data, send),
        "plot": call.plot,
        "pivot": call.pivot,
        "order": [[c, d] for c, d in call.order],
        "charted": list(call.cols),
        "limits": dict(LIMITS),
    }
    resp = await app.pool.render(req)
    if resp.get("traceback"):
        log.warning("render failed: %s\n%s", resp.get("error"), resp["traceback"])
    if resp.get("error"):
        raise PlotError("the chart could not be drawn: %s" % resp["error"])
    png = resp.get("png") or b""
    if not png:
        raise PlotError("the render worker returned no image")
    if len(png) > MAX_PNG_BYTES:
        raise PlotError("the chart's PNG is %d bytes, more than the %d allowed; use a smaller figsize or fewer points" % (len(png), MAX_PNG_BYTES))
    size = png_size(png)
    if size is None:
        raise PlotError("the render worker returned an image that is not a PNG")
    if size[0] > 1600 or size[1] > 1000:
        raise PlotError("the chart is %dx%d pixels, more than 1600x1000; use a smaller figsize" % size)
    summary = resp.get("summary") or {}

    notes = []
    if data.get("truncated"):
        notes.append("%s is truncated (%s), so the chart shows only the rows stored, not the whole result" % (handle, data.get("trunc_note") or "stopped at a store limit"))
    notes.extend(str(n) for n in (data.get("notes") or []))

    chart_id = await asyncio.to_thread(charts.save_png, cfg.charts_dir, png)
    url = charts.chart_url(cfg.charts_url, chart_id)
    title = plot_title(call)
    text = summary_text(handle, call, summary, notes) + "\n" + link_text(title, url)
    structured = {
        "tool": TOOL_NAME,
        "handle": handle,
        "id": chart_id,
        "url": url,
        "kind": call.kind,
        "series": summary.get("series") or [],
    }
    for k, sk in (("categories", "categories"), ("points", "points"), ("x_range", "x_range"), ("y_range", "y_range")):
        if summary.get(sk):
            structured[k] = summary[sk]
    if notes:
        structured["notes"] = notes
    return Reply(text=text, png=png, url=url, chart_id=chart_id, title=title, structured=structured)


def to_result(reply: Reply, return_image: bool):
    """The reply as an MCP CallToolResult: the image (when return_image),
    the summary with the markdown to write, and a resource link."""
    from mcp.types import CallToolResult, ImageContent, ResourceLink, TextContent

    if reply.error:
        return CallToolResult(content=[TextContent(type="text", text=reply.error)], isError=True)
    content: list = []
    if return_image:
        from .render import png_base64
        content.append(ImageContent(type="image", data=png_base64(reply.png), mimeType="image/png"))
    content.append(TextContent(type="text", text=reply.text))
    content.append(ResourceLink(type="resource_link", uri=reply.url, name=reply.chart_id + ".png",
                                title=reply.title, mimeType="image/png", size=len(reply.png)))
    return CallToolResult(content=content, structuredContent=reply.structured)


def user_of(ctx, header: str) -> str | None:
    """The caller's user id from the request's header, under HTTP."""
    if not header or ctx is None:
        return None
    try:
        req = ctx.request_context.request
    except (AttributeError, LookupError, ValueError):
        return None
    if req is None:
        return None
    v = req.headers.get(header)
    return v.strip() if v and v.strip() else None


def build_mcp(app: App):
    """The FastMCP server carrying the plot tool."""
    from mcp.server.fastmcp import Context, FastMCP
    from mcp.server.transport_security import TransportSecuritySettings
    from mcp.types import CallToolResult, ToolAnnotations

    cfg = app.cfg
    security = TransportSecuritySettings(
        enable_dns_rebinding_protection=True,
        allowed_hosts=["127.0.0.1:*", "localhost:*", "[::1]:*"],
        allowed_origins=["http://127.0.0.1:*", "http://localhost:*", "http://[::1]:*"],
    )
    server = FastMCP("plot", instructions=INSTRUCTIONS, host=cfg.listen_host, port=cfg.listen_port,
                     stateless_http=cfg.stateless, transport_security=security)

    async def plot(ctx: Context, DataURL: Any = None, Plot: Any = None, Pivot: Any = None,  # noqa: N803 - the tool's argument names
                   OrderBy: Any = None, AllowPartial: Any = None, unknown_args: Any = None) -> CallToolResult:
        args = {k: v for k, v in (("DataURL", DataURL), ("Plot", Plot), ("Pivot", Pivot), ("OrderBy", OrderBy), ("AllowPartial", AllowPartial)) if v is not None}
        for k in unknown_args or []:
            args[k] = True  # reported by plot_call as unrecognized
        reply = await plot_call(app, args, user_of(ctx, cfg.user_header))
        return to_result(reply, cfg.return_image)

    # This module uses postponed annotations, and FastMCP evaluates them in
    # the module's globals, where Context (imported here) is not: give it the
    # objects themselves.
    plot.__annotations__ = {"ctx": Context, "DataURL": Any, "Plot": Any, "Pivot": Any,
                            "OrderBy": Any, "AllowPartial": Any, "unknown_args": Any, "return": CallToolResult}
    server.add_tool(plot, name=TOOL_NAME, title="Chart database rows", description=TOOL_DESCRIPTION,
                    annotations=ToolAnnotations(readOnlyHint=True, idempotentHint=False, openWorldHint=False))
    # The published schema is the hand-written one, with every keyword
    # described; the function's own arguments take anything and are checked
    # by plot_call.
    tool = server._tool_manager.get_tool(TOOL_NAME)
    tool.parameters = input_schema()
    # FastMCP drops arguments the function does not declare, so a model that
    # sends Code=... would never hear it was ignored. Collect their names
    # instead, for plot_call to refuse by name.
    from pydantic import model_validator

    base = tool.fn_metadata.arg_model

    class PlotArguments(base):  # type: ignore[misc, valid-type]
        @model_validator(mode="before")
        @classmethod
        def _collect_unknown(cls, data):
            if isinstance(data, dict):
                extra = sorted(k for k in data if k not in ARGS)
                if extra:
                    data = {k: v for k, v in data.items() if k in ARGS}
                    data["unknown_args"] = extra
            return data

    tool.fn_metadata.arg_model = PlotArguments
    return server


class BearerAuth:
    """Pure ASGI middleware: every HTTP request must carry
    "Authorization: Bearer <token>", compared in constant time."""

    def __init__(self, app, token: str):
        self.app = app
        self.want = ("Bearer " + token).encode()

    async def __call__(self, scope, receive, send):
        if scope["type"] == "http":
            import hmac
            got = b""
            for k, v in scope.get("headers") or []:
                if k.lower() == b"authorization":
                    got = v.strip()
                    break
            if not hmac.compare_digest(got, self.want):
                body = b"missing or wrong bearer token"
                await send({"type": "http.response.start", "status": 401, "headers": [
                    (b"content-type", b"text/plain; charset=utf-8"),
                    (b"www-authenticate", b'Bearer realm="mssql-plot-server"'),
                    (b"content-length", str(len(body)).encode()),
                ]})
                await send({"type": "http.response.body", "body": body})
                return
        await self.app(scope, receive, send)
