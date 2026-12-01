package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The data listener: a stored result's rows, for a plot server.
//
// --data-addr opens one more loopback listener beside the MCP ones. It speaks
// plain HTTP, not MCP, and answers one request: GET /data/<capability>, with
// the rows of the handle the capability was minted for. Three checks guard it,
// and all three must pass:
//
//  1. "Authorization: Bearer <token>" with the --data-auth-token-file token.
//     The MCP token is not accepted here, and this one is not accepted on the
//     MCP listeners, so a server that can read rows cannot run queries.
//  2. A live capability, minted by <prefix>_data_url (see datacaps.go).
//  3. The --user-header value equal to the user the capability was minted
//     for, so a URL from one user's chat is useless in another's.
//
// A failure of 2 or 3 gets the same 404, so the reply says nothing about which
// capabilities exist; the log says which check failed.

// dataPathPrefix is where capabilities are served.
const dataPathPrefix = "/data/"

// dataCapPattern is what a capability looks like in a path.
var dataCapPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)

// dataURLToolName is the name of the tool that mints data URLs.
func dataURLToolName(cfg *config) string { return prefixedName(cfg, dataURLToolSuffix) }

// dataOn reports whether the data listener and <prefix>_data_url are in use.
func (cfg *config) dataOn() bool { return cfg.dataAddr != "" && cfg.handlesOn() }

// dataURLFor is the URL a capability is fetched from.
func dataURLFor(cfg *config, id string) string {
	return strings.TrimRight(cfg.dataURLBase, "/") + dataPathPrefix + id
}

// --- the tool ---

// registerDataURLTool adds <prefix>_data_url to a server. server is the
// {server} this server's tools are called under, for the text of its reply.
func registerDataURLTool(mcpServer *mcp.Server, cfg *config, server string) {
	name := dataURLToolName(cfg)
	plot := "the plot tool"
	if cfg.dataPlotTool != "" {
		plot = cfg.dataPlotTool
	}
	mcpServer.AddTool(&mcp.Tool{
		Name:  name,
		Title: "Get a data URL for a stored result",
		Description: fmt.Sprintf("Make a short-lived URL from which %s can read a stored result's rows, to chart it. "+
			"Give the handle (qx4); pass the URL it returns to %s as DataURL. The URL works only for you and only for %s.",
			plot, plot, durationWords(cfg.dataURLTTL)),
		InputSchema: objectSchema(
			prop{name: "Handle", typ: "string", desc: "The handle to share, as shown on the result (qx4).", required: true},
		),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return handleDataURL(cfg, req, server, plot)
	})
}

func handleDataURL(cfg *config, req *mcp.CallToolRequest, server, plot string) (*mcp.CallToolResult, error) {
	args, err := readArgs(req, "Handle")
	if err != nil {
		return toolErrorf("%v", err)
	}
	id, err := args.required("Handle")
	if err != nil {
		return toolErrorf("%v", err)
	}
	rs, err := callerHandles(cfg, req, true, id)
	if err != nil {
		return toolErrorf("%v", err)
	}
	r := rs[0]
	owner, _ := callerOf(cfg, req)
	capID, expires, err := cfg.dataCaps.mint(owner, r.ID)
	if err != nil {
		return toolErrorf("could not make a data URL: %v", err)
	}
	u := dataURLFor(cfg, capID)
	cols := r.visibleColumns()

	var b strings.Builder
	what := r.ID
	if r.Label != "" {
		what += " (" + r.Label + ")"
	}
	fmt.Fprintf(&b, "Data URL for %s · %d rows · %d columns: %s\n", what, len(r.Rows), len(cols), strings.Join(cols, ", "))
	b.WriteString(u + "\n")
	fmt.Fprintf(&b, "Valid for %s (until %s UTC), and only for your user. Pass it to %s as DataURL, with the columns to chart; never copy rows into a chart.\n",
		durationWords(cfg.dataURLTTL), expires.UTC().Format("15:04"), plot)
	if r.Truncated {
		fmt.Fprintf(&b, "Note: %s is truncated (%s), so a chart of it shows only the rows stored; %s refuses it unless you pass AllowPartial=true.\n", r.ID, r.TruncNote, plot)
	}
	for _, n := range r.Notes {
		b.WriteString("Note: " + n + "\n")
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: strings.TrimRight(b.String(), "\n")}},
		StructuredContent: map[string]any{
			"handle":    r.ID,
			"url":       u,
			"expires":   expires.UTC().Format(time.RFC3339),
			"columns":   cols,
			"rows":      len(r.Rows),
			"truncated": r.Truncated,
		},
	}, nil
}

