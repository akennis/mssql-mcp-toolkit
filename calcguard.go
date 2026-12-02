package main

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// A model asked to work out "800's share of the total" tends to read the two
// numbers off earlier replies and type them into calc:
// percent(46552340.92, 255273307.24). The arithmetic is then exact, but the
// inputs are transcribed by the model, which is the step calc exists to take
// away from it: a digit dropped or a row misread is silent. calc therefore
// refuses a long number that is a value of one of the caller's stored results,
// or an answer calc gave earlier, and says what to write instead.

// allowLiteralsParamName lets calc take a long number the user typed.
const allowLiteralsParamName = "AllowLiterals"

// calcMemo is one earlier calc answer.
type calcMemo struct {
	expr  string
	value float64
}

// maxCalcMemos is how many calc answers per owner are remembered.
const maxCalcMemos = 64

// minCopiedDigits is the fewest significant digits a literal needs before it
// is checked. Shorter numbers (2, 100, 0.5, 2027, 10000) are constants a
// person writes, and too often equal some cell by chance.
const minCopiedDigits = 5

// significantDigits counts a numeral's digits without leading zeros, and
// without trailing zeros of its integer part (10000 has one) or fraction.
func significantDigits(num string) int {
	intPart, frac, hasPoint := strings.Cut(num, ".")
	intPart = strings.TrimLeft(intPart, "0")
	if hasPoint {
		frac = strings.TrimRight(frac, "0")
	}
	if frac == "" {
		return len(strings.TrimRight(intPart, "0"))
	}
	if intPart == "" {
		return len(strings.TrimLeft(frac, "0"))
	}
	return len(intPart) + len(frac)
}

// sameNumber compares two values written to the cent or finer.
func sameNumber(a, b float64) bool {
	return math.Abs(a-b) <= 1e-9*math.Max(1, math.Abs(a))
}

// rememberCalc keeps owner's calc answers for copiedNumber.
func (s *resultStore) rememberCalc(owner, expr string, v float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.users[owner]
	if u == nil {
		u = &userResults{byID: map[string]*storedResult{}}
		s.users[owner] = u
	}
	u.calcs = append(u.calcs, calcMemo{expr: expr, value: v})
	if len(u.calcs) > maxCalcMemos {
		u.calcs = u.calcs[len(u.calcs)-maxCalcMemos:]
	}
}

// copiedNumber says where v (or -v, since a minus sign is its own token) is
// found among owner's stored results and calc answers, written as the
// reference to use instead. ok is false when it is found nowhere.
func (s *resultStore) copiedNumber(owner string, v float64) (where, instead string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.users[owner]
	if u == nil {
		return "", "", false
	}
	match := func(x float64) bool { return sameNumber(x, v) || sameNumber(x, -v) }
	for i := len(u.calcs) - 1; i >= 0; i-- {
		if m := u.calcs[i]; match(m.value) {
			return "the answer to " + m.expr, "(" + m.expr + ")", true
		}
	}
	// Newest result first: that is the one the model just read.
	rs := make([]*storedResult, 0, len(u.byID))
	for _, r := range u.byID {
		rs = append(rs, r)
	}
	sort.Slice(rs, func(i, j int) bool { return handleSeq(rs[i].ID) > handleSeq(rs[j].ID) })
	for _, r := range rs {
		for _, c := range r.Columns {
			if r.isHidden(c) || !isNumericType(r.typeOf(c)) {
				continue
			}
			for row, rv := range r.Rows {
				x, err := strconv.ParseFloat(strings.TrimSpace(scalarString(rv[c])), 64)
				if rv[c] == nil || err != nil || !match(x) {
					continue
				}
				return fmt.Sprintf("%s.%s at row %d", r.ID, c, row), fmt.Sprintf("@%s.value(%s, %d)", r.ID, c, row), true
			}
		}
	}
	return "", "", false
}

// handleSeq is a handle's counter (qx12 → 12), so newer handles sort later.
func handleSeq(id string) int {
	i := len(id)
	for i > 0 && id[i-1] >= '0' && id[i-1] <= '9' {
		i--
	}
	n, _ := strconv.Atoi(id[i:])
	return n
}

// checkCalcLiterals refuses an expression with a long number that the
// caller's results or calc answers already hold.
func checkCalcLiterals(s *resultStore, owner, expr string) error {
	toks, err := tokenize(expr)
	if err != nil {
		return nil // evaluation reports it
	}
	for _, t := range toks {
		if t.kind != tokNumber || significantDigits(t.text) < minCopiedDigits {
			continue
		}
		v, err := strconv.ParseFloat(t.text, 64)
		if err != nil {
			continue
		}
		if where, instead, ok := s.copiedNumber(owner, v); ok {
			return fmt.Errorf("%s is copied from %s; the operators work from the stored values, not numbers read off a reply. Write %s in its place (or a statistic such as @h.sum(Col) over a handle filtered to the rows wanted). If the number was typed by the user, pass %s=true", t.text, where, instead, allowLiteralsParamName)
		}
	}
	return nil
}
