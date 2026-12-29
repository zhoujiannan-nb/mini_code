package tools

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/user/mini_code/agent"
	"github.com/user/mini_code/util"
)

const RootAgentName = "lead"

func sortedAgentNames() []string {
	agents := agent.ListAllAgents()
	names := make([]string, 0, len(agents))
	for name := range agents {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

type JobInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Path        string `json:"path,omitempty"`
	Description string `json:"description,omitempty"`
	Role        string `json:"role"`
	Goal        string `json:"goal"`
	Status      string `json:"status"`
	Result      string `json:"result,omitempty"`
	Error       string `json:"error,omitempty"`
	StartedAt   string `json:"started_at"`
	FinishedAt  string `json:"finished_at,omitempty"`
}

type AgentSpec struct {
	Name        string
	Description string
	Role        string
	Goal        string
	Fork        bool
	Model       string
	Background  bool
}

type AgentRun struct {
	Name    string
	ChildID string
	Status  string
	Result  string
	Error   string
}

type AgentDispatcher interface {
	Dispatch(ctx context.Context, parentID string, spec AgentSpec) (AgentRun, error)
	Send(parentID, agent, message string) (mode, name string, err error)
	Resolve(parentID, agent string) (childID, name string, err error)
	Output(ctx context.Context, id string, wait bool, waitSeconds int) (string, error)
	Status(id string) (JobInfo, bool)
	Cancel(id string) bool
	List(parentID string) []JobInfo
}

// AgentInterruptor is implemented by dispatchers that can stop a descendant's
// current run. It is optional so existing dispatchers keep working.
type AgentInterruptor interface {
	Interrupt(parentID, agent string) (name string, err error)
}

// AgentCapacityReporter reports shared background-agent capacity.
type AgentCapacityReporter interface {
	Capacity(parentID string) (running, limit int)
}

type AgentTool struct {
	parentSessionID string
	dispatcher      AgentDispatcher
}

func NewAgentTool() *AgentTool { return &AgentTool{} }

func (t *AgentTool) SetSessionContext(parentSessionID string, dispatcher AgentDispatcher) {
	t.parentSessionID = parentSessionID
	t.dispatcher = dispatcher
}

func (t *AgentTool) Name() string   { return "subagent" }
func (t *AgentTool) IsHidden() bool { return false }

func (t *AgentTool) Description() string                { return dshDesc("subagent") }
func (t *AgentTool) Parameters() map[string]interface{} { return dshParams("subagent") }

func (t *AgentTool) Execute(ctx context.Context, params map[string]interface{}) (*ToolResult, error) {
	return t.dispatch(ctx, params, false, true)
}

func (t *AgentTool) dispatch(ctx context.Context, params map[string]interface{}, forceFork, forceAsync bool) (*ToolResult, error) {
	prompt, _ := params["prompt"].(string)
	if strings.TrimSpace(prompt) == "" {
		return NewTextResult("Error: missing required parameter 'prompt'"), nil
	}
	description, _ := params["description"].(string)
	if strings.TrimSpace(description) == "" {
		return NewTextResult("Error: missing required parameter 'description' (3-5 words, shown by list_agents)"), nil
	}
	role, _ := params["role"].(string)
	if role == "" {
		role = "work"
	}
	if _, ok := agent.ListAllAgents()[role]; !ok {
		return NewTextResult(fmt.Sprintf("Error: unknown role %q. Available: %s", role, strings.Join(sortedAgentNames(), ", "))), nil
	}
	fork, _ := params["fork"].(bool)
	if forceFork {
		fork = true
	}
	runBg, _ := params["run_in_background"].(bool)
	if forceAsync {
		runBg = true
	}
	model, _ := params["model"].(string)
	name, _ := params["name"].(string)
	if t.dispatcher == nil {
		return NewTextResult("Error: sub-agent service not available in this session."), nil
	}

	run, err := t.dispatcher.Dispatch(ctx, t.parentSessionID, AgentSpec{
		Name:        name,
		Description: strings.TrimSpace(description),
		Role:        role,
		Goal:        prompt,
		Fork:        fork,
		Model:       strings.TrimSpace(model),
		Background:  runBg,
	})
	if err != nil {
		return NewTextResult(fmt.Sprintf("Error: could not start the sub-agent: %s", err)), nil
	}

	if runBg {
		return NewTextResult(fmt.Sprintf(
			"Sub-agent %q started (role %s, session %s). It runs independently while you continue working.\n"+
				"- A settlement message with its result arrives when it finishes; it will wake you if you have stopped.\n"+
				"- send_message(agent=%q, message=...) reaches it while it runs (delivered at its next turn) or wakes it afterwards.\n"+
				"- list_agents() shows every agent's state; wait_agent blocks until the next input (a settlement notice, an agent message, user steering) arrives.\n"+
				"Do NOT sleep in a loop, poll for progress, or duplicate its work; avoid editing the same files it is working on. "+
				"Either continue with non-overlapping work, or briefly tell the user what you launched and end your turn.",
			run.Name, role, run.ChildID, run.Name)), nil
	}

	switch run.Status {
	case "completed":
		return NewTextResult(fmt.Sprintf("[Sub-agent %q completed (session %s)]\n\n%s\n\n(Send it another message any time with send_message.)", run.Name, run.ChildID, run.Result)), nil
	case "canceled":
		return NewTextResult(fmt.Sprintf("[Sub-agent %q was interrupted] The task was canceled.", run.Name)), nil
	default:
		return NewTextResult(fmt.Sprintf("[Sub-agent %q failed] %s", run.Name, run.Error)), nil
	}
}

type SubagentForkTool struct{ inner *AgentTool }

func NewSubagentForkTool(parentSessionID string, dispatcher AgentDispatcher) *SubagentForkTool {
	inner := NewAgentTool()
	inner.SetSessionContext(parentSessionID, dispatcher)
	return &SubagentForkTool{inner: inner}
}

func (t *SubagentForkTool) Name() string                       { return "subagent_fork" }
func (t *SubagentForkTool) Description() string                { return dshDesc("subagent_fork") }
func (t *SubagentForkTool) Parameters() map[string]interface{} { return dshParams("subagent_fork") }
func (t *SubagentForkTool) IsHidden() bool                     { return false }

func (t *SubagentForkTool) Execute(ctx context.Context, params map[string]interface{}) (*ToolResult, error) {
	return t.inner.dispatch(ctx, params, true, true)
}

type SendMessageTool struct {
	parentSessionID string
	dispatcher      AgentDispatcher
}

func NewSendMessageTool(parentSessionID string, dispatcher AgentDispatcher) *SendMessageTool {
	return &SendMessageTool{parentSessionID: parentSessionID, dispatcher: dispatcher}
}

func (t *SendMessageTool) Name() string { return "send_message" }

func (t *SendMessageTool) Description() string                { return dshDesc("send_message") }
func (t *SendMessageTool) IsHidden() bool                     { return false }
func (t *SendMessageTool) Parameters() map[string]interface{} { return dshParams("send_message") }

func (t *SendMessageTool) Execute(ctx context.Context, params map[string]interface{}) (*ToolResult, error) {
	agentRef, _ := params["agent"].(string)
	message, _ := params["message"].(string)
	if strings.TrimSpace(agentRef) == "" || strings.TrimSpace(message) == "" {
		return NewTextResult("Error: both 'agent' and 'message' are required"), nil
	}
	if t.dispatcher == nil {
		return NewTextResult("Error: sub-agent service not available in this session."), nil
	}
	mode, name, err := t.dispatcher.Send(t.parentSessionID, agentRef, message)
	if err != nil {
		return NewTextResult(fmt.Sprintf("Error: %s%s", err, unknownAgentHint(t.parentSessionID, t.dispatcher))), nil
	}
	if mode == "steer" {
		return NewTextResult(fmt.Sprintf("Delivered to %q; it is running and will see this message at its next turn. Its reply arrives as a separate message.", name)), nil
	}
	return NewTextResult(fmt.Sprintf("Woke %q with this message. It is running again and its reply arrives as a separate message.", name)), nil
}

type ListAgentsTool struct {
	parentSessionID string
	dispatcher      AgentDispatcher
}

func NewListAgentsTool(parentSessionID string, dispatcher AgentDispatcher) *ListAgentsTool {
	return &ListAgentsTool{parentSessionID: parentSessionID, dispatcher: dispatcher}
}

func (t *ListAgentsTool) Name() string { return "list_agents" }
func (t *ListAgentsTool) Description() string {
	return "List your entire sub-agent tree: the root agent and all reachable descendants, including agents created by other agents. " +
		"A descendant's name is its slash-separated path from the root, such as reviewer/checker. " +
		"You can message or wait on any other agent in the tree by that name. " +
		"running means a turn is executing right now, inactive means it is not (which says nothing about whether its last run succeeded). " +
		"Shared capacity reports running/limit; do not spawn more agents when capacity is limited. " +
		"Use it before send_message or interrupt_agent when you are unsure of a name."
}
func (t *ListAgentsTool) IsHidden() bool { return false }
func (t *ListAgentsTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type":       "object",
		"properties": map[string]interface{}{},
		"required":   []string{},
	}
}

