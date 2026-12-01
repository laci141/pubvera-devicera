package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/laci141/medical-device-intelligence/internal/cliutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// These tests talk to /mcp with the official SDK's own CLIENT, through
// NewServeHandler, so they measure what a real MCP host sees. Dispatch is
// replaced by a stub (apiDispatch), so no command runs and nothing goes
// upstream.

// The two notice sentences, written out here rather than taken from mcp.go so
// a change to either side fails a test.
const (
	mcpWantOK   = "✅ RESULT — public records from FDA, ClinicalTrials.gov and PubMed. Not medical advice and not a safety verdict; absence of records is not evidence of safety."
	mcpWantNone = "ℹ️ NO RECORDS — no public record matched this device name. Try a more general or a different device name. Absence of records is not evidence of safety."
)

// mcpTestLastUpdated is what the stubbed openFDA freshness probe returns.
const mcpTestLastUpdated = "2026-11-28"

// dispatchStub replaces apiDispatch: it records every argv and answers with a
// fixed exit code, stdout and stderr. A call whose argv contains blockOn waits
// on release (after signalling entered) before it answers.
type dispatchStub struct {
	mu     sync.Mutex
	calls  [][]string
	code   int
	stdout string
	stderr string

	blockOn string
	entered chan struct{}
	release chan struct{}
}

func (s *dispatchStub) dispatch(ctx context.Context, stdout, stderr io.Writer, argv []string) int {
	s.mu.Lock()
	s.calls = append(s.calls, append([]string(nil), argv...))
	block := false
	if s.blockOn != "" {
		for _, a := range argv {
			if a == s.blockOn {
				block = true
			}
		}
	}
	s.mu.Unlock()
	if block {
		s.entered <- struct{}{}
		select {
		case <-s.release:
		case <-ctx.Done():
		}
	}
	_, _ = io.WriteString(stdout, s.stdout)
	_, _ = io.WriteString(stderr, s.stderr)
	return s.code
}

func (s *dispatchStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func (s *dispatchStub) lastArgv() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calls) == 0 {
		return nil
	}
	return s.calls[len(s.calls)-1]
}

// useDispatchStub swaps apiDispatch for a stub, a fresh MCP limiter on a fixed
// clock, and a stubbed freshness probe. It must run before connectMCP, so the
// test server is closed before the stub is removed.
func useDispatchStub(t *testing.T, code int, stdout, stderr string) *dispatchStub {
	t.Helper()
	s := &dispatchStub{code: code, stdout: stdout, stderr: stderr}
	orig := apiDispatch
	apiDispatch = s.dispatch
	t.Cleanup(func() { apiDispatch = orig })
	swapLUCache(t, func(context.Context) string { return mcpTestLastUpdated })
	useMCPClock(t)
	return s
}

// mcpClock is the fixed time mcpNow returns in tests, as Unix nanoseconds.
var mcpClock atomic.Int64

// useMCPClock gives the test a fresh limiter and a clock that only moves when
// advanceMCPClock is called.
func useMCPClock(t *testing.T) {
	t.Helper()
	origNow, origLim := mcpNow, mcpLimiter
	mcpClock.Store(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).UnixNano())
	mcpNow = func() time.Time { return time.Unix(0, mcpClock.Load()).UTC() }
	mcpLimiter = newMCPLimiter()
	t.Cleanup(func() { mcpNow, mcpLimiter = origNow, origLim })
}

func advanceMCPClock(d time.Duration) { mcpClock.Add(int64(d)) }

// serveTest serves NewServeHandler on a test server.
func serveTest(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(NewServeHandler())
	t.Cleanup(ts.Close)
	return ts
}

