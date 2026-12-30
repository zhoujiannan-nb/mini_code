package session

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/user/mini_code/provider"
)

func teamSchemaCount(t *testing.T, req capturedRequest) int {
	t.Helper()
	if len(req.Tools) == 0 || string(req.Tools) == "null" {
		return 0
	}
	var defs []provider.ToolSchema
	if err := json.Unmarshal(req.Tools, &defs); err != nil {
		t.Fatalf("decode tool schemas: %v", err)
	}
	n := 0
	for _, d := range defs {
		if strings.HasPrefix(d.Function.Name, "team_task_") {
			n++
		}
	}
	return n
}

func assertCapturedPrefix(t *testing.T, prev, cur capturedRequest) {
	t.Helper()
	if len(cur.Messages) < len(prev.Messages) {
		t.Fatalf("request shrank from %d to %d messages", len(prev.Messages), len(cur.Messages))
	}
	for i := range prev.Messages {
		if string(prev.Messages[i]) != string(cur.Messages[i]) {
			t.Fatalf("message %d changed between requests (prefix cache invalidated):\n before: %s\n after:  %s",
				i, prev.Messages[i], cur.Messages[i])
		}
	}
}

func countReminderInRequest(t *testing.T, req capturedRequest, text string) int {
	t.Helper()
	n := 0
	for i := range req.Messages {
		m := msgAt(t, req, i)
		if m.Role == "user" && m.GetText() == text {
			n++
		}
	}
	return n
}

func countAllTeamReminders(t *testing.T, req capturedRequest) int {
	t.Helper()
	n := 0
	for i := range req.Messages {
		if isTeamPolicyReminder(msgAt(t, req, i)) {
			n++
		}
	}
	return n
}

func countMessagesMatching(messages []provider.Message, text string) int {
	n := 0
	for _, m := range messages {
		if m.Role == "user" && m.GetText() == text {
			n++
		}
	}
	return n
}

