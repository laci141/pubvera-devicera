package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/laci141/medical-device-intelligence/internal/cliutil"
	"github.com/laci141/medical-device-intelligence/internal/intelligence"
	"github.com/laci141/medical-device-intelligence/internal/sources"
	"github.com/laci141/medical-device-intelligence/web"
)

func init() { register("serve", cmdServe) }

// moduleCount is the number of intelligence modules exposed by the platform
// (01 Telemetry .. 12 Synthesis). There is no module registry to derive it from.
const moduleCount = 12

// getenv is an indirection so tests can fake the PORT environment variable
// without mutating the real process environment.
var getenv = os.Getenv

// appVersion is the CalVer build version (YYYY.MM.DD.N). The release workflow
// stamps it with -ldflags "-X <this package>.appVersion=..."; a local or pull
// request build keeps "dev". GET /version reports it and the page footer shows
// it. It is separate from the CLI's own version string in cmd/.
var appVersion = "dev"

// cmdServe starts an HTTP server that exposes the command surface as JSON
// endpoints (same-origin API for a future HTML frontend). Each endpoint is a
// thin adapter over the existing command handlers run in --json mode, so the
// envelope shape, the disclaimer, and the never-a-risk-score conventions are
// inherited rather than re-implemented. On Render-style platforms the PORT
// environment variable, when set, overrides --port.
// Server-side timeouts. ReadHeaderTimeout was the only one set, which left the
// request BODY with no deadline at all: a size limit is not a time limit, and a
// client that sends its body one byte per minute holds a handler goroutine for
// as long as it likes. Caddy fronts this app in production and sets no request
// timeout of its own, so this is the only place the limit exists.
//
// WriteTimeout is the one that must not be guessed. The slowest response is a
// dossier synthesis: the handler waits on the shared run, and that run is
// bounded by synthRunLimit, so the response cannot outlast it by more than the
// time to write the result. Deriving it here means a change to synthRunLimit
// carries over instead of silently leaving this too short.
const (
	srvReadHeaderTimeout = 10 * time.Second
	// Request bodies here are small JSON objects. Thirty seconds is far more
	// than a real client needs and far less than a slow-loris attacker wants.
	srvReadTimeout = 30 * time.Second
	// The full synthesis budget plus room to write the response.
	srvWriteTimeout = synthRunLimit + 30*time.Second
	// Keep-alive connections that go quiet are released rather than held.
	srvIdleTimeout = 120 * time.Second
)

func cmdServe(ctx context.Context, stdout, stderr io.Writer, args []string) int {
	fs, _ := newFlagSet("serve")
	port := fs.Int("port", 8080, "listen port (PORT env, when set, wins)")
	fs.String("db", "", "path to the SQLite cache (reserved for cached endpoints)")
	if err := parse(fs, stderr, args, map[string]bool{"port": true, "db": true}); err != nil {
		return 2
	}
	p := *port
	if env := getenv("PORT"); env != "" {
		n, err := strconv.Atoi(env)
		if err != nil {
			fmt.Fprintf(stderr, "serve: PORT env is not a number: %q\n", env)
			return 2
		}
		p = n
	}
	if p < 1 || p > 65535 {
		fmt.Fprintf(stderr, "serve: port must be 1-65535, got %d\n", p)
		return 2
	}

	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", p),
		Handler:           NewServeHandler(),
		ReadHeaderTimeout: srvReadHeaderTimeout,
		ReadTimeout:       srvReadTimeout,
		WriteTimeout:      srvWriteTimeout,
		IdleTimeout:       srvIdleTimeout,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	fmt.Fprintf(stderr, "serve: listening on :%d (Ctrl+C to stop)\n", p)
	startBaselinePrewarm(ctx, stderr)
	startDevicesPrewarm(ctx, stderr)

	select {
	case <-ctx.Done():
		// Graceful shutdown: stop accepting, let in-flight requests finish.
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(sctx); err != nil {
			fmt.Fprintf(stderr, "serve: shutdown: %v\n", err)
			return 1
		}
		fmt.Fprintln(stderr, "serve: stopped")
		return 0
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(stderr, "serve: %v\n", err)
			return 1
		}
		return 0
	}
}

// prewarmBaselines and prewarmEnabled are indirections so tests can count or
// disable the startup prewarm.
var (
	prewarmBaselines = intelligence.PrewarmBaselines
	prewarmEnabled   = true
)

// startBaselinePrewarm fills the two device-independent baselines in ONE
// background goroutine, so the first search does not pay for them. It returns at
// once and never fails the server: an error is logged as one line, without the
// upstream URL.
func startBaselinePrewarm(ctx context.Context, stderr io.Writer) {
	if !prewarmEnabled {
		return
	}
	go func() {
		if err := prewarmBaselines(ctx); err != nil {
			reason := "upstream unavailable"
			if cliutil.IsRateLimited(err) {
				reason = "upstream rate limit reached"
			}
			fmt.Fprintf(stderr, "serve: baseline prewarm failed: %s\n", reason)
		}
	}()
}

// Devices prewarm: DEVICERA_PREWARM_DEVICES is a comma separated list; the
// default covers the common searches. The vars are indirections for tests.
const defaultPrewarmDevices = "pacemaker,stent,defibrillator,catheter,insulin pump"

var (
	prewarmDeviceGap    = 2 * time.Second
	prewarmDevicesEvery = 12 * time.Hour // keeps entries inside the 24 h stale window
	prewarmDevice       = warmDevice
)

func prewarmDeviceList(env func(string) string) []string {
	raw := env("DEVICERA_PREWARM_DEVICES")
	if strings.TrimSpace(raw) == "" {
		raw = defaultPrewarmDevices
	}
	var out []string
	for _, d := range strings.Split(raw, ",") {
		if d = strings.TrimSpace(d); d != "" {
			out = append(out, d)
		}
	}
	return out
}

// warmDevice fills the devices cache for one device and returns the HTTP status
// (0 when the source is missing or ctx ended).
func warmDevice(ctx context.Context, device string) int {
	src, ok := getSource("openfda_device_udi")
	if !ok {
		return 0
	}
	res, _, err := fetchDevices(ctx, "/api/devices", device, src)
	if err != nil {
		return 0
	}
	return res.status
}

