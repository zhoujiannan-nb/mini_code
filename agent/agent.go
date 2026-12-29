package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

type AgentConfig struct {
	Name            string
	Description     string
	Prompt          string
	Mode            string
	Permissions     PermissionConfig
	DenyPluginTools bool
}

var basePermissions = map[string]interface{}{
	"read":              "allow",
	"write":             "allow",
	"edit":              "allow",
	"glob":              "allow",
	"grep":              "allow",
	"pwsh":              "allow",
	"read_image":        "allow",
	"skill":             "allow",
	"job_output":        "allow",
	"job_list":          "allow",
	"job_kill":          "allow",
	"todo_write":        "allow",
	"working_directory": "allow",
	"web_fetch":         "allow",
	"subagent":          "allow",
	"subagent_fork":     "allow",
	"send_message":      "allow",
	"list_agents":       "allow",
	"wait_agent":        "allow",
	"interrupt_agent":   "allow",
	"create_goal":       "allow",
	"get_goal":          "allow",
	"update_goal":       "allow",
	"workflow":          "allow",
	"read_file":         "allow",
	"write_file":        "allow",
	"edit_file":         "allow",
	"delete_file":       "allow",
	"list_dir":          "allow",
	"search_files":      "allow",
	"exec":              "allow",
	"skills":            "allow",
	"readimg":           "allow",
	"agent_output":      "allow",
	"cancel_agent":      "allow",
	"context_usage":     "allow",
	"compact_context":   "allow",
	"omni_windows":      "allow",
	"omni_look":         "allow",
	"omni_act":          "allow",
	"omni_tree":         "allow",
	"omni_element":      "allow",
	"omni_stop":         "allow",
	"team_task_create":  "allow",
	"team_task_list":    "allow",
	"team_task_get":     "allow",
	"team_task_update":  "allow",
}

func mergePermissions(overrides ...map[string]interface{}) PermissionConfig {
	merged := make(map[string]interface{}, len(basePermissions))
	for k, v := range basePermissions {
		merged[k] = v
	}
	for _, ov := range overrides {
		for k, v := range ov {
			merged[k] = v
		}
	}
	return NewPermissionConfigFromDict(merged)
}

func BuildAgentConfig() *AgentConfig {
	prompt := LoadPrompt("build.txt")
	return &AgentConfig{
		Name:        "build",
		Description: "The default agent. Executes tools based on configured permissions.",
		Prompt:      prompt,
		Mode:        "primary",
		Permissions: mergePermissions(map[string]interface{}{
			"write": "allow",
			"edit":  "allow",
		}),
	}
}

func WorkAgentConfig() *AgentConfig {
	prompt := LoadPrompt("worker.txt")
	return &AgentConfig{
		Name:        "work",
		Description: "Full-permission worker sub-agent. Inherits the parent agent's toolset (minus task) and permission mode; use for delegating substantial work, in the foreground or background.",
		Prompt:      prompt,
		Mode:        "subagent",
		Permissions: mergePermissions(map[string]interface{}{
			"write": "allow",
			"edit":  "allow",
		}),
	}
}

func SuperAgentConfig() *AgentConfig {
	prompt := LoadPrompt("super.txt")
	return &AgentConfig{
		Name:            "super",
		Description:     "Resident schedule entry: manages timed one-liner tasks bound to sessions; never executes work itself.",
		Prompt:          prompt,
		Mode:            "primary",
		DenyPluginTools: true,
		Permissions: mergePermissions(map[string]interface{}{
			"super_schedule":    "allow",
			"super_workers":     "deny",
			"super_send":        "deny",
			"super_ticket":      "deny",
			"read":              "deny",
			"grep":              "deny",
			"glob":              "deny",
			"todo_write":        "deny",
			"write":             "deny",
			"edit":              "deny",
			"pwsh":              "deny",
			"read_image":        "deny",
			"skill":             "deny",
			"web_fetch":         "deny",
			"working_directory": "deny",
			"job_output":        "deny",
			"job_list":          "deny",
			"job_kill":          "deny",
			"subagent":          "deny",
			"subagent_fork":     "deny",
			"send_message":      "deny",
			"list_agents":       "deny",
			"wait_agent":        "deny",
			"interrupt_agent":   "deny",
			"create_goal":       "deny",
			"get_goal":          "deny",
			"update_goal":       "deny",
			"workflow":          "deny",
			"omni_windows":      "deny",
			"omni_look":         "deny",
			"omni_act":          "deny",
			"omni_tree":         "deny",
			"omni_element":      "deny",
			"omni_stop":         "deny",
			"team_task_create":  "deny",
			"team_task_list":    "deny",
			"team_task_get":     "deny",
			"team_task_update":  "deny",
		}),
	}
}

var (
	customAgents     map[string]*AgentConfig
	customAgentsOnce sync.Once
	customAgentsDirs = []string{".apiguide/agents"}
)

func loadCustomAgents() map[string]*AgentConfig {
	agents := make(map[string]*AgentConfig)
	for _, dir := range customAgentsDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			name := strings.TrimSuffix(e.Name(), ".md")
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			agents[name] = &AgentConfig{
				Name:        name,
				Description: "Custom agent: " + name,
				Prompt:      strings.TrimSpace(string(data)),
				Mode:        "subagent",
				Permissions: mergePermissions(map[string]interface{}{
					"write":      "deny",
					"edit":       "deny",
					"write_file": "deny",
					"edit_file":  "deny",
					"pwsh":       map[string]interface{}{"rm": "deny", "del": "deny"},
					"exec":       map[string]interface{}{"rm": "deny", "del": "deny"},
					"skill":      "allow",
					"skills":     "allow",
				}),
			}
		}
	}
	return agents
}

func getCustomAgents() map[string]*AgentConfig {
	customAgentsOnce.Do(func() {
		customAgents = loadCustomAgents()
	})
	return customAgents
}

var agentFactories = map[string]func() *AgentConfig{
	"build": BuildAgentConfig,
	"work":  WorkAgentConfig,
	"super": SuperAgentConfig,
}

func GetAgentConfig(role string) (*AgentConfig, error) {
	custom := getCustomAgents()
	if cfg, ok := custom[role]; ok {
		return cfg, nil
	}
	factory, ok := agentFactories[role]
	if !ok {
		available := make([]string, 0, len(agentFactories)+len(custom))
		for k := range agentFactories {
			available = append(available, k)
		}
		for k := range custom {
			available = append(available, k)
		}
		sort.Strings(available)
		return nil, fmt.Errorf("unknown agent role: %s, available: %v", role, available)
	}
	return factory(), nil
}

func ListAllAgents() map[string]string {
	result := make(map[string]string)
	for _, factory := range agentFactories {
		cfg := factory()
		result[cfg.Name] = cfg.Description
	}
	for name, cfg := range getCustomAgents() {
		result[name] = cfg.Description
	}
	return result
}
