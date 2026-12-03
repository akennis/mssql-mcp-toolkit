package main

import (
	"database/sql/driver"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Stub data for group_aggregate's avg_if, median, percentile, weighted_avg
// and ratio_of_sums. Per fiscal year:
//
//	2025: Salary 10, 11, 12, NULL (odd count, a NULL); FTE has a NULL
//	2026: Salary 100, 200, NULL (even count, a NULL)
//	2027: one row, Salary 300, FTE NULL (nothing to weight or divide by)
//	2028: Salary 0 with FTE 0, and a row of NULLs (avg_if matches nothing,
//	      the weights and the denominator sum to 0)
//
// The group medians are 11, 150, 300 and 0, whose median is 80.5; the median
// of all the salaries (0, 10, 11, 12, 100, 200, 300) is 12.
func init() {
	dec := func(s string) driver.Value { return []byte(s) }
	stubScenarios["AggSalaryRows"] = []stubSet{{
		cols:  []string{"FiscalYear", "EmpNo", "Salary", "FTE"},
		types: []string{"INT", "NVARCHAR", "DECIMAL", "DECIMAL"},
		data: [][]driver.Value{
			{int64(2025), "E1", dec("10"), dec("1.0")},
			{int64(2025), "E2", dec("11"), dec("0.5")},
			{int64(2025), "E3", dec("12"), nil},
			{int64(2025), "E4", nil, dec("1.0")},
			{int64(2026), "E5", dec("100"), dec("1.0")},
			{int64(2026), "E6", dec("200"), dec("1.0")},
			{int64(2026), "E7", nil, dec("1.0")},
			{int64(2027), "E8", dec("300"), nil},
			{int64(2028), "E9", dec("0"), dec("0")},
			{int64(2028), "E10", nil, nil},
		},
	}}
}

const aggToolsYAML = handleTools + `
- name: salaries
  description: Salaries.
  query: SELECT AggSalaryRows
  outputFormat: csv
`

// aggTable is a group_aggregate reply's rows, keyed by the first column's
// value ("Total" for the total row, whose FiscalYear is blank), each a map of
// column to cell.
func aggTable(t *testing.T, text string) map[string]map[string]string {
	t.Helper()
	lines := strings.Split(text, "\n")
	start := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "FiscalYear,") {
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatalf("no FiscalYear header in:\n%s", text)
	}
	header := strings.Split(lines[start], ",")
	out := map[string]map[string]string{}
	for _, l := range lines[start+1:] {
		if strings.TrimSpace(l) == "" {
			break
		}
		f := strings.Split(l, ",")
		if len(f) != len(header) {
			break
		}
		row := map[string]string{}
		for i, h := range header {
			row[h] = f[i]
		}
		key := f[0]
		if key == "" {
			key = "Total" // a numeric By column leaves the total row's label blank
		}
		out[key] = row
	}
	return out
}

// wantCell checks one cell: "" for NULL, otherwise a number within 1e-9.
func wantCell(t *testing.T, rows map[string]map[string]string, key, col, want string) {
	t.Helper()
	row, ok := rows[key]
	if !ok {
		t.Errorf("no row %s (rows: %v)", key, rows)
		return
	}
	got, ok := row[col]
	if !ok {
		t.Errorf("row %s has no column %s: %v", key, col, row)
		return
	}
	if want == "" || got == "" {
		if got != want {
			t.Errorf("%s %s = %q, want %q", key, col, got, want)
		}
		return
	}
	g, err1 := strconv.ParseFloat(got, 64)
	w, err2 := strconv.ParseFloat(want, 64)
	if err1 != nil || err2 != nil || math.Abs(g-w) > 1e-9 {
		t.Errorf("%s %s = %q, want %q", key, col, got, want)
	}
}

func salariesHandle(t *testing.T) (*testSession, string) {
	t.Helper()
	cs, _ := handleClient(t, aggToolsYAML, nil)
	return &testSession{t: t, cs: cs}, handleOf(t, callQueryTool(t, cs, "salaries", nil))
}

