"""Drawing a chart: the render function and the worker processes it runs in.

``render`` is ported from plotworker.py on the `plot` branch: it builds the
DataFrame, sorts, pivots, checks the caps, calls DataFrame.plot and returns
the PNG with a summary of what the chart shows. It runs in a worker process,
never in the process that serves MCP, for two reasons: matplotlib is not
thread-safe, and a render stuck past its timeout cannot be stopped inside the
process that is running it. A worker past its timeout is killed and replaced.

Each worker slot is a one-process multiprocessing Pool (``spawn`` context),
so a timeout kills only the render that ran over, not the others.
"""

from __future__ import annotations

import asyncio
import base64
import io
import logging
import math
import multiprocessing
import os
import platform
import sys
import traceback
from typing import Any

from .validate import PlotError

log = logging.getLogger("plotserver.render")

PLOT_KEYS = {
    "kind", "x", "y", "by", "c", "s", "stacked", "bins", "gridsize",
    "title", "xlabel", "ylabel", "legend", "grid", "logx", "logy", "rot",
    "xlim", "ylim", "figsize", "color", "colormap", "style",
}
PIVOT_KEYS = {"index", "columns", "values", "aggfunc", "fill_value"}
KINDS = {"line", "bar", "barh", "hist", "box", "area", "pie", "scatter", "hexbin"}
AGGFUNCS = {"sum", "mean", "count", "min", "max", "median", "nunique"}


def as_list(v):
    if v is None:
        return []
    if isinstance(v, (list, tuple)):
        return list(v)
    return [v]


def flat_name(v):
    if isinstance(v, tuple):
        return " · ".join(str(p) for p in v)
    return str(v)


def apply_pivot(pd, df, pivot, ordered):
    index = pivot["index"]
    columns = pivot.get("columns")
    values = pivot["values"]
    aggfunc = pivot.get("aggfunc", "sum")
    if aggfunc not in AGGFUNCS:
        raise PlotError("Pivot aggfunc must be one of " + ", ".join(sorted(AGGFUNCS)))
    kw = {"index": index, "values": values, "aggfunc": aggfunc}
    if columns is not None:
        kw["columns"] = columns
    if pivot.get("fill_value") is not None:
        kw["fill_value"] = pivot["fill_value"]
    # With OrderBy the rows arrive in the order asked for; keep it.
    kw["sort"] = not ordered
    kw["observed"] = True
    out = df.pivot_table(**kw)
    if isinstance(out.columns, pd.MultiIndex):
        # values x columns: drop the values level when there is only one.
        if len(as_list(values)) == 1:
            out.columns = out.columns.droplevel(0)
    out.columns = [flat_name(c) for c in out.columns]
    if isinstance(out.index, pd.MultiIndex):
        out.index = pd.Index([flat_name(i) for i in out.index], name=" · ".join(str(n) for n in out.index.names))
    return out


def match_columns(df, wanted, what):
    names = {str(c).casefold(): c for c in df.columns}
    out = []
    for w in wanted:
        c = names.get(str(w).casefold())
        if c is None:
            avail = [str(c) for c in df.columns][:20]
            raise PlotError("%s %r is not a column of the pivoted table; it has: %s" % (what, w, ", ".join(avail)))
        out.append(c)
    return out


# --- formatting for the summary ---

def fmt_value(pd, v):
    if v is None:
        return None
    if isinstance(v, pd.Timestamp):
        if v.hour == 0 and v.minute == 0 and v.second == 0 and v.microsecond == 0:
            return v.strftime("%Y-%m-%d")
        return v.strftime("%Y-%m-%d %H:%M")
    try:
        f = float(v)
    except (TypeError, ValueError):
        return str(v)
    if math.isnan(f) or math.isinf(f):
        return None
    if f == int(f) and abs(f) < 1e15:
        return str(int(f))
    return "%.6g" % f


