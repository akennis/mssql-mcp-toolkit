"""Checks a plot call's keyword arguments, and describes the chart it drew.

Ported from plot.go on the `plot` branch. The keyword allowlist, ranges,
kind rules and error wording are the same; what changed is where the columns
come from. There the stored result was in memory. Here the rows sit behind a
data URL, so a call is checked twice:

1. Before the fetch, with no columns known (``columns=None``): every keyword
   name, kind rule and plain value (ranges, colours, text) is checked, and the
   column names the call refers to are collected so that only those are
   fetched. A bad keyword costs no network round trip.
2. After the fetch, against the columns that came back, with their kinds: the
   column names are resolved to their real spelling and numeric columns are
   enforced.

Nothing here imports pandas, matplotlib or mcp.
"""

from __future__ import annotations

import json
import math
import re
from dataclasses import dataclass, field
from typing import Any

# The caps a chart is held to, checked in the worker after the pivot.
MAX_CATEGORIES = 60
MAX_PIE_WEDGES = 20
MAX_SERIES = 20
MAX_POINTS = 100_000
MAX_PNG_BYTES = 2 << 20
MAX_TEXT = 200

LIMITS = {
    "categories": MAX_CATEGORIES,
    "pie_wedges": MAX_PIE_WEDGES,
    "series": MAX_SERIES,
    "points": MAX_POINTS,
    "png_bytes": MAX_PNG_BYTES,
}

KINDS = ["line", "bar", "barh", "hist", "box", "area", "pie", "scatter", "hexbin"]

KIND_NAMES = {
    "line": "Line chart", "bar": "Bar chart", "barh": "Horizontal bar chart", "hist": "Histogram",
    "box": "Box plot", "area": "Area chart", "pie": "Pie chart", "scatter": "Scatter plot", "hexbin": "Hexbin plot",
}

# Every pivot_table aggfunc allowed, and whether it needs numeric values.
AGGFUNCS = {"sum": True, "mean": True, "median": True, "min": True, "max": True, "count": False, "nunique": False}
AGGFUNC_ORDER = ["sum", "mean", "count", "min", "max", "median", "nunique"]

PIVOT_KEYS = ["index", "columns", "values", "aggfunc", "fill_value"]

# The column kinds the data route sends (see the plan's GET /data/<cap>).
NUMERIC_KINDS = {"integer", "float", "decimal"}
DATE_KINDS = {"date", "datetime", "datetimeoffset"}


class PlotError(Exception):
    """A call refused with a message for the model."""


@dataclass(frozen=True)
class Keyword:
    name: str
    kinds: tuple[str, ...] | None  # None: every kind
    schema: dict


def _s(types, desc, **extra):
    d = {"description": desc}
    if types:
        d["type"] = types
    d.update(extra)
    return d


# Leaf types also allow a string: some models write "true" or "45", and the
# checks below read those, so the published schema must not refuse them.
_STR = "string"
_BOOL = ["boolean", "string"]
_NUM = ["number", "string"]
_INT = ["integer", "string"]
_PAIR = ["array", "string"]

