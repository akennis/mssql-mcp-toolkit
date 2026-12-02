package main

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Budget-shaped stub data for the lookup, decode, rollup and arithmetic
// tests: lines with a fiscal year, fund, object and state object, and the
// object table that decodes them.
func init() {
	dec := func(s string) driver.Value { return []byte(s) }
	stubScenarios["BudgetLines"] = []stubSet{{
		cols:  []string{"FiscalYear", "Fund", "Object", "StateObject", "Amount"},
		types: []string{"INT", "NVARCHAR", "NVARCHAR", "NVARCHAR", "DECIMAL"},
		data: [][]driver.Value{
			{int64(2027), "A", "150", "150", dec("100.00")},
			{int64(2027), "A", "160", "160", dec("50.00")},
			{int64(2027), "A", "810", "800", dec("30.00")},
			{int64(2027), "A", "820", "800", dec("20.00")},
			{int64(2027), "A", "960", "960", dec("10.00")},
			{int64(2027), "A", "970", "970", dec("-10.00")},
			{int64(2027), "A", "999", "400", dec("5.00")},
			{int64(2027), "F", "810", "800", dec("7.00")},
		},
	}}
	// Cents that a binary float cannot add exactly: 0.1 + 0.2 is
	// 0.30000000000000004 in float64.
	stubScenarios["CentLines"] = []stubSet{{
		cols:  []string{"Grp", "Amount"},
		types: []string{"NVARCHAR", "DECIMAL"},
		data: [][]driver.Value{
			{"x", dec("0.10")}, {"x", dec("0.20")},
			// FY2027 fund A's state objects 950-990, which add up in float64
			// to -1147526.5400000066.
			{"y", dec("11976242.53")}, {"y", dec("57039414.66")},
			{"y", dec("-69015657.19")}, {"y", dec("-1147526.54")},
		},
	}}
	// Object 810 means something different in fund F, so it cannot be
	// decoded without the fund; 820 means the same in both.
	stubScenarios["ObjectLookupRows"] = []stubSet{{
		cols:  []string{"FiscalYear", "Fund", "Object", "ObjectDesc", "StateObject"},
		types: []string{"INT", "NVARCHAR", "NVARCHAR", "NVARCHAR", "NVARCHAR"},
		data: [][]driver.Value{
			{int64(2027), "A", "150", "Teacher Salaries", "150"},
			{int64(2027), "A", "160", "Other Salaries", "160"},
			{int64(2027), "A", "810", "Retirement-ERS", "800"},
			{int64(2027), "A", "820", "Retirement-TRS", "800"},
			{int64(2027), "A", "960", "Transfer Charge", "960"},
			{int64(2027), "A", "970", "Transfer Credit", "970"},
			{int64(2027), "F", "810", "ERS (special aid)", "800"},
			{int64(2027), "F", "820", "Retirement-TRS", "800"},
		},
	}}
	// One level column filled, one empty in every row: a GroupBy that asked
	// for the first.
	stubScenarios["LevelRows"] = []stubSet{{
		cols:  []string{"Fund", "Function", "Amount"},
		types: []string{"NVARCHAR", "NVARCHAR", "DECIMAL"},
		data: [][]driver.Value{
			{"A", nil, dec("1.00")},
			{"F", nil, dec("2.00")},
		},
	}}
}

const lookupToolsYAML = `
tools:
- name: budget
  description: Budget lines.
  query: SELECT BudgetLines
  outputFormat: csv
- name: cents
  description: Amounts in cents.
  query: SELECT CentLines
  outputFormat: csv
- name: levels
  description: Totals at the levels asked for.
  query: SELECT LevelRows WHERE @GroupBy IS NULL OR 1 IN (SELECT 1 FROM STRING_SPLIT(@GroupBy, ','))
  outputFormat: csv
  dropEmptyColumns: [Fund, Function]
  parameters:
  - name: GroupBy
    required: false
    batch: false
    values: [Fund, Function]
    description: Levels to group by.
lookups:
  object:
    description: Local objects with their description and state object.
    query: SELECT ObjectLookupRows
    key: [FiscalYear, Fund, Object]
    columns: [ObjectDesc, StateObject]
  category:
    description: Reviewed category for each state object.
    file: rollups/category.csv
    key: [StateObject]
    matches: [StateObj]
`

