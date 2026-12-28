package tools

import (
	"context"
	"encoding/json"
	"errors"
	"math"
)

// Stable Team failure codes shared with the task board implementation.
const (
	TeamErrDisabled              = "TEAM_DISABLED"
	TeamErrStateCorrupt          = "TEAM_STATE_CORRUPT"
	TeamErrTaskNotFound          = "TEAM_TASK_NOT_FOUND"
	TeamErrTaskStaleRevision     = "TEAM_TASK_STALE_REVISION"
	TeamErrTaskDeleted           = "TEAM_TASK_DELETED"
	TeamErrTaskAlreadyClaimed    = "TEAM_TASK_ALREADY_CLAIMED"
	TeamErrTaskBlocked           = "TEAM_TASK_BLOCKED"
	TeamErrTaskInvalidTransition = "TEAM_TASK_INVALID_TRANSITION"
	TeamErrTaskUnauthorized      = "TEAM_TASK_UNAUTHORIZED"
	TeamErrLeadRequired          = "TEAM_LEAD_REQUIRED"
	TeamErrTaskHasDependents     = "TEAM_TASK_HAS_DEPENDENTS"
	TeamErrTaskDependencyCycle   = "TEAM_TASK_DEPENDENCY_CYCLE"
	TeamErrInvalidArgument       = "TEAM_INVALID_ARGUMENT"
	TeamErrInvalidWriteScope     = "TEAM_INVALID_WRITE_SCOPE"
	TeamErrMemberNotFound        = "TEAM_MEMBER_NOT_FOUND"
	TeamErrTaskLimit             = "TEAM_TASK_LIMIT"
	TeamErrTaskPersistenceUnconf = "TEAM_TASK_PERSISTENCE_UNCONFIRMED"
	TeamArgInvalid               = "INVALID_ARGS"
	teamMaxSafeInteger           = 9007199254740991
)

// TeamError is a typed Team task-board failure with a stable code.
type TeamError struct {
	Code    string
	Message string
}

func (e *TeamError) Error() string { return e.Message }

func NewTeamError(code, message string) *TeamError {
	return &TeamError{Code: code, Message: message}
}

// TeamTaskToolView is one task as the model sees it: the owner's Session id is
// replaced by its agent name.
type TeamTaskToolView struct {
	ID                 string   `json:"id"`
	Revision           int      `json:"revision"`
	Subject            string   `json:"subject"`
	Description        string   `json:"description"`
	Status             string   `json:"status"`
	Owner              string   `json:"owner,omitempty"`
	BlockedBy          []string `json:"blockedBy"`
	WriteScopes        []string `json:"writeScopes"`
	Ready              bool     `json:"ready"`
	WriteScopeWarnings []string `json:"writeScopeWarnings"`

	// OwnerID is the owning Session id; it is used for host-side filtering and
	// never appears in model-facing JSON.
	OwnerID string `json:"-"`
}

type TeamCreateTaskRequest struct {
	Subject     string
	Description string
	BlockedBy   []string
	WriteScopes []string
}

type TeamUpdateTaskRequest struct {
	TaskID           string
	ExpectedRevision int
	Action           string
	Subject          string
	HasSubject       bool
	Description      string
	HasDescription   bool
	BlockedBy        []string
	HasBlockedBy     bool
	WriteScopes      []string
	HasWriteScopes   bool
	OwnerID          string
	HasOwner         bool
}

// TeamTaskBoard is the session-backed shared task board used by the Team tools.
type TeamTaskBoard interface {
	TeamCreateTask(callerID string, req TeamCreateTaskRequest) (TeamTaskToolView, error)
	TeamListTasks(callerID string) ([]TeamTaskToolView, error)
	TeamGetTask(callerID, taskID string) (TeamTaskToolView, error)
	TeamUpdateTask(callerID string, req TeamUpdateTaskRequest) (TeamTaskToolView, error)
	TeamResolveMember(callerID, ref string) (memberID string, err error)
}

