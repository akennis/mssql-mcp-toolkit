package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// dataTestConfig is a config with the data listener on, user header set, and
// a store holding nothing yet.
func dataTestConfig() *config {
	cfg := &config{
		transport: transportHTTP, httpAddr: "127.0.0.1:8090", httpAuthToken: "mcp-token", userHeader: "X-User-Id",
		toolPrefix: "sales", connString: "stub", queryTimeout: 5 * time.Second, maxOpenConns: 1,
		resultStore: true, storeMaxRows: 1000, storeMaxBytes: 1 << 24, storeUserBytes: 1 << 22, storeTTL: time.Hour,
		dataAddr: "127.0.0.1:8091", dataAuthToken: "data-token", dataURLTTL: 10 * time.Minute,
		dataURLBase: "http://127.0.0.1:8091",
	}
	cfg.ensureRuntime()
	return cfg
}

// putResult stores a result for owner and returns its handle.
func putResult(t *testing.T, cfg *config, owner string, r *storedResult) string {
	t.Helper()
	id, err := cfg.results.put(owner, r)
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	return id
}

// dataSampleResult has one of each kind of column the data route converts, and a
// hidden id.
func dataSampleResult() *storedResult {
	return &storedResult{
		Label:   "classes",
		Columns: []string{"PersonID", "Course", "Enrolled", "Avg", "Fee", "Start", "Stamp", "Offset", "Active", "Derived"},
		Types:   []string{"INT", "NVARCHAR", "INT", "FLOAT", "DECIMAL", "DATE", "DATETIME2", "DATETIMEOFFSET", "BIT", ""},
		Rows: []map[string]any{
			{"PersonID": int64(7), "Course": "Algebra", "Enrolled": int64(28), "Avg": 81.5, "Fee": "19.99",
				"Start": "2026-09-01T00:00:00Z", "Stamp": "2026-09-01T08:30:00.5Z", "Offset": "2026-09-01T08:30:00-04:00",
				"Active": true, "Derived": int64(3)},
			{"PersonID": int64(8), "Course": "Biology", "Enrolled": nil, "Avg": 77.0, "Fee": "4.50",
				"Start": "2026-09-02T00:00:00Z", "Stamp": "2026-09-02T09:00:00Z", "Offset": "2026-09-02T09:00:00Z",
				"Active": false, "Derived": int64(4)},
		},
		hidden: []string{"PersonID"},
	}
}

// fetchData runs one request through the data handler.
func fetchData(cfg *config, path, token, user string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8091"+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if user != "" {
		req.Header.Set("X-User-Id", user)
	}
	rec := httptest.NewRecorder()
	dataHandler(cfg).ServeHTTP(rec, req)
	return rec
}

// dataBody is a data response, decoded.
type dataBody struct {
	Handle    string       `json:"handle"`
	Label     string       `json:"label"`
	Columns   []dataColumn `json:"columns"`
	Rows      [][]any      `json:"rows"`
	RowCount  int          `json:"row_count"`
	Truncated bool         `json:"truncated"`
	TruncNote string       `json:"trunc_note"`
	Notes     []string     `json:"notes"`
	Expires   string       `json:"expires"`
	Error     string       `json:"error"`
}

func decodeData(t *testing.T, rec *httptest.ResponseRecorder) (dataBody, map[string]any) {
	t.Helper()
	var b dataBody
	raw := rec.Body.Bytes()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decoding %q: %v", raw, err)
	}
	// An error body's columns are names, not column objects.
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(raw, &b); err != nil {
			t.Fatalf("decoding %q: %v", raw, err)
		}
	}
	return b, m
}