// durationWords is d the way a reply says it: "10 minutes", "1 hour", "90 seconds".
func durationWords(d time.Duration) string {
	plural := func(n int64, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return fmt.Sprintf("%d %ss", n, unit)
	}
	switch {
	case d >= time.Hour && d%time.Hour == 0:
		return plural(int64(d/time.Hour), "hour")
	case d >= time.Minute && d%time.Minute == 0:
		return plural(int64(d/time.Minute), "minute")
	default:
		return plural(int64(d.Round(time.Second)/time.Second), "second")
	}
}

// --- the listener ---

// dataHandler is the data listener's whole handler: the Host guard, the
// token, then the route.
func dataHandler(cfg *config) http.Handler {
	cfg.ensureRuntime()
	var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		serveData(cfg, w, req)
	})
	h = requireBearer(h, cfg.dataAuthToken)
	h = requireLoopbackHost(h)
	return logDataRequests(h, cfg)
}

// requireLoopbackHost refuses a request whose Host is not a loopback name,
// the DNS-rebinding guard the SDK gives the MCP listeners.
func requireLoopbackHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !isLoopbackHost(req.Host) {
			http.Error(w, "forbidden: the Host header is not a loopback address", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, req)
	})
}

// isLoopbackHost reports whether a Host header names this machine's loopback.
func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// dataRefusal is the one 404 a missing, expired or someone else's capability
// gets.
func dataRefusal(cfg *config) string {
	return fmt.Sprintf("this data URL is unknown or has expired; call %s again for a new one", dataURLToolName(cfg))
}

func serveData(cfg *config, w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeDataError(w, http.StatusMethodNotAllowed, "only GET and HEAD are served here", nil)
		return
	}
	id, ok := strings.CutPrefix(req.URL.Path, dataPathPrefix)
	if !ok || !dataCapPattern.MatchString(id) {
		writeDataError(w, http.StatusNotFound, dataRefusal(cfg), nil)
		return
	}
	c, ok := cfg.dataCaps.lookup(id)
	if !ok {
		log.Printf("data: refused %s: no such capability (never minted, expired, or replaced)", redactCap(id))
		writeDataError(w, http.StatusNotFound, dataRefusal(cfg), nil)
		return
	}
	owner, ok := ownerFromHeader(cfg, req.Header)
	if !ok || owner != c.owner {
		log.Printf("data: refused %s: minted for %s, requested by %s", redactCap(id), c.owner, ownerOrNone(owner, ok))
		writeDataError(w, http.StatusNotFound, dataRefusal(cfg), nil)
		return
	}
	r, err := cfg.results.get(owner, c.handle)
	if err != nil {
		writeDataError(w, http.StatusNotFound, fmt.Sprintf("handle %s has expired or been dropped; run the query that produced it again", c.handle), nil)
		return
	}
	cols, err := dataColumns(r, req.URL.Query())
	if err != nil {
		writeDataError(w, http.StatusBadRequest, err.Error(), r.visibleColumns())
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	if req.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := writeDataBody(w, r, cols, c.expires); err != nil {
		log.Printf("data: writing %s for %s: %v", r.ID, redactCap(id), err)
	}
}

// ownerOrNone names an owner for the log.
func ownerOrNone(owner string, ok bool) string {
	if !ok {
		return "no user (the user header was missing)"
	}
	return owner
}

// redactCap is a capability as the log shows it: enough to tell two apart,
// not enough to use.
func redactCap(id string) string {
	if len(id) < 4 {
		return "cap …"
	}
	return "cap " + id[:4] + "…"
}

