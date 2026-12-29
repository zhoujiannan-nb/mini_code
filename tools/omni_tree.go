package tools

// Accessibility-tree tools complement the screenshot tools in omni.go.  They
// read the Windows UI Automation tree as compact text and act on one element
// through UIA patterns (invoke / set_value), so list/form tasks do not need an
// image in context or pixel geometry.  Like the other omni_* tools they are
// background-only: no SendInput, no pointer movement, no foreground change.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

func omniErrorHint(code, errText string) string {
	switch strings.ToUpper(strings.TrimSpace(code)) {
	case "ELEMENT_STALE":
		return "The UI changed or the element id/tree_id is out of date. Call omni_tree again and pick the element in the new tree."
	case "NO_TREE_SNAPSHOT":
		return "Call omni_tree first to get the current element ids."
	case "UNSUPPORTED_ACTION":
		return "That element has no UIA pattern for this op. Inspect the tree with details=true or use omni_look + omni_act."
	case "ACTION_FAILED":
		return "The UIA pattern call failed (for example a read-only or disabled control). Re-read the tree with omni_tree and verify the state; consider omni_look + omni_act."
	case "WINDOW_CHANGED", "WINDOW_MINIMIZED", "WINDOW_GONE":
		return "The window moved, closed or was minimized. Call omni_windows / omni_look or omni_tree again."
	case "UIA_UNAVAILABLE", "UIA_ERROR":
		return "UI Automation is unavailable for this window/process. Fall back to omni_look + omni_act."
	}
	if strings.Contains(strings.ToLower(errText), "没有正在运行") || strings.Contains(strings.ToLower(errText), "omni_look") {
		return "Call omni_look once to select/start the background window session."
	}
	return "If the tree snapshot is missing or outdated, call omni_tree again."
}

// ---- omni_tree -------------------------------------------------------------

type OmniTreeTool struct{}

func NewOmniTreeTool() *OmniTreeTool { return &OmniTreeTool{} }
func (t *OmniTreeTool) Name() string { return "omni_tree" }
func (t *OmniTreeTool) IsHidden() bool {
	return false
}
func (t *OmniTreeTool) Description() string {
	return "Read the Windows UI Automation accessibility tree of the CURRENT background window as compact text " +
		"(element ids e1, e2, ... with control type, name, automation_id, disabled/offscreen flags) instead of a " +
		"screenshot. The window must already be selected/started by omni_look; this tool does not choose a window. " +
		"Prefer omni_tree for buttons, menus, lists, forms and text fields where a direct invoke/set_value is enough " +
		"(one compact text result, no image tokens); use omni_look when layout, canvas, graphics or click geometry matters. " +
		"The tree is bounded by max_depth (default 6) and max_elements (default 150); a line ending in an ellipsis (…) " +
		"was truncated. Set details=true to include class names and supported actions per element (invoke/toggle/set_value; " +
		"slower because each element needs more UIA calls). Then call omni_element with the returned tree_id and an element_id. " +
		"Background UI Automation only: no mouse movement, no foreground activation, no system input."
}
func (t *OmniTreeTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"max_depth": map[string]any{"type": "integer", "minimum": 1, "maximum": 12,
				"description": "Maximum tree depth from the top-level window (default 6)."},
			"max_elements": map[string]any{"type": "integer", "minimum": 1, "maximum": 400,
				"description": "Maximum number of elements to return (default 150)."},
			"details": map[string]any{"type": "boolean",
				"description": "Include class names and supported actions (invoke/toggle/set_value) per element. Default false; enabling it is slower."},
		},
		"required": []string{},
	}
}

type omniTreeResponse struct {
	OK           bool   `json:"ok"`
	Error        string `json:"error"`
	ErrorCode    string `json:"error_code"`
	TreeID       string `json:"tree_id"`
	Hwnd         int    `json:"hwnd"`
	Text         string `json:"text"`
	ElementCount int    `json:"element_count"`
	Truncated    bool   `json:"truncated"`
	Details      bool   `json:"details"`
	MaxDepth     int    `json:"max_depth"`
	MaxElements  int    `json:"max_elements"`
	CaptureMS    int    `json:"capture_ms"`
	InputMode    string `json:"input_mode"`
	Window       struct {
		Title string `json:"title"`
		Proc  string `json:"proc"`
		Rect  []int  `json:"rect"`
	} `json:"window"`
}

