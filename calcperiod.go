package main

import (
	"fmt"
	"strings"
)

// Date periods: month(Col), quarter(Col), year(Col), week(Col) and
// fiscal_year(Col) turn a date column into the calendar period it falls in.
// group_aggregate's By, pivot's Rows and Columns, and project's Add accept
// them. Each period's value sorts in date order as it is, so grouping and
// pivoting need no separate sort key:
//
//	month        '2026-02'      text, yyyy-mm
//	quarter      '2026-Q1'      text, calendar quarters
//	year         2026           integer
//	week         '2026-02-23'   date of the Monday that starts the week
//	fiscal_year  2027           integer, the year the fiscal year ends in
//
// The periods come from the date itself (SQLite's strftime and date over the
// stored yyyy-mm-dd text), so month lengths and leap years need no arithmetic
// of ours: 2024-02-29 is in month 2024-02 and in the week starting 2024-02-26.

// defaultFiscalYearStart is the month a fiscal year starts in when the tool
// file does not say: July, as for US school districts and most states.
const defaultFiscalYearStart = 7

// periodFuncs maps each period function to the column name it produces when
// the call gives no AS.
var periodFuncs = map[string]string{
	"month":       "Month",
	"quarter":     "Quarter",
	"year":        "Year",
	"week":        "Week",
	"fiscal_year": "FiscalYear",
}

// periodNames lists the period functions for error messages.
const periodNames = "month, quarter, year, week, fiscal_year"

// isPeriodFunc reports whether name is one of the period functions.
func isPeriodFunc(name string) bool {
	_, ok := periodFuncs[strings.ToLower(name)]
	return ok
}

// periodType is the SQL Server type a period column is stored as.
func periodType(fn string) string {
	switch fn {
	case "year", "fiscal_year":
		return "INT"
	case "week":
		return "DATE"
	}
	return "NVARCHAR"
}

// periodSQL is the SQLite expression for fn over the date expression col.
// fyStart is the month (1-12) a fiscal year starts in.
func periodSQL(fn, col string, fyStart int) string {
	if fyStart < 1 || fyStart > 12 {
		fyStart = defaultFiscalYearStart
	}
	year := "CAST(strftime('%Y', " + col + ") AS INTEGER)"
	month := "CAST(strftime('%m', " + col + ") AS INTEGER)"
	switch fn {
	case "month":
		return "strftime('%Y-%m', " + col + ")"
	case "quarter":
		return "(strftime('%Y', " + col + ") || '-Q' || ((" + month + " + 2) / 3))"
	case "year":
		return year
	case "week":
		// 'weekday 0' moves forward to the next Sunday (or stays on one);
		// six days back from there is the Monday that starts the week.
		return "date(" + col + ", 'weekday 0', '-6 days')"
	case "fiscal_year":
		if fyStart == 1 {
			return year
		}
		return fmt.Sprintf("(%s + (%s >= %d))", year, month, fyStart)
	}
	panic("periodSQL: unknown period " + fn)
}

// period reads fn(Col) after the function name, which the caller has
// consumed, and checks that Col can hold a date.
func (p *parser) period(fn string) (string, error) {
	if err := p.expectPunct("("); err != nil {
		return "", err
	}
	c, err := p.column()
	if err != nil {
		return "", err
	}
	if err := p.expectPunct(")"); err != nil {
		return "", err
	}
	if t := p.types[c]; t != "" && !isDateType(t) && affinity(t) == "number" {
		return "", fmt.Errorf("%s: %s(%s) needs a date column, and %s holds %s values", p.what, fn, c, c, strings.ToLower(t))
	}
	return c, nil
}

// compileGroupBy parses a By list: column names and period functions over
// date columns, each optionally AS a new name. A period with no AS is named
// for the period (Month, Quarter, Year, Week, FiscalYear).
func compileGroupBy(src, what string, cols []string, types map[string]string, fyStart int) ([]selectItem, error) {
	p, err := newParser(src, what, cols, types)
	if err != nil {
		return nil, err
	}
	var items []selectItem
	for {
		t := p.peek()
		var item selectItem
		if t.kind == tokIdent && !t.quoted && isPeriodFunc(t.text) && p.toks[p.i+1].kind == tokPunct && p.toks[p.i+1].text == "(" {
			fn := strings.ToLower(t.text)
			p.i++
			c, err := p.period(fn)
			if err != nil {
				return nil, err
			}
			item = selectItem{sql: periodSQL(fn, quoteIdent(c), fyStart), name: periodFuncs[fn], fn: fn, col: c, fyStart: fyStart}
		} else {
			if t.kind == tokIdent && !t.quoted && p.toks[p.i+1].kind == tokPunct && p.toks[p.i+1].text == "(" {
				return nil, p.errorf("unknown function %q in %s: a date column groups by period with %s, e.g. month(AbsenceDate)", t.text, what, periodNames)
			}
			c, err := p.column()
			if err != nil {
				return nil, err
			}
			item = selectItem{sql: quoteIdent(c), name: c, col: c}
		}
		if p.acceptKeyword("AS") {
			if item.name, err = p.alias(); err != nil {
				return nil, err
			}
		}
		items = append(items, item)
		if p.punct(",") {
			p.i++
			continue
		}
		break
	}
	if err := p.done(); err != nil {
		return nil, fmt.Errorf("%w (%s takes column names and date periods - %s - each optionally AS a name)", err, what, periodNames)
	}
	return items, checkUniqueNames(items, what)
}

// qualified is the item's expression over the table alias: the column, or
// the period of the column.
func (it selectItem) qualified(alias string) string {
	ref := alias + "." + quoteIdent(it.col)
	if it.fn == "" {
		return ref
	}
	return periodSQL(it.fn, ref, it.fyStart)
}

// periodTypes is a type source for the period columns among items, so a
// year comes out as INT and a week as DATE rather than typed by its values.
func periodTypes(items []selectItem) *storedResult {
	v := &storedResult{}
	for _, it := range items {
		if it.fn != "" {
			v.Columns = append(v.Columns, it.name)
			v.Types = append(v.Types, periodType(it.fn))
		}
	}
	return v
}
