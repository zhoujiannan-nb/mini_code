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

func TestManualCompactRebuildsIdleSession(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sseText(w, "## Goal\nmanual summary")
	}))
	defer srv.Close()
	client := newClientWithBudget(t, srv.URL, 262144, 1024)
	defer client.Close()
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

	before, after, err := s.ManualCompact(context.Background(), "")
	if err != nil {
		t.Fatalf("ManualCompact: %v", err)
	}
	if after >= before {
		t.Fatalf("manual compaction should shrink: %d -> %d", before, after)
	}
	msgs := s.SnapshotMessages()
	if len(msgs) < 2 || !strings.Contains(msgs[1].GetText(), "<previous-summary>") {
		t.Fatalf("rebuilt context should head with the summary: %+v", msgs[:2])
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