// startDevicesPrewarm warms the devices cache in ONE background goroutine,
// sequentially with prewarmDeviceGap between devices, and repeats every
// prewarmDevicesEvery until ctx ends. A failure only logs.
func startDevicesPrewarm(ctx context.Context, _ io.Writer) {
	if !prewarmEnabled {
		return
	}
	devices := prewarmDeviceList(getenv)
	gap, every, warm := prewarmDeviceGap, prewarmDevicesEvery, prewarmDevice
	go func() {
		for {
			for i, d := range devices {
				if i > 0 {
					select {
					case <-ctx.Done():
						return
					case <-time.After(gap):
					}
				}
				if ctx.Err() != nil {
					return
				}
				start := time.Now()
				status := warm(ctx, d)
				reqLog.Info("devices prewarm", "device", d, "duration_ms", time.Since(start).Milliseconds(), "status", status)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(every):
			}
		}
	}()
}

// apiRoute maps one GET endpoint onto a registered command run in --json mode.
type apiRoute struct {
	// params are the required query parameters, checked before dispatch so a
	// missing one is a clean 400 rather than a command usage message.
	params []string
	// argv builds the command argv (including the command name) from the query.
	argv func(q url.Values) []string
	// addMeta folds a freshness meta block (queried_at, response_ms,
	// openfda_last_updated, sources) into the response envelope.
	addMeta bool
}

var apiRoutes = map[string]apiRoute{
	"/api/search": {
		params: []string{"device"},
		argv:   func(q url.Values) []string { return []string{"search", q.Get("device"), "--json"} },
	},
	"/api/signals": {
		params:  []string{"device"},
		argv:    func(q url.Values) []string { return []string{"signals", "--device", q.Get("device"), "--json"} },
		addMeta: true,
	},
	"/api/dossier": {
		params:  []string{"device"},
		argv:    func(q url.Values) []string { return []string{"dossier", "--device", q.Get("device"), "--json"} },
		addMeta: true,
	},
	"/api/compare": {
		params: []string{"a", "b"},
		argv:   func(q url.Values) []string { return []string{"compare", q.Get("a"), q.Get("b"), "--json"} },
	},
}

// NewServeHandler builds the API handler. Exported for the frontend embed step
// later; tests drive it through httptest.
func NewServeHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", handleHealth)
	// /healthz alias: the other seven Pubvera apps expose /healthz, and external
	// monitors probe that path by convention. Same handler, no behaviour change.
	mux.HandleFunc("/healthz", handleHealth)
	// Not under /api/, like /healthz: the footer reads it before sign-in, and it
	// carries nothing but the build version.
	mux.HandleFunc("/version", handleVersion)
	mux.HandleFunc("/api/trend", handleTrend)
	mux.HandleFunc("/api/failure-modes", handleFailureModes)
	mux.HandleFunc("/api/devices", handleDevices)
	// Deliberately NOT under /api/: Caddy protects /api/* with forward_auth, and
	// the page needs this config BEFORE it can sign anyone in. Serving it from a
	// protected path would make the requirement circular.
	mux.HandleFunc("/config.json", handleConfig)
	// Not under /api/ either: browsers post violation reports without
	// credentials, so the collector must not sit behind forward_auth.
	mux.HandleFunc("/csp-report", handleCSPReport)
	// MCP endpoint for Claude (mcp.go). Not under /api/ either: Claude calls it
	// from Anthropic's servers, so the page's sign-in cannot reach it.
	mux.Handle("/mcp", newMCPHandler())
	for path, route := range apiRoutes {
		mux.HandleFunc(path, routeHandler(route))
	}
	// GET / serves the embedded frontend; every other unmatched path is a JSON 404.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			if !allowGET(w, r) {
				return
			}
			// Fail closed: without a fresh nonce there is no page and no policy.
			var nb [16]byte
			if _, err := nonceRandRead(nb[:]); err != nil {
				writeJSONError(w, http.StatusInternalServerError, "internal error")
				return
			}
			nonce := base64.RawStdEncoding.EncodeToString(nb[:])
			// bytes.ReplaceAll returns a new slice; web.Index is never modified.
			data := bytes.ReplaceAll(web.Index, []byte(nonceMarker), []byte(nonce))
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			// Never stored, so a deploy is visible on the next load and a cached
			// copy cannot replay one nonce to every visitor.
			w.Header().Set("Cache-Control", "no-store")
			_, _, origin := supabaseConfig()
			w.Header().Set(cspHeaderName, contentSecurityPolicy(nonce)+cspConnectSrc(origin))
			w.Header().Set(reportingEndpointsHeaderName, `csp="/csp-report"`)
			_, _ = w.Write(data)
			return
		}
		writeJSONError(w, http.StatusNotFound, "not found")
	})
	return withLogging(withRecovery(withGzip(withTextLimit(mux))))
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	if !allowGET(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"commands":   len(commands),
		"modules":    moduleCount,
		"disclaimer": cliutil.Disclaimer,
	})
}

// handleVersion returns {"version":"<appVersion>"}. no-store, so the footer
// never shows the version of an image that has since been replaced. GET and
// HEAD only; anything else is a JSON 405 naming both.
func handleVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"version": appVersion})
}

// browserConfig is the bootstrap payload /config.json hands to the page so it
// can build its Supabase client. SupabaseAnonKey is the PUBLISHABLE
// (browser-side) key, never the secret one: it is designed to be visible in a
// browser and Row Level Security is what protects the data. It is still never
// logged.
type browserConfig struct {
	SupabaseURL     string `json:"supabase_url"`
	SupabaseAnonKey string `json:"supabase_anon_key"`
}

// handleConfig answers /config.json with the browser-side Supabase config read
// from SUPABASE_URL and SUPABASE_PUBLISHABLE_KEY.
//
// A missing variable is not an error. An empty pair with status 200 is a valid
// answer that puts the page into unauthenticated mode, which is what keeps
// local development and the current deployment working until the environment is
// set. Half a config is no config: one empty variable blanks both, so the page
// never tries to build a client it cannot use.
func handleConfig(w http.ResponseWriter, r *http.Request) {
	if !allowGET(w, r) {
		return
	}
	// supaURL, not url: the net/url package is imported in this file.
	// supabaseConfig keeps the TrimSpace and half-config rules, and is the
	// same source the index page's enforcing connect-src reads.
	supaURL, supaKey, _ := supabaseConfig()
	// Never cache: a stale key surviving a key rotation would be hard to
	// diagnose from the browser side.
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, browserConfig{SupabaseURL: supaURL, SupabaseAnonKey: supaKey})
}

// routeHandler adapts one command to HTTP: required params → 400, command usage
// error (exit 2) → 400, command runtime/upstream error (exit 1) → 502, success →
// the command's own --json envelope (disclaimer included) passed through.
func routeHandler(route apiRoute) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !allowGET(w, r) {
			return
		}
		q := r.URL.Query()
		for _, p := range route.params {
			if strings.TrimSpace(q.Get(p)) == "" {
				writeJSONError(w, http.StatusBadRequest, p+" required")
				return
			}
		}
		body, code, errText := runAPIRoute(r.Context(), route, q)
		switch code {
		case 0:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		case 2:
			writeJSONError(w, http.StatusBadRequest, firstLine(errText))
		default:
			// Runtime/upstream stderr can carry URLs, keys, or payloads: log it
			// server-side, send the client only a generic message.
			reqLog.Error("upstream", "path", r.URL.Path, "err", firstLine(errText))
			writeJSONError(w, http.StatusBadGateway, "upstream data source failed")
		}
	}
}