// connectMCP connects the SDK client to the /mcp route of ts.
func connectMCP(t *testing.T, ts *httptest.Server) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	client := mcp.NewClient(&mcp.Implementation{Name: "devicera-test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", MaxRetries: -1}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// callToolErr calls a tool and returns its single text content. It does not
// use t, so it can run in a goroutine.
func callToolErr(cs *mcp.ClientSession, name string, args map[string]any) (text string, isError bool, structured bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", false, false, err
	}
	if len(res.Content) != 1 {
		return "", false, false, fmt.Errorf("%s: got %d content blocks, want 1", name, len(res.Content))
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		return "", false, false, fmt.Errorf("%s: content is %T, want *mcp.TextContent", name, res.Content[0])
	}
	return tc.Text, res.IsError, res.StructuredContent != nil, nil
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	text, isErr, structured, err := callToolErr(cs, name, args)
	if err != nil {
		t.Fatalf("%s %v: %v", name, args, err)
	}
	if structured {
		t.Errorf("%s: structuredContent is set; the JSON must be sent once, as text", name)
	}
	return text, isErr
}

// mcpResult is the envelope every successful tool call returns.
type mcpResult struct {
	Notice string          `json:"notice"`
	Status string          `json:"status"`
	Data   json.RawMessage `json:"data"`
}

func callOK(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (mcpResult, string) {
	t.Helper()
	text, isErr := callTool(t, cs, name, args)
	if isErr {
		t.Fatalf("%s %v: isError, text %q", name, args, text)
	}
	var res mcpResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatalf("%s %v: result is not the JSON envelope: %v (%.300q)", name, args, err, text)
	}
	return res, text
}

func callErr(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	text, isErr := callTool(t, cs, name, args)
	if !isErr {
		t.Fatalf("%s %v: isError is false, text %.300q", name, args, text)
	}
	return text
}

// A small stand-in for each command's --json output.
const (
	stubSearchHit  = `{"count":1,"disclaimer":"Educational use only.","records":[{"id":"R-1","source":"openfda_device_event","summary":"lead <fracture> & pain"}]}` + "\n"
	stubSearchNone = `{"count":0,"disclaimer":"Educational use only.","message":"no records found","records":null}` + "\n"
	stubDossier    = `{"device":"pacemaker","attention_index":0.47,"highlights":["x"],"signals_measured":13}` + "\n"
	stubCompare    = `{"count":1,"records":[{"metric":"recalls_total","pacemaker":3,"stent":5}]}` + "\n"
)

// T1: exactly the three tools, read-only, with the right required fields.
func TestMCPListsThreeReadOnlyTools(t *testing.T) {
	useDispatchStub(t, 0, stubSearchHit, "")
	cs := connectMCP(t, serveTest(t))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	wantRequired := map[string][]string{
		"search_devices":  {"device"},
		"device_dossier":  {"device"},
		"compare_devices": {"a", "b"},
	}
	if len(res.Tools) != len(wantRequired) {
		t.Fatalf("got %d tools, want %d", len(res.Tools), len(wantRequired))
	}
	for _, tool := range res.Tools {
		want, ok := wantRequired[tool.Name]
		if !ok {
			t.Errorf("unexpected tool %q", tool.Name)
			continue
		}
		a := tool.Annotations
		switch {
		case a == nil:
			t.Errorf("%s: no annotations", tool.Name)
		case !a.ReadOnlyHint, !a.IdempotentHint:
			t.Errorf("%s: readOnlyHint=%v idempotentHint=%v, want both true", tool.Name, a.ReadOnlyHint, a.IdempotentHint)
		case a.OpenWorldHint == nil || !*a.OpenWorldHint:
			t.Errorf("%s: openWorldHint is not true", tool.Name)
		case a.DestructiveHint == nil || *a.DestructiveHint:
			t.Errorf("%s: destructiveHint is not false", tool.Name)
		}
		if tool.OutputSchema != nil {
			t.Errorf("%s: has an outputSchema; the result must not be duplicated as structuredContent", tool.Name)
		}
		b, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("%s: marshal schema: %v", tool.Name, err)
		}
		var schema struct {
			Required []string `json:"required"`
		}
		if err := json.Unmarshal(b, &schema); err != nil {
			t.Fatalf("%s: read schema: %v", tool.Name, err)
		}
		got := append([]string(nil), schema.Required...)
		sort.Strings(got)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: required = %v, want %v", tool.Name, schema.Required, want)
		}
	}
}

