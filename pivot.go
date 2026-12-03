package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxPivotColumns caps how many distinct values of the Columns field become
// columns, so a pivot on an id column cannot make a result thousands of
// columns wide.
const maxPivotColumns = 200

// pivotBlank is the column a NULL value of the Columns field becomes.
const pivotBlank = "(blank)"

// pivotAggs are the aggregates pivot takes, by the name a call writes.
var pivotAggs = map[string]bool{"sum": true, "count": true, "count_distinct": true, "avg": true, "min": true, "max": true}

func pivotSpec() opSpec {
	return opSpec{
		suffix: opPivot, title: "Pivot a stored result from long to wide",
		desc: "Turn a long result into a wide one: one row per value of Rows, one column per value of Columns, each cell the aggregate (Agg, default sum) of Value over the rows that share both - a heatmap or crosstab table. " +
			"Columns come in the natural order of the Columns field: date order for a date or a period, numeric order for numbers, otherwise sorted. Rows and Columns take column names or date periods - month(Col), quarter(Col), year(Col), week(Col), fiscal_year(Col) - so a pivot can group by month itself. " +
			"Cells with no rows get Fill (default 0; Fill=blank leaves them empty). TotalColumn=true adds a Total column per row, TotalRow=true a last Total row per column; totals aggregate the underlying rows, so an avg total is the average of all rows, not of the cells. " +
			"Example: Handle=qx6 Rows=BargainingUnit Columns=\"month(AbsenceDate)\" Value=Days TotalColumn=true TotalRow=true; or, from a group_aggregate result, Rows=BargainingUnit Columns=Month Value=Days.",
		props: []prop{
			{name: "Handle", typ: "string", desc: "The handle to pivot.", required: true},
			{name: "Rows", typ: "string", desc: "Column(s) whose values become the rows, comma-separated; a date period is allowed (month(Col) ...). Use readable columns, not hidden ids.", required: true},
			{name: "Columns", typ: "string", desc: "One column whose values become the columns, or a date period of one (month(AbsenceDate)).", required: true},
			{name: "Value", typ: "string", desc: "The column aggregated in each cell. Optional for Agg=count."},
			{name: "Agg", typ: "string", desc: "sum (default), count, count_distinct, avg, min or max."},
			{name: "Fill", typ: "string", desc: "What a cell with no rows holds: a number (default 0) or blank."},
			{name: "TotalColumn", typ: "boolean", desc: "True to add a Total column: each row's aggregate over all its rows."},
			{name: "TotalRow", typ: "boolean", desc: "True to add a last Total row: each column's aggregate over all its rows."},
			propSaveAs, propAllowPartial, propPreview,
		},
		run: runPivot,
	}
}

