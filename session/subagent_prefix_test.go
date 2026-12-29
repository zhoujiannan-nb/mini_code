package session

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/user/mini_code/agent"
	"github.com/user/mini_code/tools"
)

type promptPrefixSnapshot struct {
	System    string
	Tools     string
	ToolNames []string
}

// capturePromptPrefix snapshots exactly what a Session sends as its cached
// prefix: the system prompt and the ordered tool schemas.
func capturePromptPrefix(t *testing.T, s *Session) promptPrefixSnapshot {
	t.Helper()
	cfg, pb, _, err := s.preparePromptTools()
	if err != nil {
		t.Fatalf("preparePromptTools: %v", err)
	}
	defs := pb.GetFilteredDefinitions(cfg)
	raw, err := json.Marshal(defs)
	if err != nil {
		t.Fatalf("marshal tool definitions: %v", err)
	}
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.Function.Name
	}
	return promptPrefixSnapshot{
		System:    pb.BuildSystemPrompt(s.WorkDir(), ""),
		Tools:     string(raw),
		ToolNames: names,
	}
}

func hasTool(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}

// assertToolsPresent checks that every wanted tool is present in the sorted
// tool definitions returned by the registry.
func assertToolsPresent(t *testing.T, names []string, want []string) {
	t.Helper()
	for _, w := range want {
		if !hasTool(names, w) {
			t.Fatalf("tool %q missing from %v", w, names)
		}
	}
}

func assertPrefixUnchanged(t *testing.T, label string, before, after promptPrefixSnapshot) {
	t.Helper()
	if before.System != after.System {
		t.Fatalf("%s: system prompt changed (prefix cache would be invalidated)", label)
	}
	if before.Tools != after.Tools {
		t.Fatalf("%s: tool schemas changed (prefix cache would be invalidated):\n before: %s\n after:  %s", label, before.Tools, after.Tools)
	}
}

func TestSubagentToolsDoNotBreakPromptPrefixCache(t *testing.T) {
	controlTools := []string{"send_message", "list_agents", "interrupt_agent", "wait_agent"}

	t.Run("root and depth-1 child stay stable", func(t *testing.T) {
		t.Setenv("MINICODE_SUBAGENT_MAX_DEPTH", "1")
		mgr := newTestManager(t)
		svc := NewSubagentService(mgr)
		mgr.SetSubagents(svc)
		svc.PromptFunc = func(context.Context, *Session, string) (string, string, error) {
			return "ok", "", nil
		}
		root, err := mgr.CreateSessionRecord("root prefix", "build", t.TempDir(), nil)
		if err != nil {
			t.Fatalf("CreateSessionRecord: %v", err)
		}

		rootBefore := capturePromptPrefix(t, root)
		if again := capturePromptPrefix(t, root); again.System != rootBefore.System || again.Tools != rootBefore.Tools {
			t.Fatal("root prompt prefix is not stable across renders")
		}
		// Root keeps all delegation, control and goal tools.
		assertToolsPresent(t, rootBefore.ToolNames, []string{
			"subagent", "subagent_fork", "send_message", "list_agents", "interrupt_agent", "wait_agent",
			"create_goal", "get_goal", "update_goal",
		})
		for _, want := range controlTools {
			if !hasTool(rootBefore.ToolNames, want) {
				t.Fatalf("root is missing control tool %q", want)
			}
		}

		run, err := svc.Dispatch(context.Background(), root.ID(), tools.AgentSpec{
			Name: "reviewer", Description: "review the patch", Role: "work", Goal: "review",
		})
		if err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		// Spawning and settling a child must not touch the root's cached prefix.
		assertPrefixUnchanged(t, "root after child dispatch", rootBefore, capturePromptPrefix(t, root))

		child, err := mgr.Get(run.ChildID)
		if err != nil || child == nil {
			t.Fatalf("child session: %v", err)
		}
		childPrefix := capturePromptPrefix(t, child)
		assertPrefixUnchanged(t, "depth-1 child across renders", childPrefix, capturePromptPrefix(t, child))
		for _, want := range controlTools {
			if !hasTool(childPrefix.ToolNames, want) {
				t.Fatalf("depth-1 child is missing control tool %q; got %v", want, childPrefix.ToolNames)
			}
		}
		for _, banned := range []string{"subagent", "subagent_fork"} {
			if hasTool(childPrefix.ToolNames, banned) {
				t.Fatalf("depth-1 child must not expose %q at maxDepth=1; got %v", banned, childPrefix.ToolNames)
			}
		}
	})

	t.Run("nested child stays stable across delegation", func(t *testing.T) {
		t.Setenv("MINICODE_SUBAGENT_MAX_DEPTH", "4")
		mgr := newTestManager(t)
		svc := NewSubagentService(mgr)
		mgr.SetSubagents(svc)
		svc.PromptFunc = func(context.Context, *Session, string) (string, string, error) {
			return "ok", "", nil
		}
		root, err := mgr.CreateSessionRecord("root nested prefix", "build", t.TempDir(), nil)
		if err != nil {
			t.Fatalf("CreateSessionRecord: %v", err)
		}
		reviewer, err := svc.Dispatch(context.Background(), root.ID(), tools.AgentSpec{
			Name: "reviewer", Description: "review", Role: "work", Goal: "review",
		})
		if err != nil {
			t.Fatalf("dispatch reviewer: %v", err)
		}
		child, err := mgr.Get(reviewer.ChildID)
		if err != nil || child == nil {
			t.Fatalf("reviewer session: %v", err)
		}
		childBefore := capturePromptPrefix(t, child)
		assertPrefixUnchanged(t, "depth-1 child across renders", childBefore, capturePromptPrefix(t, child))
		assertToolsPresent(t, childBefore.ToolNames, []string{
			"subagent", "subagent_fork", "send_message", "list_agents", "interrupt_agent", "wait_agent",
		})

		if _, err := svc.Dispatch(context.Background(), reviewer.ChildID, tools.AgentSpec{
			Name: "checker", Description: "check", Role: "work", Goal: "check",
		}); err != nil {
			t.Fatalf("dispatch checker: %v", err)
		}
		assertPrefixUnchanged(t, "reviewer after grandchild dispatch", childBefore, capturePromptPrefix(t, child))
	})

	t.Run("worker system prompt is static", func(t *testing.T) {
		first := agent.WorkAgentConfig().Prompt
		second := agent.WorkAgentConfig().Prompt
		if first == "" {
			t.Fatal("worker prompt is empty")
		}
		if first != second {
			t.Fatal("worker system prompt changed between renders (prefix cache would be invalidated)")
		}
		if strings.Contains(first, "{{time}}") || strings.Contains(first, "{{date}}") {
			t.Fatalf("worker prompt contains dynamic placeholders: %q", first)
		}
	})
}