func (t *ListAgentsTool) Execute(ctx context.Context, params map[string]interface{}) (*ToolResult, error) {
	var b strings.Builder
	if capRep, ok := t.dispatcher.(AgentCapacityReporter); ok {
		if running, limit := capRep.Capacity(t.parentSessionID); limit > 0 {
			fmt.Fprintf(&b, "Subagent capacity: running=%d, limit=%d\n", running, limit)
		}
	}
	b.WriteString("- " + RootAgentName + "  [this conversation]\n")
	if t.dispatcher != nil {
		for _, j := range t.dispatcher.List(t.parentSessionID) {
			state := "inactive"
			if j.Status == "running" {
				state = "running"
			}
			displayName := j.Path
			if displayName == "" {
				displayName = j.Name
			}
			fmt.Fprintf(&b, "- %s  [%s]", displayName, state)
			if j.Description != "" {
				fmt.Fprintf(&b, "  %q", j.Description)
			}
			if j.Role != "" {
				fmt.Fprintf(&b, "  role=%s", j.Role)
			}
			if j.Status != "running" && j.Status != "" && j.Status != "completed" {
				fmt.Fprintf(&b, "  last=%s", j.Status)
			}
			fmt.Fprintf(&b, "  goal: %q", util.TruncateRunes(j.Goal, 120))
			if j.FinishedAt != "" {
				fmt.Fprintf(&b, " (finished %s)", j.FinishedAt)
			}
			if j.Result != "" {
				fmt.Fprintf(&b, "  result: %q", util.TruncateRunes(oneLine(j.Result), 200))
			}
			b.WriteString("\n")
		}
	}
	return NewTextResult(strings.TrimRight(b.String(), "\n")), nil
}