func TestDataRouteServesTheRowsWithKinds(t *testing.T) {
	cfg := dataTestConfig()
	h := putResult(t, cfg, "user:alice", dataSampleResult())
	capID, _, _ := cfg.dataCaps.mint("user:alice", h)

	rec := fetchData(cfg, "/data/"+capID, "data-token", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q", ct)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers = %v", rec.Header())
	}
	b, _ := decodeData(t, rec)
	if b.Handle != h || b.Label != "classes" || b.RowCount != 2 || len(b.Rows) != 2 || b.Truncated {
		t.Fatalf("body = %+v", b)
	}
	wantKinds := map[string]string{
		"Course": "string", "Enrolled": "integer", "Avg": "float", "Fee": "decimal", "Start": "date",
		"Stamp": "datetime", "Offset": "datetimeoffset", "Active": "boolean", "Derived": "integer",
	}
	if len(b.Columns) != len(wantKinds) {
		t.Fatalf("columns = %+v, want the %d visible ones (no hidden PersonID)", b.Columns, len(wantKinds))
	}
	idx := map[string]int{}
	for i, c := range b.Columns {
		idx[c.Name] = i
		if wantKinds[c.Name] != c.Kind {
			t.Errorf("column %s kind = %q, want %q", c.Name, c.Kind, wantKinds[c.Name])
		}
	}
	row := b.Rows[0]
	for col, want := range map[string]any{
		"Course": "Algebra", "Enrolled": 28.0, "Avg": 81.5, "Fee": "19.99", "Start": "2026-09-01",
		"Stamp": "2026-09-01T08:30:00.5", "Offset": "2026-09-01T08:30:00-04:00", "Active": true,
	} {
		if got := row[idx[col]]; got != want {
			t.Errorf("row 0 %s = %#v, want %#v", col, got, want)
		}
	}
	if got := b.Rows[1][idx["Enrolled"]]; got != nil {
		t.Errorf("NULL came back as %#v", got)
	}
}

func TestDataRouteColumnsNarrowAndRefuse(t *testing.T) {
	cfg := dataTestConfig()
	h := putResult(t, cfg, "user:alice", dataSampleResult())
	capID, _, _ := cfg.dataCaps.mint("user:alice", h)

	rec := fetchData(cfg, "/data/"+capID+"?columns=course,ENROLLED,course", "data-token", "alice")
	b, _ := decodeData(t, rec)
	if rec.Code != 200 || len(b.Columns) != 2 || b.Columns[0].Name != "Course" || b.Columns[1].Name != "Enrolled" {
		t.Fatalf("narrowed: %d %+v", rec.Code, b.Columns)
	}
	if len(b.Rows[0]) != 2 {
		t.Errorf("row = %v, want two values", b.Rows[0])
	}

	for _, c := range []struct{ q, want string }{
		{"Nope", `column "Nope" is not in`},
		{"personid", "an id kept only to be passed on"},
	} {
		rec := fetchData(cfg, "/data/"+capID+"?columns="+c.q, "data-token", "alice")
		_, m := decodeData(t, rec)
		if rec.Code != http.StatusBadRequest || !strings.Contains(m["error"].(string), c.want) {
			t.Errorf("columns=%s: %d %v", c.q, rec.Code, m)
		}
		cols, _ := m["columns"].([]any)
		if len(cols) != 9 {
			t.Errorf("columns=%s: listed %v, want the 9 visible columns", c.q, cols)
		}
	}
}