// apiDispatch is Dispatch behind a variable, so tests can stub the commands.
var apiDispatch = Dispatch

// runAPIRoute runs one apiRoutes entry for the query q: the command in --json
// mode and, for addMeta routes, the freshness meta block folded in. body is
// set only when code is 0; errText is the command's whole stderr. The web
// handler (routeHandler) and the MCP tools (mcp.go) both go through here, so
// they send the same argv and get the same body.
func runAPIRoute(ctx context.Context, route apiRoute, q url.Values) (body []byte, code int, errText string) {
	var out, errBuf bytes.Buffer
	start := time.Now()
	// The freshness lookup does not depend on the command's result, so it
	// runs alongside it: on a cold cache the response takes
	// max(command, lookup), not their sum. Buffered, so a command that fails
	// (and never reads it) does not leave the goroutine blocked.
	var lastUpdated chan string
	if route.addMeta {
		lastUpdated = make(chan string, 1)
		go func() { lastUpdated <- lastUpdatedCached(ctx) }()
	}
	code = apiDispatch(ctx, &out, &errBuf, route.argv(q))
	if code == 0 {
		body = out.Bytes()
		if route.addMeta {
			body = withMeta(body, start, <-lastUpdated)
		}
	}
	return body, code, errBuf.String()
}

// allowGET rejects non-GET methods with a JSON 405. Only safe GETs are served,
// which is also why the wide-open CORS header is acceptable.
func allowGET(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet {
		return true
	}
	w.Header().Set("Allow", http.MethodGet)
	writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	return false
}

// withRecovery converts a handler panic into a JSON 500 instead of killing the
// connection: module errors must never take the server down.
func withRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				// The panic value can carry paths, SQL, or upstream payloads: log it
				// server-side, send the client only a generic message.
				reqLog.Error("panic", "path", r.URL.Path, "panic", fmt.Sprint(rec))
				writeJSONError(w, http.StatusInternalServerError, "internal error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{
		"error":      msg,
		"disclaimer": cliutil.Disclaimer,
	})
}

// ---- Freshness meta ----

// apiSources is the fixed source list surfaced in the meta block.
var apiSources = []string{"openFDA MAUDE", "openFDA Enforcement", "ClinicalTrials.gov v2", "PubMed"}

// lastUpdatedHTTP is the openFDA client's HTTP side (api_key when
// OPENFDA_API_KEY is set) with the probe's own 10s timeout. The probe keeps its
// single attempt: GetJSON's retries are not worth it for a freshness stamp.
var lastUpdatedHTTP = func() *http.Client {
	c := cliutil.NewOpenFDAClient("https://api.fda.gov").HTTP
	c.Timeout = 10 * time.Second
	return c
}()

// fetchOpenFDALastUpdated probes openFDA for its dataset timestamp. An
// indirection so tests can stub it without a network call.
var fetchOpenFDALastUpdated = func(ctx context.Context) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.fda.gov/device/event.json?limit=1", nil)
	if err != nil {
		return ""
	}
	resp, err := lastUpdatedHTTP.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var env struct {
		Meta struct {
			LastUpdated string `json:"last_updated"`
		} `json:"meta"`
	}
	if json.NewDecoder(resp.Body).Decode(&env) != nil {
		return ""
	}
	return env.Meta.LastUpdated
}

var luCache struct {
	mu  sync.Mutex
	val string
	at  time.Time
	// flight is the lookup in progress, if any. /api/dossier and /api/signals
	// arrive together on a cold cache; the second one joins it instead of
	// making its own upstream call.
	flight *luFlight
}

// luFlight is one upstream lookup. val is written once, before done is closed.
type luFlight struct {
	done chan struct{}
	val  string
}

// lastUpdatedCached caches the openFDA dataset timestamp for an hour so the
// freshness header doesn't cost an extra upstream round-trip per request.
// Concurrent cold callers share one lookup and its result; a failed lookup
// (empty string) is shared with those waiters but never cached.
func lastUpdatedCached(ctx context.Context) string {
	luCache.mu.Lock()
	if luCache.val != "" && time.Since(luCache.at) < time.Hour {
		v := luCache.val
		luCache.mu.Unlock()
		return v
	}
	f := luCache.flight
	if f == nil {
		f = &luFlight{done: make(chan struct{})}
		luCache.flight = f
		// The lookup is detached from the first caller's context: if that
		// browser tab goes away, the callers still waiting must not inherit the
		// cancellation. The upstream client's own 10 s timeout bounds it. The
		// mutex is not held while it runs, so one slow upstream call doesn't
		// serialize every request.
		fetchCtx := context.WithoutCancel(ctx)
		go func() {
			v := fetchOpenFDALastUpdated(fetchCtx)
			luCache.mu.Lock()
			if v != "" {
				luCache.val, luCache.at = v, time.Now()
			} else {
				v = luCache.val // keep the last good value rather than blank it
			}
			luCache.flight = nil
			f.val = v
			luCache.mu.Unlock()
			close(f.done)
		}()
	}
	luCache.mu.Unlock()

	select {
	case <-f.done:
		return f.val
	case <-ctx.Done():
		// This caller gave up; the lookup continues for whoever else waits.
		return ""
	}
}

// withMeta folds the freshness block into a command's JSON envelope. lastUpdated
// is the openFDA dataset timestamp ("" when the lookup failed). On any parse
// hiccup the original body passes through untouched.
func withMeta(body []byte, start time.Time, lastUpdated string) []byte {
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		return body
	}
	obj["meta"] = map[string]any{
		"queried_at":           time.Now().UTC().Format(time.RFC3339),
		"response_ms":          time.Since(start).Milliseconds(),
		"openfda_last_updated": lastUpdated,
		"sources":              apiSources,
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return b
}

// ---- Direct data endpoints (sources layer, no CLI command behind them) ----

