package main

import (
	"path/filepath"
	"testing"

	"github.com/user/mini_code/channels"
	"github.com/user/mini_code/session"
)

func TestDesktopTaskEndNoticeOnlyForMainSessions(t *testing.T) {
	mgr, err := session.NewSessionManager(nil, filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	root, err := mgr.CreateSessionRecord("main session", "build", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("create root: %v", err)
	}
	parentID := root.ID()
	child, err := mgr.CreateSessionRecord("child agent", "work", t.TempDir(), &parentID)
	if err != nil {
		t.Fatalf("create child: %v", err)
	}

	done := func(sessionID string, compact bool) channels.Message {
		m := channels.NewStatusMessage("", sessionID, channels.ChannelWeb, channels.StatusTaskDone, "")
		m.Compact = compact
		return m
	}
	interrupted := channels.NewStatusMessage("", root.ID(), channels.ChannelWeb, channels.StatusInterrupted, "")

	// Main session task_done notifies.
	sid, title, wasInterrupted, ok := desktopTaskEndNotice(mgr, done(root.ID(), false))
	if !ok || sid != root.ID() || title != "main session" || wasInterrupted {
		t.Fatalf("main task_done = (%q, %q, %v, %v)", sid, title, wasInterrupted, ok)
	}
	// Main session interrupted notifies with interrupted=true.
	sid, title, wasInterrupted, ok = desktopTaskEndNotice(mgr, interrupted)
	if !ok || sid != root.ID() || title != "main session" || !wasInterrupted {
		t.Fatalf("main interrupted = (%q, %q, %v, %v)", sid, title, wasInterrupted, ok)
	}
	// Child (sub-agent) completion never raises a desktop notification.
	if sid, title, wasInterrupted, ok := desktopTaskEndNotice(mgr, done(child.ID(), false)); ok {
		t.Fatalf("child task_done must not notify: (%q, %q, %v)", sid, title, wasInterrupted)
	}
	if sid, title, wasInterrupted, ok := desktopTaskEndNotice(mgr, channels.NewStatusMessage("", child.ID(), channels.ChannelWeb, channels.StatusInterrupted, "")); ok {
		t.Fatalf("child interrupted must not notify: (%q, %q, %v)", sid, title, wasInterrupted)
	}
	// Other statuses, compaction turns, and unknown sessions stay silent.
	if _, _, _, ok := desktopTaskEndNotice(mgr, channels.NewStatusMessage("", root.ID(), channels.ChannelWeb, channels.StatusTaskStarted, "")); ok {
		t.Fatal("task_started must not notify")
	}
	if _, _, _, ok := desktopTaskEndNotice(mgr, done(root.ID(), true)); ok {
		t.Fatal("compaction task_done must not notify")
	}
	if _, _, _, ok := desktopTaskEndNotice(mgr, done("missing", false)); ok {
		t.Fatal("unknown session must not notify")
	}
}