func TestAvgIfMatchesSumIfOverCountIf(t *testing.T) {
	s, h := salariesHandle(t)
	rows := aggTable(t, s.call("sales_group_aggregate", map[string]any{
		"Handle": h, "By": "FiscalYear", "Total": true,
		"Aggregates": "avg_if(Salary, Salary > 0) AS a, sum_if(Salary, Salary > 0) AS s, count_if(Salary > 0) AS n",
	}))
	for key, row := range rows {
		n, _ := strconv.ParseFloat(row["n"], 64)
		if n == 0 {
			wantCell(t, rows, key, "a", "") // NULL, not 0, when nothing matches
			continue
		}
		sum, _ := strconv.ParseFloat(row["s"], 64)
		wantCell(t, rows, key, "a", strconv.FormatFloat(sum/n, 'f', -1, 64))
	}
	wantCell(t, rows, "2025", "a", "11")
	wantCell(t, rows, "2028", "a", "")
	wantCell(t, rows, "Total", "a", "105.5") // 633 / 6, not the average of the group averages
	if len(rows) != 5 {
		t.Errorf("want 4 years and a total, got %v", rows)
	}
}

func TestMedianAndPercentile(t *testing.T) {
	s, h := salariesHandle(t)
	rows := aggTable(t, s.call("sales_group_aggregate", map[string]any{
		"Handle": h, "By": "FiscalYear", "Total": true,
		"Aggregates": "median(Salary) AS m, percentile(Salary, 90) AS p90, percentile(Salary, 0) AS p0",
	}))
	wantCell(t, rows, "2025", "m", "11")  // odd count, NULL skipped
	wantCell(t, rows, "2026", "m", "150") // even count: mean of 100 and 200, NULL skipped
	wantCell(t, rows, "2027", "m", "300") // one row
	wantCell(t, rows, "2028", "m", "0")
	wantCell(t, rows, "2026", "p90", "190")
	wantCell(t, rows, "2025", "p0", "10")
	// The total is the median of all the salaries (12), not of the group
	// medians 0, 11, 150, 300 (80.5).
	wantCell(t, rows, "Total", "m", "12")

	// calc's median and percentile over the same rows agree.
	calc := s.call("sales_calc", map[string]any{"Expression": "@" + h + ".median(Salary); @" + h + ".percentile(Salary, 90)"})
	p90 := percentileOf([]float64{0, 10, 11, 12, 100, 200, 300}, 90)
	wantIn(t, calc, "= 12\n", "= "+formatNumber(p90)+"\n")
	wantCell(t, rows, "Total", "p90", strconv.FormatFloat(p90, 'f', -1, 64))

	// A group whose values are all NULL has a NULL median.
	nulls := aggTable(t, s.call("sales_group_aggregate", map[string]any{
		"Handle": h, "By": "FiscalYear", "Aggregates": "median(FTE) AS m", "Having": "FiscalYear = 2027",
	}))
	wantCell(t, nulls, "2027", "m", "")
}

func TestWeightedAvgAndRatioOfSums(t *testing.T) {
	s, h := salariesHandle(t)
	rows := aggTable(t, s.call("sales_group_aggregate", map[string]any{
		"Handle": h, "By": "FiscalYear", "Total": true,
		"Aggregates": "weighted_avg(Salary, FTE) AS w, ratio_of_sums(Salary, FTE) AS r",
	}))
	// 2025: only E1 (10, 1.0) and E2 (11, 0.5) have both values.
	wantCell(t, rows, "2025", "w", strconv.FormatFloat((10*1.0+11*0.5)/1.5, 'f', -1, 64))
	wantCell(t, rows, "2025", "r", "14") // 21 / 1.5
	wantCell(t, rows, "2026", "w", "150")
	wantCell(t, rows, "2026", "r", "150")
	wantCell(t, rows, "2027", "w", "") // no row has both values
	wantCell(t, rows, "2027", "r", "")
	wantCell(t, rows, "2028", "w", "") // weights sum to 0
	wantCell(t, rows, "2028", "r", "") // denominator sums to 0
	// Totals over every row with both values: E1, E2, E5, E6, E9.
	wantCell(t, rows, "Total", "w", strconv.FormatFloat(315.5/3.5, 'f', -1, 64))
	wantCell(t, rows, "Total", "r", strconv.FormatFloat(321/3.5, 'f', -1, 64))
}