// handleTrend answers /api/trend?device=X with the last 10 years of MAUDE
// report totals, one server-side date-bounded count per year.
func handleTrend(w http.ResponseWriter, r *http.Request) {
	if !allowGET(w, r) {
		return
	}
	device := strings.TrimSpace(r.URL.Query().Get("device"))
	if device == "" {
		writeJSONError(w, http.StatusBadRequest, "device required")
		return
	}
	src, ok := getSource("openfda_device_event")
	if !ok {
		writeJSONError(w, http.StatusBadGateway, "event source unavailable")
		return
	}
	year := time.Now().Year()
	type yearCount struct {
		Year  int `json:"year"`
		Count int `json:"count"`
	}
	rows := make([]yearCount, 0, 10)
	var notes []string
	rateLimited := false
	if dc, ok := src.(sources.DailyCounter); ok {
		// One count for the whole history, shared (and cached) with every other
		// caller for this device; each year is a sum over its days, Jan 1 to
		// Dec 31 inclusive, the same boundaries as the per-year loop below.
		counts, err := dc.DailyCounts(r.Context(), device)
		if err != nil {
			// The raw error (upstream URL, status line) goes to the log; the
			// response carries only a fixed class phrase.
			reqLog.Error("upstream", "path", r.URL.Path, "err", err.Error())
			msg, _ := cliutil.UpstreamClass(err)
			notes = append(notes, "all years unavailable: "+msg)
			if cliutil.IsRateLimited(err) {
				rateLimited = true
				notes = append(notes, "remaining years skipped: "+cliutil.MsgRateLimited)
			}
		} else {
			for y := year - 9; y <= year; y++ {
				rows = append(rows, yearCount{Year: y, Count: counts.Sum(fmt.Sprintf("%d0101", y), fmt.Sprintf("%d1231", y))})
			}
		}
	} else {
		// Per-year fallback for a source without DailyCounts.
		for y := year - 9; y <= year; y++ {
			q := sources.Query{
				Term:      device,
				Limit:     1,
				DateField: "date_received",
				DateFrom:  fmt.Sprintf("%d0101", y),
				DateTo:    fmt.Sprintf("%d1231", y),
			}
			_, page, err := src.Fetch(r.Context(), q)
			if err != nil {
				// The raw error (upstream URL, status line) goes to the log; the
				// response carries only a fixed class phrase.
				reqLog.Error("upstream", "path", r.URL.Path, "year", y, "err", err.Error())
				msg, _ := cliutil.UpstreamClass(err)
				notes = append(notes, fmt.Sprintf("%d unavailable: %s", y, msg))
				if cliutil.IsRateLimited(err) {
					// Nine more calls would meet the same limit: stop, and say so.
					rateLimited = true
					notes = append(notes, "remaining years skipped: "+cliutil.MsgRateLimited)
					break
				}
				continue
			}
			rows = append(rows, yearCount{Year: y, Count: page.Total})
		}
	}
	resp := map[string]any{
		"records":    rows,
		"count":      len(rows),
		"note":       "MAUDE reports received per year (server-side totals); reporting practices change over time — not a failure rate",
		"disclaimer": cliutil.Disclaimer,
	}
	if len(notes) > 0 {
		resp["partial"] = notes
	}
	if rateLimited {
		resp["rate_limited"] = true
	}
	writeJSON(w, http.StatusOK, resp)
}

// writeUpstreamFailure answers a whole-endpoint upstream failure: 502, the
// fixed "upstream data source failed" error, and a machine code naming the
// class (rate_limited / upstream_unavailable). The raw error is logged by the
// caller, never sent.
func writeUpstreamFailure(w http.ResponseWriter, limited bool) {
	code := cliutil.CodeUnavail
	if limited {
		code = cliutil.CodeRateLimited
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{
		"error":      "upstream data source failed",
		"code":       code,
		"disclaimer": cliutil.Disclaimer,
	})
}

// fieldCounter is the source capability the failure-modes endpoint needs.
type fieldCounter interface {
	CountField(ctx context.Context, q sources.Query, field string) (map[string]int, error)
}

// handleFailureModes answers /api/failure-modes?device=X with the top-10
// MAUDE product_problems.exact terms, verbatim as filed.
func handleFailureModes(w http.ResponseWriter, r *http.Request) {
	if !allowGET(w, r) {
		return
	}
	device := strings.TrimSpace(r.URL.Query().Get("device"))
	if device == "" {
		writeJSONError(w, http.StatusBadRequest, "device required")
		return
	}
	src, ok := getSource("openfda_device_event")
	if !ok {
		writeJSONError(w, http.StatusBadGateway, "event source unavailable")
		return
	}
	counter, ok := src.(fieldCounter)
	if !ok {
		writeJSONError(w, http.StatusBadGateway, "event source lacks field counting")
		return
	}
	counts, err := counter.CountField(r.Context(), sources.Query{Term: device}, "product_problems.exact")
	if err != nil {
		reqLog.Error("upstream", "path", r.URL.Path, "err", err.Error())
		writeUpstreamFailure(w, cliutil.IsRateLimited(err))
		return
	}
	type problem struct {
		Problem string `json:"problem"`
		Count   int    `json:"count"`
	}
	rows := make([]problem, 0, len(counts))
	for p, c := range counts {
		rows = append(rows, problem{Problem: p, Count: c})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Count != rows[j].Count {
			return rows[i].Count > rows[j].Count
		}
		return rows[i].Problem < rows[j].Problem
	})
	if len(rows) > 10 {
		rows = rows[:10]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"records":    rows,
		"count":      len(rows),
		"note":       "device problem terms as filed in MAUDE, verbatim (product_problems.exact)",
		"disclaimer": cliutil.Disclaimer,
	})
}

