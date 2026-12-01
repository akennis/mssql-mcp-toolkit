"""The fetched data as columns, and as a pandas DataFrame.

The data route sends rows as arrays with a kind per column (see the plan's
GET /data/<cap>). ``columns_from_data`` turns that into one list of values per
column, in the server process; ``build_frame`` runs in a render worker and is
the only part that needs pandas.
"""

from __future__ import annotations

import math
from typing import Any

from .validate import PlotError

KNOWN_KINDS = {"integer", "float", "decimal", "date", "datetime", "datetimeoffset", "boolean", "string"}


def schema_of(data: dict) -> list[tuple[str, str]]:
    """[(name, kind)] of the data's columns. An unknown kind reads as text."""
    out = []
    for c in data.get("columns") or []:
        if not isinstance(c, dict) or not isinstance(c.get("name"), str):
            raise PlotError("the data URL returned a column without a name")
        kind = c.get("kind") if c.get("kind") in KNOWN_KINDS else "string"
        out.append((c["name"], kind))
    return out


def columns_from_data(data: dict, wanted: list[str]) -> list[dict]:
    """One {name, kind, values} per wanted column, in the order given."""
    schema = schema_of(data)
    index = {name: i for i, (name, _) in enumerate(schema)}
    rows = data.get("rows") or []
    out = []
    for name in wanted:
        i = index.get(name)
        if i is None:
            raise PlotError("the data URL did not return the column %s" % name)
        kind = schema[i][1]
        values = []
        for r in rows:
            if not isinstance(r, list) or len(r) != len(schema):
                raise PlotError("the data URL returned a row that does not match its columns")
            values.append(r[i])
        if kind == "integer" and any(isinstance(v, float) and not (math.isfinite(v) and v == int(v)) for v in values):
            # A derived column typed as an integer that holds a fraction.
            kind = "float"
        out.append({"name": name, "kind": kind, "values": values})
    return out


def _num(v: Any):
    if v is None or isinstance(v, bool):
        return None
    if isinstance(v, (int, float)):
        return v if math.isfinite(v) else None
    try:
        f = float(str(v).strip())
    except ValueError:
        return None
    return f if math.isfinite(f) else None


def build_frame(pd, np, columns: list[dict], label_cols: set[str]):
    """A DataFrame of the columns, typed by kind."""
    data = {}
    for col in columns:
        name, kind, values = col["name"], col["kind"], col["values"]
        if kind == "integer":
            vals = [_num(v) for v in values]
            if any(v is None for v in vals):
                # A label keeps its integer look (2024, not 2024.0); a value
                # becomes float so NaN can stand for NULL.
                if name in label_cols:
                    s = pd.Series(pd.array([None if v is None else int(v) for v in vals], dtype="Int64"))
                else:
                    s = pd.Series([np.nan if v is None else float(v) for v in vals], dtype="float64")
            else:
                s = pd.Series([int(v) for v in vals], dtype="int64")
        elif kind in ("float", "decimal"):
            s = pd.Series([np.nan if (x := _num(v)) is None else float(x) for v in values], dtype="float64")
        elif kind in ("date", "datetime", "datetimeoffset"):
            s = pd.to_datetime(pd.Series(values, dtype="object"), utc=True, format="ISO8601", errors="coerce")
            s = s.dt.tz_convert(None)
        elif kind == "boolean":
            s = pd.Series([v if isinstance(v, bool) else None for v in values], dtype="boolean")
        else:
            s = pd.Series([None if v is None else str(v) for v in values], dtype="string")
        data[name] = s
    return pd.DataFrame(data)