func runPivot(ctx context.Context, cfg *config, req *mcp.CallToolRequest, args toolArgs) (*opOutput, error) {
	in, err := singleInput(cfg, req, args, "Handle")
	if err != nil {
		return nil, err
	}
	rowSrc, err := args.required("Rows")
	if err != nil {
		return nil, err
	}
	colSrc, err := args.required("Columns")
	if err != nil {
		return nil, err
	}
	types := in.typeMap()
	rows, err := compileGroupBy(rowSrc, "Rows", in.Columns, types, cfg.fiscalYearStart)
	if err != nil {
		return nil, err
	}
	colItems, err := compileGroupBy(colSrc, "Columns", in.Columns, types, cfg.fiscalYearStart)
	if err != nil {
		return nil, err
	}
	if len(colItems) != 1 {
		return nil, fmt.Errorf("Columns takes one column (or one period such as month(AbsenceDate)), got %d; pivot on one field and put the others in Rows", len(colItems))
	}
	colItem := colItems[0]

	agg := strings.ToLower(strings.TrimSpace(args.str("Agg")))
	if agg == "" {
		agg = "sum"
	}
	if !pivotAggs[agg] {
		return nil, fmt.Errorf("Agg must be sum, count, count_distinct, avg, min or max, got %q", args.str("Agg"))
	}
	value := strings.TrimSpace(args.str("Value"))
	if value == "" && agg != "count" {
		return nil, fmt.Errorf("Value is required for Agg=%s: name the column to aggregate (Value=Days)", agg)
	}
	aggSrc := "count()"
	if value != "" {
		v, ok := in.column(strings.Trim(value, "[]"))
		if !ok {
			return nil, fmt.Errorf("Value: no column %q (columns: %s)", value, strings.Join(in.visibleColumns(), ", "))
		}
		aggSrc = agg + "([" + v + "])"
	}
	aggs, aggParams, err := compileAggregates(aggSrc+" AS v", in.Columns, types)
	if err != nil {
		return nil, err
	}
	exactSums(in, aggs)
	a := aggs[0]
	aggType := a.typ
	switch agg {
	case "count", "count_distinct":
		aggType = "BIGINT"
	case "avg":
		aggType = "FLOAT"
	}

	var fill any = int64(0)
	switch f := strings.TrimSpace(args.str("Fill")); strings.ToLower(f) {
	case "":
	case "blank", "null", "none", "empty":
		fill = nil
	default:
		if n, err := strconv.ParseInt(f, 10, 64); err == nil {
			fill = n
		} else if x, err := strconv.ParseFloat(f, 64); err == nil {
			fill = x
		} else {
			return nil, fmt.Errorf("Fill must be a number or blank, got %q", f)
		}
	}
	totalCol, err := args.boolean("TotalColumn")
	if err != nil {
		return nil, err
	}
	totalRow, err := args.boolean("TotalRow")
	if err != nil {
		return nil, err
	}

	rowNames := make([]string, len(rows))
	for i, r := range rows {
		rowNames[i] = r.name
	}
	var out *opOutput
	err = withTables(ctx, cfg, []*storedResult{in}, func(tables []string) error {
		t := quoteIdent(tables[0]) + " AS t"
		colExpr := colItem.qualified("t")
		rowSel := make([]string, len(rows))
		rowGroup := make([]string, len(rows))
		rowOrder := make([]string, len(rows))
		for i, r := range rows {
			rowSel[i] = r.qualified("t") + " AS " + quoteIdent(r.name)
			rowGroup[i] = r.qualified("t")
			rowOrder[i] = quoteIdent(r.name) + " IS NULL, " + quoteIdent(r.name)
		}

		// The column values, in their natural order: SQLite sorts numbers
		// as numbers and dates and periods (yyyy-mm, yyyy-Qn) as text that
		// is already in date order. NULL goes last.
		cv, err := queryRows(ctx, cfg.calc.db, maxPivotColumns, "SELECT DISTINCT "+colExpr+" AS c FROM "+t+" ORDER BY c IS NULL, c")
		if err != nil {
			return err
		}
		if cv.cut {
			return fmt.Errorf("Columns=%s has more than %d distinct values, too many to make columns of; pivot on a coarser field (a month rather than a date, a name rather than an id) or filter first", colSrc, maxPivotColumns)
		}
		headers := pivotHeaders(cv.rows, colItem.name, rowNames, totalCol)
		// Text groups case-insensitively (NOCASE), so its key does too.
		keyOf := func(v any) string {
			if s, ok := v.(string); ok {
				return "s:" + strings.ToLower(s)
			}
			return fmt.Sprintf("%T:%v", v, v)
		}
		headerOf := map[string]string{}
		for i, r := range cv.rows {
			headerOf[keyOf(r["c"])] = headers[i]
		}

		rowKey := func(r map[string]any) string {
			parts := make([]string, len(rows))
			for i, n := range rowNames {
				parts[i] = keyOf(r[n])
			}
			return strings.Join(parts, "\x00")
		}

		// One output row per Rows value, in order, with its total.
		rq := "SELECT " + strings.Join(rowSel, ", ") + ", " + a.sql + " AS \"__total\" FROM " + t +
			" GROUP BY " + strings.Join(rowGroup, ", ") + " ORDER BY " + strings.Join(rowOrder, ", ")
		rr, err := queryRows(ctx, cfg.calc.db, cfg.results.maxRows, rq, aggParams...)
		if err != nil {
			return err
		}
		cols := append(append([]string{}, rowNames...), headers...)
		if totalCol {
			cols = append(cols, pivotTotalName(rowNames))
		}
		byKey := map[string]map[string]any{}
		outRows := make([]map[string]any, 0, len(rr.rows)+1)
		for _, r := range rr.rows {
			row := make(map[string]any, len(cols))
			for _, n := range rowNames {
				row[n] = r[n]
			}
			for _, h := range headers {
				row[h] = fill
			}
			if totalCol {
				row[pivotTotalName(rowNames)] = r["__total"]
			}
			byKey[rowKey(r)] = row
			outRows = append(outRows, row)
		}

		// The cells.
		cq := "SELECT " + strings.Join(rowSel, ", ") + ", " + colExpr + " AS \"__col\", " + a.sql + " AS \"__v\" FROM " + t +
			" GROUP BY " + strings.Join(rowGroup, ", ") + ", " + colExpr
		cells, err := queryRows(ctx, cfg.calc.db, 0, cq, aggParams...)
		if err != nil {
			return err
		}
		for _, c := range cells.rows {
			if row, ok := byKey[rowKey(c)]; ok {
				row[headerOf[keyOf(c["__col"])]] = c["__v"]
			}
		}

		var notes []string
		if totalRow {
			tq := "SELECT " + colExpr + " AS \"__col\", " + a.sql + " AS \"__v\" FROM " + t + " GROUP BY " + colExpr
			tr, err := queryRows(ctx, cfg.calc.db, 0, tq, aggParams...)
			if err != nil {
				return err
			}
			total := make(map[string]any, len(cols))
			for _, h := range headers {
				total[h] = fill
			}
			for _, c := range tr.rows {
				total[headerOf[keyOf(c["__col"])]] = c["__v"]
			}
			if totalCol {
				g, err := queryRows(ctx, cfg.calc.db, 1, "SELECT "+a.sql+" AS \"__v\" FROM "+t, aggParams...)
				if err != nil {
					return err
				}
				if len(g.rows) == 1 {
					total[pivotTotalName(rowNames)] = g.rows[0]["__v"]
				}
			}
			labelled := false
			for _, r := range rows {
				total[r.name] = nil
				if !labelled && r.fn != "year" && r.fn != "fiscal_year" && affinity(in.typeOf(r.col)) != "number" {
					total[r.name] = "Total"
					labelled = true
				}
			}
			outRows = append(outRows, total)
			note := "the last row is the total of each column"
			if !labelled {
				note += " (its Rows columns are blank)"
			}
			notes = append(notes, note)
		}
		notes = append(notes, fmt.Sprintf("pivoted %d rows of %s: %d row(s) by %d column(s) of %s, each cell %s", len(in.Rows), in.ID, len(rr.rows), len(headers), colSrc, aggSrc))

		res := &calcRows{cols: cols, rows: outRows}
		// Types: the Rows columns keep theirs; every cell has the aggregate's.
		typed := &storedResult{}
		for _, r := range rows {
			typed.Columns = append(typed.Columns, r.name)
			if r.fn != "" {
				typed.Types = append(typed.Types, periodType(r.fn))
			} else {
				typed.Types = append(typed.Types, in.typeOf(r.col))
			}
		}
		for _, h := range cols[len(rowNames):] {
			typed.Columns = append(typed.Columns, h)
			typed.Types = append(typed.Types, aggType)
		}
		out = &opOutput{rows: res, inputs: []*storedResult{in}, typeSources: []*storedResult{typed}, notes: notes}
		return nil
	})
	return out, err
}

