package session

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/user/mini_code/config"
	"github.com/user/mini_code/provider"
)

func TestListSessionSummaries(t *testing.T) {
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	rootA := NewSessionRecord("root A", "build", "", "")
	rootA.Messages = []provider.Message{{Role: "user", Content: "a1"}, {Role: "assistant", Content: "a2"}, {Role: "user", Content: "a3"}}
	if err := store.Create(rootA); err != nil {
		t.Fatalf("create A: %v", err)
	}
	rootB := NewSessionRecord("root B", "build", "", "")
	if err := store.Create(rootB); err != nil {
		t.Fatalf("create B: %v", err)
	}
	sub := NewSessionRecord("sub of A", "explore", "", rootA.SessionID)
	sub.Messages = []provider.Message{{Role: "user", Content: "s1"}, {Role: "assistant", Content: "s2"}}
	if err := store.Create(sub); err != nil {
		t.Fatalf("create sub: %v", err)
	}

	summaries, err := store.ListSessionSummaries(100, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("expected 2 root sessions, got %d: %+v", len(summaries), summaries)
	}
	counts := map[string]int{}
	for _, s := range summaries {
		if s.SessionID == sub.SessionID {
			t.Fatalf("sub-agent session leaked into the root list: %+v", s)
		}
		counts[s.SessionID] = s.MessageCount
	}
	if counts[rootA.SessionID] != 3 {
		t.Errorf("root A message_count = %d, want 3", counts[rootA.SessionID])
	}
	if counts[rootB.SessionID] != 0 {
		t.Errorf("root B message_count = %d, want 0", counts[rootB.SessionID])
	}

	if err := store.Delete(rootA.SessionID); err != nil {
		t.Fatalf("delete A: %v", err)
	}
	summaries, err = store.ListSessionSummaries(100, 0)
	if err != nil {
		t.Fatalf("list after delete: %v", err)
	}
	if len(summaries) != 1 || summaries[0].SessionID != rootB.SessionID {
		t.Fatalf("expected only root B after delete, got %+v", summaries)
	}
}

