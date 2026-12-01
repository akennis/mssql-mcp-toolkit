"""Keyword validation, ported from plot_test.go on the `plot` branch. Needs
only the standard library."""

import unittest

from plotserver.validate import (
    CSS4_COLOURS, PlotError, decode_kwargs, link_text, parse_order_by, plot_title, summary_text, validate_plot,
)
from tests.helpers import class_schema


def check(plot, pivot=None, order="", columns="class"):
    cols = class_schema() if columns == "class" else columns
    return validate_plot(plot, pivot, order, cols, "rs13")


class AcceptsTest(unittest.TestCase):
    CASES = [
        ("bar, names case-insensitive",
         {"kind": "bar", "x": "coursename", "y": "enrolledcount", "title": "Classes", "rot": 45.0}, None,
         {"kind": "bar", "x": "CourseName", "y": "EnrolledCount", "title": "Classes", "rot": 45.0}, ["CourseName", "EnrolledCount"]),
        ("line is the default kind", {"x": "StartDate", "y": "Score"}, None,
         {"kind": "line", "x": "StartDate", "y": "Score"}, ["StartDate", "Score"]),
        ("y list", {"kind": "line", "x": "StartDate", "y": ["Score", "AvgGrade"]}, None,
         {"kind": "line", "x": "StartDate", "y": ["Score", "AvgGrade"]}, ["StartDate", "Score", "AvgGrade"]),
        ("y as a comma list", {"kind": "bar", "y": "Score, AvgGrade"}, None,
         {"kind": "bar", "y": ["Score", "AvgGrade"]}, ["Score", "AvgGrade"]),
        ("box by, every numeric column", {"kind": "box", "by": "Section"}, None,
         {"kind": "box", "by": "Section"}, ["Section", "EnrolledCount", "AvgGrade", "Score"]),
        ("pivot, string boolean", {"kind": "bar", "stacked": "true"},
         {"index": "CourseName", "columns": "Section", "values": "EnrolledCount"},
         {"kind": "bar", "stacked": True}, ["CourseName", "Section", "EnrolledCount"]),
        ("pivot y names a series", {"kind": "line", "y": "Sec 1"},
         {"index": "StartDate", "columns": "Section", "values": "Score", "aggfunc": "MEAN"},
         {"kind": "line", "y": "Sec 1"}, ["StartDate", "Section", "Score"]),
        ("pie, pivoted count of text", {"kind": "pie"}, {"index": "CourseName", "values": "Section", "aggfunc": "count"},
         {"kind": "pie"}, ["CourseName", "Section"]),
        ("scatter, c column, s number", {"kind": "scatter", "x": "Score", "y": "AvgGrade", "c": "Section", "s": "40"}, None,
         {"kind": "scatter", "x": "Score", "y": "AvgGrade", "c": "Section", "s": 40.0}, ["Score", "AvgGrade", "Section"]),
        ("scatter, c colour, s column", {"kind": "scatter", "x": "Score", "y": "AvgGrade", "c": "SteelBlue", "s": "EnrolledCount"}, None,
         {"kind": "scatter", "x": "Score", "y": "AvgGrade", "c": "steelblue", "s": "EnrolledCount"}, ["Score", "AvgGrade", "EnrolledCount"]),
        ("hist with every plain keyword",
         {"kind": "hist", "y": "Score", "bins": 20.0, "legend": False, "grid": True, "logy": True,
          "xlim": [0.0, 10.0], "ylim": "[0, 5]", "figsize": [12.0, 4.0], "color": ["#abc", "C3", "red"], "colormap": "viridis"}, None,
         {"kind": "hist", "y": "Score", "bins": 20, "legend": False, "grid": True, "logy": True,
          "xlim": [0, 10], "ylim": [0, 5], "figsize": [12, 4], "color": ["#abc", "C3", "red"], "colormap": "viridis"}, ["Score"]),
        ("style", {"kind": "line", "y": "Score", "style": "o--"}, None, {"kind": "line", "y": "Score", "style": "o--"}, ["Score"]),
    ]

    def test_accepts(self):
        for name, plot, pivot, want_plot, want_cols in self.CASES:
            with self.subTest(name):
                call = check(plot, pivot)
                self.assertEqual(call.plot, want_plot)
                self.assertEqual(call.cols, want_cols)

    def test_pivot_normalized(self):
        call = check({"kind": "bar"}, {"index": ["coursename", "section"], "values": "avggrade", "fill_value": "0"})
        self.assertEqual(call.pivot, {"index": ["CourseName", "Section"], "values": "AvgGrade", "aggfunc": "sum", "fill_value": 0.0})

    def test_order_by(self):
        call = check({"kind": "bar", "x": "CourseName", "y": "Score"}, order="score desc, [CourseName]")
        self.assertEqual(call.order, [("Score", True), ("CourseName", False)])
        self.assertEqual(call.order_src, "score desc, [CourseName]")