// The descriptions carry the measured facts Claude must know.
func TestMCPToolDescriptions(t *testing.T) {
	useDispatchStub(t, 0, stubSearchHit, "")
	cs := connectMCP(t, serveTest(t))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	common := []string{"not a safety verdict", "notice", "rate limit: retry in N s", "wait N seconds"}
	for _, tool := range res.Tools {
		want := append([]string(nil), common...)
		if tool.Name == "device_dossier" {
			want = append(want, "13-probe", "openFDA, ClinicalTrials.gov and PubMed", "4 to 20+ seconds", "cached for 5 minutes per device")
		}
		for _, w := range want {
			if !strings.Contains(tool.Description, w) {
				t.Errorf("%s description does not contain %q: %q", tool.Name, w, tool.Description)
			}
		}
	}
}

// T2: each tool dispatches exactly the argv its apiRoutes entry builds for the
// same (trimmed) input.
func TestMCPArgvMatchesAPIRoutes(t *testing.T) {
	stub := useDispatchStub(t, 0, stubSearchHit, "")
	cs := connectMCP(t, serveTest(t))
	cases := []struct {
		tool string
		args map[string]any
		path string
		q    url.Values
	}{
		{"search_devices", map[string]any{"device": "  pacemaker  "}, "/api/search", url.Values{"device": {"pacemaker"}}},
		{"device_dossier", map[string]any{"device": "insulin pump"}, "/api/dossier", url.Values{"device": {"insulin pump"}}},
		{"compare_devices", map[string]any{"a": " pacemaker", "b": "stent "}, "/api/compare", url.Values{"a": {"pacemaker"}, "b": {"stent"}}},
	}
	for i, c := range cases {
		callOK(t, cs, c.tool, c.args)
		if n := stub.count(); n != i+1 {
			t.Fatalf("%s: dispatch count %d, want %d", c.tool, n, i+1)
		}
		want := apiRoutes[c.path].argv(c.q)
		if got := stub.lastArgv(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: argv = %q, want %q (apiRoutes[%q])", c.tool, got, want, c.path)
		}
	}
}

// dropVolatileMeta removes the two meta fields that differ between any two
// runs (queried_at, response_ms) after checking they are there.
func dropVolatileMeta(t *testing.T, who string, v map[string]any) {
	t.Helper()
	meta, ok := v["meta"].(map[string]any)
	if !ok {
		t.Fatalf("%s: no meta block: %v", who, v)
	}
	for _, k := range []string{"queried_at", "response_ms"} {
		if _, ok := meta[k]; !ok {
			t.Errorf("%s: meta has no %s", who, k)
		}
		delete(meta, k)
	}
}

// T3: the dossier carries the same meta block the web adds.
func TestMCPDossierCarriesWebMeta(t *testing.T) {
	useDispatchStub(t, 0, stubDossier, "")
	ts := serveTest(t)
	cs := connectMCP(t, ts)

	res, _ := callOK(t, cs, "device_dossier", map[string]any{"device": "pacemaker"})
	var mcpData map[string]any
	if err := json.Unmarshal(res.Data, &mcpData); err != nil {
		t.Fatalf("data: %v", err)
	}
	status, webData := getJSON(t, ts.URL+"/api/dossier?device=pacemaker")
	if status != http.StatusOK {
		t.Fatalf("web dossier status %d", status)
	}
	dropVolatileMeta(t, "mcp", mcpData)
	dropVolatileMeta(t, "web", webData)
	if !reflect.DeepEqual(mcpData, webData) {
		t.Errorf("MCP dossier data differs from the web body:\nmcp %v\nweb %v", mcpData, webData)
	}
	if got := mcpData["meta"].(map[string]any)["openfda_last_updated"]; got != mcpTestLastUpdated {
		t.Errorf("meta.openfda_last_updated = %v, want %s", got, mcpTestLastUpdated)
	}
}