func TestSetTitle(t *testing.T) {
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	rec := NewSessionRecord("old name", "build", "", "")
	if err := store.Create(rec); err != nil {
		t.Fatalf("create: %v", err)
	}
	updatedBefore := rec.UpdatedAt
	if err := store.SetTitle(rec.SessionID, "new name"); err != nil {
		t.Fatalf("set title: %v", err)
	}

	got, err := store.Get(rec.SessionID)
	if err != nil || got == nil {
		t.Fatalf("get: %v", err)
	}
	if got.Title != "new name" {
		t.Errorf("title = %q, want %q", got.Title, "new name")
	}
	if got.UpdatedAt != updatedBefore {
		t.Errorf("updated_at changed on rename: %q -> %q", updatedBefore, got.UpdatedAt)
	}
	sums, err := store.ListSessionSummaries(10, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(sums) != 1 || sums[0].Title != "new name" {
		t.Errorf("list title = %+v, want new name", sums)
	}
}

func TestRenameSession(t *testing.T) {
	mgr := newTestManager(t)
	sess, err := mgr.CreateSessionRecord("old", "build", "", nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := sess.ID()

	if err := mgr.RenameSession(id, "   "); err == nil {
		t.Fatal("expected error for blank title")
	}
	if err := mgr.RenameSession(id, strings.Repeat("长", MaxTitleLen+1)); err == nil {
		t.Fatal("expected error for over-long title")
	}
	if err := mgr.RenameSession("nope", "x"); err == nil {
		t.Fatal("expected error for unknown session")
	}
	if err := mgr.RenameSession(id, "  new title  "); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if got := sess.Title(); got != "new title" {
		t.Errorf("in-memory title = %q, want %q (trimmed)", got, "new title")
	}
	rec, err := mgr.GetStore().Get(id)
	if err != nil || rec == nil {
		t.Fatalf("get from store: %v", err)
	}
	if rec.Title != "new title" {
		t.Errorf("persisted title = %q, want %q", rec.Title, "new title")
	}
}

func TestSetModelKey(t *testing.T) {
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	rec := NewSessionRecord("model-test", "build", "", "")
	if err := store.Create(rec); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.SetModelKey(rec.SessionID, "gpt-4o"); err != nil {
		t.Fatalf("set model key: %v", err)
	}

	got, err := store.Get(rec.SessionID)
	if err != nil || got == nil {
		t.Fatalf("get: %v", err)
	}
	if got.ModelKey != "gpt-4o" {
		t.Errorf("model_key = %q, want %q", got.ModelKey, "gpt-4o")
	}
	sums, err := store.ListSessionSummaries(10, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(sums) != 1 || sums[0].ModelKey != "gpt-4o" {
		t.Errorf("list model_key = %+v, want gpt-4o", sums)
	}

	if err := store.SetModelKey(rec.SessionID, ""); err != nil {
		t.Fatalf("clear model key: %v", err)
	}
	got, err = store.Get(rec.SessionID)
	if err != nil || got == nil {
		t.Fatalf("get after clear: %v", err)
	}
	if got.ModelKey != "" {
		t.Errorf("model_key after clear = %q, want empty", got.ModelKey)
	}
}

func TestSetModel(t *testing.T) {
	mgr := newTestManager(t)
	mk := func(name string) *provider.ModelClient {
		c, err := provider.NewModelClient(config.ModelConfig{
			Provider: "vllm", BaseURL: "http://127.0.0.1:1", APIKey: "k",
			ModelName: name, MaxTokens: 100, ContextWindow: 4096,
		})
		if err != nil {
			t.Fatalf("NewModelClient(%s): %v", name, err)
		}
		return c
	}
	mgr.SetModels(map[string]*provider.ModelClient{"a": mk("a"), "b": mk("b")}, "a")

	sess, err := mgr.CreateSessionRecord("model-test", "build", "", nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := sess.ID()

	if err := mgr.SetModel(id, "nope"); err == nil {
		t.Fatal("expected error for unknown model")
	}
	if err := mgr.SetModel("nope", "a"); err == nil {
		t.Fatal("expected error for unknown session")
	}
	if err := mgr.SetModel(id, "b"); err != nil {
		t.Fatalf("set model: %v", err)
	}
	if got := sess.Record().ModelKey; got != "b" {
		t.Errorf("in-memory model_key = %q, want %q", got, "b")
	}
	rec, err := mgr.GetStore().Get(id)
	if err != nil || rec == nil {
		t.Fatalf("get from store: %v", err)
	}
	if rec.ModelKey != "b" {
		t.Errorf("persisted model_key = %q, want %q", rec.ModelKey, "b")
	}
	if got := mgr.ContextWindowFor("b"); got != 4096 {
		t.Errorf("ContextWindowFor(b) = %d, want 4096", got)
	}

	if err := mgr.SetModel(id, ""); err != nil {
		t.Fatalf("reset model: %v", err)
	}
	rec, err = mgr.GetStore().Get(id)
	if err != nil || rec == nil {
		t.Fatalf("get after reset: %v", err)
	}
	if rec.ModelKey != "" {
		t.Errorf("model_key after reset = %q, want empty", rec.ModelKey)
	}
}

func TestMigrateMessageBlob(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "agent.db")
	store, err := NewSessionStore(dbPath)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	rec := NewSessionRecord("legacy", "build", "", "")
	msgs := []provider.Message{{Role: "user", Content: "old work"}, {Role: "assistant", Content: "old answer"}}
	blob, _ := json.Marshal(msgs)
	if _, err := store.db.Execute(
		`INSERT INTO sessions (session_id, title, agent_role, work_dir, status, mode, model_key, channel_key, worker_id, messages, metadata, created_at, updated_at)
		 VALUES (?, 'legacy', 'build', '', 'idle', '', '', 'chan-legacy', '', ?, '{}', '2024-01-01T00:00:00Z', '2024-01-01T00:00:00Z')`,
		rec.SessionID, string(blob)); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	store.Close()

	store, err = NewSessionStore(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	got, err := store.Get(rec.SessionID)
	if err != nil || got == nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.Messages) != 2 || got.Messages[0].GetText() != "old work" || got.Messages[1].GetText() != "old answer" {
		t.Fatalf("migrated messages = %+v, want the legacy pair", got.Messages)
	}
	row, err := store.db.FetchOne("SELECT messages, message_count FROM sessions WHERE session_id = ?", rec.SessionID)
	if err != nil || row == nil {
		t.Fatalf("fetch row: %v", err)
	}
	if raw, _ := row["messages"].(string); raw != "[]" {
		t.Errorf("blob after migration = %q, want []", raw)
	}
	sums, err := store.ListSessionSummaries(10, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(sums) != 1 || sums[0].MessageCount != 2 {
		t.Errorf("summary = %+v, want message_count 2", sums)
	}

	byChan, err := store.GetByChannelKey("chan-legacy")
	if err != nil || byChan == nil {
		t.Fatalf("get by channel: %v", err)
	}
	if len(byChan.Messages) != 2 || byChan.Messages[1].GetText() != "old answer" {
		t.Fatalf("channel messages = %+v, want the per-row history", byChan.Messages)
	}
}

func TestMigrateMessageBlobClearsStaleBlobWithExistingRows(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "agent.db")
	store, err := NewSessionStore(dbPath)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	rec := NewSessionRecord("stale", "build", "", "")
	rec.Messages = []provider.Message{{Role: "user", Content: "fresh"}}
	if err := store.Create(rec); err != nil {
		t.Fatalf("create: %v", err)
	}
	stale, _ := json.Marshal([]provider.Message{{Role: "user", Content: "ancient blob"}})
	if _, err := store.db.Execute("UPDATE sessions SET messages = ? WHERE session_id = ?", string(stale), rec.SessionID); err != nil {
		t.Fatalf("plant stale blob: %v", err)
	}
	store.Close()

	store, err = NewSessionStore(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	row, err := store.db.FetchOne("SELECT messages FROM sessions WHERE session_id = ?", rec.SessionID)
	if err != nil || row == nil {
		t.Fatalf("fetch row: %v", err)
	}
	if raw, _ := row["messages"].(string); raw != "[]" {
		t.Fatalf("stale blob survived migration: %q", raw)
	}
	got, err := store.Get(rec.SessionID)
	if err != nil || got == nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.Messages) != 1 || got.Messages[0].GetText() != "fresh" {
		t.Fatalf("messages = %+v, want the per-row history untouched", got.Messages)
	}
}

func TestGetByChannelKeyUsesPerMessageRows(t *testing.T) {
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	rec := NewSessionRecord("chan", "build", "", "")
	rec.Messages = []provider.Message{{Role: "user", Content: "first"}}
	if err := store.Create(rec); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.SetChannelKey(rec.SessionID, "chan-x"); err != nil {
		t.Fatalf("set channel: %v", err)
	}
	if err := store.AppendMessages(rec.SessionID, []provider.Message{{Role: "assistant", Content: "second"}}, 2); err != nil {
		t.Fatalf("append: %v", err)
	}

	got, err := store.GetByChannelKey("chan-x")
	if err != nil || got == nil {
		t.Fatalf("get by channel: %v", err)
	}
	if len(got.Messages) != 2 || got.Messages[1].GetText() != "second" {
		t.Fatalf("channel messages = %+v, want both per-row messages", got.Messages)
	}
}

func TestListCountFallbackUsesPerMessageRows(t *testing.T) {
	store, err := NewSessionStore(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	rec := NewSessionRecord("fallback", "build", "", "")
	if err := store.Create(rec); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.AppendMessages(rec.SessionID, []provider.Message{{Role: "user", Content: "x"}, {Role: "assistant", Content: "y"}}, 2); err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := store.db.Execute("UPDATE sessions SET message_count = 0 WHERE session_id = ?", rec.SessionID); err != nil {
		t.Fatalf("zero count: %v", err)
	}
	sums, err := store.ListSessionSummaries(10, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(sums) != 1 || sums[0].MessageCount != 2 {
		t.Fatalf("summary = %+v, want fallback count 2 from session_message", sums)
	}
}