def data_range(pd, s):
    s = s.dropna()
    if len(s) == 0:
        return None
    if not (pd.api.types.is_numeric_dtype(s) or pd.api.types.is_datetime64_any_dtype(s)) or pd.api.types.is_bool_dtype(s):
        return None
    lo, hi = fmt_value(pd, s.min()), fmt_value(pd, s.max())
    if lo is None or hi is None:
        return None
    return [lo, hi]


def lim_range(pd, axes, axis):
    lo, hi = math.inf, -math.inf
    for ax in axes:
        lim = ax.dataLim
        a, b = (lim.x0, lim.x1) if axis == "x" else (lim.y0, lim.y1)
        if math.isfinite(a) and math.isfinite(b):
            lo, hi = min(lo, a, b), max(hi, a, b)
    if not math.isfinite(lo):
        return None
    return [fmt_value(pd, lo), fmt_value(pd, hi)]


# --- one request ---

def render(pd, np, matplotlib, req: dict) -> tuple[bytes, dict]:
    """Draws one chart. req: columns ([{name, kind, values}]), plot, pivot,
    order ([[column, descending]]), limits."""
    from .frame import build_frame

    plot = dict(req.get("plot") or {})
    pivot = req.get("pivot")
    limits = req["limits"]
    order = req.get("order") or []

    unknown = set(plot) - PLOT_KEYS
    if unknown:
        raise PlotError("Plot keyword(s) not allowed: " + ", ".join(sorted(unknown)))
    if pivot is not None:
        unknown = set(pivot) - PIVOT_KEYS
        if unknown:
            raise PlotError("Pivot keyword(s) not allowed: " + ", ".join(sorted(unknown)))
    kind = plot.pop("kind", "line")
    if kind not in KINDS:
        raise PlotError("kind must be one of " + ", ".join(sorted(KINDS)))
    if "colormap" in plot and plot["colormap"] not in matplotlib.colormaps:
        some = ", ".join(sorted(n for n in matplotlib.colormaps if not n.endswith("_r"))[:30])
        raise PlotError("colormap %r is not a matplotlib colormap; some that are: %s" % (plot["colormap"], some))

    label_cols = set()
    for k in ("x", "by"):
        if isinstance(plot.get(k), str):
            label_cols.add(plot[k])
    if pivot is not None:
        label_cols.update(as_list(pivot.get("index")))
        label_cols.update(as_list(pivot.get("columns")))
    df = build_frame(pd, np, req["columns"], label_cols)
    rows_in = len(df)

    if order:
        df = df.sort_values(by=[c for c, _ in order], ascending=[not d for _, d in order],
                            kind="stable", na_position="first").reset_index(drop=True)
        # Sort columns were fetched only to sort by; drop those not charted.
        charted = set(req.get("charted") or [c["name"] for c in req["columns"]])
        df = df[[c for c in df.columns if c in charted]]

    x = plot.get("x")
    y = plot.get("y")
    if pivot is not None:
        df = apply_pivot(pd, df, pivot, bool(order))
        if y is not None:
            picked = match_columns(df, as_list(y), "y")
            plot["y"] = picked if isinstance(y, list) else picked[0]
            y = plot["y"]
        elif kind == "pie":
            if len(df.columns) != 1:
                raise PlotError("a pie chart draws one series and the pivot made %d; pick one with y (one of: %s)"
                                % (len(df.columns), ", ".join(str(c) for c in df.columns[:20])))
            plot["y"] = y = df.columns[0]

    # A pie's labels are its index; x names the label column.
    if kind == "pie" and x is not None:
        df = df.set_index(x)
        plot.pop("x")
        x = None

    # The series the chart will draw, for the caps and the summary.
    if kind in ("scatter", "hexbin"):
        series = [str(y)]
    elif y is not None:
        series = [str(c) for c in as_list(y)]
    else:
        num = df.select_dtypes(include="number")
        series = [str(c) for c in num.columns if c != x and c != plot.get("by")]
        if not series:
            raise PlotError("there is no numeric column to plot; name one with y")

    # --- caps ---
    n_series = len(series)
    if n_series > limits["series"]:
        raise PlotError("the chart would have %d series, more than %d; pick fewer with y, or pivot on a column with fewer values"
                        % (n_series, limits["series"]))
    categories = 0
    if kind in ("bar", "barh"):
        # pandas draws one bar per row, repeated x values included.
        categories = len(df)
        if categories > limits["categories"]:
            raise PlotError("the chart would have %d categories on the %s axis, more than %d; narrow the rows first (filter, group_aggregate, sort_limit) or chart a column with fewer values"
                            % (categories, "y" if kind == "barh" else "x", limits["categories"]))
    elif kind == "pie":
        categories = len(df)
        if categories > limits["pie_wedges"]:
            raise PlotError("the pie would have %d wedges, more than %d; group or cut the rows first (group_aggregate, sort_limit), or use a bar chart"
                            % (categories, limits["pie_wedges"]))
    elif kind == "box":
        by = plot.get("by")
        categories = df[by].nunique() if by is not None else n_series
        if categories > limits["categories"]:
            raise PlotError("the chart would have %d boxes, more than %d; narrow the rows first or group by a column with fewer values"
                            % (categories, limits["categories"]))
    elif kind == "hist" and plot.get("by") is not None:
        groups = df[plot["by"]].nunique()
        if groups > limits["series"]:
            raise PlotError("by=%s has %d groups, and each gets its own panel; at most %d are drawn. Narrow the rows first or group by a column with fewer values"
                            % (plot["by"], groups, limits["series"]))
    points = 0
    if kind in ("line", "area", "scatter", "hexbin"):
        points = len(df) * (1 if kind in ("scatter", "hexbin") else n_series)
        if kind != "hexbin" and points > limits["points"]:
            raise PlotError("the chart would draw %d points, more than %d; aggregate the rows first (group_aggregate) or use kind=hexbin for a dense scatter"
                            % (points, limits["points"]))

    # --- keyword values the way pandas takes them ---
    # hist and box with by: pandas mishandles y beside by, so keep just those
    # columns instead.
    if plot.get("by") is not None and y is not None:
        df = df[[plot["by"]] + [c for c in as_list(y) if c != plot["by"]]]
        plot.pop("y")
    for k in ("figsize", "xlim", "ylim"):
        if k in plot:
            plot[k] = tuple(plot[k])
    plot.setdefault("figsize", (10, 6))
    if kind == "hexbin" and "c" in plot:
        plot["C"] = plot.pop("c")
    if kind == "scatter":
        c = plot.get("c")
        if isinstance(c, str) and c in df.columns and not pd.api.types.is_numeric_dtype(df[c]):
            df[c] = df[c].astype("category")
        s = plot.get("s")
        if isinstance(s, str) and s in df.columns:
            v = df[s].astype("float64")
            lo, hi = v.min(), v.max()
            scaled = 10.0 + 290.0 * (v - lo) / (hi - lo) if hi > lo else v * 0 + 50.0
            plot["s"] = scaled.fillna(10.0).to_numpy()

    with matplotlib.rc_context({"text.usetex": False, "text.parse_math": False}):
        result = df.plot(kind=kind, **plot)
        # One Axes, or several (an array, or a Series of them for box by).
        if isinstance(result, pd.Series):
            result = result.to_numpy()
        axes = list(np.ravel(result)) if isinstance(result, np.ndarray) else [result]
        axes = [a for a in axes if hasattr(a, "figure")]
        fig = axes[0].figure
        try:
            fig.tight_layout()
        except Exception:  # noqa: BLE001 - a layout warning never fails a chart
            pass
        buf = io.BytesIO()
        fig.savefig(buf, format="png", dpi=100)
        png = buf.getvalue()
        width, height = fig.get_size_inches() * 100

    # --- what the chart shows ---
    summary: dict[str, Any] = {
        "kind": kind,
        "series": series,
        "categories": int(categories),
        "points": int(points),
        "rows": int(rows_in),
        "plotted_rows": int(len(df)),
        "xlabel": axes[0].get_xlabel(),
        "ylabel": axes[0].get_ylabel(),
        "width": int(round(width)),
        "height": int(round(height)),
    }
    if kind in ("line", "area", "scatter", "hexbin"):
        xs = df[x] if x is not None else df.index.to_series()
        if pd.api.types.is_string_dtype(xs) or isinstance(xs.dtype, pd.CategoricalDtype) or xs.dtype == object:
            summary["categories"] = int(xs.nunique())
        else:
            summary["x_range"] = data_range(pd, xs)
        if kind in ("scatter", "hexbin"):
            summary["y_range"] = data_range(pd, df[y])
        else:
            summary["y_range"] = lim_range(pd, axes, "y")
    elif kind == "hist":
        summary["x_range"] = lim_range(pd, axes, "x")
        summary["y_range"] = lim_range(pd, axes, "y")
    elif kind == "barh":
        summary["x_range"] = lim_range(pd, axes, "x")
    elif kind in ("bar", "box"):
        summary["y_range"] = lim_range(pd, axes, "y")
    return png, summary