type InputWaiter interface {
	HasPendingInput() bool
	WaitForInput(ctx context.Context, timeout time.Duration) bool
}

type WaitAgentTool struct {
	parentSessionID string
	dispatcher      AgentDispatcher
	inputs          InputWaiter
}

func NewWaitAgentTool(parentSessionID string, dispatcher AgentDispatcher) *WaitAgentTool {
	return &WaitAgentTool{parentSessionID: parentSessionID, dispatcher: dispatcher}
}

func (t *WaitAgentTool) SetInputWaiter(w InputWaiter) { t.inputs = w }

func (t *WaitAgentTool) Name() string { return "wait_agent" }

func (t *WaitAgentTool) Description() string                { return dshDesc("wait_agent") }
func (t *WaitAgentTool) IsHidden() bool                     { return false }
func (t *WaitAgentTool) Parameters() map[string]interface{} { return dshParams("wait_agent") }

func waitAgentTimeoutMS(params map[string]interface{}) int {
	if v, ok := params["timeout_ms"].(float64); ok && v > 0 {
		return int(v)
	}
	if v, ok := params["timeout"].(float64); ok && v > 0 {
		return int(v * 1000)
	}
	return 30000
}

func clampTimeoutMS(ms int) time.Duration {
	if ms < 10000 {
		ms = 10000
	}
	if ms > 3600000 {
		ms = 3600000
	}
	return time.Duration(ms) * time.Millisecond
}

