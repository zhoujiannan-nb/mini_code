package session

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/user/mini_code/tools"
)

func TestSubagentTreePathsResolveAndCrossBranchMessaging(t *testing.T) {
	t.Setenv("MINICODE_SUBAGENT_MAX_DEPTH", "4")
	mgr := newTestManager(t)
	root := mustSession(t, mgr, "root")
	svc := NewSubagentService(mgr)

	var mu sync.Mutex
	goals := map[string][]string{}
	svc.PromptFunc = func(ctx context.Context, s *Session, goal string) (string, string, error) {
		mu.Lock()
		goals[s.ID()] = append(goals[s.ID()], goal)
		mu.Unlock()
		return "done:" + goal, "", nil
	}

	reviewer, err := svc.Dispatch(context.Background(), root.ID(), tools.AgentSpec{
		Name: "reviewer", Goal: "review", Description: "code reviewer",
	})
	if err != nil {
		t.Fatalf("dispatch reviewer: %v", err)
	}
	if reviewer.Name != "reviewer" {
		t.Fatalf("reviewer name = %q", reviewer.Name)
	}
	checker, err := svc.Dispatch(context.Background(), reviewer.ChildID, tools.AgentSpec{
		Name: "checker", Goal: "check", Description: "test checker",
	})
	if err != nil {
		t.Fatalf("dispatch nested checker: %v", err)
	}
	scribe, err := svc.Dispatch(context.Background(), root.ID(), tools.AgentSpec{
		Name: "scribe", Goal: "write", Description: "scribe",
	})
	if err != nil {
		t.Fatalf("dispatch scribe: %v", err)
	}

	rows := svc.List(root.ID())
	got := map[string]tools.JobInfo{}
	for _, r := range rows {
		got[r.Path] = r
	}
	for _, want := range []string{"reviewer", "reviewer/checker", "scribe"} {
		if _, ok := got[want]; !ok {
			t.Fatalf("List() missing path %q; rows=%+v", want, rows)
		}
	}
	if got["reviewer/checker"].Role != "work" || got["reviewer/checker"].Description != "test checker" {
		t.Fatalf("nested row metadata wrong: %+v", got["reviewer/checker"])
	}
	// A sub-agent sees the same whole tree, addressed from the root.
	if rowsFromChild := svc.List(reviewer.ChildID); len(rowsFromChild) != 3 {
		t.Fatalf("List() from sub-agent = %d rows, want 3", len(rowsFromChild))
	}

	if id, name, err := svc.Resolve(root.ID(), "reviewer/checker"); err != nil || id != checker.ChildID || name != "reviewer/checker" {
		t.Fatalf("Resolve path = (%q,%q,%v), want (%q,reviewer/checker,nil)", id, name, err, checker.ChildID)
	}
	if id, name, err := svc.Resolve(root.ID(), "lead/reviewer/checker"); err != nil || id != checker.ChildID || name != "reviewer/checker" {
		t.Fatalf("Resolve lead-prefixed path = (%q,%q,%v)", id, name, err)
	}
	if id, name, err := svc.Resolve(root.ID(), "checker"); err != nil || id != checker.ChildID || name != "reviewer/checker" {
		t.Fatalf("Resolve unique local name = (%q,%q,%v)", id, name, err)
	}
	if id, name, err := svc.Resolve(reviewer.ChildID, "scribe"); err != nil || id != scribe.ChildID || name != "scribe" {
		t.Fatalf("cross-branch Resolve = (%q,%q,%v)", id, name, err)
	}

	// Cross-branch message: reviewer's child messages the sibling branch.
	mode, name, err := svc.Send(checker.ChildID, "scribe", "cross branch hello")
	if err != nil {
		t.Fatalf("cross-branch Send: %v", err)
	}
	if name != "scribe" || mode != "wake" {
		t.Fatalf("cross-branch Send = (%q,%q), want wake/scribe", mode, name)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		var found bool
		for _, g := range goals[scribe.ChildID] {
			if strings.Contains(g, "cross branch hello") && strings.Contains(g, "Agent \"reviewer/checker\" sent you a message") {
				found = true
			}
		}
		mu.Unlock()
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("scribe never received cross-branch message; goals=%v", goals)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Upward message: a sub-agent reports to the root as "lead".
	mode, name, err = svc.Send(checker.ChildID, "lead", "all checks pass")
	if err != nil {
		t.Fatalf("Send to lead: %v", err)
	}
	if name != "lead" || (mode != "wake" && mode != "steer") {
		t.Fatalf("Send to lead = (%q,%q)", mode, name)
	}
	rootMsgs := root.SnapshotMessages()
	found := false
	for _, m := range rootMsgs {
		if strings.Contains(m.GetText(), "Agent \"reviewer/checker\" sent you a message") &&
			strings.Contains(m.GetText(), "all checks pass") {
			found = true
		}
	}
	if !found {
		t.Fatalf("root did not receive upward message; messages=%+v", rootMsgs)
	}
}

func TestSubagentAmbiguousNameIsRejectedWithPaths(t *testing.T) {
	t.Setenv("MINICODE_SUBAGENT_MAX_DEPTH", "4")
	mgr := newTestManager(t)
	root := mustSession(t, mgr, "root")
	svc := NewSubagentService(mgr)
	svc.PromptFunc = func(context.Context, *Session, string) (string, string, error) { return "ok", "", nil }

	left, err := svc.Dispatch(context.Background(), root.ID(), tools.AgentSpec{Name: "left", Goal: "a", Description: "left"})
	if err != nil {
		t.Fatal(err)
	}
	right, err := svc.Dispatch(context.Background(), root.ID(), tools.AgentSpec{Name: "right", Goal: "b", Description: "right"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Dispatch(context.Background(), left.ChildID, tools.AgentSpec{Name: "worker", Goal: "c", Description: "left worker"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Dispatch(context.Background(), right.ChildID, tools.AgentSpec{Name: "worker", Goal: "d", Description: "right worker"}); err != nil {
		t.Fatal(err)
	}
	_, _, err = svc.Resolve(root.ID(), "worker")
	if err == nil || !strings.Contains(err.Error(), "ambiguous") || !strings.Contains(err.Error(), "left/worker") || !strings.Contains(err.Error(), "right/worker") {
		t.Fatalf("ambiguous resolve error = %v", err)
	}
	if id, name, err := svc.Resolve(root.ID(), "right/worker"); err != nil || id == "" || name != "right/worker" {
		t.Fatalf("qualified resolve = (%q,%q,%v)", id, name, err)
	}
}

func TestSubagentDepthLimitEnforced(t *testing.T) {
	mgr := newTestManager(t)
	root := mustSession(t, mgr, "root")
	svc := NewSubagentService(mgr)
	svc.PromptFunc = func(context.Context, *Session, string) (string, string, error) { return "ok", "", nil }

	// Default cap is 1: root may delegate, depth-1 children may not.
	t.Setenv("MINICODE_SUBAGENT_MAX_DEPTH", "")
	first, err := svc.Dispatch(context.Background(), root.ID(), tools.AgentSpec{Name: "a", Goal: "one", Description: "first"})
	if err != nil {
		t.Fatalf("depth 1 should be allowed: %v", err)
	}
	_, err = svc.Dispatch(context.Background(), first.ChildID, tools.AgentSpec{Name: "b", Goal: "two", Description: "second"})
	if err == nil || !strings.Contains(err.Error(), "exceeds maxDepth 1") {
		t.Fatalf("depth 2 error = %v, want exceeds maxDepth 1", err)
	}

	t.Setenv("MINICODE_SUBAGENT_MAX_DEPTH", "2")
	second, err := svc.Dispatch(context.Background(), first.ChildID, tools.AgentSpec{Name: "b", Goal: "two", Description: "second"})
	if err != nil {
		t.Fatalf("depth 2 should be allowed when cap is 2: %v", err)
	}
	_, err = svc.Dispatch(context.Background(), second.ChildID, tools.AgentSpec{Name: "c", Goal: "three", Description: "third"})
	if err == nil || !strings.Contains(err.Error(), "exceeds maxDepth 2") {
		t.Fatalf("depth 3 error = %v, want exceeds maxDepth 2", err)
	}

	t.Setenv("MINICODE_SUBAGENT_MAX_DEPTH", "0")
	_, err = svc.Dispatch(context.Background(), root.ID(), tools.AgentSpec{Goal: "blocked", Description: "blocked"})
	if err == nil || !strings.Contains(err.Error(), "exceeds maxDepth 0") {
		t.Fatalf("depth 1 with cap 0 error = %v", err)
	}
}

func TestInterruptAgentRequiresAncestorAndCancelsRun(t *testing.T) {
	t.Setenv("MINICODE_SUBAGENT_MAX_DEPTH", "4")
	mgr := newTestManager(t)
	root := mustSession(t, mgr, "root")
	svc := NewSubagentService(mgr)
	release := make(chan struct{})
	defer close(release)
	svc.PromptFunc = func(ctx context.Context, s *Session, goal string) (string, string, error) {
		select {
		case <-release:
			return "released", "", nil
		case <-ctx.Done():
			return "", "", ctx.Err()
		}
	}

	worker, err := svc.Dispatch(context.Background(), root.ID(), tools.AgentSpec{
		Name: "worker", Goal: "long job", Description: "worker", Background: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	other, err := svc.Dispatch(context.Background(), root.ID(), tools.AgentSpec{
		Name: "other", Goal: "other job", Description: "other", Background: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	deep, err := svc.Dispatch(context.Background(), worker.ChildID, tools.AgentSpec{
		Name: "deep", Goal: "deep job", Description: "deep", Background: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// A sibling branch cannot interrupt the worker.
	if _, err := svc.Interrupt(other.ChildID, "worker"); err == nil || !strings.Contains(err.Error(), "not one of your descendants") {
		t.Fatalf("sibling interrupt error = %v", err)
	}
	// Root can interrupt a deeper descendant by path, without waiting.
	deeperName, err := svc.Interrupt(root.ID(), "worker/deep")
	if err != nil || deeperName != "worker/deep" {
		t.Fatalf("Interrupt deep = (%q,%v)", deeperName, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		info, ok := svc.Status(deep.ChildID)
		if ok && info.Status == "canceled" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("deep job not canceled; status=%+v ok=%v", info, ok)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := svc.Interrupt(root.ID(), "worker/deep"); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("second interrupt error = %v, want not running", err)
	}
	// A foreground child is also cancellable.
	fgDone := make(chan tools.AgentRun, 1)
	go func() {
		run, _ := svc.Dispatch(context.Background(), root.ID(), tools.AgentSpec{
			Name: "fg", Goal: "foreground job", Description: "fg",
		})
		fgDone <- run
	}()
	deadline = time.Now().Add(3 * time.Second)
	for {
		found := false
		for _, row := range svc.List(root.ID()) {
			if row.Name == "fg" && row.Status == "running" {
				found = true
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("foreground job never appeared running: %+v", svc.List(root.ID()))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if name, err := svc.Interrupt(root.ID(), "fg"); err != nil || name != "fg" {
		t.Fatalf("Interrupt foreground = (%q,%v)", name, err)
	}
	select {
	case run := <-fgDone:
		if run.Status != "canceled" {
			t.Fatalf("foreground run status = %q, want canceled", run.Status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("foreground dispatch did not return after interrupt")
	}
}

func TestSubagentCapacity(t *testing.T) {
	mgr := newTestManager(t)
	root := mustSession(t, mgr, "root")
	svc := NewSubagentService(mgr)
	release := make(chan struct{})
	svc.PromptFunc = blockingPrompt(nil, release, "done")
	if _, err := svc.Dispatch(context.Background(), root.ID(), tools.AgentSpec{Name: "a", Goal: "g", Description: "d", Background: true}); err != nil {
		t.Fatal(err)
	}
	running, limit := svc.Capacity(root.ID())
	if running != 1 || limit != maxConcurrentBg {
		t.Fatalf("Capacity = (%d,%d), want (1,%d)", running, limit, maxConcurrentBg)
	}
	close(release)
}