const categoryCSV = `# reviewed 2026-12-02
StateObject,Category
150,Salaries
160,Salaries
800,Benefits
960,Interfund
970,Interfund
`

// lookupClient is handleClient for a tool file with lookups.
func lookupClient(t *testing.T, tweak func(*config)) (*mcp.ClientSession, *config) {
	t.Helper()
	dir := writeTree(t, map[string]string{"tools.yaml": lookupToolsYAML, "rollups/category.csv": categoryCSV})
	file, err := parseQueryToolsFile(filepath.Join(dir, "tools.yaml"), builtinToolNames("sales"))
	if err != nil {
		t.Fatalf("parseQueryToolsFile: %v", err)
	}
	cfg := &config{
		toolPrefix: "sales", connString: "stub",
		queryTimeout: 5 * time.Second, maxOpenConns: 1, maxRows: 200, maxBytes: 256 << 10, maxCellBytes: 4096,
		queryTools: file.Specs, lookups: file.Lookups, lookupTTL: time.Hour,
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
	return cs, cfg
}

func mustCall(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) string {
	t.Helper()
	res := callQueryTool(t, cs, tool, args)
	if res.IsError {
		t.Fatalf("%s %v: %s", tool, args, contentText(res))
	}
	return contentText(res)
}

func mustFail(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any, want ...string) {
	t.Helper()
	res := callQueryTool(t, cs, tool, args)
	if !res.IsError {
		t.Errorf("%s %v: want an error, got:\n%s", tool, args, contentText(res))
		return
	}
	for _, w := range want {
		if !strings.Contains(contentText(res), w) {
			t.Errorf("%s %v: want an error containing %q, got:\n%s", tool, args, w, contentText(res))
		}
	}
}

func wantIn(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("missing %q in:\n%s", w, text)
		}
	}
}

func TestDecodeKeepsEveryRowAndReportsUnmapped(t *testing.T) {
	cs, _ := lookupClient(t, nil)
	h := handleOf(t, callQueryTool(t, cs, "budget", nil))
	// No Lookup: the column name says which.
	text := mustCall(t, cs, "sales_decode", map[string]any{"Handle": h, "Column": "Object"})
	wantIn(t, text,
		"8 rows",
		"FiscalYear,Fund,Object,StateObject,Amount,ObjectDesc,object_StateObject",
		"2027,A,810,800,30,Retirement-ERS,800",
		"2027,F,810,800,7,ERS (special aid),800", // fund decides
		"2027,A,999,400,5,,\n",                   // kept, blank
		"decoded Object with lookup object: 7 of 8 rows matched",
		"UNMAPPED: 1 code(s) in 1 row(s)", "FiscalYear=2027 Fund=A Object=999 (1 row)",
	)
	if strings.Contains(text, "AMBIGUOUS") {
		t.Errorf("nothing is ambiguous with the fund present:\n%s", text)
	}
}

func TestDecodeWithoutContextReportsAmbiguity(t *testing.T) {
	cs, _ := lookupClient(t, nil)
	h := handleOf(t, callQueryTool(t, cs, "budget", nil))
	noFund := handleOf(t, callQueryTool(t, cs, "sales_project", map[string]any{"Handle": h, "Columns": "FiscalYear, Object, Amount"}))
	text := mustCall(t, cs, "sales_decode", map[string]any{"Handle": noFund, "Lookup": "object", "Add": "ObjectDesc"})
	wantIn(t, text,
		"has no Fund column, so codes were matched without it",
		"AMBIGUOUS: 1 code(s) in 2 row(s)", "Object=810",
		"2027,820,20,Retirement-TRS\n", // the same in every fund: decoded
		"2027,810,30,\n",
	)
}