KEYWORDS: list[Keyword] = [
    Keyword("kind", None, _s(_STR, "The chart: line (default), bar, barh, hist, box, area, pie, scatter or hexbin.", enum=KINDS)),
    Keyword("x", ("line", "bar", "barh", "area", "pie", "scatter", "hexbin"),
            _s(_STR, "Column for the x axis (the labels of a bar chart or a pie). Not with Pivot: its index is the x axis.")),
    Keyword("y", ("line", "bar", "barh", "area", "pie", "hist", "box", "scatter", "hexbin"),
            _s(None, "Column to plot, or a list of up to 20 for line, bar, barh, area, hist and box. Omitted: every numeric column. With Pivot: picks among the pivoted columns.")),
    Keyword("by", ("hist", "box"), _s(_STR, "Column to group by: one box per value, or one histogram panel per value.")),
    Keyword("c", ("scatter", "hexbin"), _s(_STR, "scatter: a column to colour points by, or one colour. hexbin: a numeric column averaged per hexagon.")),
    Keyword("s", ("scatter",), _s(_NUM, "Point size: a number 1-500, or a numeric column (scaled to sizes 10-300).")),
    Keyword("stacked", ("bar", "barh", "area"), _s(_BOOL, "Stack the series.")),
    Keyword("bins", ("hist",), _s(_INT, "Number of bins, 1-200.")),
    Keyword("gridsize", ("hexbin",), _s(_INT, "Hexagons across the x axis, 5-200.")),
    Keyword("title", None, _s(_STR, "Chart title, up to 200 characters.")),
    Keyword("xlabel", None, _s(_STR, "x axis label, up to 200 characters.")),
    Keyword("ylabel", None, _s(_STR, "y axis label, up to 200 characters.")),
    Keyword("legend", None, _s(_BOOL, "Show the legend.")),
    Keyword("grid", None, _s(_BOOL, "Draw grid lines.")),
    Keyword("logx", None, _s(_BOOL, "Logarithmic x axis.")),
    Keyword("logy", None, _s(_BOOL, "Logarithmic y axis.")),
    Keyword("rot", None, _s(_NUM, "Rotation of the x tick labels in degrees, -90 to 90.")),
    Keyword("xlim", None, _s(_PAIR, "[min, max] of the x axis.")),
    Keyword("ylim", None, _s(_PAIR, "[min, max] of the y axis.")),
    Keyword("figsize", None, _s(_PAIR, "[width, height] in inches: width 4-16, height 3-10; default [10, 6].")),
    Keyword("color", None, _s(None, "A colour, or a list of up to 20 (one per series): a CSS colour name, #rgb, #rrggbb, or C0-C9.")),
    Keyword("colormap", None, _s(_STR, "A matplotlib colormap name (viridis, tab10, Blues, ...).")),
    Keyword("style", ("line",), _s(_STR, 'Line style: up to 4 of - . : o ^ v s x * + d D | _ ("--", "o-").')),
]
ALLOWED = [k.name for k in KEYWORDS]
BY_NAME = {k.name: k for k in KEYWORDS}

HEX_COLOUR = re.compile(r"^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6})$")
CYCLE_COLOUR = re.compile(r"^C[0-9]$")
STYLE_SPEC = re.compile(r"^[-.:o^vsx*+dD|_]{1,4}$")
CMAP_NAME = re.compile(r"^[A-Za-z][A-Za-z0-9_.]{0,39}$")

# matplotlib's CSS4_COLORS: the colour names the tool takes.
CSS4_COLOURS = frozenset("""aliceblue antiquewhite aqua aquamarine azure beige bisque black blanchedalmond
blue blueviolet brown burlywood cadetblue chartreuse chocolate coral cornflowerblue cornsilk crimson
cyan darkblue darkcyan darkgoldenrod darkgray darkgreen darkgrey darkkhaki darkmagenta darkolivegreen
darkorange darkorchid darkred darksalmon darkseagreen darkslateblue darkslategray darkslategrey
darkturquoise darkviolet deeppink deepskyblue dimgray dimgrey dodgerblue firebrick floralwhite
forestgreen fuchsia gainsboro ghostwhite gold goldenrod gray green greenyellow grey honeydew hotpink
indianred indigo ivory khaki lavender lavenderblush lawngreen lemonchiffon lightblue lightcoral
lightcyan lightgoldenrodyellow lightgray lightgreen lightgrey lightpink lightsalmon lightseagreen
lightskyblue lightslategray lightslategrey lightsteelblue lightyellow lime limegreen linen magenta
maroon mediumaquamarine mediumblue mediumorchid mediumpurple mediumseagreen mediumslateblue
mediumspringgreen mediumturquoise mediumvioletred midnightblue mintcream mistyrose moccasin
navajowhite navy oldlace olive olivedrab orange orangered orchid palegoldenrod palegreen
paleturquoise palevioletred papayawhip peachpuff peru pink plum powderblue purple rebeccapurple red
rosybrown royalblue saddlebrown salmon sandybrown seagreen seashell sienna silver skyblue slateblue
slategray slategrey snow springgreen steelblue tan teal thistle tomato turquoise violet wheat white
whitesmoke yellow yellowgreen""".split())


