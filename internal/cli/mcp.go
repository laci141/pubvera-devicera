package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"
)

// The /mcp endpoint lets Claude (claude.ai, the desktop app, the mobile apps)
// call three of the searches the web page offers, as MCP tools. Same design as
// pubvera-recallis' and pubvera-grantvera's mcp.go, with one difference: there
// is no child CLI process here. Each tool runs the SAME apiRoutes entry as its
// /api route through runAPIRoute (serve.go), so the argv, the command and the
// meta block are the web's own.
//
// The protocol is left to the official Go SDK
// (github.com/modelcontextprotocol/go-sdk), which tracks the MCP specification.
//
// Transport choices, all set in newMCPHandler:
//
//   - Stateless: no Mcp-Session-Id, no per-client state kept in memory. One
//     POST is one complete call, so a restart or a deploy loses nothing.
//   - JSONResponse: answers are application/json, not an event stream. Every
//     tool returns one result and never streams progress.
//   - MaxRequestBodyBytes: 64 KiB; a tool call is a few hundred bytes.
//
// Access control is NOT in this file: Caddy admits /mcp only from Anthropic's
// published egress range (README.md). What this file adds, in the order a call
// meets them: input validation, a cost-based rate limit (mcpLimiter), one run
// at a time (mcpSem), a byte budget per result (mcpResultBudget), and
// cross-origin protection against browser requests.

// Rate limit. The openFDA API key is shared by three apps (devicera, recallis
// and trialvera): 240 requests per minute for all three together. MCP calls
// have no sign-in, so they get one limiter of their own, for all three tools,
// that spends at most 80 tokens a minute: two thirds of the key stay free for
// the web pages. A token is one openFDA request, and each tool costs the
// openFDA requests one cold run of it was measured to make (live server,
// 2026-12-01): search 3-4, compare 6, dossier 11, rounded up to the 13 of
// signals, which runs the same 13-probe suite. A burst of 40 admits three
// dossiers or ten searches at once.
const (
	mcpRatePerMinute = 80
	mcpBurst         = 40

	mcpCostSearch  = 4
	mcpCostCompare = 6
	mcpCostDossier = 13
)

// mcpSlots is how many MCP tool calls may dispatch at once. One: a dossier is
// 17 upstream calls and up to 20 s cold, and /mcp has no sign-in. A call that
// finds the slot taken waits up to mcpSlotWait (a judgement, like Recallis'
// cliSlotWait; a var so tests can shorten it) and then fails as busy.
const mcpSlots = 1

var (
	mcpSem      = make(chan struct{}, mcpSlots)
	mcpSlotWait = 3 * time.Second
)

// mcpLimiter and mcpNow are vars so tests can start from a full bucket and
// run on a fixed clock.
var (
	mcpLimiter = newMCPLimiter()
	mcpNow     = time.Now
)

func newMCPLimiter() *rate.Limiter {
	return rate.NewLimiter(rate.Limit(mcpRatePerMinute/60.0), mcpBurst)
}

// mcpResultBudget caps the bytes of one tool result: the whole marshalled
// envelope, notice included. There are no rows to cut here; the largest
// measured result (signals) is about 9 KB, so this only stops the unexpected.
const mcpResultBudget = 80000

// mcpMaxRunes is the longest device name a tool accepts.
const mcpMaxRunes = 200

// The two notices. Every successful result starts with one of them.
const (
	mcpNoticeOK   = "✅ RESULT — public records from FDA, ClinicalTrials.gov and PubMed. Not medical advice and not a safety verdict; absence of records is not evidence of safety."
	mcpNoticeNone = "ℹ️ NO RECORDS — no public record matched this device name. Try a more general or a different device name. Absence of records is not evidence of safety."
)

// mcpInstructions is sent to the client at initialize.
const mcpInstructions = "Devicera reads public medical device records from FDA (openFDA), ClinicalTrials.gov and PubMed. " +
	"Every tool result starts with a notice field: read it first and follow it. " +
	"\"ℹ️ NO RECORDS\" means no public record matched; absence of records is not evidence of safety. " +
	"Results are not medical advice and not a safety verdict. " +
	"An error \"rate limit: retry in N s\" means wait N seconds before calling again."

// mcpCommonRules ends every tool description.
const mcpCommonRules = "Not medical advice and not a safety verdict; absence of records is not evidence of safety. " +
	"Read the \"notice\" field first; status \"none\" means no public record matched. " +
	"An error \"rate limit: retry in N s\" means wait N seconds before calling again."