func TestDataRouteChecksAllThree(t *testing.T) {
	cfg := dataTestConfig()
	h := putResult(t, cfg, "user:alice", dataSampleResult())
	capID, _, _ := cfg.dataCaps.mint("user:alice", h)
	path := "/data/" + capID

	for _, c := range []struct {
		name, path, token, user string
		want                    int
	}{
		{"right token, cap and user", path, "data-token", "alice", 200},
		{"no token", path, "", "alice", 401},
		{"the MCP token", path, "mcp-token", "alice", 401},
		{"wrong token", path, "nope", "alice", 401},
		{"no user header", path, "data-token", "", 404},
		{"another user", path, "data-token", "bob", 404},
		{"unknown cap", "/data/AAAAAAAAAAAAAAAAAAAAAA", "data-token", "alice", 404},
		{"malformed cap", "/data/short", "data-token", "alice", 404},
		{"other path", "/", "data-token", "alice", 404},
	} {
		rec := fetchData(cfg, c.path, c.token, c.user)
		if rec.Code != c.want {
			t.Errorf("%s: status %d, want %d (%s)", c.name, rec.Code, c.want, rec.Body)
		}
	}
	// The missing and the someone-else's capability read the same.
	a := fetchData(cfg, "/data/AAAAAAAAAAAAAAAAAAAAAA", "data-token", "alice").Body.String()
	b := fetchData(cfg, path, "data-token", "bob").Body.String()
	if a != b {
		t.Errorf("unknown and foreign capabilities differ:\n%s\n%s", a, b)
	}
}

func TestDataRouteRefusesBadHostAndMethod(t *testing.T) {
	cfg := dataTestConfig()
	h := putResult(t, cfg, "user:alice", dataSampleResult())
	capID, _, _ := cfg.dataCaps.mint("user:alice", h)

	req := httptest.NewRequest(http.MethodGet, "http://evil.example:8091/data/"+capID, nil)
	req.Header.Set("Authorization", "Bearer data-token")
	req.Header.Set("X-User-Id", "alice")
	rec := httptest.NewRecorder()
	dataHandler(cfg).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("non-loopback Host: %d, want 403", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8091/data/"+capID, nil)
	req.Header.Set("Authorization", "Bearer data-token")
	req.Header.Set("X-User-Id", "alice")
	rec = httptest.NewRecorder()
	dataHandler(cfg).ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d, want 405", rec.Code)
	}

	req = httptest.NewRequest(http.MethodHead, "http://localhost:8091/data/"+capID, nil)
	req.Header.Set("Authorization", "Bearer data-token")
	req.Header.Set("X-User-Id", "alice")
	rec = httptest.NewRecorder()
	dataHandler(cfg).ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.Len() != 0 {
		t.Errorf("HEAD: %d with %d bytes, want 200 and no body", rec.Code, rec.Body.Len())
	}
}

func TestDataRouteExpiryAndEviction(t *testing.T) {
	cfg := dataTestConfig()
	now := time.Now()
	cfg.dataCaps.now = func() time.Time { return now }
	h := putResult(t, cfg, "user:alice", dataSampleResult())
	capID, _, _ := cfg.dataCaps.mint("user:alice", h)

	now = now.Add(10*time.Minute - time.Second)
	if rec := fetchData(cfg, "/data/"+capID, "data-token", "alice"); rec.Code != 200 {
		t.Fatalf("before expiry: %d", rec.Code)
	}
	// Reusable until it expires.
	if rec := fetchData(cfg, "/data/"+capID, "data-token", "alice"); rec.Code != 200 {
		t.Fatalf("second fetch: %d", rec.Code)
	}
	now = now.Add(time.Second)
	if rec := fetchData(cfg, "/data/"+capID, "data-token", "alice"); rec.Code != 404 {
		t.Errorf("at expiry: %d, want 404", rec.Code)
	}

	// A capability never outlives its handle.
	cap2, _, _ := cfg.dataCaps.mint("user:alice", h)
	cfg.results.mu.Lock()
	r := cfg.results.users["user:alice"].byID[h]
	cfg.results.dropLocked(r)
	cfg.results.mu.Unlock()
	rec := fetchData(cfg, "/data/"+cap2, "data-token", "alice")
	_, m := decodeData(t, rec)
	if rec.Code != 404 || !strings.Contains(m["error"].(string), "run the query that produced it again") {
		t.Errorf("evicted handle: %d %v", rec.Code, m)
	}
}