# --- the tool's schema ---

def plot_schema() -> dict:
    return {
        "type": ["object", "string"],
        "description": "Keyword arguments for pandas DataFrame.plot, from the keywords listed here; column names are the data's.",
        "properties": {k.name: k.schema for k in KEYWORDS},
    }


def pivot_schema() -> dict:
    return {
        "type": ["object", "string", "null"],
        "description": "Optional: keyword arguments for pandas DataFrame.pivot_table, applied before plotting, for one series per group. "
                       "The index becomes the x axis; each value of columns becomes a series.",
        "properties": {
            "index": {"description": "Column (or list of columns) whose values become the x axis. Required."},
            "columns": {"type": "string", "description": "Optional column whose values become the series."},
            "values": {"description": "Column (or list of columns) to aggregate. Required."},
            "aggfunc": {"type": "string", "enum": AGGFUNC_ORDER,
                        "description": "How to aggregate: sum (default), mean, count, min, max, median or nunique."},
            "fill_value": {"type": ["number", "string"], "description": "Value for empty cells."},
        },
    }


# --- argument decoding ---

def json_kind(v: Any) -> str:
    if isinstance(v, bool):
        return "a boolean"
    if isinstance(v, (int, float)):
        return "a number"
    if isinstance(v, list):
        return "a list"
    if isinstance(v, str):
        return "a string"
    return type(v).__name__


def _lower_keys(m: dict, what: str) -> dict:
    out = {}
    for k, v in m.items():
        lk = str(k).strip().lower()
        if lk in out:
            raise PlotError("%s gives %s twice" % (what, json.dumps(lk)))
        out[lk] = v
    return out


def decode_kwargs(v: Any, what: str) -> dict | None:
    """A Plot or Pivot argument: an object, or the same object encoded as a
    string, which some clients send for a nested argument. None: not given."""
    example = 'such as {"kind": "bar", "x": "Grade"}'
    if v is None:
        return None
    if isinstance(v, dict):
        return _lower_keys(v, what)
    if isinstance(v, str):
        s = v.strip()
        if s in ("", "null") or (s == "{}" and what == "Pivot"):
            return None
        try:
            m = json.loads(s)
        except ValueError as e:
            raise PlotError("%s must be an object of keyword arguments, %s; the string given is not one: %s" % (what, example, e)) from None
        if m is None:
            return None
        if not isinstance(m, dict):
            raise PlotError("%s must be an object of keyword arguments, %s, not %s" % (what, example, json_kind(m)))
        return _lower_keys(m, what)
    raise PlotError("%s must be an object of keyword arguments, %s, not %s" % (what, example, json_kind(v)))


def as_bool_arg(v: Any, what: str) -> bool:
    if v is None:
        return False
    return as_bool(v, what)


# --- value checks ---

def format_number(f: float) -> str:
    if f == int(f) and abs(f) < 1e15:
        return str(int(f))
    return ("%.6g" % f)


def split_list(s: str) -> list[str]:
    return [p.strip() for p in s.split(",") if p.strip()]


def as_bool(raw: Any, what: str) -> bool:
    if isinstance(raw, bool):
        return raw
    if isinstance(raw, str) and raw.strip().lower() in ("true", "false"):
        return raw.strip().lower() == "true"
    raise PlotError("%s must be true or false" % what)


def as_number(raw: Any, what: str) -> float:
    if isinstance(raw, bool):
        raise PlotError("%s must be a number" % what)
    if isinstance(raw, (int, float)):
        f = float(raw)
    elif isinstance(raw, str):
        try:
            f = float(raw.strip())
        except ValueError:
            raise PlotError("%s must be a number, got %s" % (what, json.dumps(raw))) from None
    else:
        raise PlotError("%s must be a number" % what)
    if math.isnan(f) or math.isinf(f):
        raise PlotError("%s must be a finite number" % what)
    return f


def as_range(raw: Any, what: str, lo: float, hi: float) -> float:
    f = as_number(raw, what)
    if f < lo or f > hi:
        raise PlotError("%s must be between %s and %s, got %s" % (what, format_number(lo), format_number(hi), format_number(f)))
    return f