// dataColumns resolves the columns query parameter against r's visible
// columns; without it, every visible column.
func dataColumns(r *storedResult, q url.Values) ([]string, error) {
	visible := r.visibleColumns()
	raw := strings.Join(q["columns"], ",")
	want := splitList(raw)
	if len(want) == 0 {
		return visible, nil
	}
	for _, w := range want {
		for _, h := range r.hidden {
			if strings.EqualFold(h, w) {
				return nil, fmt.Errorf("column %q is an id kept only to be passed on as %s.%s; it cannot be charted", w, r.ID, h)
			}
		}
	}
	cols, err := resolveColumns(want, visible, "in "+r.ID)
	if err != nil {
		return nil, err
	}
	// A column named twice is sent once.
	seen := map[string]bool{}
	out := cols[:0:0]
	for _, c := range cols {
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out, nil
}

// writeDataError writes {"error": msg} with status, plus the visible columns
// when a column was refused.
func writeDataError(w http.ResponseWriter, status int, msg string, columns []string) {
	body := map[string]any{"error": msg}
	if columns != nil {
		body["columns"] = columns
	}
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// dataColumn is one column of a data response.
type dataColumn struct {
	Name    string `json:"name"`
	SQLType string `json:"sql_type"`
	Kind    string `json:"kind"`
}

// dataHeader is a data response without its rows, which are streamed after
// it.
type dataHeader struct {
	Handle    string       `json:"handle"`
	Label     string       `json:"label"`
	Columns   []dataColumn `json:"columns"`
	RowCount  int          `json:"row_count"`
	Truncated bool         `json:"truncated"`
	TruncNote string       `json:"trunc_note"`
	Notes     []string     `json:"notes"`
	Expires   string       `json:"expires"`
}

// writeDataBody streams r's rows, cols only, as one JSON object, one row at
// a time, so a large result is not built twice in memory.
func writeDataBody(w http.ResponseWriter, r *storedResult, cols []string, expires time.Time) error {
	kinds := make([]string, len(cols))
	head := dataHeader{
		Handle:    r.ID,
		Label:     r.Label,
		Columns:   make([]dataColumn, len(cols)),
		RowCount:  len(r.Rows),
		Truncated: r.Truncated,
		TruncNote: r.TruncNote,
		Notes:     append([]string{}, r.Notes...),
		Expires:   expires.UTC().Format(time.RFC3339),
	}
	for i, c := range cols {
		t := r.typeOf(c)
		kinds[i] = dataKind(t, r.Rows, c)
		head.Columns[i] = dataColumn{Name: c, SQLType: t, Kind: kinds[i]}
	}
	hb, err := json.Marshal(head)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(w, 64<<10)
	// The header object, reopened to append the rows: {"handle":…,"rows":[…]}.
	bw.Write(hb[:len(hb)-1])
	bw.WriteString(`,"rows":[`)
	row := make([]any, len(cols))
	for i, m := range r.Rows {
		for j, c := range cols {
			row[j] = dataValue(m[c], kinds[j])
		}
		rb, err := json.Marshal(row)
		if err != nil {
			// A value JSON cannot hold (a NaN from a calc) is sent as null
			// rather than failing the whole response.
			for j := range row {
				if _, err := json.Marshal(row[j]); err != nil {
					row[j] = nil
				}
			}
			if rb, err = json.Marshal(row); err != nil {
				return err
			}
		}
		if i > 0 {
			bw.WriteByte(',')
		}
		bw.Write(rb)
	}
	bw.WriteString("]}\n")
	return bw.Flush()
}

// dataKind is how the plot server should read a column: from its SQL type, or
// for a derived column with no type, from its first value.
func dataKind(sqlType string, rows []map[string]any, col string) string {
	t := strings.ToUpper(strings.TrimSpace(sqlType))
	if i := strings.IndexByte(t, '('); i >= 0 {
		t = strings.TrimSpace(t[:i])
	}
	switch t {
	case "TINYINT", "SMALLINT", "INT", "BIGINT":
		return "integer"
	case "FLOAT", "REAL":
		return "float"
	case "DECIMAL", "NUMERIC", "MONEY", "SMALLMONEY":
		return "decimal"
	case "DATE":
		return "date"
	case "DATETIME", "DATETIME2", "SMALLDATETIME":
		return "datetime"
	case "DATETIMEOFFSET":
		return "datetimeoffset"
	case "BIT":
		return "boolean"
	case "":
		for _, m := range rows {
			switch m[col].(type) {
			case nil:
				continue
			case int, int8, int16, int32, int64, uint8, uint16, uint32, uint64:
				return "integer"
			case float32, float64:
				return "float"
			case bool:
				return "boolean"
			default:
				return "string"
			}
		}
	}
	return "string"
}

// dataValue is one stored value as a data response carries it. Stored
// timestamps are RFC 3339 strings; a date loses its time and a datetime its
// offset (SQL Server's DATETIME has none; the driver reports it as UTC).
func dataValue(v any, kind string) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	switch kind {
	case "date":
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.Format(time.DateOnly)
		}
	case "datetime":
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.Format("2006-01-02T15:04:05.999999999")
		}
	}
	return s
}

