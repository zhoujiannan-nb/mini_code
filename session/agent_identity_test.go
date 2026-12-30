package session

import (
	"context"
	"strings"
	"testing"

	"github.com/user/mini_code/agent"
	"github.com/user/mini_code/provider"
	"github.com/user/mini_code/tools"
)

func partByLabel(parts []PromptPart, label string) *PromptPart {
	for i := range parts {
		if parts[i].Label == label {
			return &parts[i]
		}
	}
	return nil
}

func TestAgentIdentityAndDepthNoticeText(t *testing.T) {
	root := agentIdentityText(true, "", tools.RootAgentName, false)
	if !strings.Contains(root, `You are the root agent. Your name is "lead".`) {
		t.Fatalf("root identity = %q", root)
	}
	if !strings.Contains(root, "send_message") || !strings.Contains(root, "list_agents") {
		t.Fatalf("root identity missing control guidance: %q", root)
	}

	child := agentIdentityText(false, "lead", "reviewer", false)
	for _, want := range []string{
		`You are a subagent delegated by agent "lead".`,
		`Your name is "reviewer".`,
		`The root agent of your collaboration tree is "lead".`,
		"send_message",
		"list_agents",
		"When you finish, use send_message to send a self-contained result to the agent that delegated you.",
	} {
		if !strings.Contains(child, want) {
			t.Fatalf("child identity missing %q:\n%s", want, child)
		}
	}
	teamChild := agentIdentityText(false, "reviewer", "reviewer/checker", true)
	if strings.Contains(teamChild, "send a self-contained result") {
		t.Fatalf("team child should report through shared tasks, got:\n%s", teamChild)
	}
	if !strings.Contains(teamChild, `Your name is "reviewer/checker".`) {
		t.Fatalf("nested identity = %q", teamChild)
	}

	if got := subagentDepthNotice(0, 1); got != "" {
		t.Fatalf("root must not get a depth notice: %q", got)
	}
	if got := subagentDepthNotice(1, 1); !strings.Contains(got, "current 1, maximum 1, remaining levels 0") ||
		!strings.Contains(got, "Do not call `subagent` at this depth") {
		t.Fatalf("depth notice = %q", got)
	}
	if got := subagentDepthNotice(3, -1); got != "" {
		t.Fatalf("unlimited depth must not get a notice: %q", got)
	}
}

func TestPromptBuilderIdentityAndTeamPolicyParts(t *testing.T) {
	pb := &PromptBuilder{agentConfig: &agent.AgentConfig{Prompt: "persona"}, teamPolicy: true}
	pb.SetAgentIdentity(agentIdentityText(true, "", tools.RootAgentName, true))
	pb.SetDepthNotice(subagentDepthNotice(1, 1))
	parts := pb.BuildSystemPromptParts("C:\\work", "")

	id := partByLabel(parts, "智能体身份")
	if id == nil || !id.Injected || !strings.Contains(id.Text, `Your name is "lead".`) {
		t.Fatalf("identity part = %+v", id)
	}
	depth := partByLabel(parts, "委派深度")
	if depth == nil || !strings.Contains(depth.Text, "Do not call `subagent` at this depth") {
		t.Fatalf("depth part = %+v", depth)
	}
	team := partByLabel(parts, "团队协作")
	if team == nil || team.Text != "\n"+teamPolicy+"\n" {
		t.Fatalf("team policy part changed: %+v", team)
	}
	if proactive := partByLabel(parts, "团队主动协作"); proactive != nil {
		t.Fatalf("team policy must not add a forced workflow part: %+v", proactive)
	}
	reminder := teamPolicyReminder(true)
	if !strings.Contains(reminder, teamPolicy) {
		t.Fatalf("enable reminder must carry the harness Team policy: %q", reminder)
	}
	if !strings.Contains(teamPolicyReminder(false), "The earlier instructions from team:policy no longer apply.") {
		t.Fatalf("retirement wording must match harness's disabled team:policy notice: %q", teamPolicyReminder(false))
	}
	full := pb.BuildSystemPrompt("C:\\work", "")
	if strings.Count(full, teamPolicy) != 1 {
		t.Fatalf("team policy should appear exactly once in system prompt, got %d", strings.Count(full, teamPolicy))
	}
	for _, forced := range []string{"use it proactively", "do NOT start teammates", "do NOT solve", "team_task_create"} {
		if strings.Contains(full, forced) || strings.Contains(reminder, forced) {
			t.Fatalf("team guidance must not force a workflow; found %q", forced)
		}
	}
}