func TestTeamPolicyRemindersAcrossToggles(t *testing.T) {
	replies := []string{"reply one", "reply two", "reply three", "reply four", "reply five", "reply six"}
	srv := &captureServer{}
	srv.handler = func(w http.ResponseWriter, n int) {
		if n <= len(replies) {
			sseText(w, replies[n-1])
			return
		}
		sseText(w, "unexpected extra reply")
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	client := newClientWithBudget(t, ts.URL, 128000, 200)
	defer client.Close()
	mgr, err := NewSessionManager(client, filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	root, err := mgr.CreateSessionRecord("team toggle", "build", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord: %v", err)
	}
	run := func(goal string) {
		t.Helper()
		if _, _, err := root.Prompt(context.Background(), goal, nil, 3); err != nil {
			t.Fatalf("Prompt(%q): %v", goal, err)
		}
	}
	setTeam := func(enabled bool) {
		t.Helper()
		if err := mgr.Teams().TeamSetEnabled(root.ID(), enabled); err != nil {
			t.Fatalf("TeamSetEnabled(%v): %v", enabled, err)
		}
	}

	// Baseline: Team disabled, no policy in the system prompt.
	run("first")
	if srv.count() != 1 {
		t.Fatalf("expected 1 model request for the baseline prompt, got %d", srv.count())
	}
	req1 := srv.at(0)
	if got := teamSchemaCount(t, req1); got != 0 {
		t.Fatalf("disabled Team exposed %d team schemas", got)
	}
	if sys := msgAt(t, req1, 0); sys.Role != "system" || strings.Contains(sys.GetText(), teamPolicy) {
		t.Fatalf("baseline system must not carry the Team policy: %q", sys.GetText())
	}

	// Enable mid-session: append an enable reminder before the new user turn,
	// without touching the cached system head or earlier messages.
	setTeam(true)
	run("second")
	req2 := srv.at(1)
	assertCapturedPrefix(t, req1, req2)
	if len(req2.Messages) != len(req1.Messages)+3 {
		t.Fatalf("enabled request has %d messages, want %d (assistant + reminder + user)",
			len(req2.Messages), len(req1.Messages)+3)
	}
	if got := teamSchemaCount(t, req2); got != 4 {
		t.Fatalf("enabled Team exposed %d team schemas, want 4", got)
	}
	if sys := msgAt(t, req2, 0); strings.Contains(sys.GetText(), teamPolicy) {
		t.Fatal("enabling mid-session rewrote the cached system head")
	}
	if got := msgAt(t, req2, len(req2.Messages)-2); got.Role != "user" || got.GetText() != teamPolicyReminder(true) {
		t.Fatalf("enable reminder = role %q content %q", got.Role, got.GetText())
	}
	if got := msgAt(t, req2, len(req2.Messages)-1); got.Role != "user" || got.GetText() != "second" {
		t.Fatalf("new user turn did not follow the reminder: role %q content %q", got.Role, got.GetText())
	}
	if n := countReminderInRequest(t, req2, teamPolicyReminder(true)); n != 1 {
		t.Fatalf("enable reminder count = %d, want 1", n)
	}

	// Still enabled: no duplicate reminder and the whole prior request remains
	// a byte-identical prefix.
	run("third")
	req3 := srv.at(2)
	assertCapturedPrefix(t, req2, req3)
	if len(req3.Messages) != len(req2.Messages)+2 {
		t.Fatalf("unchanged enabled state added messages: %d -> %d", len(req2.Messages), len(req3.Messages))
	}
	if n := countReminderInRequest(t, req3, teamPolicyReminder(true)); n != 1 {
		t.Fatalf("unchanged enabled state duplicated the reminder: %d", n)
	}
	if got := msgAt(t, req3, len(req3.Messages)-1); got.Role != "user" || got.GetText() != "third" {
		t.Fatalf("last message = role %q content %q", got.Role, got.GetText())
	}

	// Disable mid-session: append the retirement notice, drop team schemas.
	setTeam(false)
	run("fourth")
	req4 := srv.at(3)
	assertCapturedPrefix(t, req3, req4)
	if got := teamSchemaCount(t, req4); got != 0 {
		t.Fatalf("disabled Team exposed %d team schemas", got)
	}
	if len(req4.Messages) != len(req3.Messages)+3 {
		t.Fatalf("disable request has %d messages, want %d (assistant + retirement + user)",
			len(req4.Messages), len(req3.Messages)+3)
	}
	if got := msgAt(t, req4, len(req4.Messages)-2); got.Role != "user" || got.GetText() != teamPolicyRetiredReminder {
		t.Fatalf("retirement reminder = role %q content %q", got.Role, got.GetText())
	}
	if n := countReminderInRequest(t, req4, teamPolicyRetiredReminder); n != 1 {
		t.Fatalf("retirement reminder count = %d, want 1", n)
	}
	if n := countReminderInRequest(t, req4, teamPolicyReminder(true)); n != 1 {
		t.Fatalf("historical enable reminder count = %d, want 1", n)
	}

	// Still disabled: no duplicate retirement notice.
	run("fifth")
	req5 := srv.at(4)
	assertCapturedPrefix(t, req4, req5)
	if len(req5.Messages) != len(req4.Messages)+2 {
		t.Fatalf("unchanged disabled state added messages: %d -> %d", len(req4.Messages), len(req5.Messages))
	}
	if n := countReminderInRequest(t, req5, teamPolicyRetiredReminder); n != 1 {
		t.Fatalf("unchanged disabled state duplicated the retirement notice: %d", n)
	}

	// Re-enable: append a fresh enable reminder, still preserving the prefix.
	setTeam(true)
	run("sixth")
	req6 := srv.at(5)
	assertCapturedPrefix(t, req5, req6)
	if got := teamSchemaCount(t, req6); got != 4 {
		t.Fatalf("re-enabled Team exposed %d team schemas, want 4", got)
	}
	if len(req6.Messages) != len(req5.Messages)+3 {
		t.Fatalf("re-enable request has %d messages, want %d", len(req6.Messages), len(req5.Messages)+3)
	}
	if got := msgAt(t, req6, len(req6.Messages)-2); got.Role != "user" || got.GetText() != teamPolicyReminder(true) {
		t.Fatalf("re-enable reminder = role %q content %q", got.Role, got.GetText())
	}
	if n := countReminderInRequest(t, req6, teamPolicyReminder(true)); n != 2 {
		t.Fatalf("enable reminder count after re-enable = %d, want 2", n)
	}
	if n := countReminderInRequest(t, req6, teamPolicyRetiredReminder); n != 1 {
		t.Fatalf("retirement reminder count = %d, want 1", n)
	}

	// The reminders are persisted with the conversation so a later prompt (even
	// after a restart) does not re-append them.
	rec, err := mgr.GetStore().Get(root.ID())
	if err != nil || rec == nil {
		t.Fatalf("read persisted session: %v", err)
	}
	if len(rec.Messages) != len(req6.Messages)+1 {
		t.Fatalf("persisted messages = %d, want %d", len(rec.Messages), len(req6.Messages)+1)
	}
	if last := rec.Messages[len(rec.Messages)-1]; last.Role != "assistant" || last.GetText() != "reply six" {
		t.Fatalf("persisted final assistant = role %q content %q", last.Role, last.GetText())
	}
	if n := countMessagesMatching(rec.Messages, teamPolicyReminder(true)); n != 2 {
		t.Fatalf("persisted enable reminders = %d, want 2", n)
	}
	if n := countMessagesMatching(rec.Messages, teamPolicyRetiredReminder); n != 1 {
		t.Fatalf("persisted retirement reminders = %d, want 1", n)
	}
}

func writeSSEToolCall(w http.ResponseWriter, name, args string) {
	w.Header().Set("Content-Type", "text/event-stream")
	body, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{
			"delta": map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": "call_sync", "type": "function",
				"function": map[string]any{"name": name, "arguments": args},
			}}},
			"finish_reason": "tool_calls",
		}},
	})
	writeSSEChunk(w, string(body))
	w.Write([]byte("data: [DONE]\n\n"))
}