def as_int_range(raw: Any, what: str, lo: int, hi: int) -> int:
    f = as_range(raw, what, lo, hi)
    if f != math.trunc(f):
        raise PlotError("%s must be a whole number, got %s" % (what, format_number(f)))
    return int(f)


def as_pair(raw: Any, what: str) -> list[float]:
    items: list = []
    if isinstance(raw, list):
        items = raw
    elif isinstance(raw, str):
        items = split_list(raw.strip().strip("[]()"))
    if len(items) != 2:
        raise PlotError("%s must be a list of two numbers, [a, b]" % what)
    return [as_number(it, what) for it in items]


def as_text(raw: Any, what: str) -> str:
    if isinstance(raw, str):
        s = raw
    elif isinstance(raw, (int, float)) and not isinstance(raw, bool):
        s = format_number(float(raw))
    else:
        raise PlotError("%s must be a string" % what)
    if len(s) > MAX_TEXT:
        raise PlotError("%s may be at most %d characters, got %d" % (what, MAX_TEXT, len(s)))
    return s


def parse_colour(raw: Any) -> str | None:
    if isinstance(raw, str):
        s = raw.strip()
        if HEX_COLOUR.match(s) or CYCLE_COLOUR.match(s):
            return s
        if s.lower() in CSS4_COLOURS:
            return s.lower()
    return None


def colour(raw: Any, what: str) -> str:
    c = parse_colour(raw)
    if c is None:
        raise PlotError("%s must be a colour: a CSS colour name (steelblue, darkorange), #rgb, #rrggbb, or C0-C9; got %s" % (what, raw))
    return c


# --- OrderBy ---

def _split_outside_quotes(src: str) -> list[str]:
    """src split on commas that are not inside [brackets] or "quotes"."""
    parts, cur, close = [], [], ""
    for ch in src:
        if close:
            close = "" if ch == close else close
        elif ch in "[\"":
            close = "]" if ch == "[" else '"'
        elif ch == ",":
            parts.append("".join(cur))
            cur = []
            continue
        cur.append(ch)
    parts.append("".join(cur))
    return parts


_ORDER_DIR = re.compile(r"^(?P<name>.*?)\s+(?P<dir>ASC|DESC)$", re.IGNORECASE)


def parse_order_by(src: str) -> list[tuple[str, bool]]:
    """'Col [ASC|DESC], ...' as (name, descending) pairs, names as written.
    A name may be [bracketed] or "quoted"."""
    out = []
    for part in _split_outside_quotes(src):
        item = part.strip()
        if not item:
            raise PlotError("OrderBy: an empty item in %s; write Column [DESC], comma-separated" % json.dumps(src))
        desc = False
        m = _ORDER_DIR.match(item)
        if m:
            item, desc = m.group("name").strip(), m.group("dir").upper() == "DESC"
        if len(item) >= 2 and ((item[0] == "[" and item[-1] == "]") or (item[0] == '"' and item[-1] == '"')):
            item = item[1:-1].strip()
        if not item:
            raise PlotError("OrderBy: cannot read %s; write Column [DESC], comma-separated" % json.dumps(part.strip()))
        out.append((item, desc))
    return out


# --- validation ---

@dataclass
class Call:
    """A validated call: the keywords as the worker takes them."""
    kind: str = "line"
    plot: dict = field(default_factory=dict)
    pivot: dict | None = None
    order: list = field(default_factory=list)  # (column, descending)
    order_src: str = ""
    # cols is every column the call references, in first-use order. all_numeric
    # is set when y was left out and pandas would plot every numeric column,
    # so every column must be fetched.
    cols: list = field(default_factory=list)
    all_numeric: bool = False

    def wanted_columns(self) -> list[str] | None:
        """The columns to fetch, or None for every visible column."""
        if self.all_numeric:
            return None
        out = list(self.cols)
        for name, _ in self.order:
            if name not in out:
                out.append(name)
        if any("," in n for n in out):
            # The data route splits ?columns= on commas, so a name holding
            # one cannot be asked for: fetch every column instead.
            return None
        return out