// asMaps coerces a raw []any JSON field into its object elements.
func asMaps(v any) []map[string]any {
	list, _ := v.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, e := range list {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// looseBool reads a boolean that openFDA may serialize either as a JSON bool
// or as the strings "true"/"false" (the UDI endpoint does the latter).
func looseBool(v any) (val, ok bool) {
	switch b := v.(type) {
	case bool:
		return b, true
	case string:
		if b == "true" {
			return true, true
		}
		if b == "false" {
			return false, true
		}
	}
	return false, false
}

// deviceRow flattens one GUDID record into the registration-style table row
// the frontend renders and exports. Missing fields stay empty strings so the
// table and the exports never show "null".
func deviceRow(raw map[string]any) map[string]any {
	udi := ""
	ids := asMaps(raw["identifiers"])
	for _, id := range ids {
		if str(id["type"]) == "Primary" {
			udi = str(id["id"])
			break
		}
	}
	if udi == "" && len(ids) > 0 {
		udi = str(ids[0]["id"])
	}

	class, category := "", ""
	if pcs := asMaps(raw["product_codes"]); len(pcs) > 0 {
		if of, ok := pcs[0]["openfda"].(map[string]any); ok {
			class = str(of["device_class"])
			category = str(of["device_name"])
		}
		if category == "" {
			category = str(pcs[0]["name"])
		}
	}
	switch class {
	case "1":
		class = "Class I"
	case "2":
		class = "Class II"
	case "3":
		class = "Class III"
	case "":
		class = "Not specified"
	default:
		// GUDID uses "U" (and other letter codes) for unclassified and
		// pre-amendment devices; never leak a raw code into the table.
		class = "Unclassified"
	}

	sterile := ""
	if st, ok := raw["sterilization"].(map[string]any); ok {
		if b, ok := looseBool(st["is_sterile"]); ok {
			if b {
				sterile = "Sterile"
			} else {
				sterile = "Non-sterile"
			}
		}
		if m := str(st["sterilization_methods"]); m != "" {
			if sterile == "" {
				sterile = m
			} else {
				sterile += " (" + m + ")"
			}
		}
	}

	latex := ""
	if b, ok := looseBool(raw["is_labeled_as_no_nrl"]); ok {
		if b {
			latex = "Labeled latex-free"
		} else {
			latex = "Not labeled latex-free"
		}
	}

	name := str(raw["brand_name"])
	if name == "" {
		name = clip(str(raw["device_description"]), 80)
	}
	last := str(raw["public_version_date"])
	if last == "" {
		last = str(raw["publish_date"])
	}

	return map[string]any{
		"udi":                 udi,
		"device_name":         name,
		"company":             str(raw["company_name"]),
		"device_class":        class,
		"product_category":    category,
		"registration_status": str(raw["record_status"]),
		"listing_status":      str(raw["commercial_distribution_status"]),
		"sterilization":       sterile,
		"latex":               latex,
		"last_update":         last,
		// The fields that tell apart registrations sharing a company and a
		// name (Zoll's M SERIES: one DI per hardware configuration).
		"model_number":       str(raw["version_or_model_number"]),
		"device_description": str(raw["device_description"]),
		"product_codes":      productCodeSet(raw),
		"publish_date":       str(raw["publish_date"]),
	}
}

// productCodeSet lists every product code on the record once, sorted by code,
// each with its FDA name where known; primary marks product_codes[0], the code
// whose name the row shows as its category. GUDID lists the same codes in a
// different order on sibling registrations, so the sorted set reads the same
// on every one of them.
func productCodeSet(raw map[string]any) []map[string]any {
	out := []map[string]any{}
	seen := map[string]bool{}
	for i, pc := range asMaps(raw["product_codes"]) {
		code := str(pc["code"])
		if code == "" || seen[code] {
			continue
		}
		seen[code] = true
		out = append(out, map[string]any{"code": code, "name": productCodeName(pc), "primary": i == 0})
	}
	sort.SliceStable(out, func(a, b int) bool { return str(out[a]["code"]) < str(out[b]["code"]) })
	return out
}

// udiClient reaches openFDA directly for the one UDI search the sources
// adapter's fixed brand/DI expression cannot ask for. Handler-level, like
// handleTrend: the source definition stays untouched.
var udiClient = cliutil.NewOpenFDAClient("https://api.fda.gov")

// udiCategorySearch queries device/udi by FDA product-code name
// (product_codes.openfda.device_name) — the field where "Pacemaker, Permanent,
// Implantable" lives even when no manufacturer puts the word in a brand name.
//
// openFDA serves at most 1000 records per request, so the search pages with
// skip up to udiCategoryCap: the first page reports the total, the rest are
// fetched in parallel. Pages are sorted on public_device_record_key (unique per
// record), so they cannot overlap; records are still deduplicated by UDI. Only
// a failed first page is an error: a failed later page is logged and the pages
// that succeeded are returned, so len(records) is the real fetched count. The
// bool reports that a later page failed on an upstream rate limit.
func udiCategorySearch(ctx context.Context, term string) ([]map[string]any, int, bool, error) {
	first, total, err := udiCategoryPage(ctx, term, 0)
	if err != nil {
		return nil, 0, false, err
	}
	pages := [][]map[string]any{first}
	pageLimited := false
	if want := min(total, udiCategoryCap); want > udiPageSize {
		pages = append(pages, make([][]map[string]any, (want-1)/udiPageSize)...)
		// Written by index, like pages: no goroutine touches another's slot.
		limited := make([]bool, len(pages))
		var wg sync.WaitGroup
		for i := 1; i < len(pages); i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				recs, _, err := udiCategoryPage(ctx, term, i*udiPageSize)
				if err != nil {
					reqLog.Error("upstream", "path", "/device/udi.json", "skip", i*udiPageSize, "err", err.Error())
					limited[i] = cliutil.IsRateLimited(err)
					return
				}
				pages[i] = recs
			}()
		}
		wg.Wait()
		for _, l := range limited {
			pageLimited = pageLimited || l
		}
	}
	seen := make(map[string]bool, min(total, udiCategoryCap))
	out := make([]map[string]any, 0, min(total, udiCategoryCap))
	for _, page := range pages {
		for _, raw := range page {
			if udi := str(deviceRow(raw)["udi"]); udi != "" {
				if seen[udi] {
					continue
				}
				seen[udi] = true
			}
			out = append(out, raw)
		}
	}
	return out, total, pageLimited, nil
}

// udiPageSize is openFDA's maximum limit per search request; udiCategoryCap
// bounds the category leg at three pages (Laci's decision: "pacemaker", 2,380
// records, is complete; "stent", 9,521, stays partial and says so).
const (
	udiPageSize    = 1000
	udiCategoryCap = 3000
)

// thousands formats n with comma separators: 9521 → "9,521".
func thousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// udiCategoryPage fetches one page of the category search at skip.
func udiCategoryPage(ctx context.Context, term string, skip int) ([]map[string]any, int, error) {
	params := url.Values{}
	params.Set("search", cliutil.Phrase("product_codes.openfda.device_name", term))
	params.Set("limit", strconv.Itoa(udiPageSize))
	params.Set("sort", "public_device_record_key:asc")
	if skip > 0 {
		params.Set("skip", strconv.Itoa(skip))
	}
	body, _, err := udiClient.GetJSON(ctx, "/device/udi.json", params)
	if err != nil {
		var apiErr *cliutil.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == 404 {
			return nil, 0, nil // no matches → empty, not an error
		}
		return nil, 0, err
	}
	var env struct {
		Meta struct {
			Results struct {
				Total int `json:"total"`
			} `json:"results"`
		} `json:"meta"`
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, 0, err
	}
	return env.Results, env.Meta.Results.Total, nil
}

// deviceNameNoise are tokens that carry no identity: they differ between the
// members of one mass registration (sizes, counts, model suffixes) and must not
// keep near-identical rows in separate groups.
var deviceNameNoise = regexp.MustCompile(`(?i)^(\d+([.,]\d+)?(mm|cm|ml|mg|g|kg|in|fr|ga|mhz|x)?|[a-z]?\d+[a-z]?|no|size|type|ref|rev|pcs|pack|set)$`)