# --- the worker process ---

_mods: dict[str, Any] = {}
_import_error: str | None = None


def _init_worker_process(mplconfigdir: str, max_memory: int) -> None:
    """A worker process's initializer: stdout away from the protocol, then
    _init_worker. A worker has nothing to say on stdout, and under the stdio
    transport its inherited stdout is the MCP protocol stream, so it is
    pointed at stderr at the file-descriptor level, which also covers C
    libraries writing to fd 1."""
    try:
        sys.stdout.flush()
        os.dup2(2, 1)
        sys.stdout = sys.stderr
    except (OSError, ValueError, AttributeError):
        pass
    _init_worker(mplconfigdir, max_memory)


def _init_worker(mplconfigdir: str, max_memory: int) -> None:
    """Runs once in each worker: the imports, then the memory cap. An import
    failure is kept and reported by every task, rather than raised here,
    where the Pool would only respawn the worker forever."""
    global _import_error
    os.environ["MPLBACKEND"] = "Agg"
    if mplconfigdir:
        os.environ["MPLCONFIGDIR"] = mplconfigdir
    try:
        import numpy as np
        import pandas as pd
        import matplotlib
        matplotlib.use("Agg")
        import matplotlib.pyplot as plt
        _mods.update(np=np, pd=pd, matplotlib=matplotlib, plt=plt)
    except Exception as e:  # noqa: BLE001 - any import failure is reported the same way
        _import_error = "%s: %s" % (type(e).__name__, e)
        return
    # The cap goes on after the imports, which reserve address space of their
    # own: it bounds what a chart can add, not what pandas costs to load.
    if max_memory:
        try:
            import resource
        except ImportError:  # Windows: the caps and the timeout bound a worker
            return
        try:
            _, hard = resource.getrlimit(resource.RLIMIT_AS)
            cap = max_memory if hard == resource.RLIM_INFINITY else min(max_memory, hard)
            resource.setrlimit(resource.RLIMIT_AS, (cap, hard))
        except (ValueError, OSError) as e:
            _import_error = "setting the memory cap: %s" % e