func teamToolError(err error) *ToolResult {
	if err == nil {
		return nil
	}
	var te *TeamError
	if errors.As(err, &te) {
		return NewTextResult("Error: " + te.Code + ": " + te.Message)
	}
	return NewTextResult("Error: " + err.Error())
}

func teamArgsError(msg string) *ToolResult {
	return NewTextResult("Error: " + TeamArgInvalid + ": " + msg)
}

func teamJSONResult(v interface{}) *ToolResult {
	b, err := json.Marshal(v)
	if err != nil {
		return NewTextResult("Error: " + err.Error())
	}
	return NewTextResult(string(b))
}

func teamRequiredString(params map[string]interface{}, key string) (string, bool) {
	v, ok := params[key]
	if !ok || v == nil {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func teamOptionalString(params map[string]interface{}, key string) (val string, present, ok bool) {
	v, exists := params[key]
	if !exists {
		return "", false, true
	}
	s, ok := v.(string)
	if !ok {
		return "", true, false
	}
	return s, true, true
}

func teamOptionalBool(params map[string]interface{}, key string) (val bool, present, ok bool) {
	v, exists := params[key]
	if !exists {
		return false, false, true
	}
	b, ok := v.(bool)
	if !ok {
		return false, true, false
	}
	return b, true, true
}

func teamOptionalStringSlice(params map[string]interface{}, key string) (vals []string, present, ok bool) {
	v, exists := params[key]
	if !exists {
		return nil, false, true
	}
	switch arr := v.(type) {
	case []interface{}:
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			s, ok := item.(string)
			if !ok {
				return nil, true, false
			}
			out = append(out, s)
		}
		return out, true, true
	case []string:
		out := make([]string, len(arr))
		copy(out, arr)
		return out, true, true
	default:
		return nil, true, false
	}
}

func teamOptionalSafeInt(params map[string]interface{}, key string) (val int64, present, ok bool) {
	v, exists := params[key]
	if !exists {
		return 0, false, true
	}
	n, ok := teamSafeInt(v)
	if !ok {
		return 0, true, false
	}
	return n, true, true
}

func teamRequiredSafeInt(params map[string]interface{}, key string) (int64, bool) {
	v, exists := params[key]
	if !exists || v == nil {
		return 0, false
	}
	return teamSafeInt(v)
}

func teamSafeInt(v interface{}) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < -teamMaxSafeInteger || n > teamMaxSafeInteger {
			return 0, false
		}
		return int64(n), true
	case float32:
		return teamSafeInt(float64(n))
	case int:
		if n < -teamMaxSafeInteger || n > teamMaxSafeInteger {
			return 0, false
		}
		return int64(n), true
	case int64:
		if n < -teamMaxSafeInteger || n > teamMaxSafeInteger {
			return 0, false
		}
		return n, true
	case json.Number:
		iv, err := n.Int64()
		if err != nil || iv < -teamMaxSafeInteger || iv > teamMaxSafeInteger {
			return 0, false
		}
		return iv, true
	}
	return 0, false
}

// --- team_task_create -------------------------------------------------------

type TeamTaskCreateTool struct {
	sessionID string
	board     TeamTaskBoard
}

func NewTeamTaskCreateTool(sessionID string, board TeamTaskBoard) *TeamTaskCreateTool {
	return &TeamTaskCreateTool{sessionID: sessionID, board: board}
}

func (t *TeamTaskCreateTool) Name() string   { return "team_task_create" }
func (t *TeamTaskCreateTool) IsHidden() bool { return false }
func (t *TeamTaskCreateTool) Description() string {
	return "Create one unowned pending task on the shared Team task board."
}

func (t *TeamTaskCreateTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"subject": map[string]interface{}{
				"type":        "string",
				"description": "Concise task title.",
			},
			"description": map[string]interface{}{
				"type":        "string",
				"description": "Complete task details and acceptance criteria.",
			},
			"blocked_by": map[string]interface{}{
				"type":        "array",
				"items":       map[string]interface{}{"type": "string"},
				"description": "Task ids that must complete first.",
			},
			"write_scopes": map[string]interface{}{
				"type":        "array",
				"items":       map[string]interface{}{"type": "string"},
				"description": "Advisory file or directory prefixes relative to the workspace root; no absolute paths or \"..\" segments. Omit or pass [] if no workspace files will be modified.",
			},
		},
		"required": []string{"subject", "description"},
	}
}