func TestDataRouteCarriesTruncation(t *testing.T) {
	cfg := dataTestConfig()
	r := dataSampleResult()
	r.Truncated, r.TruncNote, r.Notes = true, "stopped at 2 rows", []string{"a cell was cut"}
	h := putResult(t, cfg, "user:alice", r)
	capID, _, _ := cfg.dataCaps.mint("user:alice", h)
	b, _ := decodeData(t, fetchData(cfg, "/data/"+capID, "data-token", "alice"))
	if !b.Truncated || b.TruncNote != "stopped at 2 rows" || len(b.Notes) != 1 || b.Expires == "" {
		t.Errorf("body = %+v", b)
	}
}

func TestDataRouteSharedOwnerWithoutUserHeader(t *testing.T) {
	cfg := dataTestConfig()
	cfg.userHeader = ""
	h := putResult(t, cfg, sharedCaller, dataSampleResult())
	capID, _, _ := cfg.dataCaps.mint(sharedCaller, h)
	if rec := fetchData(cfg, "/data/"+capID, "data-token", ""); rec.Code != 200 {
		t.Errorf("shared owner: %d %s", rec.Code, rec.Body)
	}
}

func TestDataCapsPerOwnerLimit(t *testing.T) {
	s := newDataCapStore(time.Hour)
	base := time.Now()
	n := 0
	s.now = func() time.Time { n++; return base.Add(time.Duration(n) * time.Millisecond) }
	first, _, _ := s.mint("user:a", "qx1")
	for i := 0; i < dataCapsPerOwner; i++ {
		if _, _, err := s.mint("user:a", "qx1"); err != nil {
			t.Fatal(err)
		}
	}
	other, _, _ := s.mint("user:b", "qx1")
	if got := s.len(); got != dataCapsPerOwner+1 {
		t.Errorf("live = %d, want %d (a's cap plus b's one)", got, dataCapsPerOwner+1)
	}
	if _, ok := s.lookup(first); ok {
		t.Error("the oldest capability survived past the per-owner cap")
	}
	if _, ok := s.lookup(other); !ok {
		t.Error("another owner's capability was pushed out")
	}
	if !dataCapPattern.MatchString(first) {
		t.Errorf("capability %q does not match the path pattern", first)
	}
}

func TestDurationWords(t *testing.T) {
	for d, want := range map[time.Duration]string{
		10 * time.Minute: "10 minutes", time.Minute: "1 minute", time.Hour: "1 hour",
		2 * time.Hour: "2 hours", 90 * time.Second: "90 seconds",
	} {
		if got := durationWords(d); got != want {
			t.Errorf("durationWords(%s) = %q, want %q", d, got, want)
		}
	}
}

// --- configuration ---