func TestDecodeErrors(t *testing.T) {
	cs, _ := lookupClient(t, nil)
	h := handleOf(t, callQueryTool(t, cs, "budget", nil))
	mustFail(t, cs, "sales_decode", map[string]any{"Handle": h, "Column": "Fund"}, "no lookup decodes a column named \"Fund\"")
	mustFail(t, cs, "sales_decode", map[string]any{"Handle": h, "Lookup": "nope"}, "no lookup \"nope\"; lookups: category, object")
	mustFail(t, cs, "sales_decode", map[string]any{"Handle": h, "Lookup": "object", "Add": "Colour"}, "no column \"Colour\" to add")
	mustFail(t, cs, "sales_decode", map[string]any{"Handle": h, "Column": "Nope", "Lookup": "object"}, "has no column \"Nope\"")
}

func TestRollupGroupWithPercentAndTotal(t *testing.T) {
	cs, _ := lookupClient(t, nil)
	h := handleOf(t, callQueryTool(t, cs, "budget", nil))
	text := mustCall(t, cs, "sales_group_aggregate", map[string]any{
		"Handle": h, "Rollup": "category", "By": "Category",
		"Aggregates": "sum(Amount) AS Amount, percent_of_total(Amount) AS Pct, count() AS Lines",
		"Total":      true,
	})
	// 400 is not in the reviewed file: its row is reported and grouped blank,
	// never dropped. Benefits = 30 + 20 + 7; Interfund nets to 0.
	wantIn(t, text,
		"Category,Amount,Pct,Lines",
		",5,", "Benefits,57,", "Interfund,0,0,2", "Salaries,150,",
		"Total,212,100,8",
		"UNMAPPED: 1 code(s) in 1 row(s) are not in lookup category", "StateObject=400",
		"the last row is the total over the groups above",
	)
	// Shares add up to the total.
	if !strings.Contains(text, "Salaries,150,70.75") {
		t.Errorf("Salaries share should be 150/212 = 70.75...%%:\n%s", text)
	}
}

func TestGroupTotalFollowsHaving(t *testing.T) {
	cs, _ := lookupClient(t, nil)
	h := handleOf(t, callQueryTool(t, cs, "budget", nil))
	text := mustCall(t, cs, "sales_group_aggregate", map[string]any{
		"Handle": h, "By": "Fund, StateObject",
		"Aggregates": "sum(Amount) AS Amount, percent_of_total(Amount) AS Pct",
		"Having":     "Amount >= 50", "Total": true,
	})
	// Fund A's 800 is 30 + 20; fund F's 7 and the small groups are left out,
	// and the shares and the total are of what is left.
	wantIn(t, text, "A,150,100,50\n", "A,160,50,25\n", "A,800,50,25\n", "Total,,200,100\n")
	if strings.Contains(text, "960") {
		t.Errorf("Having should drop 960:\n%s", text)
	}
	mustFail(t, cs, "sales_group_aggregate", map[string]any{
		"Handle": h, "By": "Fund", "Aggregates": "percent_of_total(Amount) AS Pct", "Having": "Pct > 5",
	}, "Having cannot test a percent_of_total column")
}

func TestProjectAddComputesColumns(t *testing.T) {
	cs, _ := lookupClient(t, nil)
	h := handleOf(t, callQueryTool(t, cs, "budget", nil))
	text := mustCall(t, cs, "sales_project", map[string]any{
		"Handle": h,
		"Add":    "round(percent(Amount, @" + h + ".sum(Amount)), 2) AS Pct, Amount * 2 - 1 AS Calc, if(Amount < 0, 'credit', 'debit') AS Side, Amount / 0 AS Nothing",
	})
	wantIn(t, text,
		"FiscalYear,Fund,Object,StateObject,Amount,Pct,Calc,Side,Nothing",
		"2027,A,150,150,100,47.17,199,debit,\n",
		"2027,A,970,970,-10,-4.72,-21,credit,\n",
	)
	text = mustCall(t, cs, "sales_project", map[string]any{"Handle": h, "Columns": "Fund", "Add": "abs(Amount) AS Abs", "Distinct": true})
	wantIn(t, text, "Fund,Abs\nA,100\n")
	mustFail(t, cs, "sales_project", map[string]any{"Handle": h, "Add": "Amount * 2"}, "needs AS and a name")
	mustFail(t, cs, "sales_project", map[string]any{"Handle": h, "Add": "sqrt(Amount) AS X"}, "unknown function \"sqrt\"")
	mustFail(t, cs, "sales_project", map[string]any{"Handle": h, "Add": "Amount AS Fund"}, "appears twice")
	mustFail(t, cs, "sales_project", map[string]any{"Handle": h}, "missing required parameter \"Columns\" (or Add")
}

