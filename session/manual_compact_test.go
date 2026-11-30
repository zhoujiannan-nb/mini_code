package session

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/user/mini_code/provider"
)

func manualCompactEnv(t *testing.T, handler func(w http.ResponseWriter, n int)) (*SessionManager, *Session, *captureServer) {
	t.Helper()
	srv := &captureServer{handler: handler}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	client := newClientWithBudget(t, ts.URL, 262144, 1024)
	t.Cleanup(func() { client.Close() })
	mgr, err := NewSessionManager(client, filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	t.Cleanup(func() { mgr.Close() })
	s := mustSession(t, mgr, "manual compact")
	s.mu.Lock()
	s.record.Messages = []provider.Message{
		{Role: "user", Content: strings.Repeat("old question about the kernel benchmark ", 100)},
		{Role: "assistant", Content: strings.Repeat("old answer with detailed measurements ", 100)},
		{Role: "user", Content: "next question"},
		{Role: "assistant", Content: "a1"},
		{Role: "assistant", Content: "a2"},
		{Role: "assistant", Content: "a3"},
	}
	s.mu.Unlock()
	return mgr, s, srv
}

func TestManualCompactRunsAsVisibleCompactionTurn(t *testing.T) {
	mgr, s, srv := manualCompactEnv(t, func(w http.ResponseWriter, n int) {
		sseText(w, "## Goal\nmanual summary")
	})
	before := s.CalibratedTokenCount()
	req := BuildCompactRequest("")
	s.QueueUserMessage(req.GetText())
	if _, _, err := s.Prompt(context.Background(), req.GetText(), nil, 1); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if srv.count() != 1 {
		t.Fatalf("manual compaction should spend exactly one turn on the summary, got %d requests", srv.count())
	}
	last := msgAt(t, srv.at(0), len(srv.at(0).Messages)-1)
	if !IsCompactRequest(last) {
		t.Fatalf("the request must end with the compaction instruction: %q", last.GetText())
	}
	msgs := s.SnapshotMessages()
	if len(msgs) < 2 || !strings.Contains(msgs[1].GetText(), "<previous-summary>") {
		t.Fatalf("rebuilt context should head with the summary: %+v", msgs[:2])
	}
	if after := s.CalibratedTokenCount(); after >= before {
		t.Fatalf("manual compaction should shrink: %d -> %d", before, after)
	}
	evs, err := mgr.GetStore().ListEvents(s.ID(), 0, 100)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	done := false
	for _, e := range evs {
		if e.Type == EventCompaction && e.Payload["kind"] == "manual" && e.Payload["phase"] == "done" {
			done = true
		}
	}
	if !done {
		t.Fatal("manual compaction done event missing")
	}
}

func TestManualCompactWithoutSummaryFailsTheTurn(t *testing.T) {
	mgr, s, _ := manualCompactEnv(t, func(w http.ResponseWriter, n int) {
		sseEmpty(w)
	})
	req := BuildCompactRequest("")
	s.QueueUserMessage(req.GetText())
	_, _, err := s.Prompt(context.Background(), req.GetText(), nil, 1)
	if err == nil {
		t.Fatal("a summary-less manual compaction must surface an error, not silently pass")
	}
	evs, err2 := mgr.GetStore().ListEvents(s.ID(), 0, 100)
	if err2 != nil {
		t.Fatalf("ListEvents: %v", err2)
	}
	failed := false
	for _, e := range evs {
		if e.Type == EventCompaction && e.Payload["kind"] == "manual" && e.Payload["phase"] == "error" {
			failed = true
		}
	}
	if !failed {
		t.Fatal("manual compaction error event missing")
	}
	for _, m := range s.SnapshotMessages() {
		if IsCompactRequest(m) {
			t.Fatal("the failed compaction instruction must not linger in the context")
		}
	}
}

func TestRequestManualCompactionQueuesWhenRunning(t *testing.T) {
	mgr, _ := newDeliveryEnv(t)
	s := mustSession(t, mgr, "busy compact")
	mgr.SetActiveTaskCheck(func(string) bool { return true })
	if err := mgr.RequestManualCompaction(s.ID(), "keep tests"); err != nil {
		t.Fatalf("RequestManualCompaction: %v", err)
	}
	if !s.HasPendingInput() {
		t.Fatal("running session should queue the compaction request")
	}
	msgs := s.SnapshotMessages()
	last := msgs[len(msgs)-1]
	if !IsCompactRequest(last) || !strings.Contains(last.GetText(), "keep tests") {
		t.Fatalf("queued message should be the compaction instruction: %q", last.GetText())
	}
}

func TestRequestManualCompactionIdleGoesThroughTheDeliverHook(t *testing.T) {
	mgr, rec := newDeliveryEnv(t)
	s := mustSession(t, mgr, "idle compact")
	s.mu.Lock()
	s.record.Messages = []provider.Message{{Role: "user", Content: "earlier work"}}
	s.mu.Unlock()
	if err := mgr.RequestManualCompaction(s.ID(), ""); err != nil {
		t.Fatalf("RequestManualCompaction: %v", err)
	}
	got := rec.forSession(s.ID())
	if len(got) != 1 || !IsCompactRequestText(got[0]) {
		t.Fatalf("idle manual compaction should deliver a compaction task, got %v", got)
	}
	s.QueueUserMessage(got[0])
	if err := mgr.RequestManualCompaction(s.ID(), ""); err == nil {
		t.Fatal("a second request while one is pending must be refused")
	}
}

func TestRequestManualCompactionEmptySessionRefused(t *testing.T) {
	mgr, _ := newDeliveryEnv(t)
	s := mustSession(t, mgr, "empty compact")
	if err := mgr.RequestManualCompaction(s.ID(), ""); err == nil {
		t.Fatal("empty session should refuse compaction")
	}
}