// T4: invalid input is a tool error with the exact message; no dispatch runs
// and no rate-limit token is used. The 200-rune case at the end is the
// positive control: it is valid and does dispatch.
func TestMCPInvalidInput(t *testing.T) {
	stub := useDispatchStub(t, 0, stubSearchHit, "")
	cs := connectMCP(t, serveTest(t))
	const devMsg = "device must be 1 to 200 characters and must not start with '-'"
	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"search_devices", map[string]any{"device": ""}, devMsg},
		{"search_devices", map[string]any{"device": "   "}, devMsg},
		{"search_devices", map[string]any{"device": "-x"}, devMsg},
		{"search_devices", map[string]any{"device": " --help"}, devMsg},
		{"search_devices", map[string]any{"device": strings.Repeat("é", 201)}, devMsg},
		{"device_dossier", map[string]any{"device": "-x"}, devMsg},
		{"device_dossier", map[string]any{"device": strings.Repeat("a", 201)}, devMsg},
		{"compare_devices", map[string]any{"a": "pacemaker", "b": ""}, "b must be 1 to 200 characters and must not start with '-'"},
		{"compare_devices", map[string]any{"a": "-pacemaker", "b": "stent"}, "a must be 1 to 200 characters and must not start with '-'"},
	}
	for _, c := range cases {
		if got := callErr(t, cs, c.tool, c.args); got != c.want {
			t.Errorf("%s %.60v: error %q, want %q", c.tool, c.args, got, c.want)
		}
	}
	if n := stub.count(); n != 0 {
		t.Fatalf("invalid input dispatched %d time(s), want 0", n)
	}
	if got := mcpLimiter.TokensAt(mcpNow()); got != 40 {
		t.Fatalf("limiter has %v tokens after invalid input, want the full burst 40", got)
	}

	callOK(t, cs, "search_devices", map[string]any{"device": strings.Repeat("é", 200)})
	if n := stub.count(); n != 1 {
		t.Fatalf("control: a valid 200-rune device dispatched %d time(s), want 1", n)
	}
}

// T5: the search no-hit shape is a result with status none, not an error.
func TestMCPNoHitIsNone(t *testing.T) {
	useDispatchStub(t, 0, stubSearchNone, "")
	cs := connectMCP(t, serveTest(t))
	res, text := callOK(t, cs, "search_devices", map[string]any{"device": "nosuchdevice"})
	if res.Status != "none" {
		t.Errorf("status = %q, want none", res.Status)
	}
	if res.Notice != mcpWantNone {
		t.Errorf("notice = %q, want %q", res.Notice, mcpWantNone)
	}
	if !strings.HasPrefix(text, `{"notice":`) {
		t.Errorf("result does not start with {\"notice\": %.120q", text)
	}
	var data map[string]any
	if err := json.Unmarshal(res.Data, &data); err != nil || data["message"] != "no records found" {
		t.Errorf("data = %s (err %v), want the no-hit body", res.Data, err)
	}
}