func TestPreviewZeroShowsOnlyTheShape(t *testing.T) {
	cs, _ := lookupClient(t, nil)
	res := callQueryTool(t, cs, "budget", map[string]any{"Preview": 0})
	h := handleOf(t, res)
	text := contentText(res)
	wantIn(t, text, "· 8 rows", "columns: FiscalYear int, Fund nvarchar, Object nvarchar, StateObject nvarchar, Amount decimal", "(rows not shown: Preview=0)")
	if strings.Contains(text, "Retirement") || strings.Contains(text, "2027,A") {
		t.Errorf("Preview=0 shows rows:\n%s", text)
	}
	// On an operator, and with a few rows.
	text = mustCall(t, cs, "sales_filter", map[string]any{"Handle": h, "Where": "Fund = 'A'", "Preview": 2})
	wantIn(t, text, "SHOWING 2 OF 7 ROWS", "2027,A,150", "2027,A,160")
	if strings.Contains(text, "2027,A,810") {
		t.Errorf("Preview=2 shows a third row:\n%s", text)
	}
	// The same call with another Preview reuses the handle: Preview does not
	// change what is stored.
	again := callQueryTool(t, cs, "budget", map[string]any{"Preview": 3})
	if handleOf(t, again) != h {
		t.Errorf("Preview changed the stored result's identity")
	}
	mustFail(t, cs, "budget", map[string]any{"Preview": -1}, "must be 0 or more")
	// Advertised on list tools and operators.
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		switch tool.Name {
		case "budget", "sales_filter", "sales_decode", "sales_group_aggregate", "sales_project", "sales_join", "sales_lookup":
			js, _ := json.Marshal(tool.InputSchema)
			if !strings.Contains(string(js), `"Preview"`) {
				t.Errorf("%s does not advertise Preview: %s", tool.Name, js)
			}
		}
	}
}

func TestValuesAndDropEmptyColumns(t *testing.T) {
	cs, _ := lookupClient(t, nil)
	text := mustCall(t, cs, "levels", map[string]any{"GroupBy": "fund"})
	wantIn(t, text, "Fund,Amount\nA,1.00\nF,2.00\n")
	if strings.Contains(text, "Function") {
		t.Errorf("the empty Function column should be dropped:\n%s", text)
	}
	mustFail(t, cs, "levels", map[string]any{"GroupBy": "Fund, Location"}, `"Location" is not one of the accepted values: Fund, Function`)
	tools, _ := cs.ListTools(context.Background(), nil)
	for _, tool := range tools.Tools {
		if tool.Name == "levels" {
			js, _ := json.Marshal(tool.InputSchema)
			if !strings.Contains(string(js), "One or more of: Fund, Function.") {
				t.Errorf("values not advertised: %s", js)
			}
		}
	}
}

func TestLookupAndListLookups(t *testing.T) {
	cs, _ := lookupClient(t, nil)
	text := mustCall(t, cs, "sales_lookup", map[string]any{"Lookup": "category", "Search": "inter"})
	wantIn(t, text, "StateObject,Category\n960,Interfund\n970,Interfund\n", "lookup category (file rollups/category.csv): key StateObject")
	text = mustCall(t, cs, "sales_list_lookups", nil)
	wantIn(t, text, "Lookup,Decodes,Key,Adds,Source,Description",
		"category,\"StateObject, StateObj\",StateObject,every non-key column,file rollups/category.csv",
		"object,Object,\"FiscalYear, Fund, Object\",\"ObjectDesc, StateObject\",database query")
}

