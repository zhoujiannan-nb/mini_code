package tools

import (
	"context"
	"testing"
)

type stubTool struct{ name string }

func (s stubTool) Name() string        { return s.name }
func (s stubTool) Description() string { return "stub " + s.name }
func (s stubTool) Parameters() map[string]interface{} {
	return map[string]interface{}{"type": "object"}
}
func (s stubTool) Execute(ctx context.Context, params map[string]interface{}) (*ToolResult, error) {
	return NewTextResult("ok"), nil
}
func (s stubTool) IsHidden() bool { return false }

func TestUnregisterRemovesToolFromDefinitionsAndExecution(t *testing.T) {
	r := NewToolRegistry()
	r.Register(stubTool{"team_task_create"})
	r.Register(stubTool{"read"})
	r.RegisterAppended(stubTool{"plugin_tool"})

	r.Unregister("team_task_create")
	r.Unregister("plugin_tool")

	names := map[string]bool{}
	for _, d := range r.GetDefinitions(false) {
		names[d.Function.Name] = true
	}
	if names["team_task_create"] || names["plugin_tool"] {
		t.Fatalf("unregistered tools still advertised: %v", names)
	}
	if !names["read"] {
		t.Fatalf("unrelated tool lost: %v", names)
	}
	if r.Get("team_task_create") != nil || r.Get("plugin_tool") != nil {
		t.Fatal("unregistered tools still resolvable")
	}
	if _, err := r.Execute(context.Background(), "team_task_create", map[string]interface{}{}); err == nil {
		t.Fatal("unregistered tool still executable")
	}
}

func TestGetDefinitionsStableOrder(t *testing.T) {
	names := []string{
		"read_file", "write_file", "exec", "search_files", "list_dir",
		"glob", "copy_file", "delete_file", "move_file", "edit_file",
		"skills", "read_img",
	}
	r := NewToolRegistry()
	for _, n := range names {
		r.Register(stubTool{n})
	}

	first := r.GetDefinitions(false)
	if len(first) != len(names) {
		t.Fatalf("expected %d definitions, got %d", len(names), len(first))
	}
	for i := 1; i < len(first); i++ {
		if first[i-1].Function.Name >= first[i].Function.Name {
			t.Fatalf("definitions not sorted by name: %q !< %q", first[i-1].Function.Name, first[i].Function.Name)
		}
	}
	for trial := 0; trial < 100; trial++ {
		defs := r.GetDefinitions(false)
		for i, d := range defs {
			if d.Function.Name != first[i].Function.Name {
				t.Fatalf("trial %d: definition %d is %q, want %q (unstable order)", trial, i, d.Function.Name, first[i].Function.Name)
			}
		}
	}
}