class _Columns:
    """The data's columns: name -> kind, with case-insensitive lookup. With
    known=False (before the fetch) any name is taken as a column of unknown
    kind."""

    def __init__(self, columns: list[tuple[str, str]] | None, handle: str):
        self.known = columns is not None
        self.handle = handle or "the data"
        self.names = [c[0] for c in columns or []]
        self.kinds = {c[0]: c[1] for c in columns or []}
        self.fold = {}
        for n in self.names:
            self.fold.setdefault(n.casefold(), n)

    def lookup(self, name: str) -> str | None:
        if not self.known:
            return name.strip()
        return self.fold.get(name.strip().casefold())

    def kind(self, col: str) -> str | None:
        return self.kinds.get(col) if self.known else None

    def listing(self) -> str:
        return ", ".join(self.names)


class _Validator:
    def __init__(self, cols: _Columns):
        self.c = cols
        self.cols: list[str] = []

    def use(self, col: str):
        if col not in self.cols:
            self.cols.append(col)

    def column(self, raw: Any, what: str) -> str:
        if not isinstance(raw, str) or not raw.strip():
            if self.c.known:
                raise PlotError("%s must be a column name of %s (%s)" % (what, self.c.handle, self.c.listing()))
            raise PlotError("%s must be a column name" % what)
        col = self.c.lookup(raw)
        if col is None:
            raise PlotError("%s: %s has no column %s; its columns: %s" % (what, self.c.handle, json.dumps(raw), self.c.listing()))
        self.use(col)
        return col

    def numeric_column(self, raw: Any, what: str) -> str:
        col = self.column(raw, what)
        k = self.c.kind(col)
        if k is not None and k not in NUMERIC_KINDS:
            raise PlotError(
                "%s: %s holds %s, not numbers; %s needs a numeric column. To chart how many rows each value has, "
                "count them first with group_aggregate (By=%s Aggregates=\"count() AS n\") and chart n"
                % (what, col, self.type_word(col), what, col))
        return col

    def type_word(self, col: str) -> str:
        k = self.c.kind(col)
        if k in DATE_KINDS:
            return "dates"
        if k == "boolean":
            return "true/false values"
        return "text"

    def is_column(self, s: str) -> bool:
        return self.c.known and self.c.lookup(s) is not None

    def list_of(self, raw: Any) -> list:
        """One item or a list of them. A string that is not itself a column
        but holds commas is read as a list, the way a model writes "A, B"."""
        if isinstance(raw, list):
            return raw
        if isinstance(raw, str) and "," in raw and not self.is_column(raw):
            return split_list(raw)
        return [raw]


