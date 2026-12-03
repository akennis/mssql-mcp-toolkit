package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"
)

// Lookups: code tables a stored result's codes are decoded against.
//
// A model that is handed raw codes (an object 810, a function 2110) has to
// guess what they mean, and when it is asked for a breakdown it invents its
// own grouping. A lookup is the database's own answer instead, declared once
// in the root tool file:
//
//	lookups:
//	  object:
//	    description: Local object -> its description and state object.
//	    key: [FiscalYear, Fund, Object]
//	    matches: [Object]
//	    query: SELECT ... FROM ...
//
// or a reviewed mapping kept as a CSV file under version control, for a
// grouping the database does not hold:
//
//	  budget_category:
//	    description: Finance office's category for each state object.
//	    key: [StateObject]
//	    file: rollups/budget-category.csv
//
// The decode tool left-joins a lookup's columns onto a stored result, keeping
// every row and reporting the codes that found no match. key lists the
// columns that identify a code: the code itself last, any context columns
// (fiscal year, fund) before it. A context column the result does not carry
// is left out of the match, and a code whose context would have decided it
// differently is then reported as ambiguous rather than guessed.
//
// A query lookup runs against the database (read-only, no parameters) the
// first time it is used and is kept for --lookup-ttl; a file lookup is read
// and checked when the tool file loads. Neither reaches the model unless it
// asks: list_lookups names them, lookup stores one under a handle.

// The lookup tools' name suffixes, published as <prefix>_<suffix> on the
// server that carries the operators.
const (
	opDecode      = "decode"
	opLookup      = "lookup"
	opListLookups = "list_lookups"
)

// lookupSpec is one entry of the root file's `lookups:` block.
type lookupSpec struct {
	Name        string `yaml:"-"`
	Description string `yaml:"description"`
	// Query is a read-only SELECT with no parameters; File is a CSV file
	// (header row first) relative to the root tool file. Exactly one is set.
	Query string `yaml:"query,omitempty"`
	File  string `yaml:"file,omitempty"`
	// Key is the columns that identify one code: context columns first, the
	// code last.
	Key []string `yaml:"key"`
	// Columns is what decode adds; empty means every column not in Key.
	Columns []string `yaml:"columns,omitempty"`
	// Matches is the result columns this lookup decodes when a decode call
	// names a column but no lookup. The code column (Key's last) always
	// counts.
	Matches []string `yaml:"matches,omitempty"`

	// path is File resolved against the root file's directory.
	path string
	// fileRows is the file's contents, read when the tool file loads.
	fileRows *storedResult
}

// code is the key column that holds the code itself.
func (l *lookupSpec) code() string { return l.Key[len(l.Key)-1] }

// context is the key columns before the code.
func (l *lookupSpec) context() []string { return l.Key[:len(l.Key)-1] }

// decodes reports whether a decode call that names col but no lookup means
// this one.
func (l *lookupSpec) decodes(col string) bool {
	return strings.EqualFold(col, l.code()) || containsFold(l.Matches, col)
}

func (l *lookupSpec) source() string {
	if l.File != "" {
		return "file " + l.File
	}
	return "database query"
}

var lookupNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// readLookups reads and checks the `lookups:` block of the root tool file at
// path. A file with none yields none.
func readLookups(path string) ([]*lookupSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var probe yaml.Node
	if err := yaml.Unmarshal(data, &probe); err != nil {
		return nil, err
	}
	root := &probe
	if root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		root = root.Content[0]
	}
	if root.Kind != yaml.MappingNode || !mappingHasKey(root, "lookups") {
		return nil, nil
	}
	var wrapper struct {
		Lookups map[string]*lookupSpec `yaml:"lookups"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&wrapper); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("reading lookups in %s: %w", path, err)
	}
	// Each entry is decoded again strictly, so a misspelled field is an error
	// rather than a lookup silently missing its setting.
	strict := map[string]*lookupSpec{}
	for name := range wrapper.Lookups {
		strict[name] = nil
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != "lookups" {
			continue
		}
		m := root.Content[i+1]
		for j := 0; j+1 < len(m.Content); j += 2 {
			var b bytes.Buffer
			enc := yaml.NewEncoder(&b)
			if err := enc.Encode(m.Content[j+1]); err != nil {
				return nil, err
			}
			d := yaml.NewDecoder(&b)
			d.KnownFields(true)
			var l lookupSpec
			if err := d.Decode(&l); err != nil && !errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("lookup %s: %w", m.Content[j].Value, err)
			}
			strict[m.Content[j].Value] = &l
		}
	}
	names := make([]string, 0, len(strict))
	for n := range strict {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]*lookupSpec, 0, len(names))
	for _, n := range names {
		l := strict[n]
		if l == nil {
			return nil, fmt.Errorf("lookup %s: empty definition", n)
		}
		l.Name = n
		if err := l.validate(filepath.Dir(path)); err != nil {
			return nil, fmt.Errorf("lookup %s: %w", n, err)
		}
		out = append(out, l)
	}
	return out, nil
}

// validate checks a lookup and, for a file lookup, reads the file.
func (l *lookupSpec) validate(baseDir string) error {
	if !lookupNamePattern.MatchString(l.Name) {
		return errors.New("name must be lower-case letters, digits and _, starting with a letter")
	}
	if strings.TrimSpace(l.Description) == "" {
		return errors.New("description is required")
	}
	hasQuery, hasFile := strings.TrimSpace(l.Query) != "", strings.TrimSpace(l.File) != ""
	if hasQuery == hasFile {
		return errors.New("give exactly one of query and file")
	}
	if len(l.Key) == 0 {
		return errors.New("key is required: the code column, after any context columns (fiscal year, fund)")
	}
	seen := map[string]bool{}
	for i, k := range l.Key {
		k = strings.TrimSpace(k)
		if k == "" || seen[strings.ToLower(k)] {
			return fmt.Errorf("key[%d] is empty or repeated", i)
		}
		seen[strings.ToLower(k)] = true
		l.Key[i] = k
	}
	for i, c := range l.Columns {
		c = strings.TrimSpace(c)
		if c == "" || seen[strings.ToLower(c)] {
			return fmt.Errorf("columns[%d] %q is empty, repeated or a key column", i, c)
		}
		seen[strings.ToLower(c)] = true
		l.Columns[i] = c
	}
	for i, m := range l.Matches {
		if l.Matches[i] = strings.TrimSpace(m); l.Matches[i] == "" {
			return fmt.Errorf("matches[%d] is empty", i)
		}
	}
	if hasQuery {
		if refs := referencedParams(l.Query); len(refs) > 0 {
			return errors.New("a lookup query takes no parameters")
		}
		if err := checkReadOnly(l.Query); err != nil {
			return fmt.Errorf("query: %w", err)
		}
		return nil
	}
	l.path = l.File
	if !filepath.IsAbs(l.path) {
		l.path = filepath.Join(baseDir, l.File)
	}
	r, err := readLookupFile(l.path)
	if err != nil {
		return err
	}
	if err := l.checkColumns(r.Columns); err != nil {
		return fmt.Errorf("%s: %w", l.File, err)
	}
	if err := l.checkUniqueKeys(r); err != nil {
		return fmt.Errorf("%s: %w", l.File, err)
	}
	l.fileRows = r
	return nil
}

// checkColumns checks that the lookup's rows carry its key and columns.
func (l *lookupSpec) checkColumns(have []string) error {
	for _, c := range append(append([]string{}, l.Key...), l.Columns...) {
		if !containsFold(have, c) {
			return fmt.Errorf("no column %q (columns: %s)", c, strings.Join(have, ", "))
		}
	}
	if len(l.Columns) == 0 && len(have) <= len(l.Key) {
		return errors.New("every column is a key column, so there is nothing to add")
	}
	return nil
}

// checkUniqueKeys refuses a file that maps one key to two rows: a reviewed
// mapping that says two things about a code is a mistake to fix in the file,
// not something to pick between at run time.
func (l *lookupSpec) checkUniqueKeys(r *storedResult) error {
	seen := map[string]int{}
	for i, row := range r.Rows {
		parts := make([]string, len(l.Key))
		for j, k := range l.Key {
			col, _ := r.column(k)
			parts[j] = strings.ToLower(strings.TrimSpace(scalarString(row[col])))
		}
		k := strings.Join(parts, "\x00")
		if prev, dup := seen[k]; dup {
			return fmt.Errorf("rows %d and %d have the same key (%s)", prev+2, i+2, strings.Join(parts, ", "))
		}
		seen[k] = i
	}
	return nil
}

// readLookupFile reads a CSV lookup: a header row, then one row per code.
// Every value is text, trimmed; an empty cell is NULL.
func readLookupFile(path string) (*storedResult, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	rd := csv.NewReader(bytes.NewReader(data))
	rd.Comment = '#'
	recs, err := rd.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	if len(recs) == 0 {
		return nil, fmt.Errorf("%s is empty: the first row must name the columns", path)
	}
	r := &storedResult{ID: "lookup:" + filepath.Base(path)}
	seen := map[string]bool{}
	for _, h := range recs[0] {
		h = strings.TrimSpace(h)
		if h == "" || seen[strings.ToLower(h)] {
			return nil, fmt.Errorf("%s: header %q is empty or repeated", path, h)
		}
		seen[strings.ToLower(h)] = true
		r.Columns = append(r.Columns, h)
		r.Types = append(r.Types, "NVARCHAR")
	}
	for _, rec := range recs[1:] {
		row := make(map[string]any, len(r.Columns))
		for i, c := range r.Columns {
			if i < len(rec) {
				if v := strings.TrimSpace(rec[i]); v != "" {
					row[c] = v
				}
			}
		}
		r.Rows = append(r.Rows, row)
	}
	return r, nil
}

// --- the cache ---

// lookupCache holds each query lookup's rows, loaded on first use and
// reloaded once older than ttl. The rows are shared by every caller: they are
// code tables, not anyone's results.
type lookupCache struct {
	mu     sync.Mutex
	ttl    time.Duration
	tables map[string]*lookupTable
}

type lookupTable struct {
	rows   *storedResult
	loaded time.Time
}

func newLookupCache(ttl time.Duration) *lookupCache {
	return &lookupCache{ttl: ttl, tables: map[string]*lookupTable{}}
}

// findLookup is the declared lookup called name, or nil.
func findLookup(cfg *config, name string) *lookupSpec {
	for _, l := range cfg.lookups {
		if strings.EqualFold(l.Name, name) {
			return l
		}
	}
	return nil
}

func lookupNames(cfg *config) string {
	names := make([]string, len(cfg.lookups))
	for i, l := range cfg.lookups {
		names[i] = l.Name
	}
	return strings.Join(names, ", ")
}

// lookupRows is l's rows, from the file read at startup or from the cache,
// loading the query when it has not been or has gone stale.
func lookupRows(ctx context.Context, cfg *config, pool *connPool, l *lookupSpec) (*storedResult, error) {
	if l.fileRows != nil {
		return l.fileRows, nil
	}
	c := cfg.lookupCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if t := c.tables[l.Name]; t != nil && (c.ttl <= 0 || time.Since(t.loaded) < c.ttl) {
		return t.rows, nil
	}
	db, err := pool.get("")
	if err != nil {
		return nil, err
	}
	qctx, cancel := context.WithTimeout(ctx, cfg.queryTimeout)
	defer cancel()
	limit := cfg.results.maxRows
	res, err := runQuery(qctx, db, l.Query, budget{rows: limit, bytes: 0, cellBytes: cfg.maxStoredCellBytes})
	if err != nil {
		return nil, fmt.Errorf("loading lookup %s: %w", l.Name, describeQueryError(qctx, cfg, err))
	}
	if res.rowsCut {
		return nil, fmt.Errorf("lookup %s has more than %d rows, more than a lookup may hold", l.Name, limit)
	}
	if err := l.checkColumns(res.Columns); err != nil {
		return nil, fmt.Errorf("lookup %s: %w", l.Name, err)
	}
	r := &storedResult{ID: "lookup:" + l.Name, Columns: res.Columns, Types: res.types, Rows: res.Rows}
	if old := c.tables[l.Name]; old != nil {
		cfg.calc.drop(old.rows)
	}
	c.tables[l.Name] = &lookupTable{rows: r, loaded: time.Now()}
	return r, nil
}

// --- decode ---

// decodeOutput is a decode's output rows and what it found out about them.
type decodeOutput struct {
	rows  *calcRows
	notes []string
	added []string
}

// decodeInto joins l's columns onto in, matching in's column col to the
// lookup's code. add, when not empty, picks which of the lookup's columns to
// add.
func decodeInto(ctx context.Context, cfg *config, pool *connPool, in *storedResult, l *lookupSpec, col string, add []string) (*decodeOutput, error) {
	hcol, ok := in.column(col)
	if !ok {
		return nil, fmt.Errorf("%s has no column %q (columns: %s)", in.ID, col, strings.Join(in.visibleColumns(), ", "))
	}
	lk, err := lookupRows(ctx, cfg, pool, l)
	if err != nil {
		return nil, err
	}
	lcol := func(name string) string {
		c, _ := lk.column(name)
		return c
	}

	// The context columns the result carries take part in the match; the
	// others are left out, and say so.
	type pair struct{ h, l string }
	var pairs, ctxPairs []pair
	var missing []string
	for _, k := range l.context() {
		if hc, ok := in.column(k); ok {
			ctxPairs = append(ctxPairs, pair{hc, lcol(k)})
		} else {
			missing = append(missing, k)
		}
	}
	pairs = append(append(pairs, ctxPairs...), pair{hcol, lcol(l.code())})

	// The columns to add.
	var adds []string
	if len(add) > 0 {
		for _, a := range add {
			c, ok := lk.column(a)
			if !ok || containsFold(l.Key, c) {
				return nil, fmt.Errorf("lookup %s has no column %q to add (it adds: %s)", l.Name, a, strings.Join(lookupAddable(l, lk), ", "))
			}
			adds = append(adds, c)
		}
	} else {
		adds = lookupAddable(l, lk)
	}
	outNames := make([]string, len(adds))
	taken := map[string]bool{}
	for _, c := range in.Columns {
		taken[strings.ToLower(c)] = true
	}
	for i, a := range adds {
		name := a
		if taken[strings.ToLower(name)] {
			name = l.Name + "_" + a
		}
		for n := 2; taken[strings.ToLower(name)]; n++ {
			name = fmt.Sprintf("%s_%s_%d", l.Name, a, n)
		}
		taken[strings.ToLower(name)] = true
		outNames[i] = name
	}

	keyCols := make([]string, len(pairs))
	for i, p := range pairs {
		keyCols[i] = quoteIdent(p.l)
	}
	keyList := strings.Join(keyCols, ", ")
	cond := func(h, u string) string {
		parts := make([]string, len(pairs))
		for i, p := range pairs {
			le, re := h+"."+quoteIdent(p.h), u+"."+quoteIdent(p.l)
			if affinity(in.typeOf(p.h)) != affinity(lk.typeOf(p.l)) || affinity(in.typeOf(p.h)) != "number" {
				le, re = "TRIM(CAST("+le+" AS TEXT))", "TRIM(CAST("+re+" AS TEXT))"
				parts[i] = le + " = " + re + " COLLATE NOCASE"
				continue
			}
			parts[i] = le + " = " + re
		}
		return strings.Join(parts, " AND ")
	}

	var out *decodeOutput
	err = withTables(ctx, cfg, []*storedResult{in, lk}, func(tables []string) error {
		h, t := quoteIdent(tables[0]), quoteIdent(tables[1])
		addSel := make([]string, len(adds))
		maxSel := make([]string, len(adds))
		for i, a := range adds {
			addSel[i] = quoteIdent(a)
			maxSel[i] = "MAX(" + quoteIdent(a) + ") AS " + quoteIdent(a)
		}
		distinctCols := keyList
		if len(addSel) > 0 {
			distinctCols += ", " + strings.Join(addSel, ", ")
		}
		with := "WITH d AS (SELECT DISTINCT " + distinctCols + " FROM " + t + "), " +
			"u AS (SELECT " + keyList + ", " + strings.Join(maxSel, ", ") + " FROM d GROUP BY " + keyList + " HAVING COUNT(*) = 1), " +
			"amb AS (SELECT " + keyList + " FROM d GROUP BY " + keyList + " HAVING COUNT(*) > 1) "
		sel := make([]string, len(adds))
		for i, a := range adds {
			sel[i] = "u." + quoteIdent(a) + " AS " + quoteIdent(outNames[i])
		}
		q := with + "SELECT h.*, " + strings.Join(sel, ", ") + " FROM " + h + " AS h LEFT JOIN u ON " + cond("h", "u") + " ORDER BY h.rowid"
		rows, err := queryRows(ctx, cfg.calc.db, cfg.results.maxRows, q)
		if err != nil {
			return err
		}
		out = &decodeOutput{rows: rows, added: outNames}

		// What did not decode: blank codes, codes with no match, and codes
		// the missing context leaves ambiguous.
		code := "h." + quoteIdent(hcol)
		var blank int
		if err := cfg.calc.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+h+" AS h WHERE "+code+" IS NULL OR TRIM(CAST("+code+" AS TEXT)) = ''").Scan(&blank); err != nil {
			return err
		}
		shown := make([]string, len(pairs))
		for i, p := range pairs {
			shown[i] = "h." + quoteIdent(p.h)
		}
		uq := with + "SELECT " + strings.Join(shown, ", ") + ", COUNT(*), EXISTS (SELECT 1 FROM amb WHERE " + cond("h", "amb") + ") FROM " + h + " AS h WHERE " +
			code + " IS NOT NULL AND TRIM(CAST(" + code + " AS TEXT)) <> '' AND NOT EXISTS (SELECT 1 FROM u WHERE " + cond("h", "u") + ") GROUP BY " + strings.Join(shown, ", ") + " ORDER BY " + strings.Join(shown, ", ")
		urows, err := cfg.calc.db.QueryContext(ctx, uq)
		if err != nil {
			return err
		}
		defer urows.Close()
		var unmapped, ambiguous []string
		var unmappedRows, ambiguousRows int
		for urows.Next() {
			vals := make([]any, len(pairs)+2)
			ptrs := make([]any, len(vals))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := urows.Scan(ptrs...); err != nil {
				return err
			}
			parts := make([]string, len(pairs))
			for i, p := range pairs {
				v := vals[i]
				if b, ok := v.([]byte); ok {
					v = string(b)
				}
				parts[i] = p.h + "=" + scalarString(v)
			}
			n, _ := vals[len(pairs)].(int64)
			label := fmt.Sprintf("%s (%d row%s)", strings.Join(parts, " "), n, plural(int(n)))
			if a, _ := vals[len(pairs)+1].(int64); a == 1 {
				ambiguous = append(ambiguous, label)
				ambiguousRows += int(n)
			} else {
				unmapped = append(unmapped, label)
				unmappedRows += int(n)
			}
		}
		if err := urows.Err(); err != nil {
			return err
		}
		matched := len(rows.rows) - blank - unmappedRows - ambiguousRows
		out.notes = append(out.notes, fmt.Sprintf("decoded %s with lookup %s: %d of %d rows matched; added %s", hcol, l.Name, matched, len(rows.rows), strings.Join(outNames, ", ")))
		if len(missing) > 0 {
			out.notes = append(out.notes, fmt.Sprintf("%s has no %s column, so codes were matched without it; a code whose %s would decide its meaning is reported as ambiguous below", in.ID, strings.Join(missing, "/"), strings.Join(missing, "/")))
		}
		if len(unmapped) > 0 {
			out.notes = append(out.notes, fmt.Sprintf("UNMAPPED: %d code(s) in %d row(s) are not in lookup %s; the rows are kept with blank %s: %s", len(unmapped), unmappedRows, l.Name, strings.Join(outNames, "/"), listClipped(unmapped, 20)))
		}
		if len(ambiguous) > 0 {
			out.notes = append(out.notes, fmt.Sprintf("AMBIGUOUS: %d code(s) in %d row(s) map to more than one value of %s once %s is left out; the rows are kept blank: %s", len(ambiguous), ambiguousRows, strings.Join(outNames, "/"), strings.Join(missing, "/"), listClipped(ambiguous, 20)))
		}
		if blank > 0 {
			out.notes = append(out.notes, fmt.Sprintf("%d row(s) have no %s to decode", blank, hcol))
		}
		return nil
	})
	return out, err
}

// lookupAddable is the columns decode adds from l by default.
func lookupAddable(l *lookupSpec, lk *storedResult) []string {
	if len(l.Columns) > 0 {
		out := make([]string, len(l.Columns))
		for i, c := range l.Columns {
			out[i], _ = lk.column(c)
		}
		return out
	}
	var out []string
	for _, c := range lk.Columns {
		if !containsFold(l.Key, c) {
			out = append(out, c)
		}
	}
	return out
}

func listClipped(items []string, n int) string {
	if len(items) <= n {
		return strings.Join(items, "; ")
	}
	return strings.Join(items[:n], "; ") + fmt.Sprintf("; … and %d more", len(items)-n)
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// pickLookup works out which lookup and which column a decode means: the
// lookup named, or the one whose code or matches name the column; the column
// named, or the lookup's code column (or a matches column) in the result.
func pickLookup(cfg *config, in *storedResult, lookupName, col string) (*lookupSpec, string, error) {
	if lookupName != "" {
		l := findLookup(cfg, lookupName)
		if l == nil {
			return nil, "", fmt.Errorf("no lookup %q; lookups: %s", lookupName, lookupNames(cfg))
		}
		if col != "" {
			return l, col, nil
		}
		for _, c := range append([]string{l.code()}, l.Matches...) {
			if hc, ok := in.column(c); ok {
				return l, hc, nil
			}
		}
		return nil, "", fmt.Errorf("%s has no column lookup %s decodes (%s); name the code column with Column", in.ID, l.Name, strings.Join(append([]string{l.code()}, l.Matches...), ", "))
	}
	if col == "" {
		return nil, "", fmt.Errorf("name the code column (Column) or the lookup (Lookup); lookups: %s", lookupNames(cfg))
	}
	var found []*lookupSpec
	for _, l := range cfg.lookups {
		if l.decodes(col) {
			found = append(found, l)
		}
	}
	switch len(found) {
	case 1:
		return found[0], col, nil
	case 0:
		return nil, "", fmt.Errorf("no lookup decodes a column named %q; pass Lookup (one of: %s)", col, lookupNames(cfg))
	default:
		names := make([]string, len(found))
		for i, l := range found {
			names[i] = l.Name
		}
		return nil, "", fmt.Errorf("several lookups decode %q (%s); pass Lookup to pick one", col, strings.Join(names, ", "))
	}
}

// decodedInput is in with lookup lookupName decoded onto it, as a result that
// lives only for the call: the caller drops it from the engine when done.
func decodedInput(ctx context.Context, cfg *config, pool *connPool, in *storedResult, lookupName, col string) (*storedResult, []string, error) {
	l, col, err := pickLookup(cfg, in, lookupName, col)
	if err != nil {
		return nil, nil, err
	}
	dec, err := decodeInto(ctx, cfg, pool, in, l, col, nil)
	if err != nil {
		return nil, nil, err
	}
	lk, _ := lookupRows(ctx, cfg, pool, l)
	tmp := &storedResult{
		ID:      in.ID,
		Label:   in.Label,
		Columns: dec.rows.cols,
		Types:   resultTypes(dec.rows, in, renamedLookup(lk, l, dec.added)),
		Rows:    dec.rows.rows,
		hidden:  in.hidden,
	}
	return tmp, dec.notes, nil
}

// renamedLookup is lk with its added columns under the names decode gave
// them, so they keep their types.
func renamedLookup(lk *storedResult, l *lookupSpec, added []string) *storedResult {
	v := &storedResult{ID: lk.ID}
	src := lookupAddable(l, lk)
	for i, name := range added {
		if i < len(src) {
			v.Columns = append(v.Columns, name)
			v.Types = append(v.Types, lk.typeOf(src[i]))
		}
	}
	return v
}

// --- registration ---

var propPreview = prop{name: previewParamName, typ: "integer", desc: previewParamDesc}

// registerLookupTools adds decode, lookup and list_lookups (when the tool
// file declares lookups) to the server that carries the operators.
func registerLookupTools(mcpServer *mcp.Server, cfg *config, pool *connPool, server string) {
	add := func(suffix, title, desc string, props []prop, run func(ctx context.Context, req *mcp.CallToolRequest, args toolArgs) (*opOutput, error)) {
		name := prefixedName(cfg, suffix)
		known := make([]string, len(props))
		for i, p := range props {
			known[i] = p.name
		}
		mcpServer.AddTool(&mcp.Tool{
			Name:        name,
			Title:       title,
			Description: desc,
			InputSchema: objectSchema(props...),
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: boolPtr(false)},
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args, err := readArgs(req, known...)
			if err != nil {
				return toolErrorf("%v", err)
			}
			out, err := run(ctx, req, args)
			if err != nil {
				return toolErrorf("%v", err)
			}
			if out.scalar != nil {
				return out.scalar, nil
			}
			return storeOperatorResult(cfg, req, server, name, args, out)
		})
	}
	if len(cfg.lookups) > 0 {
		lookup := callNameOn(cfg, server, prefixedName(cfg, opLookup))
		add(opDecode, "Decode codes in a stored result",
			"Add descriptions and rollup levels to the codes in a stored result, from the database's own code tables (or a reviewed rollup file): a new handle with every row kept and the lookup's columns joined on. "+
				"It is the general way to put a readable name beside any code column a result carries, shown or hidden, whatever tool or join it came from - so a join on a code never needs a second join only to fetch its name. "+
				"Codes that find no match are listed in the reply, never dropped. Column is the code column; Lookup picks the lookup and may be left out when the column name identifies it. "+
				"Lookups: "+lookupNames(cfg)+" ("+callNameOn(cfg, server, prefixedName(cfg, opListLookups))+" describes them, "+lookup+" shows one). "+
				"Example: Handle=qx4 Column=StateObject Lookup=state_object Preview=0.",
			[]prop{
				{name: "Handle", typ: "string", desc: "The handle holding the codes.", required: true},
				{name: "Column", typ: "string", desc: "The column holding the codes; optional when Lookup is given and the result has its code column."},
				{name: "Lookup", typ: "string", desc: "The lookup to decode with; optional when Column names it."},
				{name: "Add", typ: "string", desc: "Optional: which of the lookup's columns to add, comma-separated; default all."},
				propSaveAs, propAllowPartial, propPreview,
			},
			func(ctx context.Context, req *mcp.CallToolRequest, args toolArgs) (*opOutput, error) {
				return runDecode(ctx, cfg, pool, req, args)
			})
		add(opLookup, "Show a lookup",
			"Store a lookup's rows (a code table or a reviewed rollup mapping) under a handle, to read the mapping or join it to a result. Optional Search keeps rows with the text in any column. Example: Lookup=state_object.",
			[]prop{
				{name: "Lookup", typ: "string", desc: "The lookup, one of: " + lookupNames(cfg) + ".", required: true},
				{name: "Search", typ: "string", desc: "Optional text to look for in any column."},
				propSaveAs, propPreview,
			},
			func(ctx context.Context, req *mcp.CallToolRequest, args toolArgs) (*opOutput, error) {
				return runLookup(ctx, cfg, pool, args)
			})
		add(opListLookups, "List the lookups",
			"The code tables and rollup mappings the decode tool can apply: each lookup's name, what it decodes, its key, the columns it adds and where its rows come from.",
			nil,
			func(ctx context.Context, req *mcp.CallToolRequest, args toolArgs) (*opOutput, error) {
				return runListLookups(cfg)
			})
	}
}

func runDecode(ctx context.Context, cfg *config, pool *connPool, req *mcp.CallToolRequest, args toolArgs) (*opOutput, error) {
	in, err := singleInput(cfg, req, args, "Handle")
	if err != nil {
		return nil, err
	}
	l, col, err := pickLookup(cfg, in, args.str("Lookup"), args.str("Column"))
	if err != nil {
		return nil, err
	}
	dec, err := decodeInto(ctx, cfg, pool, in, l, col, splitList(args.str("Add")))
	if err != nil {
		return nil, err
	}
	lk, err := lookupRows(ctx, cfg, pool, l)
	if err != nil {
		return nil, err
	}
	out := &opOutput{rows: dec.rows, inputs: []*storedResult{in}, notes: dec.notes, typeSources: []*storedResult{renamedLookup(lk, l, dec.added)}}
	if len(in.display) > 0 {
		out.display = append(append([]string{}, in.display...), dec.added...)
	}
	return out, nil
}

func runLookup(ctx context.Context, cfg *config, pool *connPool, args toolArgs) (*opOutput, error) {
	name, err := args.required("Lookup")
	if err != nil {
		return nil, err
	}
	l := findLookup(cfg, name)
	if l == nil {
		return nil, fmt.Errorf("no lookup %q; lookups: %s", name, lookupNames(cfg))
	}
	lk, err := lookupRows(ctx, cfg, pool, l)
	if err != nil {
		return nil, err
	}
	search := strings.ToLower(strings.TrimSpace(args.str("Search")))
	rows := &calcRows{cols: append([]string{}, lk.Columns...)}
	for _, row := range lk.Rows {
		if search != "" {
			hit := false
			for _, c := range lk.Columns {
				if strings.Contains(strings.ToLower(scalarString(row[c])), search) {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		cp := make(map[string]any, len(row))
		for k, v := range row {
			cp[k] = v
		}
		rows.rows = append(rows.rows, cp)
	}
	notes := []string{fmt.Sprintf("lookup %s (%s): key %s", l.Name, l.source(), strings.Join(l.Key, ", "))}
	return &opOutput{rows: rows, typeSources: []*storedResult{lk}, notes: notes}, nil
}

func runListLookups(cfg *config) (*opOutput, error) {
	res := &queryResult{Columns: []string{"Lookup", "Decodes", "Key", "Adds", "Source", "Description"}}
	for _, l := range cfg.lookups {
		adds := strings.Join(l.Columns, ", ")
		if adds == "" {
			adds = "every non-key column"
		}
		res.Rows = append(res.Rows, map[string]any{
			"Lookup":      l.Name,
			"Decodes":     strings.Join(append([]string{l.code()}, l.Matches...), ", "),
			"Key":         strings.Join(l.Key, ", "),
			"Adds":        adds,
			"Source":      l.source(),
			"Description": strings.TrimSpace(l.Description),
		})
	}
	text, err := csvText(res)
	if err != nil {
		return nil, err
	}
	return &opOutput{scalar: &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}}, nil
}
