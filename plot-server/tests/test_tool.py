"""plot_call end to end in process: a fake data server, then a fake render
pool (needs httpx) or real rendering (needs pandas and matplotlib too)."""

import asyncio
import os
import unittest

from tests.helpers import (
    HAVE_HTTPX, HAVE_MPL, FakeDataServer, TempDir, class_data, data_payload, make_config, sales_data, tiny_png,
)

if HAVE_HTTPX:
    from plotserver.tool import App, plot_call


class FakePool:
    """Returns a canned chart and records the requests."""

    def __init__(self, reply=None):
        self.requests = []
        self.reply = reply

    async def render(self, req):
        self.requests.append(req)
        if self.reply is not None:
            return self.reply
        return {"png": tiny_png(), "summary": {"series": ["EnrolledCount"], "categories": 4, "y_range": ["0", "31"], "ylabel": ""}}


class InProcessPool:
    """Renders in this process, one at a time: the worker function without
    the worker process."""

    _ready = False

    def __init__(self):
        from plotserver import render
        if not InProcessPool._ready:
            render._init_worker("", 0)
            InProcessPool._ready = True
        self.render_mod = render

    async def render(self, req):
        return self.render_mod.worker_render(req)


@unittest.skipUnless(HAVE_HTTPX, "httpx is not installed")
class ToolTestBase(unittest.TestCase):
    pool_factory = FakePool

    def setUp(self):
        self.td = TempDir()
        self.srv = FakeDataServer().__enter__()
        self.cfg = make_config(self.td, prefix=self.srv.prefix)
        self.pool = self.pool_factory()
        self.app = App(cfg=self.cfg, pool=self.pool)

    def tearDown(self):
        self.srv.__exit__()
        self.td.cleanup()

    def serve(self, cap, payload):
        self.srv.routes["/data/" + cap] = payload
        return self.srv.url(cap)

    def call(self, args, user="u1"):
        return asyncio.run(plot_call(self.app, args, user))

    def ok(self, args, user="u1"):
        r = self.call(args, user)
        self.assertEqual(r.error, "", r.error)
        return r

    def err(self, args, user="u1"):
        r = self.call(args, user)
        self.assertNotEqual(r.error, "", "drew a chart, want an error")
        return r.error