// normalizeDeviceName reduces a brand name to its identity: lower case, no
// punctuation or trademark marks, and with the size/model/count tokens above
// removed. "CANCER 7101" and "Cancer, 25mm" both normalise to "cancer", so one
// company's whole product line collapses into a single group.
func normalizeDeviceName(s string) string {
	var fields []string
	for _, f := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if deviceNameNoise.MatchString(f) {
			continue
		}
		fields = append(fields, f)
	}
	if len(fields) == 0 {
		// Nothing but noise: fall back to the squashed original so unrelated
		// numeric-only names are not all folded onto each other.
		return strings.Join(strings.Fields(strings.ToLower(s)), " ")
	}
	return strings.Join(fields, " ")
}

// deviceRowScore ranks a merged device row against the query on structural
// evidence only — no medical judgement, only fields already in the row.
//
// The weights, and why each one is what it is:
//
//	+4  every word of the query appears in the FDA product category. The
//	    category is assigned by FDA, not chosen by the registrant, so it is the
//	    one signal a brand name cannot fake — the strongest evidence available.
//	    Matching per word, not as a substring, is what lets "insulin pump" score
//	    "Alternate Controller Enabled Insulin Infusion Pump", which is the
//	    category the real pumps carry. A word also counts in its plural (+s,
//	    +es): FDA writes "Stents, Drains And Dilators For The Biliary Ducts"
//	    and "Automated External Defibrillators (Non-Wearable)".
//	+2  some but not all query words appear in the category: partial support.
//	+3  matched_on == "Both": the record was independently returned by the
//	    brand-name and the product-category search. Two agreeing legs.
//	+1  matched_on == "Product category": found by the category leg alone.
//	+2  the device name contains the query but is more than the query (extra
//	    tokens), e.g. "MI Cancer Seek" — the word is used descriptively inside a
//	    real product name, not as the whole brand.
//	-2  the device name IS the query (after normalisation). An exact brand-name
//	    equality with a common word is the mass-registration signature
//	    ("CANCER" microscope slides): weak evidence, so it ranks below anything
//	    with category support.
//
// FDA device class is deliberately not a term (DESIGN-06): it says how risky
// a device type is, not how well the row matches the query.
func deviceRowScore(row map[string]any, query string) int {
	q := normalizeDeviceName(query)
	name := normalizeDeviceName(str(row["device_name"]))
	score := 0

	queryWords := strings.Fields(q)
	categoryWords := make(map[string]bool)
	for _, w := range strings.Fields(normalizeDeviceName(str(row["product_category"]))) {
		categoryWords[w] = true
	}
	hits := 0
	for _, w := range queryWords {
		if categoryWords[w] || categoryWords[w+"s"] || categoryWords[w+"es"] {
			hits++
		}
	}
	switch {
	case len(queryWords) > 0 && hits == len(queryWords):
		score += 4
	case hits > 0:
		score += 2
	}
	switch str(row["matched_on"]) {
	case "Both":
		score += 3
	case "Product category":
		score++
	}
	switch {
	case q != "" && name == q:
		score -= 2
	case q != "" && strings.Contains(name, q):
		score += 2
	}
	return score
}

// queryTermIn reports whether text carries the query: as a substring of the
// normalised text, or with every query word present as a word of it (so
// "insulin pump" is in "Alternate Controller Enabled Insulin Infusion Pump").
func queryTermIn(text, query string) bool {
	q := normalizeDeviceName(query)
	if q == "" {
		return false
	}
	t := normalizeDeviceName(text)
	if strings.Contains(t, q) {
		return true
	}
	words := make(map[string]bool)
	for _, w := range strings.Fields(t) {
		words[w] = true
	}
	for _, w := range strings.Fields(q) {
		if !words[w] {
			return false
		}
	}
	return true
}

// annotateDeviceMatch records why a GUDID record matched the query, as
// match_strength and match_reason on its row. Strong: the query is in the
// device name or in the category the table shows (product_codes[0]), or it is
// the record's UDI-DI. A strong row whose query is only in the name — not in
// the shown category nor in any product code — says so ("Shoulder Pacemaker"
// is a muscle stimulator). Weak: the category search found the record only
// through a later product code (Zoll's ECG cable lists "Pacemaker, Cardiac,
// External Transcutaneous" fourth); the reason names that code, because the
// row itself never shows it.
func annotateDeviceMatch(row, raw map[string]any, query string) map[string]any {
	inName := queryTermIn(str(row["device_name"]), query)
	inCategory := queryTermIn(str(row["product_category"]), query)
	reason := ""
	switch {
	case inName && inCategory:
		reason = "Brand name + FDA category"
	case inName && !anyProductCodeHas(raw, query):
		reason = "Name contains the query; FDA category does not"
	case inName && str(raw["brand_name"]) == "":
		reason = "Device name" // no brand: the name is the clipped description
	case inName:
		reason = "Brand name"
	case inCategory:
		reason = "FDA category"
	}
	if reason == "" {
		q := strings.TrimSpace(query)
		for _, id := range asMaps(raw["identifiers"]) {
			if q != "" && strings.EqualFold(str(id["id"]), q) {
				reason = "UDI-DI"
				break
			}
		}
	}
	if reason != "" {
		row["match_strength"] = "strong"
		row["match_reason"] = reason
		return row
	}

	row["match_strength"] = "weak"
	row["match_reason"] = "openFDA match; query not found in the name or FDA categories"
	pcs := asMaps(raw["product_codes"])
	for i := 1; i < len(pcs); i++ {
		name := productCodeName(pcs[i])
		if !queryTermIn(name, query) {
			continue
		}
		code := str(pcs[i]["code"])
		if code == "" {
			row["match_reason"] = "Secondary FDA code: " + name
		} else {
			row["match_reason"] = "Secondary FDA code " + code + ": " + name
		}
		break
	}
	return row
}

// productCodeName is one product code's FDA name: the openfda device_name,
// else the code's own name.
func productCodeName(pc map[string]any) string {
	if of, ok := pc["openfda"].(map[string]any); ok {
		if name := str(of["device_name"]); name != "" {
			return name
		}
	}
	return str(pc["name"])
}

// anyProductCodeHas reports whether any product code on the record carries
// the query in its name.
func anyProductCodeHas(raw map[string]any, query string) bool {
	for _, pc := range asMaps(raw["product_codes"]) {
		if queryTermIn(productCodeName(pc), query) {
			return true
		}
	}
	return false
}