// TestTeamToggleAppliesOnNextStepWithinSameRun covers toggling Team mode while
// a task is running: the very next model step in the same run must see the new
// tool set and the enable/retirement reminder, without waiting for a new user
// message (matching harness's per-step Team mode resolution).
func TestTeamToggleAppliesOnNextStepWithinSameRun(t *testing.T) {
	cases := []struct {
		name         string
		initialTeam  bool
		toggleTo     bool
		wantSchemas  int
		wantReminder string
	}{
		{
			name:         "enabled mid-run",
			initialTeam:  false,
			toggleTo:     true,
			wantSchemas:  4,
			wantReminder: teamPolicyReminder(true),
		},
		{
			name:         "disabled mid-run",
			initialTeam:  true,
			toggleTo:     false,
			wantSchemas:  0,
			wantReminder: teamPolicyRetiredReminder,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wd := t.TempDir()
			target := filepath.Join(wd, "note.txt")
			if err := os.WriteFile(target, []byte("hello"), 0o644); err != nil {
				t.Fatalf("write temp file: %v", err)
			}
			readArgs, _ := json.Marshal(map[string]any{"file_path": target})

			srv := &captureServer{}
			srv.handler = func(w http.ResponseWriter, n int) {
				if n == 1 {
					writeSSEToolCall(w, "read", string(readArgs))
					return
				}
				sseText(w, "done")
			}
			ts := httptest.NewServer(srv)
			defer ts.Close()

			client := newClientWithBudget(t, ts.URL, 128000, 200)
			defer client.Close()
			mgr, err := NewSessionManager(client, filepath.Join(t.TempDir(), "agent.db"))
			if err != nil {
				t.Fatalf("NewSessionManager: %v", err)
			}
			t.Cleanup(func() { _ = mgr.Close() })

			var root *Session
			toggled := false
			mgr.SetSessionCallbackFactory(func(sessionID string) *SessionCallbacks {
				return &SessionCallbacks{
					OnToolStart: func(name string, params map[string]interface{}) {
						if toggled || name != "read" || root == nil {
							return
						}
						toggled = true
						if err := mgr.Teams().TeamSetEnabled(root.ID(), tc.toggleTo); err != nil {
							t.Errorf("TeamSetEnabled(%v): %v", tc.toggleTo, err)
						}
					},
				}
			})
			root, err = mgr.CreateSessionRecord("mid-run toggle", "build", wd, nil)
			if err != nil {
				t.Fatalf("CreateSessionRecord: %v", err)
			}
			if tc.initialTeam {
				if err := mgr.Teams().TeamSetEnabled(root.ID(), true); err != nil {
					t.Fatalf("TeamSetEnabled(true): %v", err)
				}
			}

			if _, _, err := root.Prompt(context.Background(), "check the file", nil, 4); err != nil {
				t.Fatalf("Prompt: %v", err)
			}
			if srv.count() != 2 {
				t.Fatalf("expected 2 model requests, got %d", srv.count())
			}
			if !toggled {
				t.Fatal("tool start callback did not toggle Team mode")
			}
			req1, req2 := srv.at(0), srv.at(1)
			if tc.initialTeam {
				if got := teamSchemaCount(t, req1); got != 4 {
					t.Fatalf("initial request exposed %d team schemas, want 4", got)
				}
			} else if got := teamSchemaCount(t, req1); got != 0 {
				t.Fatalf("initial request exposed %d team schemas, want 0", got)
			}
			if got := teamSchemaCount(t, req2); got != tc.wantSchemas {
				t.Fatalf("next-step request exposed %d team schemas, want %d", got, tc.wantSchemas)
			}
			if n := countReminderInRequest(t, req2, tc.wantReminder); n != 1 {
				t.Fatalf("next-step request carries %d matching reminders, want 1", n)
			}
			// The cached system head remains untouched; the mode change is
			// delivered as a tail reminder.
			if sys := msgAt(t, req2, 0); tc.toggleTo && strings.Contains(sys.GetText(), teamPolicy) {
				t.Fatal("mid-run toggle rewrote the cached system head")
			}
			last := len(req2.Messages) - 1
			if final := msgAt(t, req2, last); final.Role != "user" || final.GetText() != tc.wantReminder {
				t.Fatalf("next-step request tail = role %q content %q, want reminder", final.Role, final.GetText())
			}
			rec, err := mgr.GetStore().Get(root.ID())
			if err != nil || rec == nil {
				t.Fatalf("read persisted session: %v", err)
			}
			if n := countMessagesMatching(rec.Messages, tc.wantReminder); n != 1 {
				t.Fatalf("persisted matching reminders = %d, want 1", n)
			}
		})
	}
}