func (t *OmniTreeTool) Execute(ctx context.Context, params map[string]any) (*ToolResult, error) {
	body := map[string]any{}
	for _, k := range []string{"max_depth", "max_elements"} {
		if v, ok := params[k]; ok && v != nil {
			body[k] = v
		}
	}
	if v, ok := params["details"]; ok && v != nil {
		body["details"] = v
	}
	code, _, raw, err := omniHTTP(http.MethodPost, "/live/session/tree", body, 45*time.Second)
	if err != nil {
		return NewTextResult("Error: " + err.Error()), nil
	}
	var out omniTreeResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return NewTextResult(fmt.Sprintf("Error: omni_tree invalid JSON (HTTP %d): %s", code, omniBrief(raw))), nil
	}
	if !out.OK || code != http.StatusOK {
		msg := out.Error
		if msg == "" {
			msg = omniBrief(raw)
		}
		text := "Error: omni_tree failed: " + msg
		if out.ErrorCode != "" {
			text += " [error_code=" + out.ErrorCode + "]"
		}
		return NewTextResult(text + "\nHint: " + omniErrorHint(out.ErrorCode, msg)), nil
	}
	treeText := strings.TrimRight(out.Text, "\n")
	if treeText == "" {
		treeText = "(no accessible elements)"
	}
	var b strings.Builder
	title := strings.TrimSpace(out.Window.Title)
	if title == "" {
		title = "?"
	}
	fmt.Fprintf(&b, "tree_id: %s\n", out.TreeID)
	fmt.Fprintf(&b, "window: %q (hwnd=%d, %s)\n", title, out.Hwnd, firstNonEmpty(out.Window.Proc, "process ?"))
	truncNote := ""
	if out.Truncated {
		truncNote = " (truncated: lower max_depth or raise max_elements to see more)"
	}
	fmt.Fprintf(&b, "elements: %d (max_depth=%d, max_elements=%d, details=%t, capture %d ms)%s\n\n",
		out.ElementCount, out.MaxDepth, out.MaxElements, out.Details, out.CaptureMS, truncNote)
	b.WriteString(treeText)
	b.WriteString("\n\nNext: call omni_element with tree_id=\"" + out.TreeID + "\" and an element_id (e.g. \"e12\"), " +
		"op=\"invoke\" (default) or op=\"set_value\" with text. " +
		"After a successful omni_element the snapshot is consumed: call omni_tree again to see the new UI, " +
		"or omni_look if you need the screenshot. ELEMENT_STALE means the UI changed — retake the tree; " +
		"UNSUPPORTED_ACTION means that element has no UIA pattern for this op.")
	if !out.Details {
		b.WriteString(" Pass details=true on omni_tree to list each element's supported actions/class (slower).")
	}
	return NewTextResult(b.String()), nil
}

// ---- omni_element ----------------------------------------------------------

type OmniElementTool struct{}

func NewOmniElementTool() *OmniElementTool { return &OmniElementTool{} }
func (t *OmniElementTool) Name() string    { return "omni_element" }
func (t *OmniElementTool) IsHidden() bool  { return false }
func (t *OmniElementTool) Description() string {
	return "Act on ONE element from the latest omni_tree snapshot through Windows UI Automation patterns. " +
		"op=\"invoke\" (default) tries InvokePattern, TogglePattern, SelectionItemPattern, ExpandCollapsePattern " +
		"(expands/collapses by current state) and LegacyIAccessible DoDefaultAction in that order. " +
		"op=\"set_value\" requires text and tries ValuePattern, RangeValuePattern (numeric text) and LegacyIAccessible SetValue. " +
		"Background only: no mouse movement, no focus or foreground change, no system input. " +
		"Pass element_id (required) and tree_id from omni_tree so a changed UI is rejected instead of acting on the wrong control. " +
		"After a successful action the snapshot is consumed; call omni_tree again to see the new UI. " +
		"Use omni_look + omni_act instead when the element has no matching pattern, when you need layout/geometry, " +
		"or when the app does not expose UI Automation. Errors include error_code (ELEMENT_STALE, UNSUPPORTED_ACTION, " +
		"ACTION_FAILED, NO_TREE_SNAPSHOT, WINDOW_CHANGED): refresh the tree and choose another approach; never switch to system input."
}
func (t *OmniElementTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"element_id": map[string]any{"type": "string",
				"description": "Element id from the latest omni_tree text tree, e.g. \"e12\". Required."},
			"tree_id": map[string]any{"type": "string",
				"description": "tree_id returned by omni_tree. Optional but recommended: rejects a stale snapshot."},
			"op": map[string]any{"type": "string", "enum": []string{"invoke", "set_value"},
				"description": "invoke (default) or set_value."},
			"text": map[string]any{"type": "string",
				"description": "Required when op=set_value: the string value to set (an empty string clears the control)."},
		},
		"required": []string{"element_id"},
	}
}