func (t *TeamTaskCreateTool) Execute(ctx context.Context, params map[string]interface{}) (*ToolResult, error) {
	subject, ok := teamRequiredString(params, "subject")
	if !ok {
		return teamArgsError("subject must be a string"), nil
	}
	description, ok := teamRequiredString(params, "description")
	if !ok {
		return teamArgsError("description must be a string"), nil
	}
	blockedBy, _, ok := teamOptionalStringSlice(params, "blocked_by")
	if !ok {
		return teamArgsError("blocked_by must be an array of strings"), nil
	}
	writeScopes, _, ok := teamOptionalStringSlice(params, "write_scopes")
	if !ok {
		return teamArgsError("write_scopes must be an array of strings"), nil
	}
	if t.board == nil {
		return NewTextResult("Error: team task board is not available in this session."), nil
	}
	view, err := t.board.TeamCreateTask(t.sessionID, TeamCreateTaskRequest{
		Subject:     subject,
		Description: description,
		BlockedBy:   blockedBy,
		WriteScopes: writeScopes,
	})
	if err != nil {
		return teamToolError(err), nil
	}
	return teamJSONResult(view), nil
}

// --- team_task_list ---------------------------------------------------------

type TeamTaskListTool struct {
	sessionID string
	board     TeamTaskBoard
}

func NewTeamTaskListTool(sessionID string, board TeamTaskBoard) *TeamTaskListTool {
	return &TeamTaskListTool{sessionID: sessionID, board: board}
}

func (t *TeamTaskListTool) Name() string   { return "team_task_list" }
func (t *TeamTaskListTool) IsHidden() bool { return false }
func (t *TeamTaskListTool) Description() string {
	return "List shared tasks, including readiness, owner, revision, blockers, and write-scope warnings."
}

func (t *TeamTaskListTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"status": map[string]interface{}{
				"type":        "string",
				"enum":        []string{"pending", "in_progress", "completed"},
				"description": "Optional exact status filter.",
			},
			"owner": map[string]interface{}{
				"type":        "string",
				"description": "Optional owner agent name filter; cannot be combined with unowned.",
			},
			"unowned": map[string]interface{}{
				"type":        "boolean",
				"description": "Filter tasks by whether they have no owner; cannot be combined with owner.",
			},
			"ready": map[string]interface{}{
				"type":        "boolean",
				"description": "Optional readiness filter.",
			},
			"cursor": map[string]interface{}{
				"type":        "integer",
				"description": "Zero-based result offset. Defaults to 0.",
			},
			"limit": map[string]interface{}{
				"type":        "integer",
				"description": "Number of rows, 1 through 100. Defaults to 50.",
			},
		},
	}
}

type teamTaskListValue struct {
	Tasks      []TeamTaskToolView `json:"tasks"`
	NextCursor int                `json:"nextCursor,omitempty"`
}

