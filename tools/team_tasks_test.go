package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type fakeTeamBoard struct {
	caller      string
	createReq   TeamCreateTaskRequest
	createView  TeamTaskToolView
	createErr   error
	listViews   []TeamTaskToolView
	listErr     error
	getTaskID   string
	getView     TeamTaskToolView
	getErr      error
	updateReq   TeamUpdateTaskRequest
	updateView  TeamTaskToolView
	updateErr   error
	members     map[string]string
	memberErr   error
	resolveRefs []string
	createCalls int
	listCalls   int
	updateCalls int
}

func (b *fakeTeamBoard) TeamCreateTask(callerID string, req TeamCreateTaskRequest) (TeamTaskToolView, error) {
	b.caller = callerID
	b.createCalls++
	b.createReq = req
	return b.createView, b.createErr
}

func (b *fakeTeamBoard) TeamListTasks(callerID string) ([]TeamTaskToolView, error) {
	b.caller = callerID
	b.listCalls++
	return b.listViews, b.listErr
}

func (b *fakeTeamBoard) TeamGetTask(callerID, taskID string) (TeamTaskToolView, error) {
	b.caller = callerID
	b.getTaskID = taskID
	return b.getView, b.getErr
}

func (b *fakeTeamBoard) TeamUpdateTask(callerID string, req TeamUpdateTaskRequest) (TeamTaskToolView, error) {
	b.caller = callerID
	b.updateCalls++
	b.updateReq = req
	return b.updateView, b.updateErr
}

func (b *fakeTeamBoard) TeamResolveMember(callerID, ref string) (string, error) {
	b.caller = callerID
	b.resolveRefs = append(b.resolveRefs, ref)
	if b.memberErr != nil {
		return "", b.memberErr
	}
	if id, ok := b.members[ref]; ok {
		return id, nil
	}
	return ref, nil
}

func execTeamTool(t *testing.T, tool Tool, params map[string]interface{}) string {
	t.Helper()
	res, err := tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("%s Execute returned Go error: %v", tool.Name(), err)
	}
	return res.Text
}

func TestTeamToolDefinitions(t *testing.T) {
	board := &fakeTeamBoard{}
	create := NewTeamTaskCreateTool("s1", board)
	list := NewTeamTaskListTool("s1", board)
	get := NewTeamTaskGetTool("s1", board)
	update := NewTeamTaskUpdateTool("s1", board)

	if create.Name() != "team_task_create" || list.Name() != "team_task_list" ||
		get.Name() != "team_task_get" || update.Name() != "team_task_update" {
		t.Fatalf("unexpected tool names: %s %s %s %s", create.Name(), list.Name(), get.Name(), update.Name())
	}
	if create.IsHidden() || list.IsHidden() || get.IsHidden() || update.IsHidden() {
		t.Fatal("team tools must be visible")
	}
	for _, tl := range []Tool{create, list, get, update} {
		if strings.TrimSpace(tl.Description()) == "" {
			t.Fatalf("%s has empty description", tl.Name())
		}
		params := tl.Parameters()
		if params["type"] != "object" {
			t.Fatalf("%s parameters not an object schema", tl.Name())
		}
	}
	if got := create.Description(); got != "Create one unowned pending task on the shared Team task board." {
		t.Fatalf("create description drift: %q", got)
	}
	if got := update.Description(); !strings.Contains(got, "Compare-and-set") {
		t.Fatalf("update description drift: %q", got)
	}
	req := create.Parameters()["required"].([]string)
	if len(req) != 2 || req[0] != "subject" || req[1] != "description" {
		t.Fatalf("create required = %v", req)
	}
	props := update.Parameters()["properties"].(map[string]interface{})
	actionEnum := props["action"].(map[string]interface{})["enum"].([]string)
	if len(actionEnum) != 8 || actionEnum[0] != "claim" || actionEnum[7] != "delete" {
		t.Fatalf("update action enum = %v", actionEnum)
	}
	if names := TeamToolNames(); len(names) != 4 || names[3] != "team_task_update" {
		t.Fatalf("TeamToolNames = %v", names)
	}
}