// Total=true with Having: the total is over the rows of the groups kept.
func TestNewAggregatesTotalAfterHaving(t *testing.T) {
	s, h := salariesHandle(t)
	rows := aggTable(t, s.call("sales_group_aggregate", map[string]any{
		"Handle": h, "By": "FiscalYear", "Total": true, "Having": "m >= 150",
		"Aggregates": "median(Salary) AS m, avg_if(Salary, Salary > 0) AS a, ratio_of_sums(Salary, FTE) AS r",
	}))
	if len(rows) != 3 || rows["2026"] == nil || rows["2027"] == nil {
		t.Fatalf("want 2026, 2027 and a total, got %v", rows)
	}
	wantCell(t, rows, "Total", "m", "200") // median of 100, 200, 300; the group medians' is 225
	wantCell(t, rows, "Total", "a", "200") // 600 / 3; the group averages' is 225
	wantCell(t, rows, "Total", "r", "150") // only 2026 has FTEs: 300 / 2
}

func TestNewAggregatesInHaving(t *testing.T) {
	s, h := salariesHandle(t)
	for _, c := range []struct{ aggs, having, want string }{
		{"avg_if(Salary, Salary > 0) AS a", "a > 100", "2026,2027"},
		{"median(Salary) AS m", "m >= 150", "2026,2027"},
		{"percentile(Salary, 90) AS p", "p > 250", "2027"},
		{"weighted_avg(Salary, FTE) AS w", "w > 100", "2026"},
		{"ratio_of_sums(Salary, FTE) AS r", "r IS NULL", "2027,2028"},
		{"median(Salary)", "median_Salary < 50", "2025,2028"}, // the default name
	} {
		rows := aggTable(t, s.call("sales_group_aggregate", map[string]any{
			"Handle": h, "By": "FiscalYear", "Aggregates": c.aggs, "Having": c.having,
		}))
		var got []string
		for _, y := range []string{"2025", "2026", "2027", "2028"} {
			if rows[y] != nil {
				got = append(got, y)
			}
		}
		if strings.Join(got, ",") != c.want {
			t.Errorf("%s Having %s: got %v, want %s", c.aggs, c.having, got, c.want)
		}
	}
}

// The new aggregates beside the old ones leave the old ones' values alone,
// bound parameters included (avg_if's and count_if's conditions each take
// one).
func TestExistingAggregatesUnchangedBesideNewOnes(t *testing.T) {
	s, h := salariesHandle(t)
	old := "count() AS n, count(Salary) AS ns, count_distinct(EmpNo) AS e, sum(Salary) AS s, avg(Salary) AS a, min(Salary) AS lo, max(Salary) AS hi, count_if(Salary > 50) AS big, sum_if(Salary, FTE >= 1) AS full, percent_of_total(Salary) AS pct"
	alone := aggTable(t, s.call("sales_group_aggregate", map[string]any{"Handle": h, "By": "FiscalYear", "Total": true, "Aggregates": old}))
	mixed := aggTable(t, s.call("sales_group_aggregate", map[string]any{"Handle": h, "By": "FiscalYear", "Total": true,
		"Aggregates": "avg_if(Salary, Salary > 10) AS x1, " + old + ", median(Salary) AS x2, weighted_avg(Salary, FTE) AS x3, ratio_of_sums(Salary, FTE) AS x4, percentile(Salary, 25) AS x5"}))
	for key, row := range alone {
		for col, v := range row {
			if mixed[key][col] != v {
				t.Errorf("%s %s: alone %q, beside the new aggregates %q", key, col, v, mixed[key][col])
			}
		}
	}
	wantCell(t, alone, "2025", "s", "33")
	wantCell(t, alone, "2026", "full", "300")
	wantCell(t, alone, "Total", "pct", "100")
}