class ToolTest(ToolTestBase):
    def test_reply(self):
        url = self.serve("cap1", class_data(notes=["2 more result sets were not read"]))
        r = self.ok({"DataURL": url, "Plot": {"kind": "bar", "x": "CourseName", "y": "EnrolledCount", "title": "Classes"}})
        self.assertRegex(r.url, r"^https://charts\.example\.com/charts/[0-9a-f-]{36}\.png$")
        self.assertTrue(os.path.exists(os.path.join(self.cfg.charts_dir, r.chart_id + ".png")))
        self.assertIn("Bar chart of rs13 (x CourseName; y EnrolledCount).", r.text)
        self.assertIn("Note: 2 more result sets were not read", r.text)
        self.assertIn("write this markdown image in your reply exactly: ![Classes](%s)" % r.url, r.text)
        self.assertEqual(r.structured["handle"], "rs13")
        self.assertEqual(r.structured["url"], r.url)
        # Only the named columns were fetched, and sent.
        self.assertEqual(self.srv.requests[-1]["query"], "columns=CourseName,EnrolledCount")
        self.assertEqual([c["name"] for c in self.pool.requests[-1]["columns"]], ["CourseName", "EnrolledCount"])
        self.assertEqual(self.pool.requests[-1]["columns"][1]["values"], [20, 25, 31, 12])
        self.assertEqual(self.srv.requests[-1]["headers"]["X-OpenWebUI-User-Id"], "u1")

    def test_string_encoded_arguments(self):
        url = self.serve("cap1", class_data())
        self.ok({"DataURL": url, "Plot": '{"kind": "line", "x": "StartDate", "y": "Score"}', "Pivot": "", "AllowPartial": "false"})

    def test_order_by_columns_are_fetched(self):
        url = self.serve("cap1", class_data())
        self.ok({"DataURL": url, "Plot": {"kind": "bar", "x": "CourseName", "y": "Score"}, "OrderBy": "EnrolledCount DESC"})
        self.assertEqual(self.srv.requests[-1]["query"], "columns=CourseName,Score,EnrolledCount")
        req = self.pool.requests[-1]
        self.assertEqual(req["order"], [["EnrolledCount", True]])
        self.assertEqual(req["charted"], ["CourseName", "Score"])

    def test_y_left_out_fetches_every_column(self):
        url = self.serve("cap1", class_data())
        self.ok({"DataURL": url, "Plot": {"kind": "bar", "x": "CourseName"}})
        self.assertEqual(self.srv.requests[-1]["query"], "")
        self.assertEqual([c["name"] for c in self.pool.requests[-1]["columns"]], ["CourseName", "EnrolledCount", "AvgGrade", "Score"])

    def test_unknown_column_lists_the_columns(self):
        url = self.serve("cap1", class_data())
        e = self.err({"DataURL": url, "Plot": {"kind": "bar", "x": "Teacher", "y": "Score"}})
        self.assertIn('has no column "Teacher"; its columns: CourseName, Section, EnrolledCount', e)
        self.assertEqual(self.pool.requests, [])

    def test_a_column_named_with_a_comma_is_fetched_on_the_second_try(self):
        cols = [("Last, First", "NVARCHAR", "string"), ("N", "INT", "integer")]
        url = self.serve("cap1", data_payload("qx1", cols, [["A, B", 1], ["C, D", 2]]))
        # A name holding a comma cannot go in ?columns=, so every column is fetched.
        self.ok({"DataURL": url, "Plot": {"kind": "bar", "x": "Last, First", "y": "N"}, "OrderBy": "[Last, First] DESC"})
        self.assertEqual(self.srv.requests[-1]["query"], "")
        self.assertEqual(self.pool.requests[-1]["order"], [["Last, First", True]])
        # As a list, y="N, Last" reads as two names; after the 400 lists the
        # columns, the call is read again and names the bad one plainly.
        e = self.err({"DataURL": url, "Plot": {"kind": "bar", "y": "N, Last"}})
        self.assertIn('has no column "Last"', e)

    def test_errors(self):
        url = self.serve("cap1", class_data())
        trunc = self.serve("trunc", class_data(truncated=True, trunc_note="stopped at the store's limit of 4 rows"))
        empty = self.serve("empty", data_payload("qx9", [("n", "INT", "integer")], []))
        for name, args, user, want in [
            ("no Plot", {"DataURL": url}, "u1", 'missing required parameter "Plot"'),
            ("no DataURL", {"Plot": {"kind": "bar"}}, "u1", 'missing required parameter "DataURL"'),
            ("unknown argument", {"DataURL": url, "Plot": {}, "Code": "plt.show()"}, "u1", "unrecognized parameter(s) Code"),
            ("bad string Plot", {"DataURL": url, "Plot": "kind=bar"}, "u1", "must be an object of keyword arguments"),
            ("keyword", {"DataURL": url, "Plot": {"kind": "bar", "subplots": True}}, "u1", 'Plot keyword "subplots" is not allowed'),
            ("foreign URL", {"DataURL": "https://evil.example/data/x", "Plot": {"kind": "bar"}}, "u1", "not under any data source"),
            ("no user", {"DataURL": url, "Plot": {"kind": "bar", "y": "Score"}}, None, "did not carry the X-OpenWebUI-User-Id header"),
            ("expired", {"DataURL": self.srv.url("gone"), "Plot": {"kind": "bar", "y": "Score"}}, "u1", "this data URL is unknown or expired"),
            ("truncated", {"DataURL": trunc, "Plot": {"kind": "bar", "y": "Score"}}, "u1", "rs13 is truncated (stopped at the store's limit of 4 rows)"),
            ("empty", {"DataURL": empty, "Plot": {"kind": "bar", "y": "n"}}, "u1", "has 0 rows, so there is nothing to chart"),
            ("text y", {"DataURL": url, "Plot": {"kind": "bar", "y": "CourseName"}}, "u1", "CourseName holds text, not numbers"),
        ]:
            with self.subTest(name):
                n = len(self.srv.requests)
                self.assertIn(want, self.err(args, user))
                if name in ("no Plot", "no DataURL", "unknown argument", "bad string Plot", "keyword", "foreign URL", "no user"):
                    self.assertEqual(len(self.srv.requests), n, "fetched before refusing")
        self.assertEqual(self.pool.requests, [])

    def test_allow_partial(self):
        trunc = self.serve("trunc", class_data(truncated=True, trunc_note="stopped at 4 rows"))
        r = self.ok({"DataURL": trunc, "AllowPartial": True, "Plot": {"kind": "bar", "y": "Score"}})
        self.assertIn("Note: rs13 is truncated (stopped at 4 rows), so the chart shows only the rows stored", r.text)
        self.assertIn("notes", r.structured)

    def test_worker_errors(self):
        url = self.serve("cap1", class_data())
        self.pool.reply = {"error": "ValueError: bad data", "traceback": "tb"}
        self.assertIn("the chart could not be drawn: ValueError: bad data", self.err({"DataURL": url, "Plot": {"kind": "bar", "y": "Score"}}))
        self.pool.reply = {"png": b"GIF89a....", "summary": {}}
        self.assertIn("not a PNG", self.err({"DataURL": url, "Plot": {"kind": "bar", "y": "Score"}}))
        self.pool.reply = {"png": tiny_png(2000, 600), "summary": {}}
        self.assertIn("more than 1600x1000", self.err({"DataURL": url, "Plot": {"kind": "bar", "y": "Score"}}))


