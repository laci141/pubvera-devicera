package cli

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// Every /api route that takes user text refuses more than 500 characters with
// a 400 before any handler, command or upstream call runs. Driven through
// NewServeHandler, so a route that bypasses the middleware would fail here.
func TestAPIRejectsLongText(t *testing.T) {
	ts := httptest.NewServer(NewServeHandler())
	defer ts.Close()
	long := strings.Repeat("a", 501)
	for _, c := range []struct{ path, param string }{
		{"/api/search", "device"},
		{"/api/signals", "device"},
		{"/api/dossier", "device"},
		{"/api/trend", "device"},
		{"/api/failure-modes", "device"},
		{"/api/devices", "device"},
		{"/api/compare", "a"},
		{"/api/compare", "b"},
	} {
		q := url.Values{c.param: {long}}
		if c.path == "/api/compare" {
			other := map[string]string{"a": "b", "b": "a"}[c.param]
			q.Set(other, "x")
		}
		status, v := getJSON(t, ts.URL+c.path+"?"+q.Encode())
		if status != http.StatusBadRequest {
			t.Errorf("%s %s: status %d, want 400", c.path, c.param, status)
		}
		if want := c.param + " is too long (max 500 characters)"; v["error"] != want {
			t.Errorf("%s %s: error %v, want %q", c.path, c.param, v["error"], want)
		}
	}
}

// The limit itself: 500 characters pass (counted as characters, not bytes, and
// after trimming), 501 do not. Calls the middleware with a stub next handler,
// so nothing reaches the network.
func TestWithTextLimitBoundary(t *testing.T) {
	passed := 0
	h := withTextLimit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		passed++
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, c := range []struct {
		name string
		v    string
		ok   bool
	}{
		{"500 characters", strings.Repeat("a", 500), true},
		{"500 accented characters (1000 bytes)", strings.Repeat("á", 500), true},
		{"trimmed spaces do not count", "  " + strings.Repeat("a", 500) + "  ", true},
		{"501 characters", strings.Repeat("a", 501), false},
		{"501 accented characters", strings.Repeat("á", 501), false},
	} {
		before := passed
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/search?device="+url.QueryEscape(c.v), nil))
		got := passed > before
		if got != c.ok {
			t.Errorf("%s: passed=%v (status %d), want %v", c.name, got, rec.Code, c.ok)
		}
		if !c.ok && rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", c.name, rec.Code)
		}
	}
	// Paths outside /api/ are not checked (the /mcp tools have their own limit).
	before := passed
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/mcp?device="+strings.Repeat("a", 501), nil))
	if passed != before+1 {
		t.Errorf("non-/api path was checked: status %d", rec.Code)
	}
}
