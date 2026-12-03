package main

import (
	"database/sql/driver"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"modernc.org/sqlite"
)

// percentileFunc is the SQLite aggregate group_aggregate's median(Col) and
// percentile(Col, p) compile to. SQLite has no median, and computing one here
// rather than in SQL lets it share percentileOf with calc's @h.median and
// @h.percentile, so the two tools always give the same answer.
//
// It takes the value and the percentile (0 to 100, the same in every row),
// skips NULLs, and is NULL over a group with no values.
const percentileFunc = "tk_percentile"

func init() {
	sqlite.MustRegisterFunction(percentileFunc, &sqlite.FunctionImpl{
		NArgs:         2,
		Deterministic: true,
		MakeAggregate: func(sqlite.FunctionContext) (sqlite.AggregateFunction, error) {
			return &percentileAgg{p: -1}, nil
		},
	})
}

type percentileAgg struct {
	xs []float64
	p  float64
}

func (a *percentileAgg) Step(_ *sqlite.FunctionContext, args []driver.Value) error {
	if a.p < 0 {
		p, ok := sqliteNumber(args[1])
		if !ok || p < 0 || p > 100 {
			return fmt.Errorf("percentile must be from 0 to 100, got %v", args[1])
		}
		a.p = p
	}
	if args[0] == nil {
		return nil
	}
	x, ok := sqliteNumber(args[0])
	if !ok {
		return fmt.Errorf("median and percentile need numbers; %q is not a number", scalarString(args[0]))
	}
	a.xs = append(a.xs, x)
	return nil
}

func (a *percentileAgg) WindowInverse(*sqlite.FunctionContext, []driver.Value) error {
	return fmt.Errorf("%s cannot be used as a window function", percentileFunc)
}

func (a *percentileAgg) WindowValue(*sqlite.FunctionContext) (driver.Value, error) {
	if len(a.xs) == 0 {
		return nil, nil
	}
	xs := append([]float64(nil), a.xs...)
	sort.Float64s(xs)
	// Rounded as calc's formatNumber rounds what it shows, so the two tools
	// show the same number: 240, not 240.00000000000003.
	return math.Round(percentileOf(xs, a.p)*1e10) / 1e10, nil
}

func (a *percentileAgg) Final(*sqlite.FunctionContext) {}

// sqliteNumber reads a value SQLite hands a function as a number: integers
// and reals as they are, text when it parses as one.
func sqliteNumber(v driver.Value) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case float64:
		return x, !math.IsNaN(x)
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	case []byte:
		f, err := strconv.ParseFloat(strings.TrimSpace(string(x)), 64)
		return f, err == nil
	}
	return 0, false
}