func TestAggregateErrorsNameTheAggregate(t *testing.T) {
	s, h := salariesHandle(t)
	for _, c := range []struct {
		aggs string
		want []string
		not  string
	}{
		// The motivating case: an incomplete aggregate.
		{"count() AS n, avg_if(Salary", []string{`aggregate 2, "avg_if(Salary"`, `expected ","`, "avg_if is written avg_if(Col, condition)", "ratio_of_sums(NumCol, DenCol)"}, ""},
		{"count(), median", []string{`aggregate 2, "median"`, `expected "("`, "median is written median(Col)", "the aggregates are"}, ""},
		{"mode(Salary)", []string{`unknown aggregate "mode"`, "aggregate 1", "median(Col)", "percentile(Col, p)", "weighted_avg(Col, WeightCol)"}, ""},
		{"percentile(Salary, 150)", []string{"from 0 to 100", "percentile is written percentile(Col, p)"}, ""},
		{"percentile(Salary)", []string{`expected ","`, "percentile(Col, p)"}, ""},
		{"ratio_of_sums(Salary)", []string{`aggregate 1, "ratio_of_sums(Salary"`, `expected ","`}, ""},
		{"weighted_avg(Salary, FTE", []string{`expected ")"`, "weighted_avg is written weighted_avg(Col, WeightCol)"}, ""},
		{"avg_if(Salary > 0)", []string{"takes a column name first", "avg_if(Col, condition)"}, ""},
		{"count(), ", []string{"expected aggregate 2 after the comma", "avg_if(Col, condition)"}, ""},
		{"median(Nope) AS m", []string{`aggregate 1, "median(Nope"`, `no column "Nope"`, "median is written median(Col)"}, "the aggregates are"},
		{"median(Salary) AS", []string{"expected a name after AS", "median is written median(Col)"}, ""},
	} {
		text := s.fail("sales_group_aggregate", map[string]any{"Handle": h, "By": "FiscalYear", "Aggregates": c.aggs})
		for _, w := range c.want {
			if !strings.Contains(text, w) {
				t.Errorf("Aggregates=%q: %s\nwant it to mention %q", c.aggs, text, w)
			}
		}
		if c.not != "" && strings.Contains(text, c.not) {
			t.Errorf("Aggregates=%q: %s\nshould not mention %q", c.aggs, text, c.not)
		}
	}
}

// The describe tool answers for group_aggregate with its full notes.
func TestDescribeToolCoversGroupAggregate(t *testing.T) {
	s, _ := salariesHandle(t)
	text := s.call("sales_describe_tool", map[string]any{"tool": "sales_group_aggregate"})
	wantIn(t, text,
		"# sales_group_aggregate",
		"avg_if(Col, condition)", "median(Col)", "percentile(Col, p)", "weighted_avg(Col, WeightCol)", "ratio_of_sums(NumCol, DenCol)",
		"salary per FTE is ratio_of_sums(Salary, FTE), not weighted_avg",
		`Aggregates="count_distinct(EmpNo) AS teachers, avg_if(Salary, Salary > 0) AS avg_salary, median(Salary) AS median_salary, ratio_of_sums(Salary, FTE) AS salary_per_fte"`,
		"- Having (string, optional)", "- Handle (string, required)",
	)
	// A name that is neither a query tool nor an operator is still an error.
	s.fail("sales_describe_tool", map[string]any{"tool": "sales_no_such_thing"})
}

// testSession wraps a client for terse calls.
type testSession struct {
	t  *testing.T
	cs *mcp.ClientSession
}

func (s *testSession) call(tool string, args map[string]any) string {
	s.t.Helper()
	return mustCall(s.t, s.cs, tool, args)
}

func (s *testSession) fail(tool string, args map[string]any) string {
	s.t.Helper()
	res := callQueryTool(s.t, s.cs, tool, args)
	if !res.IsError {
		s.t.Fatalf("%s %v succeeded:\n%s", tool, args, contentText(res))
	}
	return contentText(res)
}