func TestCompactionRebuildsSystemPromptForTeamPolicy(t *testing.T) {
	cases := []struct {
		name               string
		teamEnabled        bool
		oldSystemHasPolicy bool
		wantPolicy         bool
		wantReminder       string
	}{
		{
			name:               "enabled mid-session",
			teamEnabled:        true,
			oldSystemHasPolicy: false,
			wantPolicy:         true,
			wantReminder:       teamPolicyReminder(true),
		},
		{
			name:               "policy already in system head",
			teamEnabled:        true,
			oldSystemHasPolicy: true,
			wantPolicy:         true,
			wantReminder:       "",
		},
		{
			name:               "disabled mid-session",
			teamEnabled:        false,
			oldSystemHasPolicy: true,
			wantPolicy:         false,
			wantReminder:       teamPolicyReminder(false),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &captureServer{}
			srv.handler = func(w http.ResponseWriter, n int) {
				if n == 1 {
					sseText(w, "## Goal\ncompacted summary for team policy\n\n## Current Work\ncontinue")
					return
				}
				sseText(w, "finished after compaction")
			}
			ts := httptest.NewServer(srv)
			defer ts.Close()

			client := newClientWithBudget(t, ts.URL, 6000, 100)
			defer client.Close()
			mgr, err := NewSessionManager(client, filepath.Join(t.TempDir(), "agent.db"))
			if err != nil {
				t.Fatalf("NewSessionManager: %v", err)
			}
			t.Cleanup(func() { _ = mgr.Close() })

			s, err := mgr.CreateSessionRecord("team compaction", "build", t.TempDir(), nil)
			if err != nil {
				t.Fatalf("CreateSessionRecord: %v", err)
			}
			oldSystem := "OLD SYSTEM PROMPT"
			if tc.oldSystemHasPolicy {
				oldSystem += "\n\n" + teamPolicy + "\n"
			}
			s.mu.Lock()
			s.record.Messages = []provider.Message{
				{Role: "system", Content: oldSystem},
				{Role: "user", Content: "old question"},
				{Role: "assistant", Content: strings.Repeat("detail ", 3200)},
			}
			s.persistLocked()
			s.mu.Unlock()

			if tc.teamEnabled {
				if err := mgr.Teams().TeamSetEnabled(s.ID(), true); err != nil {
					t.Fatalf("TeamSetEnabled(true): %v", err)
				}
			}
			if _, _, err := s.Prompt(context.Background(), "continue the task", nil, 3); err != nil {
				t.Fatalf("Prompt: %v", err)
			}
			if srv.count() != 2 {
				t.Fatalf("expected compaction request + continuation, got %d requests", srv.count())
			}
			compactionReq, afterReq := srv.at(0), srv.at(1)

			// Before compaction a mid-session toggle was delivered as a tail
			// reminder inside the compaction summary request; an already-current
			// system head needs no reminder.
			if tc.wantReminder != "" {
				if n := countReminderInRequest(t, compactionReq, tc.wantReminder); n != 1 {
					t.Fatalf("compaction request reminder count = %d, want 1", n)
				}
			} else if n := countAllTeamReminders(t, compactionReq); n != 0 {
				t.Fatalf("current policy added %d unexpected team reminders", n)
			}

			// After compaction the current system prompt heads the context.
			sys := msgAt(t, afterReq, 0)
			if sys.Role != "system" {
				t.Fatalf("continuation starts with role %q, want system", sys.Role)
			}
			if strings.Contains(sys.GetText(), "OLD SYSTEM PROMPT") {
				t.Fatalf("system head was not rebuilt by compaction")
			}
			if got := strings.Count(sys.GetText(), teamPolicy); (got == 1) != tc.wantPolicy || got > 1 {
				t.Fatalf("team policy occurrences in rebuilt system = %d, wantPolicy=%v", got, tc.wantPolicy)
			}
			if n := countAllTeamReminders(t, afterReq); n != 0 {
				t.Fatalf("continuation still carries %d team reminders", n)
			}
			if got := msgAt(t, afterReq, 1); !strings.Contains(got.GetText(), "<previous-summary>") ||
				!strings.Contains(got.GetText(), "compacted summary for team policy") {
				t.Fatalf("summary block does not head the rebuilt context: %q", got.GetText())
			}
			for i := 1; i < len(afterReq.Messages); i++ {
				m := msgAt(t, afterReq, i)
				if strings.Contains(m.GetText(), teamPolicy) {
					t.Fatalf("message %d still carries the Team policy after compaction: %q", i, m.GetText())
				}
			}

			// The rebuilt context is persisted, so the next prompt starts from it.
			rec, err := mgr.GetStore().Get(s.ID())
			if err != nil || rec == nil {
				t.Fatalf("read persisted session: %v", err)
			}
			if len(rec.Messages) == 0 || rec.Messages[0].Role != "system" || rec.Messages[0].GetText() != sys.GetText() {
				t.Fatalf("persisted system head was not rebuilt: %+v", rec.Messages[0])
			}
			for i, m := range rec.Messages[1:] {
				if isTeamPolicyReminder(m) || strings.Contains(m.GetText(), teamPolicy) {
					t.Fatalf("persisted message %d carries team policy after compaction: %q", i+1, m.GetText())
				}
			}
		})
	}
}