type omniElementResponse struct {
	OK        bool   `json:"ok"`
	Error     string `json:"error"`
	ErrorCode string `json:"error_code"`
	TreeID    string `json:"tree_id"`
	ElementID string `json:"element_id"`
	Op        string `json:"op"`
	Action    string `json:"action"`
	ExecMS    int    `json:"exec_ms"`
	Executed  bool   `json:"executed"`
	InputMode string `json:"input_mode"`
	Element   struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Name string `json:"name"`
	} `json:"element"`
	Window struct {
		Title string `json:"title"`
		Proc  string `json:"proc"`
	} `json:"window"`
}

func (t *OmniElementTool) Execute(ctx context.Context, params map[string]any) (*ToolResult, error) {
	eid := strings.TrimSpace(strParam(params, "element_id"))
	if eid == "" {
		return NewTextResult("Error: missing element_id. Call omni_tree first and pass an element id such as \"e12\" from its text tree."), nil
	}
	op := strings.ToLower(strings.TrimSpace(strParam(params, "op")))
	if op == "" {
		op = "invoke"
	}
	if op != "invoke" && op != "set_value" {
		return NewTextResult(fmt.Sprintf("Error: unknown omni_element op %q. Use invoke or set_value.", op)), nil
	}
	body := map[string]any{"element_id": eid, "op": op}
	if tid := strings.TrimSpace(strParam(params, "tree_id")); tid != "" {
		body["tree_id"] = tid
	}
	if op == "set_value" {
		raw, present := params["text"]
		if !present || raw == nil {
			return NewTextResult("Error: op=set_value requires the text parameter (use an empty string to clear the control)."), nil
		}
		s, ok := raw.(string)
		if !ok {
			s = fmt.Sprint(raw)
		}
		body["text"] = s
	}
	code, _, raw, err := omniHTTP(http.MethodPost, "/live/session/element", body, 30*time.Second)
	if err != nil {
		return NewTextResult("Error: " + err.Error()), nil
	}
	var out omniElementResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return NewTextResult(fmt.Sprintf("Error: omni_element invalid JSON (HTTP %d): %s", code, omniBrief(raw))), nil
	}
	if !out.OK || code != http.StatusOK {
		msg := out.Error
		if msg == "" {
			msg = omniBrief(raw)
		}
		text := "Error: omni_element failed: " + msg
		if out.ErrorCode != "" {
			text += " [error_code=" + out.ErrorCode + "]"
		}
		if out.ElementID != "" {
			text += "\nElement: " + out.ElementID + " (op=" + op + ")"
		}
		return NewTextResult(text + "\nHint: " + omniErrorHint(out.ErrorCode, msg)), nil
	}
	elDesc := out.ElementID
	if out.Element.Type != "" || out.Element.Name != "" {
		elDesc = fmt.Sprintf("%s (%s %q)", out.ElementID, out.Element.Type, out.Element.Name)
	}
	title := strings.TrimSpace(out.Window.Title)
	if title == "" {
		title = "?"
	}
	return NewTextResult(fmt.Sprintf(
		"omni_element succeeded: %s op=%s via UIA pattern %s in %d ms (window %q).\n"+
			"Snapshot consumed: call omni_tree again to see the updated UI (or omni_look for a screenshot), "+
			"then verify the effect before the next action. If the window did not change as expected, "+
			"check the new tree or use omni_look + omni_act; never switch to system input.",
		elDesc, op, firstNonEmpty(out.Action, "done"), out.ExecMS, title)), nil
}

// OmniTreeTools returns the accessibility-tree tools only (used by tests and
// by callers that want to register them separately from the screenshot set).
func OmniTreeTools() []Tool {
	return []Tool{NewOmniTreeTool(), NewOmniElementTool()}
}