func writeToken(t *testing.T, dir, name, token string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDataFlags(t *testing.T) {
	dir := t.TempDir()
	mcpTok := writeToken(t, dir, "mcp", "mcp-token")
	dataTok := writeToken(t, dir, "data", "data-token")
	sameTok := writeToken(t, dir, "same", "mcp-token")
	base := []string{"--conn-string", "sqlserver://h?database=d", "--tool-prefix", "sales"}
	httpBase := append(append([]string{}, base...), "--transport", "http", "--http-addr", "127.0.0.1:8090", "--http-auth-token-file", mcpTok, "--user-header", "X-User-Id")

	ok, err := loadConfig(append(append([]string{}, httpBase...), "--data-addr", "127.0.0.1:8091", "--data-auth-token-file", dataTok, "--data-plot-tool", "plot_plot"))
	if err != nil {
		t.Fatalf("valid flags: %v", err)
	}
	if ok.dataAddr != "127.0.0.1:8091" || ok.dataAuthToken != "data-token" || ok.dataURLBase != "http://127.0.0.1:8091" || ok.dataURLTTL != defaultDataURLTTL {
		t.Errorf("config = %+v", ok)
	}

	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"stdio without token", append(append([]string{}, base...), "--data-addr", "127.0.0.1:8091"), "needs --data-auth-token-file"},
		{"ttl without addr", append(append([]string{}, httpBase...), "--data-url-ttl", "5m"), "--data-url-ttl needs --data-addr"},
		{"token without addr", append(append([]string{}, httpBase...), "--data-auth-token-file", dataTok), "needs --data-addr"},
		{"no token", append(append([]string{}, httpBase...), "--data-addr", "127.0.0.1:8091"), "needs --data-auth-token-file"},
		{"routable", append(append([]string{}, httpBase...), "--data-addr", "0.0.0.0:8091", "--data-auth-token-file", dataTok), "--data-addr host must be a loopback"},
		{"port 0", append(append([]string{}, httpBase...), "--data-addr", "127.0.0.1:0", "--data-auth-token-file", dataTok), "fixed port"},
		{"same port as MCP", append(append([]string{}, httpBase...), "--data-addr", "localhost:8090", "--data-auth-token-file", dataTok), "same port as --http-addr"},
		{"same token", append(append([]string{}, httpBase...), "--data-addr", "127.0.0.1:8091", "--data-auth-token-file", sameTok), "same token"},
		{"store off", append(append([]string{}, httpBase...), "--result-store=false", "--data-addr", "127.0.0.1:8091", "--data-auth-token-file", dataTok), "needs --result-store"},
		{"bad ttl", append(append([]string{}, httpBase...), "--data-addr", "127.0.0.1:8091", "--data-auth-token-file", dataTok, "--data-url-ttl", "0s"), "--data-url-ttl must be positive"},
		{"bad base", append(append([]string{}, httpBase...), "--data-addr", "127.0.0.1:8091", "--data-auth-token-file", dataTok, "--data-url-base", "ftp://x"), "--data-url-base must be"},
		{"base with query", append(append([]string{}, httpBase...), "--data-addr", "127.0.0.1:8091", "--data-auth-token-file", dataTok, "--data-url-base", "http://x/?a=1"), "--data-url-base must be"},
		{"bad tool name", append(append([]string{}, httpBase...), "--data-addr", "127.0.0.1:8091", "--data-auth-token-file", dataTok, "--data-plot-tool", "plot tool"), "not a tool name"},
		{"missing token file", append(append([]string{}, httpBase...), "--data-addr", "127.0.0.1:8091", "--data-auth-token-file", filepath.Join(dir, "nope")), "--data-auth-token-file:"},
	} {
		_, err := loadConfig(c.args)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}

	// Under stdio: allowed, with no MCP port to clash with.
	stdio, err := loadConfig(append(append([]string{}, base...), "--data-addr", "127.0.0.1:8090", "--data-auth-token-file", dataTok))
	if err != nil || stdio.transport != transportStdio || stdio.dataAddr != "127.0.0.1:8090" {
		t.Errorf("stdio: %v %+v", err, stdio)
	}

	withBase, err := loadConfig(append(append([]string{}, httpBase...), "--data-addr", "127.0.0.1:8091", "--data-auth-token-file", dataTok, "--data-url-base", "http://data.local:9000/"))
	if err != nil || withBase.dataURLBase != "http://data.local:9000" {
		t.Errorf("base: %v %q", err, withBase.dataURLBase)
	}
}

// --- end to end, over real listeners ---