class RefusesTest(unittest.TestCase):
    CASES = [
        ("unknown keyword", {"kind": "bar", "fontsize": 12.0}, None, "", 'Plot keyword "fontsize" is not allowed; the allowed keywords are: kind, x, y'),
        ("subplots", {"subplots": True}, None, "", '"subplots" is not allowed (one chart per call; for one series per group use Pivot)'),
        ("unknown kind", {"kind": "donut"}, None, "", "Plot kind must be one of line, bar"),
        ("keyword for another kind", {"kind": "bar", "bins": 10.0}, None, "", 'Plot keyword "bins" does not apply to kind bar; it is for hist'),
        ("unknown column", {"kind": "bar", "x": "Teacher"}, None, "", 'has no column "Teacher"; its columns: CourseName, Section'),
        ("text y", {"kind": "bar", "y": "CourseName"}, None, "", "CourseName holds text, not numbers"),
        ("date y", {"kind": "line", "y": "StartDate"}, None, "", "StartDate holds dates, not numbers"),
        ("x with a pivot", {"kind": "bar", "x": "CourseName"}, {"index": "CourseName", "values": "Score"}, "", "Plot x cannot be used with Pivot"),
        ("by with a pivot", {"kind": "box", "by": "Section"}, {"index": "CourseName", "values": "Score"}, "", "Plot by cannot be used with Pivot"),
        ("scatter with a pivot", {"kind": "scatter"}, {"index": "CourseName", "values": "Score"}, "", "leave out Pivot"),
        ("scatter needs x and y", {"kind": "scatter", "x": "Score"}, None, "", "needs both x and y"),
        ("scatter text x", {"kind": "scatter", "x": "Section", "y": "Score"}, None, "", "needs numbers or dates on the x axis"),
        ("pie needs y", {"kind": "pie", "x": "CourseName"}, None, "", "a pie chart needs y"),
        ("pie y list", {"kind": "pie", "y": ["Score", "AvgGrade"]}, None, "", "takes one column, not a list"),
        ("too many y", {"kind": "line", "y": ["Score"] * 21}, None, "", "a list of 1-20"),
        ("bins range", {"kind": "hist", "bins": 500.0}, None, "", "Plot bins must be between 1 and 200, got 500"),
        ("bins fraction", {"kind": "hist", "bins": 2.5}, None, "", "whole number"),
        ("gridsize range", {"kind": "hexbin", "x": "Score", "y": "AvgGrade", "gridsize": 2.0}, None, "", "between 5 and 200"),
        ("rot range", {"rot": 120.0}, None, "", "between -90 and 90"),
        ("figsize width", {"figsize": [30.0, 6.0]}, None, "", "width must be 4-16"),
        ("figsize height", {"figsize": [10.0, 1.0]}, None, "", "height must be 3-10"),
        ("figsize shape", {"figsize": [10.0]}, None, "", "a list of two numbers"),
        ("xlim equal", {"xlim": [1.0, 1.0]}, None, "", "two different numbers"),
        ("title too long", {"title": "x" * 201}, None, "", "at most 200 characters"),
        ("bad boolean", {"legend": "maybe"}, None, "", "Plot legend must be true or false"),
        ("bad colour", {"color": "blurple"}, None, "", "Plot color must be a colour"),
        ("bad colour in list", {"color": ["red", "url(x)"]}, None, "", "Plot color must be a colour"),
        ("bad c", {"kind": "scatter", "x": "Score", "y": "AvgGrade", "c": "Teacher"}, None, "", "Plot c must be a column of"),
        ("s range", {"kind": "scatter", "x": "Score", "y": "AvgGrade", "s": 900.0}, None, "", "between 1 and 500"),
        ("s text column", {"kind": "scatter", "x": "Score", "y": "AvgGrade", "s": "Section"}, None, "", "not numbers"),
        ("style", {"kind": "line", "style": "rm -rf"}, None, "", "Plot style must be"),
        ("colormap path", {"colormap": "../../etc/passwd"}, None, "", "Plot colormap must be"),
        ("pivot unknown keyword", {}, {"index": "CourseName", "values": "Score", "margins": True}, "", 'Pivot keyword "margins" is not allowed'),
        ("pivot needs index", {}, {"values": "Score"}, "", "Pivot needs index"),
        ("pivot needs values", {}, {"index": "CourseName"}, "", "Pivot needs values"),
        ("pivot sums text", {}, {"index": "CourseName", "values": "Section"}, "", "or use aggfunc count or nunique"),
        ("pivot aggfunc", {}, {"index": "CourseName", "values": "Score", "aggfunc": "lambda x: x"}, "", "Pivot aggfunc must be one of"),
        ("pivot column twice", {}, {"index": "Score", "values": "Score"}, "", "as both index and values"),
        ("pivot y not a value", {"y": "Section"}, {"index": "CourseName", "values": "Score"}, "", "after the pivot the columns are Score"),
        ("orderby unknown column", {"kind": "bar", "y": "Score"}, None, "Nope DESC", 'OrderBy: rs13 has no column "Nope"'),
        ("orderby empty item", {"kind": "bar", "y": "Score"}, None, "Score,,", "an empty item"),
    ]

    def test_refuses(self):
        for name, plot, pivot, order, want in self.CASES:
            with self.subTest(name):
                with self.assertRaises(PlotError) as cm:
                    check(plot, pivot, order)
                self.assertIn(want, str(cm.exception))

    def test_y_defaults_to_every_numeric_column(self):
        call = check({"kind": "bar", "x": "CourseName"})
        self.assertEqual(call.cols, ["CourseName", "EnrolledCount", "AvgGrade", "Score"])

    def test_no_numeric_column(self):
        with self.assertRaisesRegex(PlotError, "no numeric column to plot"):
            check({"kind": "bar", "x": "Name"}, columns=[("Name", "string")])