def validate_plot(plot_arg: dict, pivot_arg: dict | None, order_by: str | None,
                  columns: list[tuple[str, str]] | None = None, handle: str = "") -> Call:
    """Checks Plot, Pivot and OrderBy. columns is the data's [(name, kind)],
    or None before the fetch, when names are only collected."""
    cols = _Columns(columns, handle)
    v = _Validator(cols)
    call = Call(order_src=(order_by or "").strip())

    raw_kind = plot_arg.get("kind")
    if raw_kind is not None:
        k = raw_kind.strip().lower() if isinstance(raw_kind, str) else ""
        if k not in KINDS:
            raise PlotError("Plot kind must be one of %s; got %s" % (", ".join(KINDS), raw_kind))
        call.kind = k
    kind = call.kind
    call.plot["kind"] = kind
    pivoted = pivot_arg is not None

    if kind in ("scatter", "hexbin") and pivoted:
        raise PlotError("a %s plot draws one point per row from an x and a y column, which a pivot does not leave; leave out Pivot" % kind)

    pivot_values: list[str] = []
    pivot_has_columns = False
    if pivoted:
        pv = _validate_pivot(v, pivot_arg)
        call.pivot = pv
        pivot_values = pv["values"] if isinstance(pv["values"], list) else [pv["values"]]
        pivot_has_columns = "columns" in pv

    rank = {name: i for i, name in enumerate(ALLOWED)}
    keys = sorted(plot_arg, key=lambda k: (rank.get(k, -1), k))
    for k in keys:
        kw = BY_NAME.get(k)
        if kw is None:
            why = " (one chart per call; for one series per group use Pivot)" if k in ("subplots", "layout", "sharex", "sharey") else ""
            raise PlotError("Plot keyword %s is not allowed%s; the allowed keywords are: %s" % (json.dumps(k), why, ", ".join(ALLOWED)))
        if kw.kinds is not None and kind not in kw.kinds:
            raise PlotError("Plot keyword %s does not apply to kind %s; it is for %s" % (json.dumps(k), kind, ", ".join(kw.kinds)))

    def what(k):
        return "Plot " + k

    for k in keys:
        raw = plot_arg[k]
        if k == "kind" or raw is None:
            continue
        if k == "x":
            if pivoted:
                raise PlotError("Plot x cannot be used with Pivot: the pivot's index (%s) is the x axis. Leave x out, or leave out Pivot"
                                % _list_text(call.pivot["index"]))
            if kind in ("scatter", "hexbin"):
                val = v.column(raw, what(k))
                ck = cols.kind(val)
                if ck is not None and ck not in NUMERIC_KINDS and ck not in DATE_KINDS:
                    raise PlotError("Plot x: a %s plot needs numbers or dates on the x axis, and %s holds %s" % (kind, val, v.type_word(val)))
            else:
                val = v.column(raw, what(k))
        elif k == "y":
            val = _validate_y(v, raw, kind, pivoted, pivot_values, pivot_has_columns)
        elif k == "by":
            if pivoted:
                raise PlotError("Plot by cannot be used with Pivot: it names a column of %s, and after the pivot the columns are the pivoted series" % cols.handle)
            val = v.column(raw, what(k))
        elif k == "c":
            if kind == "hexbin":
                val = v.numeric_column(raw, what(k))
            elif isinstance(raw, str) and (v.is_column(raw) or (not cols.known and parse_colour(raw) is None)):
                # Before the fetch a string that is not a colour is taken as a
                # column; after it, a real column wins over a colour name.
                val = v.column(raw, what(k))
            else:
                c = parse_colour(raw)
                if c is None:
                    raise PlotError("Plot c must be a column of %s or a colour; Plot c must be a colour: a CSS colour name (steelblue, darkorange), #rgb, #rrggbb, or C0-C9; got %s" % (cols.handle, raw))
                val = c
        elif k == "s":
            if isinstance(raw, str) and (v.is_column(raw) or (not cols.known and not _looks_numeric(raw))):
                val = v.numeric_column(raw, what(k))
            else:
                val = as_range(raw, what(k), 1, 500)
        elif k in ("stacked", "legend", "grid", "logx", "logy"):
            val = as_bool(raw, what(k))
        elif k == "bins":
            val = as_int_range(raw, what(k), 1, 200)
        elif k == "gridsize":
            val = as_int_range(raw, what(k), 5, 200)
        elif k in ("title", "xlabel", "ylabel"):
            val = as_text(raw, what(k))
        elif k == "rot":
            val = as_range(raw, what(k), -90, 90)
        elif k in ("xlim", "ylim"):
            p = as_pair(raw, what(k))
            if p[0] == p[1]:
                raise PlotError("%s must be two different numbers, [min, max]" % what(k))
            val = p
        elif k == "figsize":
            p = as_pair(raw, what(k))
            if p[0] < 4 or p[0] > 16:
                raise PlotError("Plot figsize width must be 4-16 inches, got %s" % format_number(p[0]))
            if p[1] < 3 or p[1] > 10:
                raise PlotError("Plot figsize height must be 3-10 inches, got %s" % format_number(p[1]))
            val = p
        elif k == "color":
            if isinstance(raw, list):
                if not raw or len(raw) > MAX_SERIES:
                    raise PlotError("Plot color takes one colour or a list of 1-%d" % MAX_SERIES)
                val = [colour(it, what(k)) for it in raw]
            else:
                val = colour(raw, what(k))
        elif k == "colormap":
            s = raw.strip() if isinstance(raw, str) else ""
            if not CMAP_NAME.match(s):
                raise PlotError("Plot colormap must be a matplotlib colormap name, such as viridis, plasma, tab10 or Blues")
            val = s
        elif k == "style":
            if not isinstance(raw, str) or not STYLE_SPEC.match(raw):
                raise PlotError('Plot style must be up to 4 of the characters - . : o ^ v s x * + d D | _ (for example "--" or "o-"), got %s' % raw)
            val = raw
        else:  # pragma: no cover - every allowed keyword is handled above
            raise PlotError("Plot keyword %s is not handled" % k)
        call.plot[k] = val

    has_x, has_y = "x" in call.plot, "y" in call.plot
    if kind in ("scatter", "hexbin") and not (has_x and has_y):
        raise PlotError("a %s plot needs both x and y columns" % kind)
    if kind == "pie" and not has_y and not pivoted:
        raise PlotError("a pie chart needs y, the numeric column that sizes the wedges, and usually x, the column that labels them")
    if not has_y and not pivoted and kind not in ("scatter", "hexbin", "pie"):
        # pandas plots every numeric column when y is left out.
        if not cols.known:
            call.all_numeric = True
        else:
            x, by = call.plot.get("x"), call.plot.get("by")
            n = 0
            for c in cols.names:
                if c in (x, by) or cols.kind(c) not in NUMERIC_KINDS:
                    continue
                v.use(c)
                n += 1
            if n == 0:
                raise PlotError("%s has no numeric column to plot; name the column with y (its columns: %s)" % (cols.handle, cols.listing()))

    if call.order_src:
        order = []
        for name, desc in parse_order_by(call.order_src):
            col = cols.lookup(name)
            if col is None:
                raise PlotError("OrderBy: %s has no column %s; its columns: %s" % (cols.handle, json.dumps(name), cols.listing()))
            order.append((col, desc))
        call.order = order
    call.cols = v.cols
    return call