// T6: a hit is status ok, compact, notice first, emoji and markup as UTF-8.
func TestMCPHitIsOK(t *testing.T) {
	useDispatchStub(t, 0, stubSearchHit, "")
	cs := connectMCP(t, serveTest(t))
	res, text := callOK(t, cs, "search_devices", map[string]any{"device": "pacemaker"})
	if res.Status != "ok" {
		t.Errorf("status = %q, want ok", res.Status)
	}
	if res.Notice != mcpWantOK {
		t.Errorf("notice = %q, want %q", res.Notice, mcpWantOK)
	}
	if !strings.HasPrefix(text, `{"notice":`) {
		t.Errorf("result does not start with {\"notice\": %.120q", text)
	}
	if !strings.Contains(text, "✅") || strings.Contains(text, `\u2705`) || strings.Contains(text, `\u2014`) {
		t.Errorf("the emoji or the dash is escaped instead of sent as UTF-8: %.200q", text)
	}
	if !strings.Contains(text, "lead <fracture> & pain") {
		t.Errorf("markup in the data was HTML-escaped: %.300q", text)
	}
	if strings.Contains(text, "\n") {
		t.Errorf("result is not compact JSON: %.200q", text)
	}
	var want bytes.Buffer
	_ = json.Compact(&want, []byte(stubSearchHit))
	if string(res.Data) != want.String() {
		t.Errorf("data = %s, want the route body %s", res.Data, want.String())
	}
	if !strings.HasSuffix(text, `"status":"ok","data":`+want.String()+`}`) {
		t.Errorf("key order is not notice, status, data: %.300q", text)
	}
}

// T7: a body over the byte budget is a tool error.
func TestMCPResultTooLarge(t *testing.T) {
	if mcpResultBudget != 80000 {
		t.Fatalf("mcpResultBudget = %d, want 80000", mcpResultBudget)
	}
	big := `{"count":1,"records":[{"summary":"` + strings.Repeat("x", 80000) + `"}]}`
	useDispatchStub(t, 0, big, "")
	cs := connectMCP(t, serveTest(t))
	text := callErr(t, cs, "search_devices", map[string]any{"device": "pacemaker"})
	if !strings.HasPrefix(text, "result too large (") || !strings.HasSuffix(text, " bytes); ask for a more specific device name") {
		t.Errorf("error %q, want \"result too large (N bytes); ask for a more specific device name\"", text)
	}
}

// A body that is not JSON is a tool error; the body stays in the log.
func TestMCPBodyNotJSON(t *testing.T) {
	useDispatchStub(t, 0, "SECRET-BODY not json", "")
	cs := connectMCP(t, serveTest(t))
	if text := callErr(t, cs, "search_devices", map[string]any{"device": "pacemaker"}); text != "unexpected data" {
		t.Errorf("error %q, want \"unexpected data\"", text)
	}
}

// T8: exit 2 passes the first stderr line on (as the web's 400 does); exit 1
// never passes stderr on.
func TestMCPDispatchErrors(t *testing.T) {
	t.Run("code 2", func(t *testing.T) {
		stderr := "compare: the two device names must differ\nusage: ...\n"
		useDispatchStub(t, 2, "", stderr)
		cs := connectMCP(t, serveTest(t))
		text := callErr(t, cs, "compare_devices", map[string]any{"a": "pacemaker", "b": "stent"})
		if text != firstLine(stderr) {
			t.Errorf("error %q, want %q", text, firstLine(stderr))
		}
	})
	t.Run("code 1", func(t *testing.T) {
		useDispatchStub(t, 1, "", "SECRET-STDERR https://api.fda.gov/?api_key=k\n")
		cs := connectMCP(t, serveTest(t))
		text := callErr(t, cs, "search_devices", map[string]any{"device": "pacemaker"})
		if text != "upstream data source failed, try again later" {
			t.Errorf("error %q, want \"upstream data source failed, try again later\"", text)
		}
		if strings.Contains(text, "SECRET-STDERR") {
			t.Errorf("stderr reached the client: %q", text)
		}
	})
}

// T11: a browser POST from another origin is refused before the SDK.
func TestMCPCrossOriginPostIsRefused(t *testing.T) {
	useDispatchStub(t, 0, stubSearchHit, "")
	ts := serveTest(t)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Origin", "https://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status %d, want 403", resp.StatusCode)
	}
}