func TestChildIdentityUpdatesWhenTeamTogglesAcrossPrompts(t *testing.T) {
	replies := []string{"child one", "child two", "child three"}
	srv := &captureServer{}
	srv.handler = func(w http.ResponseWriter, n int) {
		if n <= len(replies) {
			sseText(w, replies[n-1])
			return
		}
		sseText(w, "unexpected extra reply")
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	client := newClientWithBudget(t, ts.URL, 128000, 200)
	defer client.Close()
	mgr, err := NewSessionManager(client, filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	mgr.SetSubagents(NewSubagentService(mgr))

	root := teamTestRoot(t, mgr)
	child := teamTestChild(t, mgr, root.ID(), "reviewer")
	expectedOff := agentIdentityText(false, "lead", "reviewer", false)
	expectedOn := agentIdentityText(false, "lead", "reviewer", true)
	run := func(goal string) capturedRequest {
		t.Helper()
		if _, _, err := child.Prompt(context.Background(), goal, nil, 2); err != nil {
			t.Fatalf("Prompt(%q): %v", goal, err)
		}
		return srv.at(srv.count() - 1)
	}

	// Team off: the child identity asks it to send a self-contained result.
	req1 := run("first")
	if sys := msgAt(t, req1, 0); !strings.Contains(sys.GetText(), expectedOff) {
		t.Fatalf("initial child system prompt missing Team-off identity:\n%s", sys.GetText())
	}
	if got := teamSchemaCount(t, req1); got != 0 {
		t.Fatalf("disabled Team exposed %d team schemas", got)
	}

	// Toggle Team on before the next prompt: the cached system head stays put,
	// and the next request carries an updated identity snapshot and policy.
	if err := mgr.Teams().TeamSetEnabled(root.ID(), true); err != nil {
		t.Fatalf("TeamSetEnabled(true): %v", err)
	}
	req2 := run("second")
	if got := teamSchemaCount(t, req2); got != 4 {
		t.Fatalf("enabled Team exposed %d team schemas, want 4", got)
	}
	if sys := msgAt(t, req2, 0); strings.Contains(sys.GetText(), teamPolicy) || strings.Contains(sys.GetText(), expectedOn) {
		t.Fatal("enabling Team rewrote the cached child system head")
	}
	snapOn := agentIdentityReminder(expectedOn)
	if n := countReminderInRequest(t, req2, snapOn); n != 1 {
		t.Fatalf("Team-on child identity snapshot count = %d, want 1", n)
	}
	if n := countReminderInRequest(t, req2, teamPolicyReminder(true)); n != 1 {
		t.Fatalf("Team-on policy reminder count = %d, want 1", n)
	}

	// Toggle back off: a new snapshot restores the report guidance and the
	// retirement notice retracts the policy.
	if err := mgr.Teams().TeamSetEnabled(root.ID(), false); err != nil {
		t.Fatalf("TeamSetEnabled(false): %v", err)
	}
	req3 := run("third")
	if got := teamSchemaCount(t, req3); got != 0 {
		t.Fatalf("disabled Team exposed %d team schemas", got)
	}
	snapOff := agentIdentityReminder(expectedOff)
	if n := countReminderInRequest(t, req3, snapOff); n != 1 {
		t.Fatalf("Team-off child identity snapshot count = %d, want 1", n)
	}
	if got := msgAt(t, req3, len(req3.Messages)-2); got.Role != "user" || got.GetText() != teamPolicyRetiredReminder {
		t.Fatalf("retirement reminder = role %q content %q", got.Role, got.GetText())
	}
	if got := msgAt(t, req3, len(req3.Messages)-1); got.Role != "user" || got.GetText() != "third" {
		t.Fatalf("last message = role %q content %q", got.Role, got.GetText())
	}
	rec, err := mgr.GetStore().Get(child.ID())
	if err != nil || rec == nil {
		t.Fatalf("read persisted child: %v", err)
	}
	if n := countMessagesMatching(rec.Messages, snapOn); n != 1 {
		t.Fatalf("persisted Team-on snapshots = %d, want 1", n)
	}
	if n := countMessagesMatching(rec.Messages, snapOff); n != 1 {
		t.Fatalf("persisted Team-off snapshots = %d, want 1", n)
	}
}

func TestChildIdentityUpdatesWhenTeamTogglesMidRun(t *testing.T) {
	wd := t.TempDir()
	target := filepath.Join(wd, "note.txt")
	if err := os.WriteFile(target, []byte("hello"), 0o644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	readArgs, _ := json.Marshal(map[string]any{"file_path": target})

	srv := &captureServer{}
	srv.handler = func(w http.ResponseWriter, n int) {
		if n == 1 {
			writeSSEToolCall(w, "read", string(readArgs))
			return
		}
		sseText(w, "done")
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	client := newClientWithBudget(t, ts.URL, 128000, 200)
	defer client.Close()
	mgr, err := NewSessionManager(client, filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	mgr.SetSubagents(NewSubagentService(mgr))

	toggled := false
	var root *Session
	mgr.SetSessionCallbackFactory(func(sessionID string) *SessionCallbacks {
		return &SessionCallbacks{
			OnToolStart: func(name string, params map[string]interface{}) {
				if toggled || name != "read" || root == nil {
					return
				}
				toggled = true
				if err := mgr.Teams().TeamSetEnabled(root.ID(), true); err != nil {
					t.Errorf("TeamSetEnabled(true): %v", err)
				}
			},
		}
	})
	root = teamTestRoot(t, mgr)
	parentID := root.ID()
	child, err := mgr.CreateSessionRecord("team child reviewer", "work", wd, &parentID)
	if err != nil {
		t.Fatalf("create child session: %v", err)
	}
	child.mu.Lock()
	if child.record.Metadata == nil {
		child.record.Metadata = map[string]interface{}{}
	}
	child.record.Metadata["agent_name"] = "reviewer"
	child.persistLocked()
	child.mu.Unlock()

	if _, _, err := child.Prompt(context.Background(), "check the file", nil, 3); err != nil {
		t.Fatalf("child Prompt: %v", err)
	}
	if srv.count() != 2 {
		t.Fatalf("expected 2 model requests, got %d", srv.count())
	}
	if !toggled {
		t.Fatal("tool start callback did not toggle Team mode")
	}
	req1, req2 := srv.at(0), srv.at(1)
	expectedOff := agentIdentityText(false, "lead", "reviewer", false)
	expectedOn := agentIdentityText(false, "lead", "reviewer", true)
	if got := teamSchemaCount(t, req1); got != 0 {
		t.Fatalf("initial request exposed %d team schemas, want 0", got)
	}
	if sys := msgAt(t, req1, 0); !strings.Contains(sys.GetText(), expectedOff) {
		t.Fatalf("initial child system prompt missing Team-off identity:\n%s", sys.GetText())
	}
	if got := teamSchemaCount(t, req2); got != 4 {
		t.Fatalf("next-step request exposed %d team schemas, want 4", got)
	}
	if sys := msgAt(t, req2, 0); strings.Contains(sys.GetText(), teamPolicy) || strings.Contains(sys.GetText(), expectedOn) {
		t.Fatal("mid-run toggle rewrote the cached child system head")
	}
	snapOn := agentIdentityReminder(expectedOn)
	if n := countReminderInRequest(t, req2, snapOn); n != 1 {
		t.Fatalf("next-step child identity snapshot count = %d, want 1", n)
	}
	if n := countReminderInRequest(t, req2, teamPolicyReminder(true)); n != 1 {
		t.Fatalf("next-step policy reminder count = %d, want 1", n)
	}
	if final := msgAt(t, req2, len(req2.Messages)-1); final.Role != "user" || final.GetText() != teamPolicyReminder(true) {
		t.Fatalf("next-step request tail = role %q content %q, want policy reminder", final.Role, final.GetText())
	}
	rec, err := mgr.GetStore().Get(child.ID())
	if err != nil || rec == nil {
		t.Fatalf("read persisted child: %v", err)
	}
	if n := countMessagesMatching(rec.Messages, snapOn); n != 1 {
		t.Fatalf("persisted child identity snapshots = %d, want 1", n)
	}
}

func TestRebuildContextStripsAgentIdentityReminder(t *testing.T) {
	identity := agentIdentityText(false, "lead", "reviewer", true)
	msgs := []provider.Message{
		{Role: "system", Content: "SYS"},
		{Role: "user", Content: "task"},
		{Role: "user", Content: agentIdentityReminder(identity)},
		{Role: "user", Content: teamPolicyReminder(false)},
	}
	out, ok := RebuildContext(msgs, "summary", 10, 10000)
	if !ok {
		t.Fatal("RebuildContext did not rebuild")
	}
	for i, m := range out {
		if isAgentIdentityReminder(m) || isTeamPolicyReminder(m) {
			t.Fatalf("rebuilt message %d still carries Team transition state: %q", i, m.GetText())
		}
	}
}