def _looks_numeric(s: str) -> bool:
    try:
        float(s.strip())
        return True
    except ValueError:
        return False


def _validate_y(v: _Validator, raw: Any, kind: str, pivoted: bool, pivot_values: list[str], pivot_has_columns: bool):
    items = v.list_of(raw)
    single = kind in ("pie", "scatter", "hexbin")
    if single and len(items) != 1:
        raise PlotError("Plot y for a %s takes one column, not a list" % kind)
    if not items or len(items) > MAX_SERIES:
        raise PlotError("Plot y takes one column or a list of 1-%d" % MAX_SERIES)
    out = []
    for it in items:
        if not isinstance(it, str) or not it.strip():
            raise PlotError("Plot y must name columns, got %s" % it)
        if pivoted and pivot_has_columns:
            # The series are the values of the pivot's columns column, which
            # only the worker sees; it matches them.
            out.append(it.strip())
        elif pivoted:
            found = next((pv for pv in pivot_values if pv.casefold() == it.strip().casefold()), "")
            if not found:
                raise PlotError("Plot y: after the pivot the columns are %s; %s is not one of them" % (", ".join(pivot_values), json.dumps(it)))
            out.append(found)
        else:
            out.append(v.numeric_column(it, "Plot y"))
    if isinstance(raw, list) or len(out) > 1:
        return out
    return out[0]