func TestTeamTaskCreateToolArgsAndOutput(t *testing.T) {
	board := &fakeTeamBoard{createView: TeamTaskToolView{
		ID: "task-1", Revision: 1, Subject: "Do it", Description: "Details",
		Status: "pending", BlockedBy: []string{}, WriteScopes: []string{},
		Ready: true, WriteScopeWarnings: []string{}, OwnerID: "hidden-owner-id",
	}}
	tool := NewTeamTaskCreateTool("sess-1", board)

	text := execTeamTool(t, tool, map[string]interface{}{
		"subject":      " Do it ",
		"description":  "Details",
		"blocked_by":   []interface{}{"task-0"},
		"write_scopes": []interface{}{"src\\a"},
	})
	if board.caller != "sess-1" || board.createReq.Subject != " Do it " || board.createReq.Description != "Details" {
		t.Fatalf("unexpected create request: %+v", board.createReq)
	}
	if len(board.createReq.BlockedBy) != 1 || board.createReq.BlockedBy[0] != "task-0" {
		t.Fatalf("blocked_by not passed: %+v", board.createReq.BlockedBy)
	}
	if len(board.createReq.WriteScopes) != 1 || board.createReq.WriteScopes[0] != "src\\a" {
		t.Fatalf("write_scopes not passed: %+v", board.createReq.WriteScopes)
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("create output is not JSON: %q (%v)", text, err)
	}
	if strings.Contains(text, "\n") || strings.Contains(text, " ") {
		// Compact JSON: no pretty-printing whitespace outside string values.
		if !strings.Contains(text, `"subject":"Do it"`) {
			t.Fatalf("expected compact JSON output, got %q", text)
		}
	}
	if _, has := parsed["ownerId"]; has {
		t.Fatalf("tool view must not expose ownerId: %s", text)
	}
	if _, has := parsed["ownerName"]; has {
		t.Fatalf("tool view must not expose ownerName: %s", text)
	}
	if _, has := parsed["owner"]; has {
		t.Fatalf("unowned view should omit owner: %s", text)
	}
	if parsed["blockedBy"] == nil || parsed["writeScopeWarnings"] == nil || parsed["writeScopes"] == nil {
		t.Fatalf("slices must marshal as [] not null: %s", text)
	}

	// Argument failures are INVALID_ARGS tool results, not Go errors.
	cases := []map[string]interface{}{
		{"description": "x"},
		{"subject": "x"},
		{"subject": 1, "description": "x"},
		{"subject": "x", "description": "y", "blocked_by": "task-1"},
		{"subject": "x", "description": "y", "write_scopes": []interface{}{1}},
	}
	for _, params := range cases {
		text := execTeamTool(t, tool, params)
		if !strings.HasPrefix(text, "Error: INVALID_ARGS: ") {
			t.Fatalf("params %v: expected INVALID_ARGS, got %q", params, text)
		}
	}

	// Typed board errors keep their stable code.
	board.createErr = NewTeamError(TeamErrDisabled, "enable Agent Teams for this Session before using the task board")
	text = execTeamTool(t, tool, map[string]interface{}{"subject": "x", "description": "y"})
	if text != "Error: TEAM_DISABLED: enable Agent Teams for this Session before using the task board" {
		t.Fatalf("unexpected error formatting: %q", text)
	}
	board.createErr = errors.New("boom")
	text = execTeamTool(t, tool, map[string]interface{}{"subject": "x", "description": "y"})
	if text != "Error: boom" {
		t.Fatalf("unexpected generic error formatting: %q", text)
	}
}