// deviceRowDetail counts the populated, informative fields of a row. Used only
// to choose the representative of a fold group — the richest record wins.
func deviceRowDetail(row map[string]any) int {
	n := 0
	for _, k := range []string{"udi", "device_class", "product_category", "registration_status", "listing_status", "sterilization", "latex", "last_update"} {
		if str(row[k]) != "" {
			n++
		}
	}
	return n + len(str(row["device_name"]))/40
}

// collapseDeviceGroups folds mass registrations: rows sharing a company, an FDA
// product category and a normalised device name are one product line, and one
// company's product line must not fill the page. The most informative row of
// each group is kept and carries similar_folded = how many rows it stands for,
// so nothing is dropped silently. Rows missing both a company and a name are
// never grouped. Input order is preserved.
func collapseDeviceGroups(rows []map[string]any) ([]map[string]any, int) {
	out := make([]map[string]any, 0, len(rows))
	index := make(map[string]int, len(rows))
	folded := 0
	for _, row := range rows {
		key := deviceGroupKey(row)
		if key == "" {
			out = append(out, row)
			continue
		}
		i, ok := index[key]
		if !ok {
			index[key] = len(out)
			out = append(out, row)
			continue
		}
		folded++
		kept := out[i]
		if deviceRowDetail(row) > deviceRowDetail(kept) {
			// The newcomer is richer: promote it, but keep the group's
			// accumulated matched_on evidence and its position.
			if str(kept["matched_on"]) == "Both" {
				row["matched_on"] = "Both"
			}
			out[i], kept = row, row
		} else if str(row["matched_on"]) == "Both" {
			kept["matched_on"] = "Both"
		}
		n, _ := kept["similar_folded"].(int)
		kept["similar_folded"] = n + 1
	}
	return out, folded
}

// deviceGroupKey is the collapseDeviceGroups key: company, FDA product
// category and normalised device name. "" means the row is never grouped.
func deviceGroupKey(row map[string]any) string {
	company := strings.ToLower(strings.TrimSpace(str(row["company"])))
	name := normalizeDeviceName(str(row["device_name"]))
	if company == "" && name == "" {
		return ""
	}
	return company + "\x00" + strings.ToLower(str(row["product_category"])) + "\x00" + name
}

// assignDeviceGroups sets row["group"] on every (UDI-deduplicated, unfolded)
// row to the 1-based position of its group's representative in the folded,
// ranked and capped result, so an unfolded export joins the folded one. The
// folding runs on shallow copies: the rows themselves keep their own
// matched_on and carry no similar_folded. A group cut by the cap gets 0.
// Returns the number of rows the folded result folds away.
func assignDeviceGroups(rows []map[string]any, query string, max int) int {
	const keyField = "\x00group_key"
	keys := make([]string, len(rows))
	copies := make([]map[string]any, len(rows))
	for i, row := range rows {
		keys[i] = deviceGroupKey(row)
		if keys[i] == "" {
			keys[i] = "\x01" + strconv.Itoa(i) // ungrouped: a group of its own
		}
		c := make(map[string]any, len(row)+1)
		for k, v := range row {
			c[k] = v
		}
		c[keyField] = keys[i]
		copies[i] = c
	}
	folded, n := collapseDeviceGroups(copies)
	rankDeviceRows(folded, query)
	if max > 0 && len(folded) > max {
		folded = folded[:max]
	}
	pos := make(map[string]int, len(folded))
	for i, c := range folded {
		pos[c[keyField].(string)] = i + 1
	}
	for i, row := range rows {
		row["group"] = pos[keys[i]]
	}
	return n
}

// rankDeviceRows orders the union by deviceRowScore, highest first. The sort is
// stable, so rows of equal evidence keep their union order (brand-name leg
// first) and the result stays deterministic.
func rankDeviceRows(rows []map[string]any, query string) {
	scores := make(map[int]int, len(rows))
	for i, row := range rows {
		scores[i] = deviceRowScore(row, query)
	}
	idx := make([]int, len(rows))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return scores[idx[a]] > scores[idx[b]] })
	sorted := make([]map[string]any, len(rows))
	for i, j := range idx {
		sorted[i] = rows[j]
	}
	copy(rows, sorted)
}

// mergeDeviceRows unions the brand-name and product-category result sets,
// deduplicating by UDI: a row present in both comes out once with matched_on
// "Both". Rows without a UDI are kept as-is (never collapsed onto each other).
// The full union is then collapsed (mass registrations) and ranked against the
// query BEFORE the cap is applied, so the category leg can never be truncated
// away by a brand-name leg that happened to arrive first.
// Returns the rows (capped at max), the number of UDI duplicates folded and
// the number of near-identical rows folded into a group representative.
func mergeDeviceRows(brand, category []map[string]any, query string, max int) ([]map[string]any, int, int) {
	return mergeDeviceRowsMode(brand, category, query, max, false)
}

// mergeDeviceRowsMode is mergeDeviceRows; unfolded skips the collapse (UDI
// dedupe, ranking and cap unchanged) and gives every row its group. The
// folded count is reported either way.
func mergeDeviceRowsMode(brand, category []map[string]any, query string, max int, unfolded bool) ([]map[string]any, int, int) {
	out := make([]map[string]any, 0, len(brand)+len(category))
	seen := make(map[string]int, len(brand)) // udi -> index in out
	dups := 0
	add := func(rows []map[string]any, label string) {
		for _, row := range rows {
			udi, _ := row["udi"].(string)
			if udi != "" {
				if i, ok := seen[udi]; ok {
					dups++
					if out[i]["matched_on"] != label {
						out[i]["matched_on"] = "Both"
					}
					continue
				}
				seen[udi] = len(out)
			}
			row["matched_on"] = label
			out = append(out, row)
		}
	}
	add(brand, "Brand name")
	add(category, "Product category")
	var folded int
	if unfolded {
		folded = assignDeviceGroups(out, query, max)
	} else {
		out, folded = collapseDeviceGroups(out)
	}
	rankDeviceRows(out, query)
	if max > 0 && len(out) > max {
		out = out[:max]
	}
	return out, dups, folded
}

