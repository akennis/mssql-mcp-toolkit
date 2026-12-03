package main

import (
	"context"
	"database/sql/driver"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Stub data for date periods, pivot, decode and the as-of join: absences
// around a leap-year February and a fiscal-year boundary, and a position
// history in which employee E1 moves from the clerical unit to the
// custodial one on 2024-03-01, mid-year.
func init() {
	d := func(y, m, day int) driver.Value { return time.Date(y, time.Month(m), day, 0, 0, 0, 0, time.UTC) }
	dec := func(s string) driver.Value { return []byte(s) }
	stubScenarios["AbsenceRows"] = []stubSet{{
		cols:  []string{"EmpNo", "AbsenceDate", "Days"},
		types: []string{"NVARCHAR", "DATE", "DECIMAL"},
		data: [][]driver.Value{
			{"E1", d(2024, 1, 31), dec("1.0")},
			{"E1", d(2024, 2, 28), dec("1.0")},
			{"E1", d(2024, 2, 29), dec("0.5")}, // leap day
			{"E1", d(2024, 3, 1), dec("1.0")},  // first day in the new unit
			{"E2", d(2024, 2, 29), dec("1.0")},
			{"E2", d(2024, 6, 30), dec("1.0")}, // last day of FY2024
			{"E2", d(2024, 7, 1), dec("1.0")},  // first day of FY2025
			{"E3", d(2024, 3, 5), dec("1.0")},  // no position on file
		},
	}}
	stubScenarios["PositionHistory"] = []stubSet{{
		cols:  []string{"EmpNo", "Position", "BargUnit", "ValidFrom", "ValidTo"},
		types: []string{"NVARCHAR", "NVARCHAR", "NVARCHAR", "DATE", "DATE"},
		data: [][]driver.Value{
			{"E1", "Typist", "CLER", d(2023, 7, 1), d(2024, 2, 29)},
			{"E1", "Cleaner", "CUST", d(2024, 3, 1), d(2024, 6, 30)},
			{"E1", "Cleaner", "CUST", d(2024, 7, 1), nil}, // open: current
			{"E2", "Cleaner", "CUST", d(2023, 7, 1), d(2024, 6, 30)},
			{"E2", "Cleaner", "CUST", d(2024, 7, 1), d(2025, 6, 30)},
		},
	}}
	// Two positions in effect for E1 on the same day.
	stubScenarios["OverlappingPositions"] = []stubSet{{
		cols:  []string{"EmpNo", "BargUnit", "ValidFrom", "ValidTo"},
		types: []string{"NVARCHAR", "NVARCHAR", "DATE", "DATE"},
		data: [][]driver.Value{
			{"E1", "CLER", d(2023, 7, 1), d(2024, 6, 30)},
			{"E1", "CUST", d(2024, 2, 1), d(2024, 6, 30)},
		},
	}}
	stubScenarios["BargUnitRows"] = []stubSet{{
		cols:  []string{"BargUnit", "BargainingUnit"},
		types: []string{"NVARCHAR", "NVARCHAR"},
		data: [][]driver.Value{
			{"CLER", "Clerical"},
			{"CUST", "Custodial"},
		},
	}}
}

const chainToolsYAML = `
fiscalYearStartMonth: 7
tools:
- name: absences
  description: Absences.
  query: SELECT AbsenceRows
  outputFormat: csv
- name: positions
  description: Position history.
  query: SELECT PositionHistory
  outputFormat: csv
  columns: [EmpNo, Position, ValidFrom, ValidTo]
  effectiveDates: [ValidFrom, ValidTo]
- name: overlapping
  description: Positions that overlap.
  query: SELECT OverlappingPositions
  outputFormat: csv
  effectiveDates: [ValidFrom, ValidTo]
lookups:
  barg_unit:
    description: Bargaining unit code to its name.
    query: SELECT BargUnitRows
    key: [BargUnit]
`

// chainClient serves chainToolsYAML.
func chainClient(t *testing.T, tweak func(*config)) *mcp.ClientSession {
	t.Helper()
	dir := writeTree(t, map[string]string{"tools.yaml": chainToolsYAML})
	file, err := parseQueryToolsFile(filepath.Join(dir, "tools.yaml"), builtinToolNames("sales"))
	if err != nil {
		t.Fatalf("parseQueryToolsFile: %v", err)
	}
	if file.FiscalYearStart != 7 {
		t.Fatalf("fiscalYearStartMonth: got %d, want 7", file.FiscalYearStart)
	}
	cfg := &config{
		toolPrefix: "sales", connString: "stub",
		queryTimeout: 5 * time.Second, maxOpenConns: 1, maxRows: 200, maxBytes: 256 << 10, maxCellBytes: 4096,
		queryTools: file.Specs, lookups: file.Lookups, lookupTTL: time.Hour, fiscalYearStart: file.FiscalYearStart,
		resultStore: true, storeMaxRows: defaultStoreMaxRows, storeMaxBytes: defaultStoreMaxBytes,
		storeUserBytes: defaultStoreUserBytes, storeTTL: time.Hour,
	}
	if tweak != nil {
		tweak(cfg)
	}
	db := openStub(t)
	server := newServer(cfg, db, newConnPool(cfg, db))
	serverT, clientT := mcp.NewInMemoryTransports()
	ss, err := server.Connect(context.Background(), serverT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).Connect(context.Background(), clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func TestGroupByMonthHandlesLeapYearFebruary(t *testing.T) {
	cs := chainClient(t, nil)
	h := handleOf(t, callQueryTool(t, cs, "absences", nil))
	text := mustCall(t, cs, "sales_group_aggregate", map[string]any{"Handle": h, "By": "month(AbsenceDate)", "Aggregates": "sum(Days) AS Days, count() AS n"})
	// 2024-02-28 and the leap day 2024-02-29 are both February; 2024-03-01
	// is March. Months come out in date order.
	wantIn(t, text, "Month,Days,n\n2024-01,1,1\n2024-02,2.5,3\n2024-03,2,2\n2024-06,1,1\n2024-07,1,1")
}

func TestGroupByEveryPeriod(t *testing.T) {
	cs := chainClient(t, nil)
	h := handleOf(t, callQueryTool(t, cs, "absences", nil))
	cases := []struct{ by, want string }{
		{"quarter(AbsenceDate)", "Quarter,n\n2024-Q1,6\n2024-Q2,1\n2024-Q3,1"},
		{"year(AbsenceDate)", "Year,n\n2024,8"},
		// The week of the leap day starts Monday 2024-02-26; 2024-03-01 (a
		// Friday) is in the same week, 2024-03-05 in the next.
		{"week(AbsenceDate)", "Week,n\n2024-01-29,1\n2024-02-26,4\n2024-03-04,1\n2024-06-24,1\n2024-07-01,1"},
		// July to June: 2024-06-30 ends FY2024, 2024-07-01 starts FY2025.
		{"fiscal_year(AbsenceDate)", "FiscalYear,n\n2024,7\n2025,1"},
		{"EmpNo, month(AbsenceDate) AS M", "EmpNo,M,n\nE1,2024-01,1\nE1,2024-02,2\nE1,2024-03,1\nE2,2024-02,1"},
	}
	for _, c := range cases {
		text := mustCall(t, cs, "sales_group_aggregate", map[string]any{"Handle": h, "By": c.by, "Aggregates": "count() AS n"})
		wantIn(t, text, c.want)
	}
	mustFail(t, cs, "sales_group_aggregate", map[string]any{"Handle": h, "By": "month(Days)", "Aggregates": "count()"}, "needs a date column")
	mustFail(t, cs, "sales_group_aggregate", map[string]any{"Handle": h, "By": "decade(AbsenceDate)", "Aggregates": "count()"}, "unknown function", "month, quarter, year, week, fiscal_year")
}

func TestFiscalYearFollowsTheConfiguredStartMonth(t *testing.T) {
	cs := chainClient(t, func(c *config) { c.fiscalYearStart = 1 })
	h := handleOf(t, callQueryTool(t, cs, "absences", nil))
	text := mustCall(t, cs, "sales_group_aggregate", map[string]any{"Handle": h, "By": "fiscal_year(AbsenceDate)", "Aggregates": "count() AS n"})
	wantIn(t, text, "FiscalYear,n\n2024,8")
}

func TestFiscalYearStartMonthValidation(t *testing.T) {
	for _, v := range []string{"0", "13", "July"} {
		dir := writeTree(t, map[string]string{"tools.yaml": "fiscalYearStartMonth: " + v + "\n" + strings.SplitN(chainToolsYAML, "\n", 3)[2]})
		if _, err := parseQueryToolsFile(filepath.Join(dir, "tools.yaml"), builtinToolNames("sales")); err == nil || !strings.Contains(err.Error(), "fiscalYearStartMonth") {
			t.Errorf("fiscalYearStartMonth: %s: want an error, got %v", v, err)
		}
	}
	dir := writeTree(t, map[string]string{
		"tools.yaml":     "include: [sub]\n",
		"sub/tools.yaml": "fiscalYearStartMonth: 7\ntools:\n- name: x\n  description: x\n  query: SELECT AbsenceRows\n  outputFormat: csv\n",
	})
	if _, err := parseQueryToolsFile(filepath.Join(dir, "tools.yaml"), builtinToolNames("sales")); err == nil || !strings.Contains(err.Error(), "belongs in the root file") {
		t.Errorf("fiscalYearStartMonth in an included file: want an error, got %v", err)
	}
}

func TestProjectAddDerivesPeriods(t *testing.T) {
	cs := chainClient(t, nil)
	h := handleOf(t, callQueryTool(t, cs, "absences", nil))
	text := mustCall(t, cs, "sales_project", map[string]any{"Handle": h, "Columns": "EmpNo, AbsenceDate", "Add": "month(AbsenceDate) AS M, fiscal_year(AbsenceDate) AS FY"})
	wantIn(t, text, "EmpNo,AbsenceDate,M,FY\n", "E1,2024-02-29,2024-02,2024\n", "E2,2024-07-01,2024-07,2025\n")
}

func TestPivotLongToWide(t *testing.T) {
	cs := chainClient(t, nil)
	h := handleOf(t, callQueryTool(t, cs, "absences", nil))
	// Straight from the rows, with the month worked out by the pivot.
	text := mustCall(t, cs, "sales_pivot", map[string]any{"Handle": h, "Rows": "EmpNo", "Columns": "month(AbsenceDate)", "Value": "Days", "TotalColumn": true, "TotalRow": true})
	wantIn(t, text,
		"EmpNo,2024-01,2024-02,2024-03,2024-06,2024-07,Total\n",
		"E1,1,1.5,1,0,0,3.5\n",
		"E2,0,1,0,1,1,3\n",
		"E3,0,0,1,0,0,1\n",
		"Total,1,2.5,2,1,1,7.5",
		"the last row is the total of each column",
	)

	// From a grouped result, as the long-to-wide step of a chain.
	g := handleOf(t, callQueryTool(t, cs, "sales_group_aggregate", map[string]any{"Handle": h, "By": "EmpNo, month(AbsenceDate)", "Aggregates": "sum(Days) AS Days"}))
	text = mustCall(t, cs, "sales_pivot", map[string]any{"Handle": g, "Rows": "EmpNo", "Columns": "Month", "Value": "Days"})
	wantIn(t, text, "EmpNo,2024-01,2024-02,2024-03,2024-06,2024-07\nE1,1,1.5,1,0,0\n")

	// count needs no Value; Fill=blank leaves empty cells empty. Numbers as
	// columns sort as numbers.
	text = mustCall(t, cs, "sales_pivot", map[string]any{"Handle": h, "Rows": "EmpNo", "Columns": "fiscal_year(AbsenceDate)", "Agg": "count", "Fill": "blank"})
	wantIn(t, text, "EmpNo,2024,2025\nE1,4,\nE2,2,1\nE3,1,\n")

	mustFail(t, cs, "sales_pivot", map[string]any{"Handle": h, "Rows": "EmpNo", "Columns": "EmpNo, AbsenceDate", "Value": "Days"}, "Columns takes one column")
	mustFail(t, cs, "sales_pivot", map[string]any{"Handle": h, "Rows": "EmpNo", "Columns": "AbsenceDate"}, "Value is required")
	mustFail(t, cs, "sales_pivot", map[string]any{"Handle": h, "Rows": "EmpNo", "Columns": "AbsenceDate", "Value": "Days", "Agg": "median"}, "Agg must be")
}

func TestPivotColumnLimit(t *testing.T) {
	r := &storedResult{Columns: []string{"k"}}
	for i := 0; i < maxPivotColumns+1; i++ {
		r.Rows = append(r.Rows, map[string]any{"k": string(rune('a'+i%26)) + strings.Repeat("x", i/26)})
	}
	vals := make([]map[string]any, len(r.Rows))
	for i, row := range r.Rows {
		vals[i] = map[string]any{"c": row["k"]}
	}
	if h := pivotHeaders(vals, "k", []string{"k"}, true); len(h) != len(vals) {
		t.Fatalf("pivotHeaders: %d names for %d values", len(h), len(vals))
	}
	// A value that clashes with a Rows column or Total is prefixed.
	h := pivotHeaders([]map[string]any{{"c": "Unit"}, {"c": "Total"}, {"c": nil}}, "Month", []string{"Unit"}, true)
	if strings.Join(h, ",") != "Month_Unit,Month_Total,(blank)" {
		t.Errorf("pivotHeaders clash: %v", h)
	}
}

func TestDecodeAddsTheNameBesideACodeColumn(t *testing.T) {
	cs := chainClient(t, nil)
	p := handleOf(t, callQueryTool(t, cs, "positions", nil))
	// BargUnit is a hidden key of positions; decode by its name alone
	// finds the lookup and adds the readable BargainingUnit.
	text := mustCall(t, cs, "sales_decode", map[string]any{"Handle": p, "Column": "BargUnit"})
	wantIn(t, text, "decoded BargUnit with lookup barg_unit: 5 of 5 rows matched; added BargainingUnit", "E1,Typist,2023-07-01,2024-02-29,Clerical\n")
}

func TestAsOfJoinFollowsAMidYearUnitChange(t *testing.T) {
	cs := chainClient(t, nil)
	a := handleOf(t, callQueryTool(t, cs, "absences", nil))
	p := handleOf(t, callQueryTool(t, cs, "positions", nil))

	j := callQueryTool(t, cs, "sales_join", map[string]any{"Left": a, "Right": p, "On": "EmpNo", "AsOfLeft": "AbsenceDate", "Type": "left"})
	text := contentText(j)
	if j.IsError {
		t.Fatalf("as-of join: %s", text)
	}
	wantIn(t, text,
		"8 rows", // one row per absence: nothing doubled
		"as of each row's AbsenceDate: matched to the "+p+" row whose ValidFrom..ValidTo holds that date",
		"1 of 8 left row(s) have no right row in effect on their date, and are kept with the right columns blank",
	)
	if strings.Contains(text, "WARNING") {
		t.Errorf("no absence matches two positions:\n%s", text)
	}
	jh := handleOf(t, j)
	d := handleOf(t, callQueryTool(t, cs, "sales_decode", map[string]any{"Handle": jh, "Column": "BargUnit", "Preview": 0}))
	text = mustCall(t, cs, "sales_group_aggregate", map[string]any{"Handle": d, "By": "BargainingUnit, month(AbsenceDate)", "Aggregates": "sum(Days) AS Days"})
	// E1's February days (the leap day included) are clerical; March 1 on
	// is custodial. E2 crosses the fiscal year in one unit; E3 has none.
	wantIn(t, text, "BargainingUnit,Month,Days\n,2024-03,1\nClerical,2024-01,1\nClerical,2024-02,1.5\nCustodial,2024-02,1\nCustodial,2024-03,1\nCustodial,2024-06,1\nCustodial,2024-07,1")

	// Without AsOfLeft every absence meets every position row of its
	// employee: the history multiplies the rows.
	text = mustCall(t, cs, "sales_join", map[string]any{"Left": a, "Right": p, "On": "EmpNo", "Type": "left"})
	wantIn(t, text, "19 rows")

	// The effective dates survive a filter, and AsOfRight names them for a
	// result that does not carry them.
	f := handleOf(t, callQueryTool(t, cs, "sales_filter", map[string]any{"Handle": p, "Where": "EmpNo = 'E1'"}))
	text = mustCall(t, cs, "sales_join", map[string]any{"Left": a, "Right": f, "On": "EmpNo", "AsOfLeft": "AbsenceDate"})
	wantIn(t, text, "4 rows")
	pr := handleOf(t, callQueryTool(t, cs, "sales_project", map[string]any{"Handle": p, "Columns": "EmpNo, BargUnit, ValidFrom AS StartsOn, ValidTo AS EndsOn"}))
	mustFail(t, cs, "sales_join", map[string]any{"Left": a, "Right": pr, "On": "EmpNo", "AsOfLeft": "AbsenceDate"}, "pass AsOfRight")
	text = mustCall(t, cs, "sales_join", map[string]any{"Left": a, "Right": pr, "On": "EmpNo", "AsOfLeft": "AbsenceDate", "AsOfRight": "StartsOn, EndsOn"})
	wantIn(t, text, "7 rows")

	mustFail(t, cs, "sales_join", map[string]any{"Left": a, "Right": p, "On": "EmpNo", "AsOfLeft": "Days"}, "not a date column")
	mustFail(t, cs, "sales_join", map[string]any{"Left": a, "Right": p, "On": "EmpNo", "AsOfRight": "ValidFrom, ValidTo"}, "AsOfRight needs AsOfLeft")
}

func TestAsOfJoinWarnsWhenTwoRowsAreInEffect(t *testing.T) {
	cs := chainClient(t, nil)
	a := handleOf(t, callQueryTool(t, cs, "absences", nil))
	o := handleOf(t, callQueryTool(t, cs, "overlapping", nil))
	text := mustCall(t, cs, "sales_join", map[string]any{"Left": a, "Right": o, "On": "EmpNo", "AsOfLeft": "AbsenceDate"})
	// E1's February 28 and 29 and March 1 fall in both rows; January 31
	// only in the first.
	wantIn(t, text, "7 rows", "WARNING: 3 left row(s) matched more than one right row in effect on the same date (6 joined rows)")
}

func TestDescribeShowsEffectiveDates(t *testing.T) {
	cs := chainClient(t, nil)
	text := mustCall(t, cs, "sales_describe_tool", map[string]any{"tool": "positions"})
	wantIn(t, text, "Effective dates: each row was in effect from ValidFrom to ValidTo", "AsOfLeft")
	if p := pivotSpec(); !strings.Contains(p.desc, "month(Col)") {
		t.Errorf("pivot description names no periods")
	}
}
