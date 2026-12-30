package session

import (
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"

	"github.com/user/mini_code/agent"
	"github.com/user/mini_code/provider"
	"github.com/user/mini_code/tools"
)

const workConstraints = `<work_requirements>
- The "# Working Directory" block below names this session's folder (for a worker session, the worker's shared workspace). It is a scratch area for temporary scripts and intermediate artifacts — it is NOT a boundary: you may read, write, and run commands on any path the task needs, and no approval is required.
- When a scratch script is the shortest path, put it in a '_work_{timestamp}_{theme}' directory under the working directory (theme in the user's language) and delete it before you finish; never leave temp files in a project directory. Final deliverables stay exactly where the task asked for them.
</work_requirements>`

func workingDirectorySection(workDir string) string {
	return "\n# Working Directory\n\nThe current working directory is: " + workDir +
		"\nRelative paths resolve against it and shell commands start there. Keep temporary scripts and intermediate artifacts here (in a '_work_{timestamp}_{theme}' subdirectory) instead of polluting the project. Access is not restricted to this directory: use absolute paths to read, write, or run commands anywhere the task requires; no approval is needed to go outside it.\n"
}

// teamPolicy is the model-facing collaboration guidance shared by the Team
// Lead and every teammate. It is reused verbatim from deepseek-harness.
const teamPolicy = `Agent Teams is available in this session.

The Team Lead and all teammates share the same working directory and filesystem. Edits are immediately visible to every member. Split write work into disjoint scopes, record expected write scopes on shared tasks, and use task dependencies when work must be ordered. Write-scope overlap is advisory, not a lock.

Use the names returned by subagent, subagent_fork, or list_agents as owner when assigning or filtering shared tasks. The root can reassign tasks to itself or any continuable descendant; other agents claim ready tasks themselves. Shared-task workflow is list, get, claim with the current revision, perform the work, then complete. Task readiness never starts an owner. The root agent must wait for required teammates before giving the final answer.

Task changes do not end wait_agent calls, add inbox messages, or start idle agents. Use send_message when another agent needs to act on a task.`

// teamProactivePolicy sits next to the harness-verbatim teamPolicy and turns
// Team mode into an explicit default workflow: split, create shared tasks,
// then spawn one teammate per task instead of doing everything serially.
const teamProactivePolicy = `Team mode is enabled — use it proactively. Act as the Team Lead. When a request contains more than one independent piece of work (separate modules or files, several unrelated bugs or questions, parallel research or verification), do NOT solve all of it serially yourself, and do NOT start teammates without shared tasks:
1. Split the work into clear, disjoint workstreams. First create one shared task per workstream with team_task_create (send these calls in parallel in one assistant message; concise subject, actionable description, write scopes, dependencies when order matters).
2. Then start one teammate per task with subagent in the same assistant message: give each a unique name (for example auth-dev, billing-dev, report-dev), the task id or subject it owns, its exact write scope, and what to report back.
3. Teammates claim their task with team_task_update (reading the current revision from team_task_list or team_task_get first), do the work, and mark it completed.
4. Keep integration, review, and the final verification for yourself; while teammates run you can review or prepare non-overlapping work, then collect their results and verify before the final answer. Use the shared task board to see progress.
For a truly single-file, single-step request, doing it directly is fine.`

// Retiring the Team board only retracts its instructions; the tools themselves
// disappear from the next request. The wording matches deepseek-harness.
const teamPolicyRetiredReminder = `<system-reminder>
The shared task board is no longer available. Its instructions no longer apply.
</system-reminder>`

// teamPolicyReminder is the user-role system-reminder appended to the tail of
// an existing conversation when Team mode is toggled mid-session. Keeping it
// out of the system head preserves the cached prefix; the next compaction
// folds the current state back into the system prompt and drops reminders.
func teamPolicyReminder(enabled bool) string {
	if !enabled {
		return teamPolicyRetiredReminder
	}
	return "<system-reminder>\n" +
		"Agent Teams is now enabled in this session. The following collaboration policy applies from now on:\n\n" +
		teamPolicy + "\n\n" +
		teamProactivePolicy +
		"\n</system-reminder>"
}

// agentIdentityText mirrors deepseek-harness's subagent:identity context: every
// agent in the collaboration tree is told its own name, its parent, the root
// name, and how to reach the other agents.
func agentIdentityText(isRoot bool, parent, self string, teamEnabled bool) string {
	if isRoot {
		return `You are the root agent. Your name is "` + tools.RootAgentName + `".

To message other agents, use send_message({ agent: "<agent-name>", message: "..." }).
Use list_agents({}) to find your collaborator agents and their names.`
	}
	if self == "" {
		self = "agent"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "You are a subagent delegated by agent %q.\n", parent)
	fmt.Fprintf(&b, "Your name is %q.\n", self)
	fmt.Fprintf(&b, "The root agent of your collaboration tree is %q.\n\n", tools.RootAgentName)
	b.WriteString("To message other agents, use send_message({ agent: \"<agent-name>\", message: \"...\" }).\n")
	if !teamEnabled {
		b.WriteString("When you finish, your closing message is delivered back to the agent that delegated you as a self-contained result. " +
			"Message any agent as soon as a finding changes what it should do next; sending a message does not end your turn.\n")
	}
	b.WriteString("Use list_agents({}) to find your collaborator agents and their names.")
	return b.String()
}