def worker_versions() -> dict:
    if _import_error:
        return {"error": _import_error}
    return {
        "python": platform.python_version(),
        "pandas": _mods["pd"].__version__,
        "matplotlib": _mods["matplotlib"].__version__,
        "numpy": _mods["np"].__version__,
    }


def worker_render(req: dict) -> dict:
    """One chart, as {"png": bytes, "summary": {...}} or {"error": ..., "traceback": ...}."""
    if _import_error:
        return {"error": "the render worker could not start: " + _import_error}
    plt = _mods["plt"]
    try:
        png, summary = render(_mods["pd"], _mods["np"], _mods["matplotlib"], req)
        cap = req["limits"]["png_bytes"]
        if len(png) > cap:
            raise PlotError("the chart's PNG is %d bytes, more than the %d allowed; use a smaller figsize or fewer points" % (len(png), cap))
        return {"png": png, "summary": summary}
    except PlotError as e:
        return {"error": str(e)}
    except MemoryError:
        return {"error": "the chart ran out of memory; narrow the data or simplify the chart", "traceback": traceback.format_exc()}
    except Exception as e:  # noqa: BLE001 - every failure becomes a reply
        return {"error": "%s: %s" % (type(e).__name__, e), "traceback": traceback.format_exc()}
    finally:
        plt.close("all")