// handleDevices answers /api/devices?device=X with flattened GUDID device
// records. Two searches run in parallel — brand name / UDI-DI (the existing
// source) and FDA product-category name (direct) — because major manufacturers
// rarely put the generic word in a brand name ("Azure XT DR MRI SureScan" is a
// pacemaker). One failing leg degrades to the other's results, not to a 502.
func handleDevices(w http.ResponseWriter, r *http.Request) {
	if !allowGET(w, r) {
		return
	}
	device := strings.TrimSpace(r.URL.Query().Get("device"))
	if device == "" {
		writeJSONError(w, http.StatusBadRequest, "device required")
		return
	}
	// unfolded=1 skips the mass-registration folding (the export's All records
	// sheet); absent keeps today's answer; any other value is rejected.
	uf, unfolded := r.URL.Query()["unfolded"]
	if unfolded && (len(uf) != 1 || uf[0] != "1") {
		writeJSONError(w, http.StatusBadRequest, "unfolded must be 1")
		return
	}
	src, ok := getSource("openfda_device_udi")
	if !ok {
		writeJSONError(w, http.StatusBadGateway, "UDI source unavailable")
		return
	}

	res, state, err := fetchDevicesMode(r.Context(), r.URL.Path, device, src, unfolded)
	if err != nil {
		return // the caller went away; nothing to write to
	}
	w.Header().Set("X-Cache", state)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(res.status)
	_, _ = w.Write(res.body)
}

// fetchDevices is the cached path shared by the handler and the prewarm.
func fetchDevices(ctx context.Context, path, device string, src sources.Source) (devicesResult, string, error) {
	return fetchDevicesMode(ctx, path, device, src, false)
}

// fetchDevicesMode is fetchDevices; an unfolded answer is cached under its own
// key, so it never replaces the folded one.
func fetchDevicesMode(ctx context.Context, path, device string, src sources.Source, unfolded bool) (devicesResult, string, error) {
	key := strings.ToLower(strings.TrimSpace(device))
	if unfolded {
		key = "unfolded\x00" + key
	}
	return sharedDevices.Do(ctx, key, func(ctx context.Context) devicesResult {
		return computeDevices(ctx, path, device, src, unfolded)
	})
}

// encodeDevicesBody encodes v exactly as writeJSON does (trailing newline).
func encodeDevicesBody(v any) []byte {
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(v)
	return buf.Bytes()
}

// computeDevices runs both UDI legs and builds the response. A both-legs
// failure is a 502 with ttl 0 (never cached); a complete answer gets
// devicesCacheTTL (stale-servable up to devicesStaleTTL), a rate_limited or
// partial one devicesShortTTL (never stale).
func computeDevices(ctx context.Context, path, device string, src sources.Source, unfolded bool) devicesResult {
	var (
		brandRecs  []sources.RawRecord
		brandTotal int
		brandErr   error
		catRecs    []map[string]any
		catTotal   int
		catPageLim bool // a later category page hit an upstream rate limit
		catErr     error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		var page sources.Page
		brandRecs, page, brandErr = src.Fetch(ctx, sources.Query{Term: device, Limit: 100})
		brandTotal = page.Total
	}()
	go func() {
		defer wg.Done()
		// Up to udiCategoryCap records in pages of 1000: one page missed real
		// devices ("pacemaker": 2,380 matches, 158 strong device groups, ACCOLADE
		// MRI DR among them, sat past the first 1,000).
		catRecs, catTotal, catPageLim, catErr = udiCategorySearch(ctx, device)
	}()
	wg.Wait()
	if brandErr != nil && catErr != nil {
		// The raw errors carry the upstream URL: log them, send a class only.
		reqLog.Error("upstream", "path", path, "leg", "brand", "err", brandErr.Error())
		reqLog.Error("upstream", "path", path, "leg", "category", "err", catErr.Error())
		code := cliutil.CodeUnavail
		if cliutil.IsRateLimited(brandErr) || cliutil.IsRateLimited(catErr) {
			code = cliutil.CodeRateLimited
		}
		return devicesResult{status: http.StatusBadGateway, body: encodeDevicesBody(map[string]any{
			"error":      "upstream data source failed",
			"code":       code,
			"disclaimer": cliutil.Disclaimer,
		})}
	}

	brandRows := make([]map[string]any, 0, len(brandRecs))
	for _, rec := range brandRecs {
		brandRows = append(brandRows, annotateDeviceMatch(deviceRow(rec.Raw), rec.Raw, device))
	}
	catRows := make([]map[string]any, 0, len(catRecs))
	for _, raw := range catRecs {
		catRows = append(catRows, annotateDeviceMatch(deviceRow(raw), raw, device))
	}
	// Cap = brand page (100) + category cap (3,000): every fetched row fits, so
	// the cut can never drop the weak matches the ranking puts last.
	rows, dups, folded := mergeDeviceRowsMode(brandRows, catRows, device, 100+udiCategoryCap, unfolded)

	resp := map[string]any{
		"records":          rows,
		"count":            len(rows),
		"total":            brandTotal + catTotal - dups,
		"total_brand":      brandTotal,
		"total_category":   catTotal,
		"fetched_category": len(catRecs),
		"folded_similar":   folded,
		"note":             "GUDID device records via openFDA device/udi; union of a brand-name/UDI-DI search (first 100 records) and an FDA product-category search (" + fmt.Sprintf("fetched %s of %s category records", thousands(len(catRecs)), thousands(catTotal)) + ", in pages of 1,000 up to 3,000; fetched_category says how many were fetched out of total_category), deduplicated by UDI (total is approximate when the sets overlap beyond the fetched pages); near-identical rows from one company's product line are folded into a single row carrying similar_folded, and rows are ranked by structural relevance (not by device class); the row cap (3,100) holds every fetched record, so no match is cut; match_strength is strong when the query is in the device name or the shown FDA category and weak when the record matched only through a secondary FDA product code, which match_reason names; registration data may be incomplete or delayed",
		"disclaimer":       cliutil.Disclaimer,
	}
	if unfolded {
		resp["unfolded"] = true
	}
	var partial []string
	rateLimited := catPageLim
	if brandErr != nil {
		reqLog.Error("upstream", "path", path, "leg", "brand", "err", brandErr.Error())
		msg, _ := cliutil.UpstreamClass(brandErr)
		partial = append(partial, "brand-name search unavailable: "+msg)
		rateLimited = rateLimited || cliutil.IsRateLimited(brandErr)
	}
	if catErr != nil {
		reqLog.Error("upstream", "path", path, "leg", "category", "err", catErr.Error())
		msg, _ := cliutil.UpstreamClass(catErr)
		partial = append(partial, "product-category search unavailable: "+msg)
		rateLimited = rateLimited || cliutil.IsRateLimited(catErr)
	}
	if partial != nil {
		resp["partial"] = partial
	}
	if rateLimited {
		resp["rate_limited"] = true
	}
	ttl, stale := devicesCacheTTL, devicesStaleTTL
	if rateLimited || partial != nil {
		ttl, stale = devicesShortTTL, 0
	}
	return devicesResult{status: http.StatusOK, body: encodeDevicesBody(resp), ttl: ttl, stale: stale}
}

// firstLine trims a multi-line stderr capture to its first line for the JSON
// error field; the full text stays server-side only.
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		s = "command failed"
	}
	return s
}