func (t *WaitAgentTool) Execute(ctx context.Context, params map[string]interface{}) (*ToolResult, error) {
	timeout := clampTimeoutMS(waitAgentTimeoutMS(params))

	agentRef, _ := params["agent"].(string)
	if strings.TrimSpace(agentRef) == "" {
		if t.inputs == nil {
			return NewTextResult("Error: wait_agent is not wired to this session's input queue in this build."), nil
		}
		if t.inputs.HasPendingInput() {
			return NewTextResult("An input is already waiting. It enters your conversation as the next user message."), nil
		}
		if !t.inputs.WaitForInput(ctx, timeout) {
			if ctx.Err() != nil {
				return NewTextResult("Wait aborted: the task was interrupted."), nil
			}
			return NewTextResult(fmt.Sprintf("No new input within %s. Nothing is waiting; decide what to do next.", timeout.Truncate(time.Second))), nil
		}
		return NewTextResult("An input has arrived. It enters your conversation as the next user message — read it there before deciding your next step."), nil
	}

	if t.dispatcher == nil {
		return NewTextResult("Error: sub-agent service not available in this session."), nil
	}
	childID, name, err := t.dispatcher.Resolve(t.parentSessionID, agentRef)
	if err != nil {
		return NewTextResult(fmt.Sprintf("Error: %s%s", err, unknownAgentHint(t.parentSessionID, t.dispatcher))), nil
	}
	out, err := t.dispatcher.Output(ctx, childID, true, int(timeout/time.Second))
	if err != nil {
		return NewTextResult(fmt.Sprintf("Error: agent %q: %s", name, err)), nil
	}
	return NewTextResult(out), nil
}

type InterruptAgentTool struct {
	parentSessionID string
	dispatcher      AgentDispatcher
}

func NewInterruptAgentTool(parentSessionID string, dispatcher AgentDispatcher) *InterruptAgentTool {
	return &InterruptAgentTool{parentSessionID: parentSessionID, dispatcher: dispatcher}
}

func (t *InterruptAgentTool) Name() string { return "interrupt_agent" }
func (t *InterruptAgentTool) Description() string {
	return "Ask a sub-agent you delegated to (direct child or deeper descendant) to stop its current work. " +
		"This call returns without waiting for it to stop. You can continue a local sub-agent's conversation later with send_message. " +
		"Sub-agents it started keep running. Only an ancestor agent can interrupt its descendants."
}
func (t *InterruptAgentTool) IsHidden() bool { return false }
func (t *InterruptAgentTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"agent": map[string]interface{}{"type": "string",
				"description": "The name (path from list_agents) of an agent created under you: your direct child or a deeper descendant."},
		},
		"required": []string{"agent"},
	}
}

func (t *InterruptAgentTool) Execute(ctx context.Context, params map[string]interface{}) (*ToolResult, error) {
	agentRef, _ := params["agent"].(string)
	if strings.TrimSpace(agentRef) == "" {
		return NewTextResult("Error: missing required parameter 'agent'"), nil
	}
	if t.dispatcher == nil {
		return NewTextResult("Error: sub-agent service not available in this session."), nil
	}
	interruptor, ok := t.dispatcher.(AgentInterruptor)
	if !ok {
		return NewTextResult("Error: interrupt_agent is not supported by this session's dispatcher."), nil
	}
	name, err := interruptor.Interrupt(t.parentSessionID, agentRef)
	if err != nil {
		return NewTextResult(fmt.Sprintf("Error: %s%s", err, unknownAgentHint(t.parentSessionID, t.dispatcher))), nil
	}
	return NewTextResult(fmt.Sprintf("Interrupt requested for agent %q. It returns without waiting for it to stop; send_message can continue its conversation later.", name)), nil
}

func unknownAgentHint(parentID string, d AgentDispatcher) string {
	if d == nil {
		return ""
	}
	rows := d.List(parentID)
	if len(rows) == 0 {
		return " (no sub-agents in this conversation yet)"
	}
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		if r.Path != "" {
			names = append(names, r.Path)
		} else {
			names = append(names, r.Name)
		}
	}
	sort.Strings(names)
	return " Known agents: " + strings.Join(names, ", ")
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.Join(strings.Fields(s), " ")
}