func TestLookupFileValidation(t *testing.T) {
	for _, c := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"duplicate key", map[string]string{"t.yaml": lookupYAML("file: m.csv"), "m.csv": "Code,Name\n1,a\n1,b\n"}, "rows 2 and 3 have the same key (1)"},
		{"missing key column", map[string]string{"t.yaml": lookupYAML("file: m.csv"), "m.csv": "Other,Name\n1,a\n"}, `no column "Code"`},
		{"query and file", map[string]string{"t.yaml": lookupYAML("file: m.csv\n    query: SELECT 1"), "m.csv": "Code,Name\n1,a\n"}, "exactly one of query and file"},
		{"parameters", map[string]string{"t.yaml": lookupYAML("query: SELECT x WHERE y = @y")}, "takes no parameters"},
		{"writes", map[string]string{"t.yaml": lookupYAML("query: DELETE FROM x")}, "read-only"},
		{"misspelt field", map[string]string{"t.yaml": lookupYAML("file: m.csv\n    colums: [Name]"), "m.csv": "Code,Name\n1,a\n"}, "colums"},
		{"bad name", map[string]string{"t.yaml": strings.Replace(lookupYAML("file: m.csv"), "  codes:", "  Codes:", 1), "m.csv": "Code,Name\n1,a\n"}, "lower-case"},
		{"in an include", map[string]string{
			"t.yaml":         "include: [sub]\n",
			"sub/tools.yaml": lookupYAML("file: m.csv"),
		}, "`lookups:` belongs in the root file"},
	} {
		dir := writeTree(t, c.files)
		_, err := parseQueryToolsFile(filepath.Join(dir, "t.yaml"), nil)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}

func lookupYAML(source string) string {
	return `tools:
- name: t
  description: T.
  query: SELECT 1
  outputFormat: csv
lookups:
  codes:
    description: Codes.
    key: [Code]
    ` + source + "\n"
}

func TestValuesValidation(t *testing.T) {
	for _, c := range []struct{ param, want string }{
		{"{name: N, type: int, values: [a]}", "values applies to a string parameter"},
		{"{name: N, values: [a, A]}", "listed more than once"},
		{"{name: N, values: ['a,b']}", "contains a comma"},
	} {
		path := writeQueryToolsFile(t, "- name: t\n  description: T.\n  query: SELECT @N\n  outputFormat: csv\n  parameters:\n  - "+c.param+"\n")
		if _, err := loadQueryTools(path, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.param, err, c.want)
		}
	}
}

func TestDecimalSumsAreExact(t *testing.T) {
	cs, _ := lookupClient(t, nil)
	h := handleOf(t, callQueryTool(t, cs, "cents", nil))
	text := mustCall(t, cs, "sales_group_aggregate", map[string]any{
		"Handle": h, "By": "Grp",
		"Aggregates": "sum(Amount) AS Amount, sum_if(Amount, Amount <> 0) AS Pos, percent_of_total(Amount) AS Pct",
		"Total":      true,
	})
	wantIn(t, text, "x,0.3,0.3,", "y,-1147526.54,-1147526.54,", "Total,-1147526.24,-1147526.24,100")
	if strings.Contains(text, "0000000") {
		t.Errorf("a decimal sum carries float noise:\n%s", text)
	}
	// A tie-out that should be exactly zero is.
	text = mustCall(t, cs, "sales_project", map[string]any{"Handle": handleIn(t, text), "Add": "Amount - Pos AS Diff"})
	text = mustCall(t, cs, "sales_filter", map[string]any{"Handle": handleIn(t, text), "Where": "Diff <> 0"})
	wantIn(t, text, "0 rows")
	// calc's sum of the same column is exact too.
	text = mustCall(t, cs, "sales_calc", map[string]any{"Expression": "@" + h + ".sum(Amount)"})
	wantIn(t, text, "= -1147526.24\n")
}

// handleIn is the handle a reply's text names.
func handleIn(t *testing.T, text string) string {
	t.Helper()
	m := handleLine.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("reply names no handle:\n%s", text)
	}
	return m[1]
}