func (t *TeamTaskListTool) Execute(ctx context.Context, params map[string]interface{}) (*ToolResult, error) {
	cursor, hasCursor, ok := teamOptionalSafeInt(params, "cursor")
	if !ok {
		return teamArgsError("cursor must be a non-negative safe integer"), nil
	}
	if !hasCursor {
		cursor = 0
	}
	if cursor < 0 {
		return teamArgsError("cursor must be a non-negative safe integer"), nil
	}
	limit, hasLimit, ok := teamOptionalSafeInt(params, "limit")
	if !ok {
		return teamArgsError("limit must be an integer from 1 through 100"), nil
	}
	if !hasLimit {
		limit = 50
	}
	if limit < 1 || limit > 100 {
		return teamArgsError("limit must be an integer from 1 through 100"), nil
	}

	status, hasStatus, ok := teamOptionalString(params, "status")
	if !ok {
		return teamArgsError("status must be a string"), nil
	}
	if hasStatus && status != "pending" && status != "in_progress" && status != "completed" {
		return teamArgsError("status must be one of pending, in_progress, or completed"), nil
	}
	ownerRef, hasOwner, ok := teamOptionalString(params, "owner")
	if !ok {
		return teamArgsError("owner must be a string"), nil
	}
	unowned, hasUnowned, ok := teamOptionalBool(params, "unowned")
	if !ok {
		return teamArgsError("unowned must be a boolean"), nil
	}
	if hasOwner && hasUnowned {
		return teamArgsError("owner and unowned filters cannot be combined"), nil
	}
	ready, hasReady, ok := teamOptionalBool(params, "ready")
	if !ok {
		return teamArgsError("ready must be a boolean"), nil
	}
	if t.board == nil {
		return NewTextResult("Error: team task board is not available in this session."), nil
	}
	ownerID := ""
	if hasOwner {
		resolved, err := t.board.TeamResolveMember(t.sessionID, ownerRef)
		if err != nil {
			return teamToolError(err), nil
		}
		ownerID = resolved
	}
	views, err := t.board.TeamListTasks(t.sessionID)
	if err != nil {
		return teamToolError(err), nil
	}
	filtered := make([]TeamTaskToolView, 0, len(views))
	for _, v := range views {
		if hasStatus && v.Status != status {
			continue
		}
		if hasOwner {
			if ownerID == "" || v.OwnerID != ownerID {
				continue
			}
		}
		if hasUnowned && (v.OwnerID == "") != unowned {
			continue
		}
		if hasReady && v.Ready != ready {
			continue
		}
		filtered = append(filtered, v)
	}
	start := int(cursor)
	if start > len(filtered) {
		start = len(filtered)
	}
	end := start + int(limit)
	if end > len(filtered) {
		end = len(filtered)
	}
	page := make([]TeamTaskToolView, 0, end-start)
	page = append(page, filtered[start:end]...)
	out := teamTaskListValue{Tasks: page}
	if start+int(limit) < len(filtered) {
		out.NextCursor = start + int(limit)
	}
	return teamJSONResult(out), nil
}

// --- team_task_get ----------------------------------------------------------

type TeamTaskGetTool struct {
	sessionID string
	board     TeamTaskBoard
}

func NewTeamTaskGetTool(sessionID string, board TeamTaskBoard) *TeamTaskGetTool {
	return &TeamTaskGetTool{sessionID: sessionID, board: board}
}

func (t *TeamTaskGetTool) Name() string   { return "team_task_get" }
func (t *TeamTaskGetTool) IsHidden() bool { return false }
func (t *TeamTaskGetTool) Description() string {
	return "Read the complete latest value of one shared task before changing or executing it."
}

func (t *TeamTaskGetTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"task_id": map[string]interface{}{
				"type":        "string",
				"description": "Shared task id.",
			},
		},
		"required": []string{"task_id"},
	}
}

func (t *TeamTaskGetTool) Execute(ctx context.Context, params map[string]interface{}) (*ToolResult, error) {
	taskID, ok := teamRequiredString(params, "task_id")
	if !ok {
		return teamArgsError("task_id must be a string"), nil
	}
	if t.board == nil {
		return NewTextResult("Error: team task board is not available in this session."), nil
	}
	view, err := t.board.TeamGetTask(t.sessionID, taskID)
	if err != nil {
		return teamToolError(err), nil
	}
	return teamJSONResult(view), nil
}

// --- team_task_update -------------------------------------------------------

type TeamTaskUpdateTool struct {
	sessionID string
	board     TeamTaskBoard
}

func NewTeamTaskUpdateTool(sessionID string, board TeamTaskBoard) *TeamTaskUpdateTool {
	return &TeamTaskUpdateTool{sessionID: sessionID, board: board}
}

func (t *TeamTaskUpdateTool) Name() string   { return "team_task_update" }
func (t *TeamTaskUpdateTool) IsHidden() bool { return false }
func (t *TeamTaskUpdateTool) Description() string {
	return "Compare-and-set a shared task action using the latest revision from team_task_get or team_task_list."
}