func TestAgentIdentityReminderRoundTrip(t *testing.T) {
	identity := agentIdentityText(false, "lead", "reviewer", false)
	msg := provider.Message{Role: "user", Content: agentIdentityReminder(identity)}
	if !isAgentIdentityReminder(msg) {
		t.Fatal("agent identity reminder was not recognized")
	}
	if isAgentIdentityReminder(provider.Message{Role: "user", Content: teamPolicyReminder(true)}) {
		t.Fatal("team policy reminder must not be treated as an identity reminder")
	}
	if isAgentIdentityReminder(provider.Message{Role: "assistant", Content: agentIdentityReminder(identity)}) {
		t.Fatal("non-user message must not be treated as an identity reminder")
	}
}

func TestContextPlanIdentityForRootAndChild(t *testing.T) {
	mgr := newTestManager(t)
	svc := NewSubagentService(mgr)
	mgr.SetSubagents(svc)
	root, err := mgr.CreateSessionRecord("root task", "build", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord: %v", err)
	}
	parts, defs, err := root.ContextPlan()
	if err != nil {
		t.Fatalf("root ContextPlan: %v", err)
	}
	id := partByLabel(parts, "智能体身份")
	if id == nil || !strings.Contains(id.Text, `You are the root agent. Your name is "lead".`) {
		t.Fatalf("root identity part = %+v", id)
	}
	if partByLabel(parts, "委派深度") != nil {
		t.Fatal("root must not carry a depth notice")
	}
	foundSubagent := false
	for _, d := range defs {
		if d.Function.Name == "subagent" {
			foundSubagent = true
		}
	}
	if !foundSubagent {
		t.Fatal("root ContextPlan missing subagent tool")
	}

	svc.PromptFunc = func(context.Context, *Session, string) (string, string, error) {
		return "done", "", nil
	}
	run, err := svc.Dispatch(context.Background(), root.ID(), tools.AgentSpec{
		Name: "auth-dev", Description: "修复 auth 模块", Goal: "修复 auth 模块里的全部失败测试",
	})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	child, err := mgr.Get(run.ChildID)
	if err != nil {
		t.Fatalf("Get child: %v", err)
	}
	rec := child.Record()
	if rec.Title != "修复 auth 模块" {
		t.Fatalf("child title = %q, want its short description", rec.Title)
	}
	childParts, childDefs, err := child.ContextPlan()
	if err != nil {
		t.Fatalf("child ContextPlan: %v", err)
	}
	cid := partByLabel(childParts, "智能体身份")
	if cid == nil || !strings.Contains(cid.Text, `You are a subagent delegated by agent "lead".`) ||
		!strings.Contains(cid.Text, `Your name is "auth-dev".`) {
		t.Fatalf("child identity part = %+v", cid)
	}
	cdepth := partByLabel(childParts, "委派深度")
	if cdepth == nil || !strings.Contains(cdepth.Text, "current 1, maximum 1") {
		t.Fatalf("child depth part = %+v", cdepth)
	}
	for _, d := range childDefs {
		if d.Function.Name == "subagent" || d.Function.Name == "subagent_fork" {
			t.Fatalf("depth-1 child must not get delegation tool %s", d.Function.Name)
		}
	}
}