const (
	mcpSearchDescription = "Search public records for one medical device name (for example pacemaker) in openFDA, ClinicalTrials.gov and PubMed. " +
		"Returns, in \"data\", up to 10 records, each with its source, its record id and a short summary. " +
		mcpCommonRules
	mcpDossierDescription = "Build the evidence dossier for one medical device name: a 13-probe analysis across openFDA, ClinicalTrials.gov and PubMed. " +
		"Returns, in \"data\", the measured signals, the highlights, the attention index with its formula, data-quality notes, and a meta block (queried_at, response_ms, openfda_last_updated, sources). " +
		"It can take 4 to 20+ seconds; the result is cached for 5 minutes per device. " +
		mcpCommonRules
	mcpCompareDescription = "Compare two medical device names side by side from openFDA, ClinicalTrials.gov and PubMed. " +
		"Returns, in \"data\", one row per metric (recalls_total, class1_recalls, serious_adverse_events, deaths, trials_total, publications_total) with a value for each device. " +
		"These are counts of public records, not risk: market size and reporting practice differ between devices. a and b must differ. " +
		mcpCommonRules
)

// Tool inputs. The jsonschema tags become the field descriptions Claude
// reads; a field without omitempty is required in the generated schema.

type mcpDeviceInput struct {
	Device string `json:"device" jsonschema:"medical device name, for example pacemaker; 1 to 200 characters, not starting with '-'"`
}

type mcpCompareInput struct {
	A string `json:"a" jsonschema:"first medical device name, for example pacemaker; 1 to 200 characters, not starting with '-'"`
	B string `json:"b" jsonschema:"second medical device name, for example stent; 1 to 200 characters, not starting with '-'"`
}

// readOnlyTool marks a tool as reading only. OpenWorldHint is true: the tools
// reach public sources. DestructiveHint is set to false explicitly, because
// MCP reads a missing destructiveHint as true.
func readOnlyTool(name, title, description string) *mcp.Tool {
	openWorld, destructive := true, false
	return &mcp.Tool{
		Name:        name,
		Title:       title,
		Description: description,
		Annotations: &mcp.ToolAnnotations{
			Title:           title,
			ReadOnlyHint:    true,
			IdempotentHint:  true,
			DestructiveHint: &destructive,
			OpenWorldHint:   &openWorld,
		},
	}
}

// newMCPServer builds the MCP server with its three tools. One server serves
// every request: the handler is stateless and the tools keep no state.
func newMCPServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:       "devicera",
		Title:      "Devicera",
		Version:    appVersion,
		WebsiteURL: "https://devicera.pubvera.com",
	}, &mcp.ServerOptions{Instructions: mcpInstructions})

	mcp.AddTool(s, readOnlyTool("search_devices", "Search medical device records", mcpSearchDescription), mcpSearch)
	mcp.AddTool(s, readOnlyTool("device_dossier", "Medical device evidence dossier", mcpDossierDescription), mcpDossier)
	mcp.AddTool(s, readOnlyTool("compare_devices", "Compare two medical devices", mcpCompareDescription), mcpCompare)
	return s
}

// newMCPHandler returns the HTTP handler for /mcp.
//
// The cross-origin wrapper refuses POSTs that a browser marks as coming from
// another site (Sec-Fetch-Site / Origin), so a web page cannot use a visitor's
// browser to call /mcp. Server-to-server calls, which is what Claude makes,
// carry neither header and pass.
func newMCPHandler() http.Handler {
	s := newMCPServer()
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		MaxRequestBodyBytes:          64 << 10,
		PropagateRequestCancellation: true,
	})
	return http.NewCrossOriginProtection().Handler(h)
}

// mcpTextArg trims a device name and checks it. A leading '-' would be read
// as a flag by the command's flag parser, so it is refused here.
func mcpTextArg(field, v string) (string, error) {
	v = strings.TrimSpace(v)
	bad := v == ""
	if utf8.RuneCountInString(v) > mcpMaxRunes {
		bad = true
	}
	if strings.HasPrefix(v, "-") {
		bad = true
	}
	if bad {
		return "", fmt.Errorf("%s must be 1 to %d characters and must not start with '-'", field, mcpMaxRunes)
	}
	return v, nil
}

func mcpSearch(ctx context.Context, _ *mcp.CallToolRequest, in mcpDeviceInput) (*mcp.CallToolResult, any, error) {
	device, err := mcpTextArg("device", in.Device)
	if err != nil {
		return nil, nil, err
	}
	return mcpRun(ctx, "search_devices", "/api/search", mcpCostSearch, url.Values{"device": {device}})
}

func mcpDossier(ctx context.Context, _ *mcp.CallToolRequest, in mcpDeviceInput) (*mcp.CallToolResult, any, error) {
	device, err := mcpTextArg("device", in.Device)
	if err != nil {
		return nil, nil, err
	}
	return mcpRun(ctx, "device_dossier", "/api/dossier", mcpCostDossier, url.Values{"device": {device}})
}

