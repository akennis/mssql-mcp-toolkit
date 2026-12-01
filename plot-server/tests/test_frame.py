import unittest

from plotserver.frame import columns_from_data, schema_of
from plotserver.validate import PlotError
from tests.helpers import HAVE_PANDAS, class_data, data_payload


class ColumnsTest(unittest.TestCase):
    def test_columns_from_data(self):
        cols = columns_from_data(class_data(), ["EnrolledCount", "CourseName"])
        self.assertEqual(cols[0], {"name": "EnrolledCount", "kind": "integer", "values": [20, 25, 31, 12]})
        self.assertEqual(cols[1]["values"], ["Algebra", "Algebra", "Biology", "Chemistry"])

    def test_unknown_kind_reads_as_text(self):
        d = data_payload("q", [("G", "GEOGRAPHY", "spatial")], [["POINT(1 2)"]])
        self.assertEqual(schema_of(d), [("G", "string")])

    def test_fractional_integers_become_float(self):
        d = data_payload("q", [("N", "BIGINT", "integer")], [[1], [2.5]])
        self.assertEqual(columns_from_data(d, ["N"])[0]["kind"], "float")

    def test_bad_payloads(self):
        with self.assertRaisesRegex(PlotError, "did not return the column"):
            columns_from_data(class_data(), ["Nope"])
        d = class_data()
        d["rows"][1] = ["short"]
        with self.assertRaisesRegex(PlotError, "does not match its columns"):
            columns_from_data(d, ["CourseName"])


@unittest.skipUnless(HAVE_PANDAS, "pandas is not installed")
class BuildFrameTest(unittest.TestCase):
    def test_types(self):
        import numpy as np
        import pandas as pd

        from plotserver.frame import build_frame
        cols = [("Year", "INT", "integer"), ("N", "INT", "integer"), ("D", "DECIMAL", "decimal"), ("At", "DATETIMEOFFSET", "datetimeoffset"),
                ("Day", "DATE", "date"), ("B", "BIT", "boolean"), ("S", "NVARCHAR", "string"), ("F", "FLOAT", "float")]
        rows = [[2024, 3, "1.50", "2026-09-01T08:00:00+02:00", "2026-09-01", True, "a", 1.5],
                [None, None, None, None, None, None, None, None]]
        d = data_payload("q", cols, rows)
        df = build_frame(pd, np, columns_from_data(d, [c[0] for c in cols]), {"Year"})
        self.assertEqual(str(df["Year"].dtype), "Int64")
        self.assertEqual(str(df["N"].dtype), "float64")
        self.assertEqual(df["D"][0], 1.5)
        self.assertEqual(str(df["At"][0]), "2026-09-01 06:00:00")
        self.assertEqual(str(df["Day"][0]), "2026-09-01 00:00:00")
        self.assertEqual(str(df["B"].dtype), "boolean")
        self.assertTrue(pd.isna(df["S"][1]))
        self.assertTrue(pd.isna(df["F"][1]))


if __name__ == "__main__":
    unittest.main()