// subagentDepthNotice matches deepseek-harness's delegation depth context when
// the current agent is at the configured maximum depth.
func subagentDepthNotice(depth, maxDepth int) string {
	if maxDepth < 0 || depth < maxDepth {
		return ""
	}
	return fmt.Sprintf("Delegation depth for `subagent`: current %d, maximum %d, remaining levels 0. "+
		"Do not call `subagent` at this depth; carry out the work directly.", depth, maxDepth)
}

func isTeamPolicyReminder(m provider.Message) bool {
	if m.Role != "user" {
		return false
	}
	text := m.GetText()
	return text == teamPolicyReminder(true) || text == teamPolicyReminder(false)
}

// teamPolicyReminderForHistory reports whether history needs a new Team policy
// reminder to match want. A system head records the initial policy state and
// later reminders override it. History without a system head (for example a
// forked subagent) receives the fresh system prompt from the loop, so only an
// explicit reminder mismatch needs another reminder.
func teamPolicyReminderForHistory(history []provider.Message, want bool) (provider.Message, bool) {
	if len(history) == 0 {
		return provider.Message{}, false
	}
	state := want
	known := false
	if history[0].Role == "system" {
		head := history[0].GetText()
		state = strings.Contains(head, teamPolicy)
		// System heads built before the proactive Team workflow existed only
		// carry teamPolicy; treat them as not yet enabled when Team is wanted so
		// the session receives the refreshed guidance once.
		if state && want && !strings.Contains(head, teamProactivePolicy) {
			state = false
		}
		known = true
	}
	for _, m := range history {
		if m.Role != "user" {
			continue
		}
		text := m.GetText()
		if text == teamPolicyReminder(true) {
			state = true
			known = true
		} else if text == teamPolicyReminder(false) {
			state = false
			known = true
		}
	}
	if !known || state == want {
		return provider.Message{}, false
	}
	return provider.Message{Role: "user", Content: teamPolicyReminder(want)}, true
}

// appendTeamPolicyReminder inserts the reminder at the end of the conversation
// but before trailing compaction requests, so a resumed compaction still sees
// its instruction as the last message.
func appendTeamPolicyReminder(history []provider.Message, reminder provider.Message) []provider.Message {
	insertAt := len(history)
	for insertAt > 0 && IsCompactRequest(history[insertAt-1]) {
		insertAt--
	}
	out := make([]provider.Message, 0, len(history)+1)
	out = append(out, history[:insertAt]...)
	out = append(out, reminder)
	out = append(out, history[insertAt:]...)
	return out
}

type PromptBuilder struct {
	agentConfig *agent.AgentConfig
	Tools       *tools.ToolRegistry
	workDir     string
	goalStore   *tools.GoalStore
	modelName   string
	teamPolicy  bool
	identity    string
	depthNotice string
}

func (pb *PromptBuilder) SetModelName(name string) { pb.modelName = name }

func (pb *PromptBuilder) SetAgentIdentity(text string) { pb.identity = text }

func (pb *PromptBuilder) SetDepthNotice(text string) { pb.depthNotice = text }

func NewPromptBuilder(config *agent.AgentConfig, workDir string) *PromptBuilder {
	pb := &PromptBuilder{
		agentConfig: config,
		Tools:       tools.NewToolRegistry(),
		workDir:     workDir,
	}
	pb.registerDefaultTools()
	pb.registerPluginTools()
	return pb
}

func (pb *PromptBuilder) registerDefaultTools() {
	ws := pb.workDir
	pb.Tools.Register(tools.NewReadFileTool(ws))
	pb.Tools.Register(tools.NewWriteFileTool(ws))
	pb.Tools.Register(tools.NewEditFileTool(ws))
	pb.Tools.Register(tools.NewGlobTool(ws))
	pb.Tools.Register(tools.NewSearchTool(ws))
	execTool := tools.NewExecTool(120, ws)
	pb.Tools.Register(execTool)
	pb.Tools.Register(tools.NewReadImgTool(ws))
	pb.Tools.Register(tools.NewSkillsTool(ws))
	pb.Tools.Register(tools.NewTodoTool())
	cdTool := tools.NewWorkingDirectoryTool(ws)
	cdTool.SetExecHost(execTool)
	pb.Tools.Register(cdTool)
	pb.Tools.Register(tools.NewWebFetchTool())
	if runtime.GOOS == "windows" {
		for _, t := range tools.OmniTools() {
			pb.Tools.Register(t)
		}
	}
}