def worker_sleep(seconds: float) -> dict:
    """For the tests: a render that hangs."""
    import time
    time.sleep(seconds)
    return {"error": "slept"}


# --- the pool ---

class RenderTimeout(Exception):
    pass


class _Slot:
    def __init__(self, ctx, initargs):
        self.ctx, self.initargs = ctx, initargs
        self.pool = self._new()

    def _new(self):
        return self.ctx.Pool(processes=1, initializer=_init_worker_process, initargs=self.initargs)

    def run(self, fn, args, timeout):
        res = self.pool.apply_async(fn, args)
        try:
            return res.get(timeout)
        except multiprocessing.TimeoutError:
            self.restart()
            raise RenderTimeout() from None

    def restart(self):
        try:
            self.pool.terminate()
            self.pool.join()
        finally:
            self.pool = self._new()

    def close(self):
        self.pool.terminate()
        self.pool.join()


class RenderPool:
    """``workers`` render processes, each killed and replaced when a render
    runs past ``timeout`` seconds."""

    def __init__(self, workers: int, timeout: float, max_memory: int = 0, mplconfigdir: str = ""):
        self.workers, self.timeout = workers, timeout
        self.initargs = (mplconfigdir, max_memory)
        self._slots: list[_Slot] = []
        self._free: asyncio.Queue | None = None

    def start(self, startup_timeout: float = 180.0) -> dict:
        """Starts the workers and returns the versions they report. A failed
        import is an error naming the fix."""
        self.start_slots()
        try:
            info = self._slots[0].run(worker_versions, (), startup_timeout)
        except RenderTimeout:
            self.close()
            raise RuntimeError("the render worker did not start within %ds" % startup_timeout) from None
        if "error" in info:
            self.close()
            raise RuntimeError("the render worker cannot import pandas and matplotlib (%s); install them into this interpreter: pip install -r requirements.txt" % info["error"])
        return info

    def start_slots(self) -> None:
        """Starts the worker processes, without the import check."""
        ctx = multiprocessing.get_context("spawn")
        self._slots = [_Slot(ctx, self.initargs) for _ in range(self.workers)]
        self._free = None

    def _queue(self) -> asyncio.Queue:
        # Made on first use, inside the event loop that serves calls.
        if self._free is None:
            self._free = asyncio.Queue()
            for s in self._slots:
                self._free.put_nowait(s)
        return self._free

    async def call(self, fn, *args) -> dict:
        free = self._queue()
        slot = await free.get()
        try:
            return await asyncio.to_thread(slot.run, fn, args, self.timeout)
        finally:
            free.put_nowait(slot)

    async def render(self, req: dict) -> dict:
        try:
            return await self.call(worker_render, req)
        except RenderTimeout:
            return {"error": "the chart took longer than %s; narrow the data or simplify the chart" % _secs(self.timeout)}

    def close(self):
        for s in self._slots:
            try:
                s.close()
            except Exception:  # noqa: BLE001 - shutting down regardless
                pass
        self._slots = []


def _secs(t: float) -> str:
    return "%gs" % t


def png_base64(png: bytes) -> str:
    return base64.b64encode(png).decode("ascii")
