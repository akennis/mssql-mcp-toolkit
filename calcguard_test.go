package main

import (
	"context"
	"strings"
	"testing"
)

func TestSignificantDigits(t *testing.T) {
	for num, want := range map[string]int{
		"46552340.92": 10, "12008875": 8, "12008875.00": 8, "2027": 4, "10000": 1,
		"100": 1, "0.5": 1, "0.000123": 3, "3689.22": 6, "007": 1, "1147526.5": 8,
	} {
		if got := significantDigits(num); got != want {
			t.Errorf("significantDigits(%q) = %d, want %d", num, got, want)
		}
	}
}

// The cents handle's rows: x 0.10, x 0.20, y 11976242.53, y 57039414.66,
// y -69015657.19, y -1147526.54.
func TestCalcRefusesNumbersCopiedFromResults(t *testing.T) {
	cs, _ := lookupClient(t, nil)
	h := handleOf(t, callQueryTool(t, cs, "cents", nil))

	// A value read off the reply is refused, naming the reference to use.
	mustFail(t, cs, "sales_calc", map[string]any{"Expression": "percent(57039414.66, 100)"},
		"57039414.66 is copied from "+h+".Amount at row 3", "@"+h+".value(Amount, 3)", "AllowLiterals=true")
	// The minus sign is its own token: a negative cell is caught too.
	mustFail(t, cs, "sales_calc", map[string]any{"Expression": "-69015657.19 + 1"},
		"@"+h+".value(Amount, 4)")

	// The reference form works, and -1 is the last row.
	text := mustCall(t, cs, "sales_calc", map[string]any{
		"Expression": "@" + h + ".value(Amount, 2); @" + h + ".value(Amount, -1); round(percent(@" + h + ".value(Amount, 3), @" + h + ".sum(Amount)), 2)",
	})
	wantIn(t, text, "= 11976242.53\n", "= -1147526.54\n", "= -4970.64\n")

	// A number an earlier calc answered is refused too, with its expression.
	mustCall(t, cs, "sales_calc", map[string]any{"Expression": "@" + h + ".sum(Amount)"})
	mustFail(t, cs, "sales_calc", map[string]any{"Expression": "1147526.24 * 2"},
		"the answer to @"+h+".sum(Amount)", "(@"+h+".sum(Amount))")

	// Short constants are left alone, and so is a number the user typed.
	wantIn(t, mustCall(t, cs, "sales_calc", map[string]any{"Expression": "2027 + 0.5 * 100 + 10000"}), "= 12077\n")
	wantIn(t, mustCall(t, cs, "sales_calc", map[string]any{"Expression": "57039414.66 / 2", "AllowLiterals": true}), "= 28519707.33\n")
	wantIn(t, mustCall(t, cs, "sales_calc", map[string]any{"Expression": "12345678 / 2"}), "= 6172839\n")
}

func TestCalcValueErrors(t *testing.T) {
	cs, _ := lookupClient(t, nil)
	h := handleOf(t, callQueryTool(t, cs, "cents", nil))
	mustFail(t, cs, "sales_calc", map[string]any{"Expression": "@" + h + ".value(Amount, 6)"}, "rows 0 to 5; row 6 does not exist")
	mustFail(t, cs, "sales_calc", map[string]any{"Expression": "@" + h + ".value(Amount)"}, "value takes a column and a row number")
	mustFail(t, cs, "sales_calc", map[string]any{"Expression": "@" + h + ".value(Grp, 0)"}, "which is not a number")
}

func TestProjectAddRefusesCopiedNumbers(t *testing.T) {
	cs, _ := lookupClient(t, nil)
	h := handleOf(t, callQueryTool(t, cs, "cents", nil))
	mustFail(t, cs, "sales_project", map[string]any{"Handle": h, "Add": "Amount / 11976242.53 AS Share"},
		"Add: 11976242.53 is copied from "+h+".Amount at row 2", "@"+h+".value(Amount, 2)")
	text := mustCall(t, cs, "sales_project", map[string]any{"Handle": h, "Add": "round(Amount - @" + h + ".value(Amount, -1), 2) AS FromLast"})
	wantIn(t, text, ",-1147526.54,0\n")
	mustCall(t, cs, "sales_project", map[string]any{"Handle": h, "Add": "Amount / 11976242.53 AS Share", "AllowLiterals": true})
}

func TestOperatorsPreferThemselvesOverCode(t *testing.T) {
	cs, _ := lookupClient(t, func(c *config) { c.calcSQL = true })
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, s := range []string{opUnion, opIntersect, opDifference, opFilter, opGroup, opJoin, opProject, opSort, opCalc, opCalcSQL} {
		want["sales_"+s] = true
	}
	for _, tool := range tools.Tools {
		if want[tool.Name] {
			delete(want, tool.Name)
			if !strings.HasSuffix(tool.Description, preferOverCode) {
				t.Errorf("%s does not end with the prefer-over-code sentence: %s", tool.Name, tool.Description)
			}
		}
	}
	for name := range want {
		t.Errorf("%s not served", name)
	}
}