// The flow a plot server sees: alice mints a URL through MCP, the URL serves
// her rows with the data token and her header, and bob, with the same URL and
// token, gets nothing.
func TestDataURLEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	specs, err := loadQueryTools(writeQueryToolsFile(t, handleTools), builtinToolNames("sales"))
	if err != nil {
		t.Fatal(err)
	}
	addr := reserveLoopbackPort(t)
	dataAddr := reserveLoopbackPort(t)
	cfg := &config{
		transport: transportHTTP, httpAddr: addr, httpAuthToken: "s3cret", userHeader: "X-User-Id",
		toolPrefix: "sales", connString: "stub", queryTimeout: 5 * time.Second, maxOpenConns: 1,
		maxRows: 200, queryTools: specs,
		resultStore: true, storeMaxRows: 1000, storeMaxBytes: 1 << 24, storeUserBytes: 1 << 22, storeTTL: time.Hour,
		dataAddr: dataAddr, dataAuthToken: "data-token", dataURLTTL: time.Minute, dataURLBase: "http://" + dataAddr,
		dataPlotTool: "plot_plot",
	}
	go serveHTTP(ctx, cfg, oneServer(cfg, newServer(cfg, openStub(t), nil)))
	waitForListener(t, addr)
	waitForListener(t, dataAddr)

	alice := connectAs(t, ctx, addr, "alice")
	bob := connectAs(t, ctx, addr, "bob")

	init := alice.InitializeResult()
	if init == nil || !strings.Contains(init.Instructions, "sales_data_url") || !strings.Contains(init.Instructions, "plot_plot") {
		t.Errorf("instructions do not name the data_url and plot tools: %v", init)
	}

	h := handleOf(t, callQueryTool(t, alice, "roster", nil))
	res := callQueryTool(t, alice, "sales_data_url", map[string]any{"Handle": h})
	if res.IsError {
		t.Fatalf("data_url: %s", contentText(res))
	}
	text := contentText(res)
	var u string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "http://"+dataAddr+"/data/") {
			u = line
		}
	}
	if u == "" || !strings.Contains(text, "plot_plot") || !strings.Contains(text, "1 minute") {
		t.Fatalf("reply has no data URL or names: %s", text)
	}

	get := func(user, token string) (int, string) {
		req, _ := http.NewRequest(http.MethodGet, u+"?columns=first,last", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if user != "" {
			req.Header.Set("X-User-Id", user)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := get("alice", "data-token"); code != 200 || !strings.Contains(body, `"name":"first"`) {
		t.Errorf("alice: %d %s", code, body)
	}
	if code, _ := get("bob", "data-token"); code != 404 {
		t.Errorf("bob with alice's URL: %d, want 404", code)
	}
	if code, _ := get("alice", "s3cret"); code != 401 {
		t.Errorf("the MCP token on the data listener: %d, want 401", code)
	}

	// Bob cannot mint for alice's handle, and the data token does not open
	// the MCP listener.
	if res := callQueryTool(t, bob, "sales_data_url", map[string]any{"Handle": h}); !res.IsError || !strings.Contains(contentText(res), "unknown handle") {
		t.Errorf("bob minting alice's handle: %v %s", res.IsError, contentText(res))
	}
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr, strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer data-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("data token on the MCP listener: %d, want 401", resp.StatusCode)
	}
}

// Under stdio the data listener runs on its own beside the stdio session, and
// serves the one local owner's handles with no user header.
func TestDataListenerUnderStdio(t *testing.T) {
	dataAddr := reserveLoopbackPort(t)
	cfg := dataTestConfig()
	cfg.transport, cfg.httpAddr, cfg.httpAuthToken, cfg.userHeader = transportStdio, "", "", ""
	cfg.dataAddr, cfg.dataURLBase = dataAddr, "http://"+dataAddr
	h := putResult(t, cfg, localCaller, dataSampleResult())
	capID, _, _ := cfg.dataCaps.mint(localCaller, h)

	stop, err := startDataListener(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	waitForListener(t, dataAddr)

	get := func(token string) int {
		req, _ := http.NewRequest(http.MethodGet, dataURLFor(cfg, capID), nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := get("data-token"); code != 200 {
		t.Errorf("local owner: %d, want 200", code)
	}
	if code := get("nope"); code != 401 {
		t.Errorf("wrong token: %d, want 401", code)
	}
	// A second copy of the server cannot take the same port.
	if _, err := startDataListener(cfg); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("second listener: %v", err)
	}
}