@unittest.skipUnless(HAVE_HTTPX and HAVE_MPL, "needs httpx, pandas and matplotlib")
class RealRenderTest(ToolTestBase):
    """The rendering cases of plot_python_test.go, through the fake data
    server and the real render function."""

    pool_factory = InProcessPool

    def size(self, png):
        from plotserver.tool import png_size
        return png_size(png)

    def test_every_kind(self):
        classes = self.serve("classes", class_data())
        sales = self.serve("sales", sales_data(12))
        for name, args, checks in [
            ("bar, pivoted", {"DataURL": classes,
                              "Pivot": {"index": "CourseName", "columns": "Section", "values": "EnrolledCount", "aggfunc": "sum"},
                              "Plot": {"kind": "bar", "title": "Earl Hopper's classes, 2026-27", "ylabel": "Students", "rot": 45}},
             ["Bar chart of rs13 (pivoted: index CourseName, columns Section, values EnrolledCount, sum).",
              "2 series: Sec 1, Sec 2 · 3 categories · y from 0 to 31 (Students).", "Title: Earl Hopper's classes, 2026-27"]),
            ("barh", {"DataURL": classes, "Plot": {"kind": "barh", "x": "CourseName", "y": "EnrolledCount"}},
             ["Horizontal bar chart", "1 series: EnrolledCount · 4 categories · x from 0 to 31"]),
            ("line over dates, decimals as numbers", {"DataURL": sales, "Plot": {"kind": "line", "x": "Month", "y": "Amount"}},
             ["Line chart of qx4 (x Month; y Amount).", "1 series: Amount · 12 points · x from 2026-01-01 to 2026-04-01 (Month) · y from 100.25 to 111.25"]),
            ("line, pivoted by date", {"DataURL": sales, "Pivot": {"index": "Month", "columns": "Region", "values": "Units"}, "Plot": {"style": "o-"}},
             ["3 series: East, North, South", "12 points", "x from 2026-01-01 to 2026-04-01"]),
            ("hist", {"DataURL": sales, "Plot": {"kind": "hist", "y": "Price", "bins": 5}},
             ["Histogram", "1 series: Price", "12 rows", "x from 0.5 to 4.5"]),
            ("hist by", {"DataURL": sales, "Plot": {"kind": "hist", "y": "Units", "by": "Region"}}, ["Histogram", "(y Units; by Region)"]),
            ("box by", {"DataURL": sales, "Plot": {"kind": "box", "y": "Units", "by": "Region"}}, ["Box plot", "3 boxes"]),
            ("box of every numeric column", {"DataURL": sales, "Plot": {"kind": "box"}}, ["3 series: Amount, Units, Price"]),
            ("area, stacked", {"DataURL": sales, "Pivot": {"index": "Month", "columns": "Region", "values": "Units"}, "Plot": {"kind": "area", "stacked": True}},
             ["Area chart", "3 series"]),
            ("pie with labels", {"DataURL": classes, "Plot": {"kind": "pie", "x": "CourseName", "y": "EnrolledCount", "legend": False}},
             ["Pie chart", "4 wedges"]),
            ("pie, pivoted", {"DataURL": sales, "Pivot": {"index": "Region", "values": "Units", "aggfunc": "sum"}, "Plot": {"kind": "pie"}},
             ["Pie chart", "3 wedges"]),
            ("scatter, coloured by text, sized by a column", {"DataURL": sales, "Plot": {"kind": "scatter", "x": "Price", "y": "Units", "c": "Region", "s": "Amount"}},
             ["Scatter plot", "12 points", "x from 0.5 to 4.5", "y from 10 to 16"]),
            ("scatter over dates", {"DataURL": sales, "Plot": {"kind": "scatter", "x": "Month", "y": "Units", "c": "darkorange"}},
             ["x from 2026-01-01 to 2026-04-01"]),
            ("hexbin", {"DataURL": sales, "Plot": {"kind": "hexbin", "x": "Price", "y": "Units", "gridsize": 10, "c": "Amount", "colormap": "viridis"}},
             ["Hexbin plot"]),
            ("dollar signs are text", {"DataURL": classes, "Plot": {"kind": "bar", "y": "Score", "title": "Cost in $ and $x^2$ \\frac{1}{2}", "xlabel": "$$$"}},
             ["Title: Cost in $ and $x^2$ \\frac{1}{2}"]),
            ("sorted bars", {"DataURL": classes, "OrderBy": "EnrolledCount DESC", "Plot": {"kind": "bar", "x": "CourseName", "y": "EnrolledCount", "color": ["#336699"]}},
             ["sorted by EnrolledCount DESC"]),
            ("sorted by a column not charted", {"DataURL": classes, "OrderBy": "StartDate DESC", "Plot": {"kind": "bar", "x": "CourseName", "y": "EnrolledCount"}},
             ["1 series: EnrolledCount · 4 categories"]),
        ]:
            with self.subTest(name):
                r = self.ok(args)
                self.assertEqual(self.size(r.png), (1000, 600))
                for want in checks:
                    self.assertIn(want, r.text)

    def test_figsize(self):
        url = self.serve("c", class_data())
        self.assertEqual(self.size(self.ok({"DataURL": url, "Plot": {"kind": "bar", "y": "Score", "figsize": [16, 10]}}).png), (1600, 1000))
        self.assertEqual(self.size(self.ok({"DataURL": url, "Plot": {"kind": "bar", "y": "Score", "figsize": "[4, 3]"}}).png), (400, 300))

    def test_caps(self):
        many_cols = [("Name", "NVARCHAR", "string"), ("Group", "NVARCHAR", "string"), ("N", "INT", "integer"), ("V", "FLOAT", "float")]
        many = self.serve("many", data_payload("qm", many_cols, [["n%02d" % i, "g%02d" % (i % 21), i, float(i)] for i in range(61)]))
        dense_cols = [("X", "INT", "integer"), ("A", "FLOAT", "float"), ("B", "FLOAT", "float")]
        dense = self.serve("dense", data_payload("qd", dense_cols, [[i, float(i), float(-i)] for i in range(50001)]))
        self.cfg.max_response_bytes = 64 << 20
        for name, args, want in [
            ("categories", {"DataURL": many, "Plot": {"kind": "bar", "x": "Name", "y": "N"}}, "61 categories on the x axis, more than 60"),
            ("pie wedges", {"DataURL": many, "Pivot": {"index": "Group", "values": "N"}, "Plot": {"kind": "pie"}}, "21 wedges, more than 20"),
            ("series", {"DataURL": many, "Pivot": {"index": "Name", "columns": "Group", "values": "N"}, "Plot": {"kind": "line"}}, "21 series, more than 20"),
            ("points", {"DataURL": dense, "Plot": {"kind": "line", "x": "X", "y": ["A", "B"]}}, "100002 points, more than 100000"),
            ("colormap", {"DataURL": many, "Plot": {"kind": "bar", "y": "N", "colormap": "NotAColormap"}}, "is not a matplotlib colormap"),
            ("pivot y not a series", {"DataURL": many, "Pivot": {"index": "Name", "columns": "Group", "values": "N"}, "Plot": {"y": "g99"}},
             "'g99' is not a column of the pivoted table"),
        ]:
            with self.subTest(name):
                self.assertIn(want, self.err(args))
        r = self.ok({"DataURL": dense, "Plot": {"kind": "line", "x": "X", "y": "A"}})
        self.assertIn("50001 points", r.text)

    def test_css_colours(self):
        from plotserver.validate import CSS4_COLOURS, MAX_SERIES
        url = self.serve("c", class_data())
        names = sorted(CSS4_COLOURS)
        for i in range(0, len(names), MAX_SERIES):
            self.ok({"DataURL": url, "Plot": {"kind": "bar", "y": "Score", "color": names[i:i + MAX_SERIES]}})
        self.ok({"DataURL": url, "Plot": {"kind": "bar", "y": "Score", "color": ["#abc", "#A0B1C2", "C9"]}})

    def test_nulls(self):
        cols = [("Year", "INT", "integer"), ("N", "INT", "integer"), ("Flag", "BIT", "boolean")]
        url = self.serve("n", data_payload("qn", cols, [[2024, 3, True], [None, None, None], [2026, 5, False]]))
        self.assertIn("3 categories", self.ok({"DataURL": url, "Plot": {"kind": "bar", "x": "Year", "y": "N"}}).text)
        self.assertIn("2 categories", self.ok({"DataURL": url, "Pivot": {"index": "Flag", "values": "N", "aggfunc": "count"}, "Plot": {"kind": "bar"}}).text)

    def test_datetimeoffset_and_fractional_integers(self):
        cols = [("At", "DATETIMEOFFSET", "datetimeoffset"), ("N", "BIGINT", "integer")]
        url = self.serve("o", data_payload("qo", cols, [["2026-09-01T08:00:00+02:00", 1.5], ["2026-09-02T08:00:00-05:00", 2]]))
        r = self.ok({"DataURL": url, "Plot": {"kind": "line", "x": "At", "y": "N"}})
        self.assertIn("x from 2026-09-01 06:00 to 2026-09-02 13:00", r.text)
        self.assertIn("y from 1.5 to 2", r.text)


if __name__ == "__main__":
    unittest.main()
