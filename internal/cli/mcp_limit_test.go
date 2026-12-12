package cli

import (
	"net/http"
	"testing"
	"time"
)

// T9: one cost-based limiter for every MCP tool: 80 tokens per minute, burst
// 40; search_devices costs 4, device_dossier 13. The clock is fixed, so no
// token comes back until the test moves it.
func TestMCPRateLimitByCost(t *testing.T) {
	t.Run("dossier", func(t *testing.T) {
		stub := useDispatchStub(t, 0, stubDossier, "")
		cs := connectMCP(t, serveTest(t))
		for i := 0; i < 3; i++ {
			callOK(t, cs, "device_dossier", map[string]any{"device": "pacemaker"})
		}
		// 40 - 3*13 = 1 token left; 13 more need 12, at 80/60 per second: 9 s.
		if text := callErr(t, cs, "device_dossier", map[string]any{"device": "pacemaker"}); text != "rate limit: retry in 9 s" {
			t.Fatalf("4th dossier: error %q, want \"rate limit: retry in 9 s\"", text)
		}
		if n := stub.count(); n != 3 {
			t.Fatalf("dispatch count %d, want 3: a limited call must not dispatch", n)
		}
		// The refused call gave its reservation back: 8.9 s is still too early.
		advanceMCPClock(8900 * time.Millisecond)
		if text := callErr(t, cs, "device_dossier", map[string]any{"device": "pacemaker"}); text != "rate limit: retry in 1 s" {
			t.Fatalf("after 8.9 s: error %q, want \"rate limit: retry in 1 s\"", text)
		}
		// Well past the 9 s, so float rounding in the limiter cannot matter.
		advanceMCPClock(time.Second)
		callOK(t, cs, "device_dossier", map[string]any{"device": "pacemaker"})
		if n := stub.count(); n != 4 {
			t.Fatalf("dispatch count %d, want 4", n)
		}
	})
	t.Run("search", func(t *testing.T) {
		stub := useDispatchStub(t, 0, stubSearchHit, "")
		cs := connectMCP(t, serveTest(t))
		for i := 0; i < 10; i++ {
			callOK(t, cs, "search_devices", map[string]any{"device": "pacemaker"})
		}
		// 40 tokens used; 4 more at 80/60 per second: 3 s.
		if text := callErr(t, cs, "search_devices", map[string]any{"device": "pacemaker"}); text != "rate limit: retry in 3 s" {
			t.Fatalf("11th search: error %q, want \"rate limit: retry in 3 s\"", text)
		}
		if n := stub.count(); n != 10 {
			t.Fatalf("dispatch count %d, want 10", n)
		}
	})
	t.Run("one limiter for all tools", func(t *testing.T) {
		useDispatchStub(t, 0, stubCompare, "")
		cs := connectMCP(t, serveTest(t))
		// 3 dossiers (39) leave 1 token; a compare (6) needs 5 more: 3.75 s -> 4 s.
		for i := 0; i < 3; i++ {
			callOK(t, cs, "device_dossier", map[string]any{"device": "pacemaker"})
		}
		if text := callErr(t, cs, "compare_devices", map[string]any{"a": "pacemaker", "b": "stent"}); text != "rate limit: retry in 4 s" {
			t.Fatalf("compare after 3 dossiers: error %q, want \"rate limit: retry in 4 s\"", text)
		}
	})
}

// T10: one MCP run at a time. With one MCP call held inside dispatch, a second
// MCP call is refused as busy after a short wait, and the web page is still
// served.
func TestMCPSemaphoreOneRun(t *testing.T) {
	if mcpSlots != 1 {
		t.Fatalf("mcpSlots = %d, want 1", mcpSlots)
	}
	stub := useDispatchStub(t, 0, stubSearchHit, "")
	stub.blockOn = "block-me"
	stub.entered = make(chan struct{}, 1)
	stub.release = make(chan struct{})
	oldWait := mcpSlotWait
	mcpSlotWait = 100 * time.Millisecond
	t.Cleanup(func() { mcpSlotWait = oldWait })

	ts := serveTest(t)
	cs := connectMCP(t, ts)

	type result struct {
		text  string
		isErr bool
		err   error
	}
	first := make(chan result, 1)
	go func() {
		text, isErr, _, err := callToolErr(cs, "search_devices", map[string]any{"device": "block-me"})
		first <- result{text, isErr, err}
	}()
	select {
	case <-stub.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first MCP call never reached dispatch")
	}
	released := false
	defer func() {
		if !released {
			close(stub.release)
		}
	}()

	if text := callErr(t, cs, "search_devices", map[string]any{"device": "pacemaker"}); text != "server busy, retry shortly" {
		t.Errorf("second MCP call: error %q, want \"server busy, retry shortly\"", text)
	}
	if status, _, _, body := webGet(t, ts, "/api/search?device=pacemaker"); status != http.StatusOK || body != stubSearchHit {
		t.Errorf("web /api/search with the MCP slot held: status %d body %q, want 200", status, body)
	}

	close(stub.release)
	released = true
	r := <-first
	if r.err != nil || r.isErr {
		t.Fatalf("first MCP call: err=%v isError=%v text=%q", r.err, r.isErr, r.text)
	}
	// block-me and the web call dispatched; the busy MCP call did not.
	if n := stub.count(); n != 2 {
		t.Errorf("dispatch count %d, want 2", n)
	}
}