func (pb *PromptBuilder) EnableJobTools(mgr *SessionManager, sessionID string) {
	host, ok := pb.Tools.Get("pwsh").(tools.JobHost)
	if !ok || host.Jobs() == nil {
		slog.Warn("pwsh tool exposes no job registry; background commands unavailable", "session", sessionID)
		return
	}
	reg := host.Jobs()
	reg.SetListener(jobListener(mgr, sessionID))
	for _, jt := range tools.NewJobTools(reg) {
		pb.Tools.Register(jt)
	}
	slog.Debug("job tools enabled", "session", sessionID)
}

func environmentSection() string {
	switch runtime.GOOS {
	case "windows":
		return `# Environment

Operating system: Windows. Commands run through PowerShell (pwsh when installed, otherwise Windows PowerShell), one fresh process per pwsh tool call — pass workdir instead of relying on cd carrying over.
- For code, prefer the dedicated tools over shell equivalents: read over type/Get-Content, grep over Select-String, glob over Get-ChildItem -Recurse. Reaching for the shell to inspect files turns one call into several round trips.
- If a Unix-style command fails, translate it to its PowerShell equivalent immediately instead of retrying the same command.`
	case "darwin":
		return "# Environment\n\nOperating system: macOS. Commands run through pwsh (PowerShell), one fresh process per pwsh tool call."
	default:
		return "# Environment\n\nOperating system: " + runtime.GOOS + ". Commands run through pwsh (PowerShell), one fresh process per pwsh tool call."
	}
}

type PromptPart struct {
	Label    string `json:"label"`
	Injected bool   `json:"injected"`
	Text     string `json:"text"`
}

func (pb *PromptBuilder) BuildSystemPromptParts(workDir, extraContext string) []PromptPart {
	var parts []PromptPart
	add := func(label string, injected bool, text string) {
		parts = append(parts, PromptPart{Label: label, Injected: injected, Text: text})
	}
	if pb.agentConfig.Prompt != "" {
		persona := pb.agentConfig.Prompt
		name := pb.modelName
		if name == "" {
			name = "default"
		}
		persona = strings.ReplaceAll(persona, "{{model}}", name)
		add("人设", false, persona)
	}
	add("工作约束", false, workConstraints)
	if workDir != "" {
		add("工作目录", true, workingDirectorySection(workDir))
	}
	if ins := agentsInstructionsSection(workDir); ins != "" {
		add("项目指令", true, ins)
	}
	if ps := pluginsSection(); ps != "" {
		add("插件清单", true, ps)
	}
	add("环境信息", true, "\n"+environmentSection()+"\n")
	if pb.identity != "" {
		add("智能体身份", true, "\n"+pb.identity+"\n")
	}
	if pb.depthNotice != "" {
		add("委派深度", true, "\n"+pb.depthNotice+"\n")
	}
	if pb.teamPolicy {
		add("团队协作", true, "\n"+teamPolicy+"\n")
		add("团队主动协作", true, "\n"+teamProactivePolicy+"\n")
	}
	if extraContext != "" {
		add("附加上下文", true, "\n# Additional Context\n\n"+extraContext+"\n")
	}
	return parts
}

func (pb *PromptBuilder) BuildSystemPrompt(workDir, extraContext string) string {
	parts := pb.BuildSystemPromptParts(workDir, extraContext)
	texts := make([]string, 0, len(parts))
	for _, p := range parts {
		texts = append(texts, p.Text)
	}
	return strings.Join(texts, "\n")
}

// EnableDelegationTools registers the tools that create sub-agents
// (subagent, subagent_fork) for callers allowed to delegate.
func (pb *PromptBuilder) EnableDelegationTools(mgr *SessionManager, sessionID string) {
	dispatcher := mgr.Subagents()
	agentTool := tools.NewAgentTool()
	agentTool.SetSessionContext(sessionID, dispatcher)
	pb.Tools.Register(agentTool)
	pb.Tools.Register(tools.NewSubagentForkTool(sessionID, dispatcher))
}

// EnableAgentControlTools registers the shared multi-agent control tools
// (messaging, discovery, waiting, interruption) for any agent in the tree,
// including sub-agents, so siblings and descendants can collaborate.
func (pb *PromptBuilder) EnableAgentControlTools(mgr *SessionManager, sessionID string) {
	dispatcher := mgr.Subagents()
	pb.Tools.Register(tools.NewSendMessageTool(sessionID, dispatcher))
	pb.Tools.Register(tools.NewListAgentsTool(sessionID, dispatcher))
	pb.Tools.Register(tools.NewInterruptAgentTool(sessionID, dispatcher))
	waitTool := tools.NewWaitAgentTool(sessionID, dispatcher)
	if s := mgr.Peek(sessionID); s != nil {
		waitTool.SetInputWaiter(s)
	}
	pb.Tools.Register(waitTool)
}