def _validate_pivot(v: _Validator, pivot: dict) -> dict:
    for k in sorted(pivot):
        if k not in PIVOT_KEYS:
            raise PlotError("Pivot keyword %s is not allowed; the allowed keywords are: %s" % (json.dumps(k), ", ".join(PIVOT_KEYS)))
    out: dict = {}
    agg = "sum"
    raw = pivot.get("aggfunc")
    if raw is not None:
        s = raw.strip().lower() if isinstance(raw, str) else ""
        if s not in AGGFUNCS:
            raise PlotError("Pivot aggfunc must be one of sum, mean, count, min, max, median, nunique; got %s" % raw)
        agg = s
    out["aggfunc"] = agg

    used: dict[str, str] = {}

    def claim(col, role):
        if col in used:
            raise PlotError("Pivot names %s as both %s and %s; each column plays one part" % (col, used[col], role))
        used[col] = role

    needs = {"index": "the column whose values become the x axis", "values": "the numeric column to aggregate"}

    def cols(key, most, numeric):
        raw = pivot.get(key)
        if raw is None:
            raise PlotError("Pivot needs %s: %s" % (key, needs[key]))
        items = v.list_of(raw)
        if not items or len(items) > most:
            raise PlotError("Pivot %s takes one column or a list of 1-%d" % (key, most))
        names = []
        for it in items:
            if numeric:
                try:
                    col = v.numeric_column(it, "Pivot " + key)
                except PlotError as e:
                    raise PlotError("%s (or use aggfunc count or nunique, which count values of any kind)" % e) from None
            else:
                col = v.column(it, "Pivot " + key)
            claim(col, key)
            names.append(col)
        if isinstance(raw, list) or len(names) > 1:
            return names
        return names[0]

    out["index"] = cols("index", 3, False)
    raw = pivot.get("columns")
    if raw is not None:
        if isinstance(raw, list):
            raise PlotError("Pivot columns takes one column")
        col = v.column(raw, "Pivot columns")
        claim(col, "columns")
        out["columns"] = col
    out["values"] = cols("values", MAX_SERIES, AGGFUNCS[agg])
    raw = pivot.get("fill_value")
    if raw is not None:
        out["fill_value"] = as_number(raw, "Pivot fill_value")
    return out


# --- the reply ---

def _list_text(v: Any) -> str:
    if isinstance(v, (list, tuple)):
        return ", ".join(str(x) for x in v)
    return str(v)


def clip(s: str, n: int) -> str:
    return s if len(s) <= n else s[: n - 1] + "…"


def plot_title(call: Call) -> str:
    """The chart's title for its markdown image: the title it was drawn with,
    or its kind. Brackets and line breaks, which would end the alt text early,
    are dropped."""
    title = call.plot.get("title") or ""
    if not str(title).strip():
        title = KIND_NAMES.get(call.kind, "Chart")
    return " ".join(str(title).replace("[", " ").replace("]", " ").split())


def link_text(title: str, url: str) -> str:
    return "Chart: %s\nTo show it to the user, write this markdown image in your reply exactly: ![%s](%s)" % (url, title, url)


def summary_text(handle: str, call: Call, summary: dict, notes: list[str]) -> str:
    """The chart in words, so a model that cannot see the image can still
    describe it accurately."""
    name = KIND_NAMES.get(call.kind, "Chart")
    lines = "%s of %s" % (name, handle or "the data")
    how = []
    if call.pivot is not None:
        p = call.pivot
        desc = "pivoted: index " + _list_text(p["index"])
        if "columns" in p:
            desc += ", columns " + _list_text(p["columns"])
        desc += ", values " + _list_text(p["values"]) + ", " + str(p["aggfunc"])
        how.append(desc)
    for k in ("x", "y", "by"):
        if call.pivot is not None and k == "y":
            continue
        if k in call.plot:
            how.append(k + " " + _list_text(call.plot[k]))
    if call.order_src:
        how.append("sorted by " + call.order_src)
    if how:
        lines += " (%s)" % "; ".join(how)
    out = [lines + ".\n"]

    parts = []
    series = summary.get("series") or []
    if series:
        parts.append("%d series: %s" % (len(series), ", ".join(clip(str(s), 60) for s in series)))
    if summary.get("categories"):
        word = {"pie": "wedges", "box": "boxes"}.get(call.kind, "categories")
        parts.append("%d %s" % (summary["categories"], word))
    if summary.get("points"):
        parts.append("%d points" % summary["points"])
    if call.kind in ("hist", "box"):
        parts.append("%d rows" % summary.get("rows", 0))

    def axis(n, rng, label):
        if not rng or len(rng) != 2:
            return
        s = "%s from %s to %s" % (n, rng[0], rng[1])
        if label:
            s += " (" + clip(label, 60) + ")"
        parts.append(s)

    axis("x", summary.get("x_range"), summary.get("xlabel"))
    axis("y", summary.get("y_range"), summary.get("ylabel"))
    if parts:
        out.append(" · ".join(parts) + ".\n")
    if call.plot.get("title"):
        out.append("Title: %s\n" % call.plot["title"])
    for n in notes:
        out.append("Note: %s\n" % n)
    return "".join(out)