func (t *TeamTaskUpdateTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"task_id": map[string]interface{}{
				"type":        "string",
				"description": "Shared task id.",
			},
			"expected_revision": map[string]interface{}{
				"type":        "integer",
				"description": "Current task revision used as the CAS precondition.",
			},
			"action": map[string]interface{}{
				"type":        "string",
				"enum":        []string{"claim", "release", "edit", "set_dependencies", "complete", "reopen", "reassign", "delete"},
				"description": "Task transition to apply.",
			},
			"subject": map[string]interface{}{
				"type":        "string",
				"description": "Replacement title for edit.",
			},
			"description": map[string]interface{}{
				"type":        "string",
				"description": "Replacement details for edit.",
			},
			"blocked_by": map[string]interface{}{
				"type":        "array",
				"items":       map[string]interface{}{"type": "string"},
				"description": "Complete blocker list for set_dependencies.",
			},
			"write_scopes": map[string]interface{}{
				"type":        "array",
				"items":       map[string]interface{}{"type": "string"},
				"description": "Replacement workspace-relative write scopes for edit. Omit to keep current scopes; [] clears them.",
			},
			"owner": map[string]interface{}{
				"type":        "string",
				"description": "Agent name of the root or any continuable descendant for root-only reassign; omit to unassign.",
			},
		},
		"required": []string{"task_id", "expected_revision", "action"},
	}
}

func (t *TeamTaskUpdateTool) Execute(ctx context.Context, params map[string]interface{}) (*ToolResult, error) {
	taskID, ok := teamRequiredString(params, "task_id")
	if !ok {
		return teamArgsError("task_id must be a string"), nil
	}
	expected, ok := teamRequiredSafeInt(params, "expected_revision")
	if !ok {
		return teamArgsError("expected_revision must be a safe integer"), nil
	}
	action, ok := teamRequiredString(params, "action")
	if !ok {
		return teamArgsError("action must be a string"), nil
	}
	req := TeamUpdateTaskRequest{
		TaskID:           taskID,
		ExpectedRevision: int(expected),
		Action:           action,
	}
	subject, hasSubject, ok := teamOptionalString(params, "subject")
	if !ok {
		return teamArgsError("subject must be a string"), nil
	}
	req.Subject, req.HasSubject = subject, hasSubject
	description, hasDescription, ok := teamOptionalString(params, "description")
	if !ok {
		return teamArgsError("description must be a string"), nil
	}
	req.Description, req.HasDescription = description, hasDescription
	blockedBy, hasBlockedBy, ok := teamOptionalStringSlice(params, "blocked_by")
	if !ok {
		return teamArgsError("blocked_by must be an array of strings"), nil
	}
	req.BlockedBy, req.HasBlockedBy = blockedBy, hasBlockedBy
	writeScopes, hasWriteScopes, ok := teamOptionalStringSlice(params, "write_scopes")
	if !ok {
		return teamArgsError("write_scopes must be an array of strings"), nil
	}
	req.WriteScopes, req.HasWriteScopes = writeScopes, hasWriteScopes
	ownerRef, hasOwner, ok := teamOptionalString(params, "owner")
	if !ok {
		return teamArgsError("owner must be a string"), nil
	}
	if t.board == nil {
		return NewTextResult("Error: team task board is not available in this session."), nil
	}
	if hasOwner {
		ownerID, err := t.board.TeamResolveMember(t.sessionID, ownerRef)
		if err != nil {
			return teamToolError(err), nil
		}
		req.OwnerID, req.HasOwner = ownerID, true
	}
	view, err := t.board.TeamUpdateTask(t.sessionID, req)
	if err != nil {
		return teamToolError(err), nil
	}
	return teamJSONResult(view), nil
}

// TeamToolNames lists the Team task-board tool names in stable order.
func TeamToolNames() []string {
	return []string{"team_task_create", "team_task_list", "team_task_get", "team_task_update"}
}
