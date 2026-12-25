package session

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/user/mini_code/provider"
	"github.com/user/mini_code/tools"
)

func TestCompactionMadeProgressUsesThePreCompactionSize(t *testing.T) {
	// Regression: the second compaction of a long session kept a larger tail
	// (21350 -> 31307 tokens) than the first one, which used to be mistaken for
	// "no progress" and permanently disabled automatic compaction.
	if !compactionMadeProgress(194557, 31307) {
		t.Fatal("a compaction from 194557 down to 31307 tokens made no progress")
	}
	if compactionMadeProgress(5000, 5000) || compactionMadeProgress(5000, 6000) {
		t.Fatal("a rebuild that does not shrink the request must be reported as no progress")
	}
}

func TestCompactionStaysEnabledAfterLaterSummaryKeepsLargerTail(t *testing.T) {
	state := tools.NewContextState()
	srv := &captureServer{}
	srv.handler = func(w http.ResponseWriter, n int) {
		switch n {
		case 1:
			state.RequestCompaction("")
			sseEmpty(w)
		case 2:
			sseText(w, "## Goal\nsummary one")
		case 3:
			state.RequestCompaction("")
			sseEmpty(w)
		case 4:
			sseText(w, "## Goal\nsummary two")
		default:
			sseText(w, "done")
		}
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	loop, client := newTestLoop(t, ts.URL)
	defer client.Close()
	loop.compactionOn = true
	loop.SetContextState(state)
	// Simulate a previous compaction whose resulting context was tiny.
	loop.lastCompactionTokens = 1

	var compactionDone int
	loop.SetEventSink(func(typ string, turn int, payload map[string]any) {
		if typ == EventCompaction && payload["phase"] == "done" {
			compactionDone++
		}
	})

	if _, err := loop.Run(context.Background(), "SYSTEM PROMPT", "task", nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if loop.compactionBlocked {
		t.Fatal("a successful second compaction was misclassified as no progress and blocked future compaction")
	}
	if compactionDone < 2 {
		t.Fatalf("expected two completed compactions, got %d (requests: %d)", compactionDone, srv.count())
	}
}

func TestCompactionTurnFitsOversizedHistoryBeforeCallingModel(t *testing.T) {
	var rejected int32
	var gotCompact int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		total, hasCompact := 0, false
		for _, raw := range req.Messages {
			var m provider.Message
			_ = json.Unmarshal(raw, &m)
			total += countTokens(m)
			if IsCompactRequest(m) {
				hasCompact = true
			}
		}
		if total > 3850 {
			atomic.AddInt32(&rejected, 1)
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"This model's maximum context length is 2000 tokens. However, your prompt contains too many input tokens","code":"context_length_exceeded"}}`))
			return
		}
		if hasCompact {
			atomic.AddInt32(&gotCompact, 1)
			sseText(w, "## Goal\nfit summary")
			return
		}
		sseText(w, "finished")
	}))
	defer ts.Close()

	// contextWindow 4096 -> the compaction request is fitted to ~3686 tokens.
	client := newClientWithBudget(t, ts.URL, 4096, 100)
	defer client.Close()
	loop := NewAgentLoop(client, 8, nil, testToolDefs(), nil, nil, nil, nil)
	loop.compactionOn = true

	// Each message is below shrinkForOverflow's 1024-token truncation threshold,
	// so only dropping the oldest turns can bring the request under the limit.
	content := strings.Repeat("detail ", 900)
	history := []provider.Message{
		{Role: "system", Content: "SYSTEM PROMPT"},
		{Role: "user", Content: content},
		{Role: "assistant", Content: content},
		{Role: "user", Content: content},
		{Role: "assistant", Content: content},
	}
	res, err := loop.Run(context.Background(), "SYSTEM PROMPT", "continue", history)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Success || res.Content != "finished" {
		t.Fatalf("loop should compact an oversized history and finish, got %+v", res)
	}
	if atomic.LoadInt32(&rejected) != 0 {
		t.Fatalf("the compaction request should have been fitted before hitting the model, got %d over-limit requests", rejected)
	}
	if atomic.LoadInt32(&gotCompact) == 0 {
		t.Fatal("the compaction request was never sent")
	}
}

func TestCompactionTurnRetriesAfterProviderStillRejectsOversizedPrompt(t *testing.T) {
	var rejected, gotCompact int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		total, hasCompact := 0, false
		for _, raw := range req.Messages {
			var m provider.Message
			_ = json.Unmarshal(raw, &m)
			total += countTokens(m)
			if IsCompactRequest(m) {
				hasCompact = true
			}
		}
		// Stricter than the client's own estimate: the first fitted compaction
		// request is still rejected, forcing recoverFromOverflow to trim harder.
		if total > 2000 {
			atomic.AddInt32(&rejected, 1)
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"This model's maximum context length is 2000 tokens. However, your prompt contains too many input tokens","code":"context_length_exceeded"}}`))
			return
		}
		if hasCompact {
			atomic.AddInt32(&gotCompact, 1)
			sseText(w, "## Goal\nrecovered summary")
			return
		}
		sseText(w, "finished after compaction")
	}))
	defer ts.Close()

	client := newClientWithBudget(t, ts.URL, 4096, 100)
	defer client.Close()
	loop := NewAgentLoop(client, 10, nil, testToolDefs(), nil, nil, nil, nil)
	loop.compactionOn = true

	content := strings.Repeat("detail ", 900)
	history := []provider.Message{
		{Role: "system", Content: "SYSTEM PROMPT"},
		{Role: "user", Content: content},
		{Role: "assistant", Content: content},
		{Role: "user", Content: content},
		{Role: "assistant", Content: content},
	}
	res, err := loop.Run(context.Background(), "SYSTEM PROMPT", "continue", history)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res == nil || !res.Success {
		t.Fatalf("loop should recover and finish after a rejected compaction request, got %+v", res)
	}
	if atomic.LoadInt32(&rejected) == 0 {
		t.Fatal("test did not exercise the provider-rejected compaction path")
	}
	if atomic.LoadInt32(&gotCompact) == 0 {
		t.Fatal("the trimmed compaction request was never accepted")
	}
}