// logDataRequests writes one line per data request under --http-log, with
// the capability redacted: the log is not a place for working secrets.
func logDataRequests(next http.Handler, cfg *config) http.Handler {
	if !cfg.httpLog {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(recorder, req)
		path := req.URL.Path
		if id, ok := strings.CutPrefix(path, dataPathPrefix); ok {
			path = dataPathPrefix + redactCap(id)
		}
		user := ""
		if cfg.userHeader != "" {
			who := strings.TrimSpace(req.Header.Get(cfg.userHeader))
			if who == "" {
				who = "-"
			}
			user = " user=" + who
		}
		log.Printf("http %s %s host=%s server=data%s -> %d (held %s)",
			req.Method, path, req.Host, user, recorder.status, time.Since(start).Round(time.Millisecond))
	})
}

// --- configuration ---

// checkDataFlags validates the --data-* flags after the rest of the
// configuration, since it needs the transport, the token and the group ports.
func checkDataFlags(cfg *config, fs *flag.FlagSet, addr, tokenFile string) error {
	if strings.TrimSpace(addr) == "" {
		// The other --data-* flags tune a listener only --data-addr opens.
		for _, name := range []string{"data-auth-token-file", "data-url-ttl", "data-url-base", "data-plot-tool"} {
			if isFlagSet(fs, name) {
				return fmt.Errorf("--%s needs --data-addr: without it there is no data listener", name)
			}
		}
		return nil
	}
	if !cfg.resultStore {
		return errors.New("--data-addr needs --result-store: data URLs serve stored results by their handles")
	}
	a, err := localhostAddrFor("--data-addr", addr)
	if err != nil {
		return err
	}
	_, portStr, _ := net.SplitHostPort(a)
	port, _ := strconv.Atoi(portStr)
	if port == 0 {
		return errors.New("--data-addr needs a fixed port: data URLs carry it, so it cannot be chosen at random (0)")
	}
	// No MCP listener may share the port. Under stdio there is none.
	if _, basePort, err := net.SplitHostPort(cfg.httpAddr); cfg.transport == transportHTTP && err == nil && basePort == portStr {
		return fmt.Errorf("--data-addr %s uses the same port as --http-addr; give the data listener a port of its own", a)
	}
	for _, g := range cfg.queryToolGroups {
		if g.resolvedPort == port {
			return fmt.Errorf("--data-addr %s uses the same port as group %q; give the data listener a port of its own", a, g.Name)
		}
	}
	if strings.TrimSpace(tokenFile) == "" {
		return errors.New("--data-addr needs --data-auth-token-file: the data listener refuses any request without its own bearer token")
	}
	token, err := readTokenFile("--data-auth-token-file", tokenFile)
	if err != nil {
		return err
	}
	if cfg.httpAuthToken != "" && token == cfg.httpAuthToken {
		return errors.New("--data-auth-token-file holds the same token as --http-auth-token-file; use a different one, so a server that can read rows cannot also run queries")
	}
	if cfg.dataURLTTL <= 0 {
		return fmt.Errorf("--data-url-ttl must be positive, got %s", cfg.dataURLTTL)
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.dataURLBase), "/")
	if base == "" {
		base = "http://" + a
	} else {
		u, err := url.Parse(base)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return fmt.Errorf("--data-url-base must be an absolute http(s) URL with no query, fragment or user, got %q", cfg.dataURLBase)
		}
	}
	cfg.dataPlotTool = strings.TrimSpace(cfg.dataPlotTool)
	if cfg.dataPlotTool != "" && !toolNamePattern.MatchString(cfg.dataPlotTool) {
		return fmt.Errorf("--data-plot-tool %q is not a tool name (letters, digits, _ and -, up to 64)", cfg.dataPlotTool)
	}
	cfg.dataAddr, cfg.dataAuthToken, cfg.dataURLBase = a, token, base
	return nil
}