func (pb *PromptBuilder) EnableAgentTools(mgr *SessionManager, sessionID string) {
	pb.EnableDelegationTools(mgr, sessionID)
	pb.EnableAgentControlTools(mgr, sessionID)
	if pb.goalStore == nil {
		pb.goalStore = tools.NewGoalStore()
	}
	pb.Tools.Register(tools.NewCreateGoalTool(pb.goalStore))
	pb.Tools.Register(tools.NewGetGoalTool(pb.goalStore))
	pb.Tools.Register(tools.NewUpdateGoalTool(pb.goalStore))
	slog.Debug("agent tools enabled", "session", sessionID)
}

func (pb *PromptBuilder) EnableContextTools(state *tools.ContextState) {
	pb.Tools.Register(tools.NewContextUsageTool(state))
	pb.Tools.Register(tools.NewCompactContextTool(state))
}

// EnableTeamTools registers the shared Team task-board tools and injects the
// Team collaboration policy into the system prompt.
func (pb *PromptBuilder) EnableTeamTools(mgr *SessionManager, sessionID string) {
	if mgr == nil {
		return
	}
	board := mgr.Teams()
	if board == nil {
		return
	}
	pb.RegisterTeamTools(board, sessionID)
	pb.teamPolicy = true
	slog.Debug("team tools enabled", "session", sessionID)
}

// RegisterTeamTools registers the four shared task-board tools on an existing
// builder. Used when Team mode turns on during a running step loop.
func (pb *PromptBuilder) RegisterTeamTools(board *TeamService, sessionID string) {
	pb.Tools.Register(tools.NewTeamTaskCreateTool(sessionID, board))
	pb.Tools.Register(tools.NewTeamTaskListTool(sessionID, board))
	pb.Tools.Register(tools.NewTeamTaskGetTool(sessionID, board))
	pb.Tools.Register(tools.NewTeamTaskUpdateTool(sessionID, board))
}

// DisableTeamTools removes the shared task-board tools and retracts the Team
// policy so the next model step stops seeing or executing them.
func (pb *PromptBuilder) DisableTeamTools() {
	for _, name := range teamToolNames {
		pb.Tools.Unregister(name)
	}
	pb.teamPolicy = false
}

var teamToolNames = []string{"team_task_create", "team_task_list", "team_task_get", "team_task_update"}

func (pb *PromptBuilder) GetFilteredDefinitions(cfg *agent.AgentConfig) []provider.ToolSchema {
	defs := pb.Tools.GetDefinitions(false)
	defs = dropDisabledTools(defs)
	if cfg == nil || len(cfg.Permissions.Tools) == 0 {
		return defs
	}
	var filtered []provider.ToolSchema
	for _, d := range defs {
		name := d.Function.Name
		if cfg.Permissions.IsToolAllowed(name, "") {
			filtered = append(filtered, d)
			continue
		}
		if pb.Tools.IsAppended(name) && !explicitlyDenied(cfg, name) && !cfg.DenyPluginTools {
			filtered = append(filtered, d)
		}
	}
	return filtered
}

const ablationEnv = "MC_DISABLE_TOOLS"

var (
	ablationOnce     sync.Once
	ablationDisabled map[string]bool
)

func disabledTools() map[string]bool {
	ablationOnce.Do(func() {
		ablationDisabled = parseDisabledTools(os.Getenv(ablationEnv))
	})
	return ablationDisabled
}

func parseDisabledTools(v string) map[string]bool {
	set := map[string]bool{}
	for _, name := range strings.Split(v, ",") {
		if name = strings.TrimSpace(name); name != "" {
			set[name] = true
		}
	}
	return set
}

func dropDisabledTools(defs []provider.ToolSchema) []provider.ToolSchema {
	return filterOutTools(defs, disabledTools())
}

func filterOutTools(defs []provider.ToolSchema, dis map[string]bool) []provider.ToolSchema {
	if len(dis) == 0 || len(defs) == 0 {
		return defs
	}
	kept := make([]provider.ToolSchema, 0, len(defs))
	for _, d := range defs {
		if dis[d.Function.Name] {
			continue
		}
		kept = append(kept, d)
	}
	return kept
}

func explicitlyDenied(cfg *agent.AgentConfig, name string) bool {
	tp, ok := cfg.Permissions.Tools[name]
	if !ok {
		return false
	}
	return !tp.IsAllowed("")
}