func TestTeamTaskListToolFiltersAndPagination(t *testing.T) {
	board := &fakeTeamBoard{
		members: map[string]string{"lead": "root-id", "worker-a": "child-a"},
		listViews: []TeamTaskToolView{
			{ID: "task-1", Revision: 1, Status: "pending", Ready: true, BlockedBy: []string{}, WriteScopes: []string{}, WriteScopeWarnings: []string{}},
			{ID: "task-2", Revision: 2, Status: "in_progress", Owner: "worker-a", OwnerID: "child-a", BlockedBy: []string{}, WriteScopes: []string{}, WriteScopeWarnings: []string{}},
			{ID: "task-3", Revision: 1, Status: "pending", Owner: "lead", OwnerID: "root-id", Ready: false, BlockedBy: []string{"task-2"}, WriteScopes: []string{}, WriteScopeWarnings: []string{}},
			{ID: "task-4", Revision: 3, Status: "completed", Owner: "worker-a", OwnerID: "child-a", BlockedBy: []string{}, WriteScopes: []string{}, WriteScopeWarnings: []string{}},
		},
	}
	tool := NewTeamTaskListTool("sess-1", board)

	var out struct {
		Tasks      []map[string]interface{} `json:"tasks"`
		NextCursor *int                     `json:"nextCursor"`
	}
	decode := func(text string) {
		t.Helper()
		out.Tasks, out.NextCursor = nil, nil
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("list output not JSON: %q (%v)", text, err)
		}
	}

	decode(execTeamTool(t, tool, map[string]interface{}{}))
	if len(out.Tasks) != 4 || out.NextCursor != nil {
		t.Fatalf("unfiltered list = %s", execTeamTool(t, tool, map[string]interface{}{}))
	}
	decode(execTeamTool(t, tool, map[string]interface{}{"status": "pending"}))
	if len(out.Tasks) != 2 || out.Tasks[0]["id"] != "task-1" || out.Tasks[1]["id"] != "task-3" {
		t.Fatalf("status filter wrong: %+v", out.Tasks)
	}
	decode(execTeamTool(t, tool, map[string]interface{}{"owner": "worker-a"}))
	if len(out.Tasks) != 2 || out.Tasks[0]["id"] != "task-2" || out.Tasks[1]["id"] != "task-4" {
		t.Fatalf("owner filter wrong: %+v", out.Tasks)
	}
	if len(board.resolveRefs) == 0 || board.resolveRefs[len(board.resolveRefs)-1] != "worker-a" {
		t.Fatalf("owner was not resolved through the board: %v", board.resolveRefs)
	}
	decode(execTeamTool(t, tool, map[string]interface{}{"owner": "lead"}))
	if len(out.Tasks) != 1 || out.Tasks[0]["id"] != "task-3" {
		t.Fatalf("lead owner filter wrong: %+v", out.Tasks)
	}
	decode(execTeamTool(t, tool, map[string]interface{}{"unowned": true}))
	if len(out.Tasks) != 1 || out.Tasks[0]["id"] != "task-1" {
		t.Fatalf("unowned true filter wrong: %+v", out.Tasks)
	}
	decode(execTeamTool(t, tool, map[string]interface{}{"unowned": false}))
	if len(out.Tasks) != 3 {
		t.Fatalf("unowned false filter wrong: %+v", out.Tasks)
	}
	decode(execTeamTool(t, tool, map[string]interface{}{"ready": true}))
	if len(out.Tasks) != 1 || out.Tasks[0]["id"] != "task-1" {
		t.Fatalf("ready true filter wrong: %+v", out.Tasks)
	}
	decode(execTeamTool(t, tool, map[string]interface{}{"ready": false}))
	if len(out.Tasks) != 3 {
		t.Fatalf("ready false filter wrong: %+v", out.Tasks)
	}
	decode(execTeamTool(t, tool, map[string]interface{}{"limit": 2}))
	if len(out.Tasks) != 2 || out.NextCursor == nil || *out.NextCursor != 2 {
		t.Fatalf("first page wrong: %+v next=%v", out.Tasks, out.NextCursor)
	}
	decode(execTeamTool(t, tool, map[string]interface{}{"cursor": 2, "limit": 2}))
	if len(out.Tasks) != 2 || out.NextCursor != nil {
		t.Fatalf("second page wrong: %+v next=%v", out.Tasks, out.NextCursor)
	}
	decode(execTeamTool(t, tool, map[string]interface{}{"cursor": 10}))
	if len(out.Tasks) != 0 || out.NextCursor != nil {
		t.Fatalf("out-of-range cursor should return empty tasks list: %s", string(mustJSON(t, out)))
	}
	if !strings.Contains(string(mustJSON(t, out)), `"tasks":[]`) {
		t.Fatalf("empty page must marshal tasks as []: %s", string(mustJSON(t, out)))
	}

	bad := []map[string]interface{}{
		{"cursor": -1},
		{"cursor": 1.5},
		{"cursor": "1"},
		{"limit": 0},
		{"limit": 101},
		{"limit": 1.5},
		{"owner": "lead", "unowned": true},
		{"owner": 1},
		{"unowned": "yes"},
		{"ready": 1},
		{"status": "deleted"},
		{"status": "bogus"},
		{"status": 1},
	}
	for _, params := range bad {
		text := execTeamTool(t, tool, params)
		if !strings.HasPrefix(text, "Error: INVALID_ARGS: ") {
			t.Fatalf("params %v: expected INVALID_ARGS, got %q", params, text)
		}
	}
	board.listErr = NewTeamError(TeamErrDisabled, "enable Agent Teams for this Session before using the task board")
	if text := execTeamTool(t, tool, map[string]interface{}{}); text != "Error: TEAM_DISABLED: enable Agent Teams for this Session before using the task board" {
		t.Fatalf("unexpected list error: %q", text)
	}
	board.listErr = nil
	board.memberErr = NewTeamError(TeamErrMemberNotFound, `agent "x/y" not found`)
	if text := execTeamTool(t, tool, map[string]interface{}{"owner": "x/y"}); text != `Error: TEAM_MEMBER_NOT_FOUND: agent "x/y" not found` {
		t.Fatalf("unexpected resolve error: %q", text)
	}
}