class BeforeFetchTest(unittest.TestCase):
    """With no columns known, names are collected for the fetch."""

    def wanted(self, plot, pivot=None, order=""):
        return validate_plot(plot, pivot, order).wanted_columns()

    def test_collects_names(self):
        self.assertEqual(self.wanted({"kind": "bar", "x": "CourseName", "y": "EnrolledCount"}), ["CourseName", "EnrolledCount"])
        self.assertEqual(self.wanted({"kind": "bar", "y": "Score"}, order="CourseName DESC"), ["Score", "CourseName"])
        self.assertEqual(self.wanted({"kind": "bar"}, {"index": "CourseName", "columns": "Section", "values": "EnrolledCount"}),
                         ["CourseName", "Section", "EnrolledCount"])

    def test_y_left_out_fetches_everything(self):
        self.assertIsNone(self.wanted({"kind": "bar", "x": "CourseName"}))

    def test_colour_or_column(self):
        self.assertEqual(self.wanted({"kind": "scatter", "x": "A", "y": "B", "c": "steelblue", "s": 30}), ["A", "B"])
        self.assertEqual(self.wanted({"kind": "scatter", "x": "A", "y": "B", "c": "Region", "s": "Size"}), ["A", "B", "Region", "Size"])

    def test_plain_values_checked_before_the_fetch(self):
        for plot, want in [({"kind": "bar", "bins": 3}, "does not apply to kind bar"),
                           ({"rot": 500}, "between -90 and 90"),
                           ({"kind": "line", "x": ""}, "Plot x must be a column name")]:
            with self.subTest(want), self.assertRaisesRegex(PlotError, want):
                validate_plot(plot, None, "")


class DecodeKwargsTest(unittest.TestCase):
    def test_decode(self):
        self.assertEqual(decode_kwargs('{"Kind": "bar", "x": "Grade"}', "Plot"), {"kind": "bar", "x": "Grade"})
        self.assertEqual(decode_kwargs({"KIND": "pie"}, "Plot"), {"kind": "pie"})
        self.assertIsNone(decode_kwargs("", "Pivot"))
        self.assertIsNone(decode_kwargs("{}", "Pivot"))
        self.assertIsNone(decode_kwargs(None, "Plot"))
        with self.assertRaisesRegex(PlotError, "must be an object of keyword arguments"):
            decode_kwargs('{"kind": ', "Plot")
        with self.assertRaisesRegex(PlotError, "must be an object of keyword arguments"):
            decode_kwargs("kind=bar", "Plot")
        with self.assertRaisesRegex(PlotError, "not a list"):
            decode_kwargs(["kind"], "Plot")
        with self.assertRaisesRegex(PlotError, "twice"):
            decode_kwargs({"kind": "bar", "Kind": "pie"}, "Plot")


class ReplyTextTest(unittest.TestCase):
    def test_summary_text(self):
        call = check({"kind": "bar", "title": "Earl Hopper's classes, 2026-27", "ylabel": "Students"},
                     {"index": "CourseName", "columns": "Section", "values": "EnrolledCount", "aggfunc": "sum"})
        summary = {"series": ["Sec 1", "Sec 2", "Sec 3"], "categories": 6, "y_range": ["0", "31"], "ylabel": "Students"}
        want = ("Bar chart of rs13 (pivoted: index CourseName, columns Section, values EnrolledCount, sum).\n"
                "3 series: Sec 1, Sec 2, Sec 3 · 6 categories · y from 0 to 31 (Students).\n"
                "Title: Earl Hopper's classes, 2026-27\n")
        self.assertEqual(summary_text("rs13", call, summary, []), want)

    def test_title_and_link(self):
        call = check({"kind": "bar", "y": "Score", "title": "A [bracketed]\ntitle"})
        self.assertEqual(plot_title(call), "A bracketed title")
        self.assertEqual(plot_title(check({"kind": "barh", "y": "Score"})), "Horizontal bar chart")
        self.assertEqual(link_text("T", "https://x/a.png"),
                         "Chart: https://x/a.png\nTo show it to the user, write this markdown image in your reply exactly: ![T](https://x/a.png)")


class MiscTest(unittest.TestCase):
    def test_css4_count(self):
        self.assertEqual(len(CSS4_COLOURS), 148)

    def test_parse_order_by(self):
        self.assertEqual(parse_order_by('A, B desc, [C D] ASC, "E"'), [("A", False), ("B", True), ("C D", False), ("E", False)])
        self.assertEqual(parse_order_by('[Last, First] DESC, "x, y"'), [("Last, First", True), ("x, y", False)])


if __name__ == "__main__":
    unittest.main()