func mcpCompare(ctx context.Context, _ *mcp.CallToolRequest, in mcpCompareInput) (*mcp.CallToolResult, any, error) {
	a, err := mcpTextArg("a", in.A)
	if err != nil {
		return nil, nil, err
	}
	b, err := mcpTextArg("b", in.B)
	if err != nil {
		return nil, nil, err
	}
	return mcpRun(ctx, "compare_devices", "/api/compare", mcpCostCompare, url.Values{"a": {a}, "b": {b}})
}

// Tool error messages. The command's stderr is never one of them for a
// runtime failure: it can carry upstream URLs and keys, so it goes to the log.
var (
	errMCPBusy       = errors.New("server busy, retry shortly")
	errMCPUpstream   = errors.New("upstream data source failed, try again later")
	errMCPUnexpected = errors.New("unexpected data")
)

// mcpTake spends cost tokens of the shared MCP budget, or refuses the call
// with the whole seconds to wait. A refused call takes nothing: its
// reservation is cancelled at the same instant it was made (CancelAt, not
// Cancel, which would use the wall clock instead of mcpNow).
func mcpTake(cost int) error {
	now := mcpNow()
	r := mcpLimiter.ReserveN(now, cost)
	if !r.OK() {
		return fmt.Errorf("rate limit: request cost %d exceeds the burst %d", cost, mcpBurst)
	}
	if d := r.DelayFrom(now); d > 0 {
		r.CancelAt(now)
		secs := max(int(math.Ceil(d.Seconds())), 1)
		return fmt.Errorf("rate limit: retry in %d s", secs)
	}
	return nil
}

// mcpAcquire takes the MCP slot, waiting up to mcpSlotWait for it.
func mcpAcquire(ctx context.Context) error {
	select {
	case mcpSem <- struct{}{}:
		return nil
	default:
	}
	t := time.NewTimer(mcpSlotWait)
	defer t.Stop()
	select {
	case mcpSem <- struct{}{}:
		return nil
	case <-t.C:
		return errMCPBusy
	case <-ctx.Done():
		return ctx.Err()
	}
}

func mcpRelease() { <-mcpSem }

// mcpRun is every tool after validation: rate limit, then the slot, then the
// route. A returned error becomes a tool result with isError set (the SDK
// does this for typed handlers), so Claude sees the message.
func mcpRun(ctx context.Context, tool, path string, cost int, q url.Values) (*mcp.CallToolResult, any, error) {
	if err := mcpTake(cost); err != nil {
		reqLog.Info("mcp", "tool", tool, "result", "rate_limited")
		return nil, nil, err
	}
	if err := mcpAcquire(ctx); err != nil {
		reqLog.Info("mcp", "tool", tool, "result", "busy", "err", err.Error())
		return nil, nil, err
	}
	defer mcpRelease()

	body, code, errText := runAPIRoute(ctx, apiRoutes[path], q)
	switch code {
	case 0:
	case 2:
		// The same first line the web returns as its 400.
		return nil, nil, errors.New(firstLine(errText))
	default:
		reqLog.Error("upstream", "path", "/mcp", "tool", tool, "err", firstLine(errText))
		return nil, nil, errMCPUpstream
	}
	text, err := mcpEnvelopeText(body)
	if err != nil {
		if errors.Is(err, errMCPUnexpected) {
			reqLog.Error("mcp", "tool", tool, "result", "unexpected data", "bytes", len(body))
		}
		return nil, nil, err
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}, nil, nil
}

// mcpEnvelope is what every successful tool call returns. The field order is
// the JSON key order, so "notice" is the first thing the model reads.
type mcpEnvelope struct {
	Notice string          `json:"notice"`
	Status string          `json:"status"`
	Data   json.RawMessage `json:"data"`
}

// mcpEnvelopeText wraps a route body in the envelope as one compact JSON
// text. Status is "none" only for the search no-hit shape (a top-level count
// of 0), "ok" otherwise.
func mcpEnvelopeText(body []byte) (string, error) {
	var data bytes.Buffer
	if err := json.Compact(&data, body); err != nil {
		return "", errMCPUnexpected
	}
	env := mcpEnvelope{Notice: mcpNoticeOK, Status: "ok", Data: data.Bytes()}
	var top struct {
		Count *float64 `json:"count"`
	}
	if json.Unmarshal(data.Bytes(), &top) == nil && top.Count != nil && *top.Count == 0 {
		env.Notice, env.Status = mcpNoticeNone, "none"
	}

	// SetEscapeHTML(false) keeps the emoji, the dash and any "&", "<" or ">"
	// in the data as UTF-8 characters instead of \u escapes.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(env); err != nil {
		return "", errMCPUnexpected
	}
	out := bytes.TrimRight(buf.Bytes(), "\n")
	if len(out) > mcpResultBudget {
		return "", fmt.Errorf("result too large (%d bytes); ask for a more specific device name", len(out))
	}
	return string(out), nil
}