func TestTeamTaskGetAndUpdateTools(t *testing.T) {
	board := &fakeTeamBoard{
		getView: TeamTaskToolView{ID: "task-7", Revision: 4, Status: "completed", Owner: "worker-a",
			BlockedBy: []string{}, WriteScopes: []string{"src"}, Ready: false, WriteScopeWarnings: []string{}},
		updateView: TeamTaskToolView{ID: "task-7", Revision: 5, Status: "in_progress", Owner: "worker-a",
			BlockedBy: []string{}, WriteScopes: []string{}, Ready: false, WriteScopeWarnings: []string{}},
		members: map[string]string{"worker-a": "child-a", "lead": "root-id"},
	}
	get := NewTeamTaskGetTool("sess-1", board)
	if text := execTeamTool(t, get, map[string]interface{}{}); !strings.HasPrefix(text, "Error: INVALID_ARGS: ") {
		t.Fatalf("missing task_id should be INVALID_ARGS, got %q", text)
	}
	text := execTeamTool(t, get, map[string]interface{}{"task_id": "task-7"})
	if board.getTaskID != "task-7" || !strings.Contains(text, `"owner":"worker-a"`) {
		t.Fatalf("get result wrong: %q (id=%q)", text, board.getTaskID)
	}
	board.getErr = NewTeamError(TeamErrTaskNotFound, `team task "task-7" not found`)
	if text := execTeamTool(t, get, map[string]interface{}{"task_id": "task-7"}); text != `Error: TEAM_TASK_NOT_FOUND: team task "task-7" not found` {
		t.Fatalf("get error wrong: %q", text)
	}

	update := NewTeamTaskUpdateTool("sess-1", board)
	// Minimal update: optional fields stay absent.
	text = execTeamTool(t, update, map[string]interface{}{
		"task_id": "task-7", "expected_revision": float64(4), "action": "claim",
	})
	if board.updateReq.TaskID != "task-7" || board.updateReq.ExpectedRevision != 4 || board.updateReq.Action != "claim" {
		t.Fatalf("update request wrong: %+v", board.updateReq)
	}
	if board.updateReq.HasSubject || board.updateReq.HasDescription || board.updateReq.HasBlockedBy || board.updateReq.HasWriteScopes || board.updateReq.HasOwner {
		t.Fatalf("optional fields should be absent: %+v", board.updateReq)
	}
	if !strings.Contains(text, `"revision":5`) {
		t.Fatalf("update output wrong: %q", text)
	}

	// Present-but-empty write_scopes and blocked_by are distinguishable from omitted.
	text = execTeamTool(t, update, map[string]interface{}{
		"task_id": "task-7", "expected_revision": 4, "action": "edit",
		"subject": "New", "description": "Desc",
		"blocked_by": []interface{}{}, "write_scopes": []interface{}{},
	})
	if text == "" {
		t.Fatal("empty output")
	}
	req := board.updateReq
	if !req.HasSubject || req.Subject != "New" || !req.HasDescription || req.Description != "Desc" {
		t.Fatalf("edit fields wrong: %+v", req)
	}
	if !req.HasBlockedBy || req.BlockedBy == nil || len(req.BlockedBy) != 0 {
		t.Fatalf("blocked_by presence wrong: %+v", req)
	}
	if !req.HasWriteScopes || req.WriteScopes == nil || len(req.WriteScopes) != 0 {
		t.Fatalf("write_scopes presence wrong: %+v", req)
	}

	// Owner is resolved through the board before reaching the update.
	text = execTeamTool(t, update, map[string]interface{}{
		"task_id": "task-7", "expected_revision": 4, "action": "reassign", "owner": "worker-a",
	})
	if !board.updateReq.HasOwner || board.updateReq.OwnerID != "child-a" {
		t.Fatalf("owner not resolved: %+v", board.updateReq)
	}
	if !strings.Contains(text, `"owner":"worker-a"`) {
		t.Fatalf("owner tool view wrong: %q", text)
	}

	bad := []map[string]interface{}{
		{"expected_revision": 1, "action": "claim"},
		{"task_id": 7, "expected_revision": 1, "action": "claim"},
		{"task_id": "task-7", "action": "claim"},
		{"task_id": "task-7", "expected_revision": "1", "action": "claim"},
		{"task_id": "task-7", "expected_revision": 1.5, "action": "claim"},
		{"task_id": "task-7", "expected_revision": 1},
		{"task_id": "task-7", "expected_revision": 1, "action": 1},
		{"task_id": "task-7", "expected_revision": 1, "action": "edit", "subject": 1},
		{"task_id": "task-7", "expected_revision": 1, "action": "edit", "blocked_by": "task-1"},
		{"task_id": "task-7", "expected_revision": 1, "action": "edit", "write_scopes": []interface{}{1}},
		{"task_id": "task-7", "expected_revision": 1, "action": "reassign", "owner": 1},
	}
	for _, params := range bad {
		text := execTeamTool(t, update, params)
		if !strings.HasPrefix(text, "Error: INVALID_ARGS: ") {
			t.Fatalf("params %v: expected INVALID_ARGS, got %q", params, text)
		}
	}

	board.updateErr = NewTeamError(TeamErrTaskStaleRevision, `stale team task "task-7" revision 3; current revision is 4`)
	text = execTeamTool(t, update, map[string]interface{}{"task_id": "task-7", "expected_revision": 3, "action": "complete"})
	if text != `Error: TEAM_TASK_STALE_REVISION: stale team task "task-7" revision 3; current revision is 4` {
		t.Fatalf("stale error formatting wrong: %q", text)
	}
}

func mustJSON(t *testing.T, v interface{}) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}
