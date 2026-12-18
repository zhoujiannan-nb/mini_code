package session

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/user/mini_code/tools"
)

const (
	altNudgeFirstPhrase  = "Stop the alternation"
	altNudgeSecondPhrase = "STILL alternating"
)

func alternatingSSEServer(t *testing.T, altTurns int, withBreak bool) *httptest.Server {
	t.Helper()
	var requests int64
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&requests, 1)
		turn := int(n)
		w.Header().Set("Content-Type", "text/event-stream")
		switch {
		case turn <= altTurns:
			if turn%2 == 1 {
				writeSSEChunk(w, sseToolCallChunk("exec", `{\"command\":\"ls\"}`, "tool_calls"))
			} else {
				writeSSEChunk(w, sseToolCallChunk("exec", `{\"command\":\"dir\"}`, "tool_calls"))
			}
		case withBreak && turn == altTurns+1:
			writeSSEChunk(w, sseToolCallChunk("exec", `{\"command\":\"type notes.txt\"}`, "tool_calls"))
		default:
			writeSSEChunk(w, sseTextChunk("done", "stop"))
		}
		w.Write([]byte("data: [DONE]\n\n"))
	}))
}

func TestNudgeOnAlternatingToolCalls(t *testing.T) {
	reg := tools.NewToolRegistry()
	reg.Register(&fakeTool{name: "exec", result: "ok"})

	srv := alternatingSSEServer(t, 6, false)
	defer srv.Close()

	loop, client := newTestLoop(t, srv.URL)
	defer client.Close()
	loop.tools = reg
	loop.maxTurns = 20

	res, err := loop.Run(context.Background(), "system prompt", "do it", nil)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected success, got error: %q", res.Error)
	}
	if got := countNudges(res.Messages, altNudgeFirstPhrase); got != 1 {
		t.Fatalf("expected exactly 1 alternating nudge, got %d", got)
	}
	if got := countNudges(res.Messages, nudgeFirstPhrase); got != 0 {
		t.Fatalf("expected no exact-repeat nudge, got %d", got)
	}
}

func TestNoAltNudgeOnBrokenAlternation(t *testing.T) {
	reg := tools.NewToolRegistry()
	reg.Register(&fakeTool{name: "exec", result: "ok"})

	srv := alternatingSSEServer(t, 5, true)
	defer srv.Close()

	loop, client := newTestLoop(t, srv.URL)
	defer client.Close()
	loop.tools = reg
	loop.maxTurns = 20

	res, err := loop.Run(context.Background(), "system prompt", "do it", nil)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected success, got error: %q", res.Error)
	}
	if got := countNudges(res.Messages, altNudgeFirstPhrase); got != 0 {
		t.Fatalf("expected no alternating nudge for broken alternation, got %d", got)
	}
	if got := countNudges(res.Messages, nudgeFirstPhrase); got != 0 {
		t.Fatalf("expected no exact-repeat nudge, got %d", got)
	}
}

func TestAltNudgeEscalatesOnce(t *testing.T) {
	reg := tools.NewToolRegistry()
	reg.Register(&fakeTool{name: "exec", result: "ok"})

	srv := alternatingSSEServer(t, 12, false)
	defer srv.Close()

	loop, client := newTestLoop(t, srv.URL)
	defer client.Close()
	loop.tools = reg
	loop.maxTurns = 20

	res, err := loop.Run(context.Background(), "system prompt", "do it", nil)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected success, got error: %q", res.Error)
	}
	if got := countNudges(res.Messages, altNudgeFirstPhrase); got != 1 {
		t.Fatalf("expected exactly 1 first-level alternating nudge, got %d", got)
	}
	if got := countNudges(res.Messages, altNudgeSecondPhrase); got != 1 {
		t.Fatalf("expected exactly 1 second-level alternating nudge, got %d", got)
	}
}

func TestAlternatingOmniCallsWithFreshTokensAreStillNudged(t *testing.T) {
	reg := tools.NewToolRegistry()
	reg.Register(&fakeTool{name: "omni_act", result: "ok"})

	var requests int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(atomic.AddInt64(&requests, 1))
		w.Header().Set("Content-Type", "text/event-stream")
		if n <= 6 {
			key := "Up"
			if n%2 == 0 {
				key = "Down"
			}
			// Every action has a fresh token, exactly like the real tool.
			args := fmt.Sprintf(`{\"snapshot_token\":\"17660000%02d.0\",\"action\":\"key\",\"key\":\"%s\"}`, n, key)
			writeSSEChunk(w, sseToolCallChunk("omni_act", args, "tool_calls"))
		} else {
			writeSSEChunk(w, sseTextChunk("done", "stop"))
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	loop, client := newTestLoop(t, srv.URL)
	defer client.Close()
	loop.tools = reg
	loop.maxTurns = 20

	res, err := loop.Run(context.Background(), "system prompt", "solve a puzzle", nil)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected success, got error: %q", res.Error)
	}
	if got := countNudges(res.Messages, altNudgeFirstPhrase); got != 1 {
		t.Fatalf("changing snapshot_token hid the alternating loop: got %d nudges, want 1", got)
	}
}

func TestAlternatingPairPure(t *testing.T) {
	cases := []struct {
		name    string
		hist    []string
		wantOK  bool
		wantKey string
	}{
		{"strict alternation", []string{"A", "B", "A", "B", "A", "B"}, true, "A\x01B"},
		{"order-independent key", []string{"B", "A", "B", "A", "B", "A"}, true, "A\x01B"},
		{"too short", []string{"A", "B", "A", "B", "A"}, false, ""},
		{"same call repeated", []string{"A", "A", "A", "A", "A", "A"}, false, ""},
		{"three distinct calls", []string{"A", "B", "C", "A", "B", "C"}, false, ""},
		{"broken at the end", []string{"A", "B", "A", "B", "A", "C"}, false, ""},
		{"broken in the middle", []string{"A", "B", "B", "A", "B", "A"}, false, ""},
	}
	for _, c := range cases {
		gotKey, gotOK := alternatingPair(c.hist)
		if gotOK != c.wantOK || (gotOK && gotKey != c.wantKey) {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", c.name, gotKey, gotOK, c.wantKey, c.wantOK)
		}
	}
}

func TestCallDescPure(t *testing.T) {
	if got := callDesc("exec\x00"); got != "exec" {
		t.Errorf("empty args: got %q, want %q", got, "exec")
	}
	if got := callDesc("exec\x00{\"command\":\"ls\"}"); got != `exec({"command":"ls"})` {
		t.Errorf("short args: got %q", got)
	}
	long := "exec\x00" + makeLongString(200)
	if got := callDesc(long); !strings.HasSuffix(got, "…)") || len(got) > len("exec(")+80+len("…)") {
		t.Errorf("long args not truncated: %q (len %d)", got, len(got))
	}
}

func makeLongString(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('a' + i%26)
	}
	return string(b)
}