// pivotHeaders names the columns the Columns field's values become: the
// value as text, NULL as (blank), and a value that would clash with a Rows
// column, the Total column or another value prefixed with the field's name.
func pivotHeaders(vals []map[string]any, field string, rowNames []string, totalCol bool) []string {
	taken := map[string]bool{}
	for _, n := range rowNames {
		taken[strings.ToLower(n)] = true
	}
	if totalCol {
		taken[strings.ToLower(pivotTotalName(rowNames))] = true
	}
	out := make([]string, len(vals))
	for i, r := range vals {
		h := pivotBlank
		switch v := r["c"].(type) {
		case nil:
		case float64:
			h = strconv.FormatFloat(v, 'f', -1, 64)
		default:
			h = strings.TrimSpace(scalarString(v))
			if h == "" {
				h = pivotBlank
			}
		}
		if taken[strings.ToLower(h)] {
			h = field + "_" + h
		}
		base := h
		for n := 2; taken[strings.ToLower(h)]; n++ {
			h = fmt.Sprintf("%s_%d", base, n)
		}
		taken[strings.ToLower(h)] = true
		out[i] = h
	}
	return out
}

// pivotTotalName is the Total column's name: Total, unless a Rows column
// already has it.
func pivotTotalName(rowNames []string) string {
	if containsFold(rowNames, "Total") {
		return "RowTotal"
	}
	return "Total"
}