// webGet fetches a path and returns status, the two headers routeHandler sets
// and the raw body.
func webGet(t *testing.T, ts *httptest.Server, path string) (int, string, string, string) {
	t.Helper()
	resp, err := http.Get(ts.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Access-Control-Allow-Origin"), string(b)
}

// webErrorBody is the body writeJSONError produced before the refactor.
func webErrorBody(msg string) string {
	b, _ := json.Marshal(map[string]any{"error": msg, "disclaimer": cliutil.Disclaimer})
	return string(b) + "\n"
}

// T12: the web routes answer exactly as before the refactor.
func TestServeAPIRoutesUnchanged(t *testing.T) {
	t.Run("success passes the body through", func(t *testing.T) {
		for _, c := range []struct{ path, route, body string }{
			{"/api/search?device=pacemaker", "/api/search", stubSearchHit},
			{"/api/compare?a=pacemaker&b=stent", "/api/compare", stubCompare},
		} {
			stub := useDispatchStub(t, 0, c.body, "")
			ts := serveTest(t)
			status, ct, acao, body := webGet(t, ts, c.path)
			if status != 200 || ct != "application/json" || acao != "*" || body != c.body {
				t.Errorf("%s: status=%d ct=%q acao=%q body=%q, want 200 application/json * %q", c.path, status, ct, acao, body, c.body)
			}
			u, _ := url.Parse(c.path)
			if want := apiRoutes[c.route].argv(u.Query()); !reflect.DeepEqual(stub.lastArgv(), want) {
				t.Errorf("%s: argv %q, want %q", c.path, stub.lastArgv(), want)
			}
		}
	})
	t.Run("dossier gets the meta block", func(t *testing.T) {
		useDispatchStub(t, 0, stubDossier, "")
		ts := serveTest(t)
		status, ct, acao, body := webGet(t, ts, "/api/dossier?device=pacemaker")
		if status != 200 || ct != "application/json" || acao != "*" {
			t.Fatalf("status=%d ct=%q acao=%q", status, ct, acao)
		}
		var got, want map[string]any
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal([]byte(stubDossier), &want)
		dropVolatileMeta(t, "web", got)
		want["meta"] = map[string]any{"openfda_last_updated": mcpTestLastUpdated, "sources": []any{"openFDA MAUDE", "openFDA Enforcement", "ClinicalTrials.gov v2", "PubMed"}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("body %v, want %v", got, want)
		}
		if strings.HasSuffix(body, "\n") {
			t.Errorf("withMeta body ends with a newline; it did not before")
		}
	})
	t.Run("code 2 is 400 with the first stderr line", func(t *testing.T) {
		useDispatchStub(t, 2, "", "search: a term is required\nusage\n")
		ts := serveTest(t)
		status, ct, acao, body := webGet(t, ts, "/api/search?device=pacemaker")
		if status != 400 || ct != "application/json" || acao != "*" || body != webErrorBody("search: a term is required") {
			t.Errorf("status=%d ct=%q acao=%q body=%q", status, ct, acao, body)
		}
	})
	t.Run("code 1 is 502 without stderr", func(t *testing.T) {
		useDispatchStub(t, 1, "", "SECRET-STDERR\n")
		ts := serveTest(t)
		status, ct, acao, body := webGet(t, ts, "/api/compare?a=pacemaker&b=stent")
		if status != 502 || ct != "application/json" || acao != "*" || body != webErrorBody("upstream data source failed") {
			t.Errorf("status=%d ct=%q acao=%q body=%q", status, ct, acao, body)
		}
	})
	t.Run("missing param is 400 and does not dispatch", func(t *testing.T) {
		stub := useDispatchStub(t, 0, stubCompare, "")
		ts := serveTest(t)
		status, _, _, body := webGet(t, ts, "/api/compare?a=pacemaker")
		if status != 400 || body != webErrorBody("b required") || stub.count() != 0 {
			t.Errorf("status=%d body=%q dispatches=%d", status, body, stub.count())
		}
	})
}
