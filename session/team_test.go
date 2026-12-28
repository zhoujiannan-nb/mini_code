package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/user/mini_code/provider"
	"github.com/user/mini_code/tools"
)

func teamTestManagerAt(t *testing.T, dbPath string) *SessionManager {
	t.Helper()
	mgr, err := NewSessionManager(nil, dbPath)
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

func teamTestManager(t *testing.T) *SessionManager {
	t.Helper()
	return teamTestManagerAt(t, t.TempDir()+"/agent.db")
}

func teamTestRoot(t *testing.T, mgr *SessionManager) *Session {
	t.Helper()
	s, err := mgr.CreateSessionRecord("team root", "build", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("create root session: %v", err)
	}
	return s
}

func teamTestChild(t *testing.T, mgr *SessionManager, rootID, name string) *Session {
	t.Helper()
	pid := rootID
	child, err := mgr.CreateSessionRecord("team child "+name, "work", t.TempDir(), &pid)
	if err != nil {
		t.Fatalf("create child session: %v", err)
	}
	child.mu.Lock()
	if child.record.Metadata == nil {
		child.record.Metadata = map[string]interface{}{}
	}
	child.record.Metadata["agent_name"] = name
	child.persistLocked()
	child.mu.Unlock()
	return child
}

func teamTestErrCode(t *testing.T, err error, code string) *tools.TeamError {
	t.Helper()
	if err == nil {
		t.Fatalf("expected TeamError %s, got nil", code)
	}
	var te *tools.TeamError
	if !errors.As(err, &te) {
		t.Fatalf("expected TeamError %s, got %T: %v", code, err, err)
	}
	if te.Code != code {
		t.Fatalf("expected TeamError %s, got %s: %s", code, te.Code, te.Message)
	}
	return te
}

func teamTestWantStrings(t *testing.T, label string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %v, want %v", label, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: got %v, want %v", label, got, want)
		}
	}
}

func teamTestUpdate(taskID string, revision int, action string) tools.TeamUpdateTaskRequest {
	return tools.TeamUpdateTaskRequest{TaskID: taskID, ExpectedRevision: revision, Action: action}
}

func teamTestTaskEvent(teamID, id string, rev int, status string, blockedBy []string, extra map[string]any) map[string]any {
	if blockedBy == nil {
		blockedBy = []string{}
	}
	task := map[string]any{
		"id":          id,
		"revision":    rev,
		"subject":     "subject " + id,
		"description": "description " + id,
		"status":      status,
		"blockedBy":   blockedBy,
		"writeScopes": []string{},
	}
	for k, v := range extra {
		if v == nil {
			delete(task, k)
			continue
		}
		task[k] = v
	}
	return map[string]any{"version": 2, "teamId": teamID, "task": task}
}

func TestTeamBoardLifecycleAndAuthorization(t *testing.T) {
	mgr := teamTestManager(t)
	root := teamTestRoot(t, mgr)
	child := teamTestChild(t, mgr, root.ID(), "builder")
	other := teamTestChild(t, mgr, root.ID(), "other")
	teams := mgr.Teams()

	proj, err := teams.TeamProjection(root.ID())
	if err != nil {
		t.Fatalf("TeamProjection: %v", err)
	}
	if proj.Enabled || proj.Failure != "" || proj.Tasks == nil || len(proj.Tasks) != 0 {
		t.Fatalf("initial projection = %+v", proj)
	}
	_, err = teams.TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{Subject: "blocked", Description: "team is off"})
	teamTestErrCode(t, err, tools.TeamErrDisabled)

	// Only the root Session may change Team mode.
	teamTestErrCode(t, teams.TeamSetEnabled(child.ID(), true), tools.TeamErrLeadRequired)
	if err := teams.TeamSetEnabled(root.ID(), true); err != nil {
		t.Fatalf("TeamSetEnabled(root,true): %v", err)
	}
	if err := teams.TeamSetEnabled(root.ID(), true); err != nil {
		t.Fatalf("TeamSetEnabled idempotent: %v", err)
	}
	modeEvents, err := mgr.GetStore().ListTeamEvents(root.ID())
	if err != nil {
		t.Fatalf("ListTeamEvents: %v", err)
	}
	if len(modeEvents) != 1 || modeEvents[0].Type != EventTeamMode {
		t.Fatalf("expected one team/mode event after idempotent enable, got %d", len(modeEvents))
	}
	if !teams.TeamEnabled(child.ID()) {
		t.Fatalf("descendant should inherit the root Team mode")
	}
	childProj, err := teams.TeamProjection(child.ID())
	if err != nil || !childProj.Enabled {
		t.Fatalf("child TeamProjection = %+v, err=%v", childProj, err)
	}

	// Member resolution: names, ids, root lead, single-token passthrough.
	for _, ref := range []string{"lead", root.ID()} {
		got, err := teams.TeamResolveMember(child.ID(), ref)
		if err != nil || got != root.ID() {
			t.Fatalf("resolve %q = %q, %v", ref, got, err)
		}
	}
	for _, ref := range []string{"builder", child.ID()} {
		got, err := teams.TeamResolveMember(root.ID(), ref)
		if err != nil || got != child.ID() {
			t.Fatalf("resolve %q = %q, %v", ref, got, err)
		}
	}
	if got, err := teams.TeamResolveMember(root.ID(), ""); err != nil || got != "" {
		t.Fatalf("resolve empty = %q, %v", got, err)
	}
	if got, err := teams.TeamResolveMember(root.ID(), "ghost"); err != nil || got != "ghost" {
		t.Fatalf("resolve single token = %q, %v", got, err)
	}
	_, err = teams.TeamResolveMember(root.ID(), "ghost/nested")
	te := teamTestErrCode(t, err, tools.TeamErrMemberNotFound)
	if te.Message != `agent "ghost/nested" not found` {
		t.Fatalf("nested resolve message = %q", te.Message)
	}

	// Create: text is trimmed, write scopes are normalized and de-duplicated.
	t1, err := teams.TeamCreateTask(child.ID(), tools.TeamCreateTaskRequest{
		Subject:     "  Build core  ",
		Description: "core work",
		WriteScopes: []string{"./src/app/", `src\app`, "src/app"},
	})
	if err != nil {
		t.Fatalf("create task-1: %v", err)
	}
	if t1.ID != "task-1" || t1.Revision != 1 || t1.Status != "pending" || !t1.Ready ||
		t1.Subject != "Build core" || t1.Owner != "" || t1.OwnerID != "" {
		t.Fatalf("task-1 create view = %+v", t1)
	}
	teamTestWantStrings(t, "task-1 scopes", t1.WriteScopes, []string{"src/app"})
	teamTestWantStrings(t, "task-1 blockedBy", t1.BlockedBy, []string{})

	t2, err := teams.TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{
		Subject:     "API layer",
		Description: "api work",
		BlockedBy:   []string{t1.ID},
		WriteScopes: []string{"src/app/api"},
	})
	if err != nil {
		t.Fatalf("create task-2: %v", err)
	}
	if t2.ID != "task-2" || t2.Revision != 1 || t2.Ready || len(t2.WriteScopeWarnings) != 0 {
		t.Fatalf("task-2 create view = %+v", t2)
	}
	teamTestWantStrings(t, "task-2 blockedBy", t2.BlockedBy, []string{"task-1"})

	// A blocked task cannot be claimed, and stale revisions are rejected before the action.
	_, err = teams.TeamUpdateTask(child.ID(), teamTestUpdate("task-2", 1, "claim"))
	te = teamTestErrCode(t, err, tools.TeamErrTaskBlocked)
	if !strings.Contains(te.Message, "unfinished dependencies") {
		t.Fatalf("blocked claim message = %q", te.Message)
	}
	_, err = teams.TeamUpdateTask(child.ID(), teamTestUpdate("task-1", 2, "claim"))
	te = teamTestErrCode(t, err, tools.TeamErrTaskStaleRevision)
	if te.Message != `stale team task "task-1" revision 2; current revision is 1` {
		t.Fatalf("stale message = %q", te.Message)
	}
	_, err = teams.TeamUpdateTask(root.ID(), teamTestUpdate("task-99", 1, "claim"))
	te = teamTestErrCode(t, err, tools.TeamErrTaskNotFound)
	if te.Message != `team task "task-99" not found` {
		t.Fatalf("not found message = %q", te.Message)
	}
	_, err = teams.TeamUpdateTask(root.ID(), teamTestUpdate("task-1", 1, "explode"))
	te = teamTestErrCode(t, err, tools.TeamErrInvalidArgument)
	if te.Message != "unsupported task action explode" {
		t.Fatalf("unsupported action message = %q", te.Message)
	}

	// Child claims task-1.
	t1, err = teams.TeamUpdateTask(child.ID(), teamTestUpdate("task-1", 1, "claim"))
	if err != nil {
		t.Fatalf("claim task-1: %v", err)
	}
	if t1.Revision != 2 || t1.Status != "in_progress" || t1.Owner != "builder" || t1.OwnerID != child.ID() || t1.Ready {
		t.Fatalf("task-1 after claim = %+v", t1)
	}
	_, err = teams.TeamUpdateTask(child.ID(), teamTestUpdate("task-1", 2, "claim"))
	te = teamTestErrCode(t, err, tools.TeamErrTaskBlocked)
	if te.Message != `team task "task-1" is in_progress; claim requires pending` {
		t.Fatalf("double claim message = %q", te.Message)
	}
	_, err = teams.TeamUpdateTask(root.ID(), teamTestUpdate("task-1", 2, "claim"))
	te = teamTestErrCode(t, err, tools.TeamErrTaskAlreadyClaimed)
	if te.Message != `team task "task-1" is owned by another member` {
		t.Fatalf("already claimed message = %q", te.Message)
	}

	// Root creates and claims task-3, whose write scope overlaps task-1's in-progress scope.
	t3, err := teams.TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{
		Subject:     "Docs",
		Description: "docs work",
		WriteScopes: []string{"src/app/docs"},
	})
	if err != nil {
		t.Fatalf("create task-3: %v", err)
	}
	if t3.ID != "task-3" || t3.Revision != 1 {
		t.Fatalf("task-3 create view = %+v", t3)
	}
	teamTestWantStrings(t, "task-3 create warnings", t3.WriteScopeWarnings, []string{"write scopes overlap with task-1"})
	t3, err = teams.TeamUpdateTask(root.ID(), teamTestUpdate("task-3", 1, "claim"))
	if err != nil {
		t.Fatalf("claim task-3: %v", err)
	}
	if t3.Status != "in_progress" || t3.Owner != "lead" || t3.OwnerID != root.ID() || t3.Revision != 2 {
		t.Fatalf("task-3 after claim = %+v", t3)
	}
	teamTestWantStrings(t, "task-3 warnings", t3.WriteScopeWarnings, []string{"write scopes overlap with task-1"})
	got1, err := teams.TeamGetTask(child.ID(), "task-1")
	if err != nil {
		t.Fatalf("get task-1: %v", err)
	}
	teamTestWantStrings(t, "task-1 warnings", got1.WriteScopeWarnings, []string{"write scopes overlap with task-3"})

	// Edit requires a field and can clear write scopes with [].
	_, err = teams.TeamUpdateTask(child.ID(), teamTestUpdate("task-1", 2, "edit"))
	te = teamTestErrCode(t, err, tools.TeamErrInvalidArgument)
	if te.Message != "task edit requires subject, description, or write_scopes" {
		t.Fatalf("empty edit message = %q", te.Message)
	}
	t1, err = teams.TeamUpdateTask(child.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-1", ExpectedRevision: 2, Action: "edit", Subject: "  Core v2 ", HasSubject: true,
	})
	if err != nil {
		t.Fatalf("edit task-1 subject: %v", err)
	}
	if t1.Revision != 3 || t1.Subject != "Core v2" || t1.Description != "core work" || len(t1.WriteScopes) != 1 {
		t.Fatalf("task-1 after subject edit = %+v", t1)
	}
	_, err = teams.TeamUpdateTask(child.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-1", ExpectedRevision: 3, Action: "edit", Subject: "   ", HasSubject: true,
	})
	te = teamTestErrCode(t, err, tools.TeamErrInvalidArgument)
	if te.Message != "subject must be non-empty" {
		t.Fatalf("blank subject message = %q", te.Message)
	}
	t1, err = teams.TeamUpdateTask(child.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-1", ExpectedRevision: 3, Action: "edit", WriteScopes: []string{}, HasWriteScopes: true,
	})
	if err != nil {
		t.Fatalf("clear task-1 write scopes: %v", err)
	}
	if t1.Revision != 4 || len(t1.WriteScopes) != 0 || len(t1.WriteScopeWarnings) != 0 {
		t.Fatalf("task-1 after clearing scopes = %+v", t1)
	}
	// The Team Lead may edit any task (task-2 moves to revision 2).
	if _, err := teams.TeamUpdateTask(root.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-2", ExpectedRevision: 1, Action: "edit", Subject: "API layer v2", HasSubject: true,
	}); err != nil {
		t.Fatalf("lead edit task-2: %v", err)
	}

	// Self dependency and missing blockers.
	_, err = teams.TeamUpdateTask(child.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-1", ExpectedRevision: 4, Action: "set_dependencies", BlockedBy: []string{"task-1"}, HasBlockedBy: true,
	})
	te = teamTestErrCode(t, err, tools.TeamErrTaskDependencyCycle)
	if te.Message != "a team task cannot block itself" {
		t.Fatalf("self dependency message = %q", te.Message)
	}
	_, err = teams.TeamUpdateTask(child.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-1", ExpectedRevision: 4, Action: "set_dependencies",
	})
	te = teamTestErrCode(t, err, tools.TeamErrInvalidArgument)
	if te.Message != "set_dependencies requires blocked_by" {
		t.Fatalf("missing blocked_by message = %q", te.Message)
	}
	_, err = teams.TeamUpdateTask(child.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-1", ExpectedRevision: 4, Action: "set_dependencies", BlockedBy: []string{"task-404"}, HasBlockedBy: true,
	})
	te = teamTestErrCode(t, err, tools.TeamErrTaskNotFound)
	if te.Message != `blocker task "task-404" not found` {
		t.Fatalf("missing blocker message = %q", te.Message)
	}

	// Release/complete/reopen transitions.
	_, err = teams.TeamUpdateTask(other.ID(), teamTestUpdate("task-1", 4, "release"))
	te = teamTestErrCode(t, err, tools.TeamErrTaskUnauthorized)
	if te.Message != "task mutation requires its owner or Team Lead" {
		t.Fatalf("unauthorized message = %q", te.Message)
	}
	t1, err = teams.TeamUpdateTask(child.ID(), teamTestUpdate("task-1", 4, "complete"))
	if err != nil {
		t.Fatalf("complete task-1: %v", err)
	}
	if t1.Revision != 5 || t1.Status != "completed" || t1.Owner != "builder" || t1.OwnerID != child.ID() || t1.Ready {
		t.Fatalf("task-1 after complete = %+v", t1)
	}
	_, err = teams.TeamUpdateTask(child.ID(), teamTestUpdate("task-1", 5, "complete"))
	te = teamTestErrCode(t, err, tools.TeamErrTaskInvalidTransition)
	if te.Message != "only an in-progress task can complete" {
		t.Fatalf("double complete message = %q", te.Message)
	}
	_, err = teams.TeamUpdateTask(child.ID(), teamTestUpdate("task-1", 5, "release"))
	te = teamTestErrCode(t, err, tools.TeamErrTaskInvalidTransition)
	if te.Message != "only an in-progress task can be released" {
		t.Fatalf("release completed message = %q", te.Message)
	}
	t3, err = teams.TeamUpdateTask(root.ID(), teamTestUpdate("task-3", 2, "complete"))
	if err != nil {
		t.Fatalf("complete task-3: %v", err)
	}
	if t3.Revision != 3 || t3.Status != "completed" || t3.Owner != "lead" {
		t.Fatalf("task-3 after complete = %+v", t3)
	}
	got2, err := teams.TeamGetTask(root.ID(), "task-2")
	if err != nil {
		t.Fatalf("get task-2: %v", err)
	}
	if !got2.Ready || got2.Status != "pending" || len(got2.BlockedBy) != 1 || got2.Revision != 2 {
		t.Fatalf("task-2 after unblock = %+v", got2)
	}
	t2, err = teams.TeamUpdateTask(child.ID(), teamTestUpdate("task-2", 2, "claim"))
	if err != nil {
		t.Fatalf("claim task-2: %v", err)
	}
	if t2.Status != "in_progress" || t2.Owner != "builder" || t2.Revision != 3 {
		t.Fatalf("task-2 after claim = %+v", t2)
	}
	if _, err := teams.TeamUpdateTask(child.ID(), teamTestUpdate("task-2", 3, "release")); err != nil {
		t.Fatalf("release task-2: %v", err)
	}
	t2, err = teams.TeamGetTask(child.ID(), "task-2")
	if err != nil {
		t.Fatalf("get task-2 after release: %v", err)
	}
	if t2.Revision != 4 || t2.Status != "pending" || t2.Owner != "" || t2.OwnerID != "" || !t2.Ready {
		t.Fatalf("task-2 after release = %+v", t2)
	}
	_, err = teams.TeamUpdateTask(root.ID(), teamTestUpdate("task-2", 4, "reopen"))
	te = teamTestErrCode(t, err, tools.TeamErrTaskInvalidTransition)
	if te.Message != "only a completed task can reopen" {
		t.Fatalf("reopen pending message = %q", te.Message)
	}

	// Reassign is Team Lead only.
	_, err = teams.TeamUpdateTask(child.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-2", ExpectedRevision: 4, Action: "reassign", OwnerID: child.ID(), HasOwner: true,
	})
	te = teamTestErrCode(t, err, tools.TeamErrLeadRequired)
	if te.Message != "only the Team Lead can reassign tasks" {
		t.Fatalf("reassign by child message = %q", te.Message)
	}
	_, err = teams.TeamUpdateTask(root.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-2", ExpectedRevision: 4, Action: "reassign", OwnerID: "ghost", HasOwner: true,
	})
	te = teamTestErrCode(t, err, tools.TeamErrMemberNotFound)
	if te.Message != `agent "ghost" is not a continuable descendant of this task board's root` {
		t.Fatalf("reassign ghost message = %q", te.Message)
	}
	t2, err = teams.TeamUpdateTask(root.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-2", ExpectedRevision: 4, Action: "reassign", OwnerID: child.ID(), HasOwner: true,
	})
	if err != nil {
		t.Fatalf("reassign task-2 to child: %v", err)
	}
	if t2.Revision != 5 || t2.Status != "in_progress" || t2.Owner != "builder" || t2.OwnerID != child.ID() || t2.Ready {
		t.Fatalf("task-2 after reassign to child = %+v", t2)
	}
	t2, err = teams.TeamUpdateTask(root.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-2", ExpectedRevision: 5, Action: "reassign", OwnerID: root.ID(), HasOwner: true,
	})
	if err != nil {
		t.Fatalf("reassign task-2 to root: %v", err)
	}
	if t2.Revision != 6 || t2.Status != "in_progress" || t2.Owner != "lead" || t2.OwnerID != root.ID() {
		t.Fatalf("task-2 after reassign to root = %+v", t2)
	}
	t2, err = teams.TeamUpdateTask(root.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-2", ExpectedRevision: 6, Action: "reassign",
	})
	if err != nil {
		t.Fatalf("reassign task-2 to unowned: %v", err)
	}
	if t2.Revision != 7 || t2.Status != "pending" || t2.Owner != "" || t2.OwnerID != "" || !t2.Ready {
		t.Fatalf("task-2 after unassign = %+v", t2)
	}
	t2, err = teams.TeamUpdateTask(root.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-2", ExpectedRevision: 7, Action: "reassign", OwnerID: child.ID(), HasOwner: true,
	})
	if err != nil {
		t.Fatalf("reassign task-2 back to child: %v", err)
	}
	if t2.Revision != 8 || t2.Owner != "builder" {
		t.Fatalf("task-2 after second reassign = %+v", t2)
	}
	// Reassigning a blocked task requires readiness.
	t4, err := teams.TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{Subject: "Blocked target", Description: "waits on task-2"})
	if err != nil {
		t.Fatalf("create task-4: %v", err)
	}
	if t4.ID != "task-4" {
		t.Fatalf("task-4 id = %q", t4.ID)
	}
	t4, err = teams.TeamUpdateTask(root.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-4", ExpectedRevision: 1, Action: "set_dependencies", BlockedBy: []string{"task-2"}, HasBlockedBy: true,
	})
	if err != nil {
		t.Fatalf("set task-4 dependency: %v", err)
	}
	if t4.Revision != 2 || len(t4.BlockedBy) != 1 || t4.Ready {
		t.Fatalf("task-4 after set_dependencies = %+v", t4)
	}
	_, err = teams.TeamUpdateTask(root.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-4", ExpectedRevision: 2, Action: "reassign", OwnerID: child.ID(), HasOwner: true,
	})
	te = teamTestErrCode(t, err, tools.TeamErrTaskBlocked)
	if te.Message != `team task "task-4" is blocked` {
		t.Fatalf("blocked reassign message = %q", te.Message)
	}
	// Reassigning a completed task is not allowed.
	_, err = teams.TeamUpdateTask(root.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-3", ExpectedRevision: 3, Action: "reassign", OwnerID: child.ID(), HasOwner: true,
	})
	te = teamTestErrCode(t, err, tools.TeamErrTaskInvalidTransition)
	if te.Message != "only a pending or in-progress task can be reassigned" {
		t.Fatalf("reassign completed message = %q", te.Message)
	}

	// Delete rules: dependents block deletion, deleted tasks remain as tombstones.
	t5, err := teams.TeamCreateTask(child.ID(), tools.TeamCreateTaskRequest{
		Subject: "Dependent", Description: "blocked by task-4", BlockedBy: []string{"task-4"},
	})
	if err != nil {
		t.Fatalf("create task-5: %v", err)
	}
	if t5.ID != "task-5" || t5.Ready {
		t.Fatalf("task-5 view = %+v", t5)
	}
	_, err = teams.TeamUpdateTask(root.ID(), teamTestUpdate("task-4", 2, "delete"))
	te = teamTestErrCode(t, err, tools.TeamErrTaskHasDependents)
	if te.Message != `team task "task-4" still blocks "task-5"` {
		t.Fatalf("has dependents message = %q", te.Message)
	}
	_, err = teams.TeamUpdateTask(child.ID(), teamTestUpdate("task-4", 2, "delete"))
	te = teamTestErrCode(t, err, tools.TeamErrTaskUnauthorized)
	if te.Message != "task mutation requires its owner or Team Lead" {
		t.Fatalf("unauthorized delete message = %q", te.Message)
	}
	t5, err = teams.TeamUpdateTask(root.ID(), teamTestUpdate("task-5", 1, "delete"))
	if err != nil {
		t.Fatalf("delete task-5: %v", err)
	}
	if t5.Revision != 2 || t5.Status != "deleted" || t5.Ready {
		t.Fatalf("task-5 after delete = %+v", t5)
	}
	t4, err = teams.TeamUpdateTask(root.ID(), teamTestUpdate("task-4", 2, "delete"))
	if err != nil {
		t.Fatalf("delete task-4: %v", err)
	}
	if t4.Revision != 3 || t4.Status != "deleted" {
		t.Fatalf("task-4 after delete = %+v", t4)
	}
	_, err = teams.TeamUpdateTask(root.ID(), teamTestUpdate("task-4", 2, "delete"))
	te = teamTestErrCode(t, err, tools.TeamErrTaskStaleRevision)
	if te.Message != `stale team task "task-4" revision 2; current revision is 3` {
		t.Fatalf("stale deleted message = %q", te.Message)
	}
	_, err = teams.TeamUpdateTask(root.ID(), tools.TeamUpdateTaskRequest{
		TaskID: "task-4", ExpectedRevision: 3, Action: "edit", Subject: "revive", HasSubject: true,
	})
	te = teamTestErrCode(t, err, tools.TeamErrTaskDeleted)
	if te.Message != `team task "task-4" is deleted` {
		t.Fatalf("deleted mutation message = %q", te.Message)
	}
	tomb, err := teams.TeamGetTask(root.ID(), "task-5")
	if err != nil {
		t.Fatalf("get deleted task-5: %v", err)
	}
	if tomb.Status != "deleted" || tomb.Revision != 2 || len(tomb.WriteScopes) != 0 {
		t.Fatalf("task-5 tombstone view = %+v", tomb)
	}

	// New tasks keep numbering past deleted ids.
	t6, err := teams.TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{Subject: "After delete", Description: "still numbered"})
	if err != nil {
		t.Fatalf("create task-6: %v", err)
	}
	if t6.ID != "task-6" || t6.Revision != 1 || !t6.Ready {
		t.Fatalf("task-6 view = %+v", t6)
	}

	// Reopen a completed task: owner is cleared and the task becomes ready again.
	t3, err = teams.TeamUpdateTask(root.ID(), teamTestUpdate("task-3", 3, "reopen"))
	if err != nil {
		t.Fatalf("reopen task-3: %v", err)
	}
	if t3.Revision != 4 || t3.Status != "pending" || t3.Owner != "" || t3.OwnerID != "" || !t3.Ready {
		t.Fatalf("task-3 after reopen = %+v", t3)
	}

	list, err := teams.TeamListTasks(child.ID())
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	var ids []string
	for _, task := range list {
		ids = append(ids, task.ID)
	}
	teamTestWantStrings(t, "listed ids", ids, []string{"task-1", "task-2", "task-3", "task-6"})

	proj, err = teams.TeamProjection(root.ID())
	if err != nil {
		t.Fatalf("final projection: %v", err)
	}
	if !proj.Enabled || proj.Failure != "" || len(proj.Tasks) != 4 {
		t.Fatalf("final projection = %+v", proj)
	}
	hostByID := map[string]TeamTaskView{}
	for _, task := range proj.Tasks {
		hostByID[task.ID] = task
	}
	if got := hostByID["task-1"]; got.OwnerID != child.ID() || got.OwnerName != "builder" || got.Status != "completed" || got.Revision != 5 {
		t.Fatalf("projection task-1 = %+v", got)
	}
	if got := hostByID["task-2"]; got.OwnerID != child.ID() || got.OwnerName != "builder" || got.Status != "in_progress" || got.Revision != 8 {
		t.Fatalf("projection task-2 = %+v", got)
	}
	if got := hostByID["task-3"]; got.Status != "pending" || !got.Ready || got.Revision != 4 || got.OwnerID != "" || got.OwnerName != "" {
		t.Fatalf("projection task-3 = %+v", got)
	}
	if got := hostByID["task-6"]; got.Status != "pending" || !got.Ready || got.BlockedBy == nil || got.WriteScopes == nil {
		t.Fatalf("projection task-6 = %+v", got)
	}
}

func TestTeamBoardValidationAndLimits(t *testing.T) {
	mgr := teamTestManager(t)
	root := teamTestRoot(t, mgr)
	teams := mgr.Teams()
	if err := teams.TeamSetEnabled(root.ID(), true); err != nil {
		t.Fatalf("enable: %v", err)
	}

	// Subject / description validation with UTF-16 lengths.
	for _, tc := range []struct {
		name    string
		subject string
		desc    string
		wantMsg string
	}{
		{"blank subject", "   ", "desc", "subject must be non-empty"},
		{"blank description", "subject", " \t ", "description must be non-empty"},
		{"long subject", strings.Repeat("a", 201), "desc", "subject exceeds 200 characters"},
		{"long emoji subject", strings.Repeat("\U0001F600", 101), "desc", "subject exceeds 200 characters"},
		{"long description", "subject", strings.Repeat("a", 16385), "description exceeds 16384 characters"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := teams.TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{Subject: tc.subject, Description: tc.desc})
			te := teamTestErrCode(t, err, tools.TeamErrInvalidArgument)
			if te.Message != tc.wantMsg {
				t.Fatalf("message = %q, want %q", te.Message, tc.wantMsg)
			}
		})
	}

	// Invalid write scopes.
	for _, scope := range []string{"", "/abs", "C:\\tmp", "c:/tmp", "a/../b", "a//b", ".", "a/./b", "./", "a\\..\\b"} {
		_, err := teams.TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{
			Subject: "scope check", Description: "scope check", WriteScopes: []string{scope},
		})
		te := teamTestErrCode(t, err, tools.TeamErrInvalidWriteScope)
		want := fmt.Sprintf("invalid workspace-relative write scope %q", scope)
		if te.Message != want {
			t.Fatalf("scope %q message = %q, want %q", scope, te.Message, want)
		}
	}

	// Duplicate and missing blockers.
	t1, err := teams.TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{Subject: "base", Description: "base"})
	if err != nil {
		t.Fatalf("create task-1: %v", err)
	}
	if t1.ID != "task-1" {
		t.Fatalf("task-1 id = %q", t1.ID)
	}
	_, err = teams.TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{
		Subject: "dup", Description: "dup", BlockedBy: []string{"task-1", "task-1"},
	})
	te := teamTestErrCode(t, err, tools.TeamErrInvalidArgument)
	if te.Message != `duplicate blocker "task-1"` {
		t.Fatalf("duplicate blocker message = %q", te.Message)
	}
	_, err = teams.TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{
		Subject: "missing", Description: "missing", BlockedBy: []string{"task-99"},
	})
	te = teamTestErrCode(t, err, tools.TeamErrTaskNotFound)
	if te.Message != `blocker task "task-99" not found` {
		t.Fatalf("missing create blocker message = %q", te.Message)
	}
	// A deleted blocker acts as missing.
	_, err = teams.TeamUpdateTask(root.ID(), teamTestUpdate("task-1", 1, "delete"))
	if err != nil {
		t.Fatalf("delete task-1: %v", err)
	}
	_, err = teams.TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{
		Subject: "deleted blocker", Description: "deleted blocker", BlockedBy: []string{"task-1"},
	})
	te = teamTestErrCode(t, err, tools.TeamErrTaskNotFound)
	if te.Message != `blocker task "task-1" not found` {
		t.Fatalf("deleted create blocker message = %q", te.Message)
	}

	// Service-level dependency cycle via set_dependencies.
	a, err := teams.TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{Subject: "A", Description: "A"})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	b, err := teams.TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{Subject: "B", Description: "B", BlockedBy: []string{a.ID}})
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	if a.ID != "task-2" || b.ID != "task-3" {
		t.Fatalf("ids = %q, %q", a.ID, b.ID)
	}
	_, err = teams.TeamUpdateTask(root.ID(), tools.TeamUpdateTaskRequest{
		TaskID: a.ID, ExpectedRevision: 1, Action: "set_dependencies", BlockedBy: []string{b.ID}, HasBlockedBy: true,
	})
	te = teamTestErrCode(t, err, tools.TeamErrTaskDependencyCycle)
	if te.Message != `task dependency cycle includes "task-2"` {
		t.Fatalf("cycle message = %q", te.Message)
	}
	_, err = teams.TeamUpdateTask(root.ID(), tools.TeamUpdateTaskRequest{
		TaskID: a.ID, ExpectedRevision: 1, Action: "set_dependencies", BlockedBy: []string{"task-3", "task-3"}, HasBlockedBy: true,
	})
	te = teamTestErrCode(t, err, tools.TeamErrInvalidArgument)
	if te.Message != `duplicate blocker "task-3"` {
		t.Fatalf("service duplicate blocker message = %q", te.Message)
	}

	// Task limit 256 counts non-deleted tasks.
	limitRoot := teamTestRoot(t, mgr)
	if err := teams.TeamSetEnabled(limitRoot.ID(), true); err != nil {
		t.Fatalf("enable limit root: %v", err)
	}
	for i := 1; i <= 256; i++ {
		payload := teamTestTaskEvent(limitRoot.ID(), fmt.Sprintf("task-%d", i), 1, "pending", nil, nil)
		if _, err := mgr.GetStore().AppendEvent(limitRoot.ID(), EventTeamTask, 0, payload); err != nil {
			t.Fatalf("append task-%d: %v", i, err)
		}
	}
	_, err = teams.TeamCreateTask(limitRoot.ID(), tools.TeamCreateTaskRequest{Subject: "257", Description: "over limit"})
	te = teamTestErrCode(t, err, tools.TeamErrTaskLimit)
	if te.Message != "Team task limit 256 reached" {
		t.Fatalf("limit message = %q", te.Message)
	}
	proj, err := teams.TeamProjection(limitRoot.ID())
	if err != nil || len(proj.Tasks) != 256 {
		t.Fatalf("limit projection tasks=%d err=%v", len(proj.Tasks), err)
	}

	// Maximum safe integer task id fills the id space.
	maxRoot := teamTestRoot(t, mgr)
	if err := teams.TeamSetEnabled(maxRoot.ID(), true); err != nil {
		t.Fatalf("enable max root: %v", err)
	}
	maxID := fmt.Sprintf("task-%d", teamMaxSafeInteger)
	if _, err := mgr.GetStore().AppendEvent(maxRoot.ID(), EventTeamTask, 0, teamTestTaskEvent(maxRoot.ID(), maxID, 1, "pending", nil, nil)); err != nil {
		t.Fatalf("append max task: %v", err)
	}
	_, err = teams.TeamCreateTask(maxRoot.ID(), tools.TeamCreateTaskRequest{Subject: "overflow", Description: "overflow"})
	te = teamTestErrCode(t, err, tools.TeamErrTaskLimit)
	if te.Message != "Team task id space exhausted" {
		t.Fatalf("exhausted message = %q", te.Message)
	}

	// Gaps in persisted ids advance the next id.
	gapRoot := teamTestRoot(t, mgr)
	if err := teams.TeamSetEnabled(gapRoot.ID(), true); err != nil {
		t.Fatalf("enable gap root: %v", err)
	}
	if _, err := mgr.GetStore().AppendEvent(gapRoot.ID(), EventTeamTask, 0, teamTestTaskEvent(gapRoot.ID(), "task-5", 1, "pending", nil, nil)); err != nil {
		t.Fatalf("append gap task: %v", err)
	}
	next, err := teams.TeamCreateTask(gapRoot.ID(), tools.TeamCreateTaskRequest{Subject: "next", Description: "next"})
	if err != nil || next.ID != "task-6" {
		t.Fatalf("next after gap = %+v, err=%v", next, err)
	}

	// Super sessions cannot enable Team mode.
	superRoot, err := mgr.CreateSessionRecord("super root", "super", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("create super session: %v", err)
	}
	err = teams.TeamSetEnabled(superRoot.ID(), true)
	te = teamTestErrCode(t, err, tools.TeamErrDisabled)
	if te.Message != "Team mode is not available for this session" {
		t.Fatalf("super message = %q", te.Message)
	}
}

func TestTeamBoardPersistencePruneAndReopen(t *testing.T) {
	dbPath := t.TempDir() + "/agent.db"
	mgr, err := NewSessionManager(nil, dbPath)
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	root := teamTestRoot(t, mgr)
	child := teamTestChild(t, mgr, root.ID(), "builder")
	teams := mgr.Teams()
	if err := teams.TeamSetEnabled(root.ID(), true); err != nil {
		t.Fatalf("enable: %v", err)
	}
	t1, err := teams.TeamCreateTask(child.ID(), tools.TeamCreateTaskRequest{
		Subject: "Persisted task", Description: "durable", WriteScopes: []string{"internal/team"},
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := teams.TeamUpdateTask(child.ID(), teamTestUpdate(t1.ID, 1, "claim")); err != nil {
		t.Fatalf("claim: %v", err)
	}

	// Unrelated events are pruned; Team records survive.
	if _, err := mgr.GetStore().AppendEvent(root.ID(), EventTaskStart, 0, map[string]any{"goal": "x"}); err != nil {
		t.Fatalf("append normal event: %v", err)
	}
	pruned, err := mgr.GetStore().PruneEvents(time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("PruneEvents: %v", err)
	}
	if pruned < 1 {
		t.Fatalf("expected normal events to be pruned, got %d", pruned)
	}
	regular, err := mgr.GetStore().ListEvents(root.ID(), 0, 500)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	for _, ev := range regular {
		if ev.Type == EventTaskStart {
			t.Fatalf("normal event survived prune: %+v", ev)
		}
	}
	teamEvents, err := mgr.GetStore().ListTeamEvents(root.ID())
	if err != nil {
		t.Fatalf("ListTeamEvents: %v", err)
	}
	if len(teamEvents) != 3 {
		t.Fatalf("expected mode + 2 task revisions to survive prune, got %d", len(teamEvents))
	}
	for _, ev := range teamEvents {
		if ev.Type != EventTeamMode && ev.Type != EventTeamTask {
			t.Fatalf("unexpected event type %q", ev.Type)
		}
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("close first manager: %v", err)
	}
	mgr2, err := NewSessionManager(nil, dbPath)
	if err != nil {
		t.Fatalf("reopen manager: %v", err)
	}
	t.Cleanup(func() { _ = mgr2.Close() })

	proj, err := mgr2.Teams().TeamProjection(root.ID())
	if err != nil {
		t.Fatalf("projection after reopen: %v", err)
	}
	if !proj.Enabled || proj.Failure != "" || len(proj.Tasks) != 1 {
		t.Fatalf("projection after reopen = %+v", proj)
	}
	if got := proj.Tasks[0]; got.ID != "task-1" || got.Revision != 2 || got.Status != "in_progress" ||
		got.OwnerID != child.ID() || got.OwnerName != "builder" || len(got.WriteScopes) != 1 || got.WriteScopes[0] != "internal/team" {
		t.Fatalf("persisted task view = %+v", got)
	}
	childView, err := mgr2.Teams().TeamGetTask(child.ID(), "task-1")
	if err != nil {
		t.Fatalf("get after reopen: %v", err)
	}
	if childView.Owner != "builder" || childView.Status != "in_progress" {
		t.Fatalf("get after reopen = %+v", childView)
	}
	_, err = mgr2.Teams().TeamCreateTask(child.ID(), tools.TeamCreateTaskRequest{
		Subject: "Second", Description: "after reopen", BlockedBy: []string{"task-1"},
	})
	if err != nil {
		t.Fatalf("create after reopen: %v", err)
	}
	if _, err := mgr2.Teams().TeamCreateTask(child.ID(), tools.TeamCreateTaskRequest{Subject: "Third", Description: "after reopen"}); err != nil {
		t.Fatalf("create third after reopen: %v", err)
	}
}

func TestTeamProjectionCorruption(t *testing.T) {
	mgr := teamTestManager(t)
	appendEvent := func(t *testing.T, rootID, typ string, payload any) {
		t.Helper()
		if _, err := mgr.GetStore().AppendEvent(rootID, typ, 0, payload); err != nil {
			t.Fatalf("append %s: %v", typ, err)
		}
	}
	runRoot := func(t *testing.T, tip string) (string, *Session) {
		t.Helper()
		root := teamTestRoot(t, mgr)
		return root.ID(), root
	}

	t.Run("invalid mode keeps previous enabled and records failure", func(t *testing.T) {
		_, root := runRoot(t, "invalid mode")
		appendEvent(t, root.ID(), EventTeamMode, map[string]any{"enabled": true})
		appendEvent(t, root.ID(), EventTeamMode, map[string]any{"enabled": "yes"})
		appendEvent(t, root.ID(), EventTeamMode, map[string]any{"enabled": false, "extra": 1})
		proj, err := mgr.Teams().TeamProjection(root.ID())
		if err != nil {
			t.Fatalf("projection: %v", err)
		}
		if !proj.Enabled || proj.Failure != "persisted Agent Teams team/mode payload is invalid" {
			t.Fatalf("projection = %+v", proj)
		}
		_, err = mgr.Teams().TeamListTasks(root.ID())
		te := teamTestErrCode(t, err, tools.TeamErrStateCorrupt)
		if te.Message != "persisted Agent Teams team/mode payload is invalid" {
			t.Fatalf("corrupt board message = %q", te.Message)
		}
		// A valid later mode selection still applies while the failure stays sticky.
		if err := mgr.Teams().TeamSetEnabled(root.ID(), false); err != nil {
			t.Fatalf("set enabled after failure: %v", err)
		}
		proj, err = mgr.Teams().TeamProjection(root.ID())
		if err != nil {
			t.Fatalf("projection after valid mode: %v", err)
		}
		if proj.Enabled || proj.Failure != "persisted Agent Teams team/mode payload is invalid" {
			t.Fatalf("projection after valid mode = %+v", proj)
		}
	})

	t.Run("invalid task payload variants", func(t *testing.T) {
		cases := []struct {
			name    string
			payload func(rootID string) any
			want    string
		}{
			{"missing selector", func(string) any { return map[string]any{"version": 2} }, "persisted Agent Teams team/task payload is invalid"},
			{"non numeric version", func(string) any {
				return map[string]any{"version": "2", "teamId": "x", "task": map[string]any{}}
			}, "persisted Agent Teams team/task payload is invalid"},
			{"unsupported version", func(rootID string) any {
				p := teamTestTaskEvent(rootID, "task-1", 1, "pending", nil, nil)
				p["version"] = 3
				return p
			}, "unsupported Agent Teams event version 3"},
			{"extra task key", func(rootID string) any {
				p := teamTestTaskEvent(rootID, "task-1", 1, "pending", nil, map[string]any{"extra": true})
				return p
			}, "persisted Agent Teams team/task payload is invalid"},
			{"extra payload key", func(rootID string) any {
				p := teamTestTaskEvent(rootID, "task-1", 1, "pending", nil, nil)
				p["extra"] = 1
				return p
			}, "persisted Agent Teams team/task payload is invalid"},
			{"ownerName without ownerId", func(rootID string) any {
				return teamTestTaskEvent(rootID, "task-1", 1, "pending", nil, map[string]any{"ownerName": "lead"})
			}, "persisted Agent Teams team/task payload is invalid"},
			{"empty ownerId", func(rootID string) any {
				return teamTestTaskEvent(rootID, "task-1", 1, "pending", nil, map[string]any{"ownerId": ""})
			}, "persisted Agent Teams team/task payload is invalid"},
			{"unsafe task id", func(rootID string) any {
				return teamTestTaskEvent(rootID, "task-9007199254740992", 1, "pending", nil, nil)
			}, "persisted Agent Teams team/task payload is invalid"},
			{"unknown status", func(rootID string) any {
				return teamTestTaskEvent(rootID, "task-1", 1, "blocked", nil, nil)
			}, "persisted Agent Teams team/task payload is invalid"},
			{"zero revision", func(rootID string) any {
				return teamTestTaskEvent(rootID, "task-1", 0, "pending", nil, nil)
			}, "persisted Agent Teams team/task payload is invalid"},
			{"starts past revision 1", func(rootID string) any {
				return teamTestTaskEvent(rootID, "task-1", 2, "pending", nil, nil)
			}, `team task "task-1" must begin at revision 1`},
			{"self blocking graph", func(rootID string) any {
				return teamTestTaskEvent(rootID, "task-1", 1, "pending", []string{"task-1"}, nil)
			}, `team task "task-1" cannot block itself`},
			{"missing blocker graph", func(rootID string) any {
				return teamTestTaskEvent(rootID, "task-1", 1, "pending", []string{"task-2"}, nil)
			}, `blocker task "task-2" for "task-1" is missing or deleted`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root := teamTestRoot(t, mgr)
				appendEvent(t, root.ID(), EventTeamTask, tc.payload(root.ID()))
				proj, err := mgr.Teams().TeamProjection(root.ID())
				if err != nil {
					t.Fatalf("projection: %v", err)
				}
				if proj.Failure != tc.want {
					t.Fatalf("failure = %q, want %q", proj.Failure, tc.want)
				}
				if len(proj.Tasks) != 0 {
					t.Fatalf("tasks should be empty, got %+v", proj.Tasks)
				}
			})
		}
	})

	t.Run("foreign teamId is ignored without failure", func(t *testing.T) {
		root := teamTestRoot(t, mgr)
		payload := teamTestTaskEvent("someone-else", "task-1", 1, "pending", nil, nil)
		payload["version"] = 3
		appendEvent(t, root.ID(), EventTeamTask, payload)
		proj, err := mgr.Teams().TeamProjection(root.ID())
		if err != nil {
			t.Fatalf("projection: %v", err)
		}
		if proj.Failure != "" || proj.Enabled || len(proj.Tasks) != 0 {
			t.Fatalf("foreign event projection = %+v", proj)
		}
		// The ignored event allocated no task number.
		if err := mgr.Teams().TeamSetEnabled(root.ID(), true); err != nil {
			t.Fatalf("enable: %v", err)
		}
		first, err := mgr.Teams().TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{Subject: "fresh", Description: "fresh"})
		if err != nil || first.ID != "task-1" {
			t.Fatalf("first task after ignored foreign event = %+v, err=%v", first, err)
		}
	})

	t.Run("revision continuity and failure ignores later task events", func(t *testing.T) {
		root := teamTestRoot(t, mgr)
		appendEvent(t, root.ID(), EventTeamTask, teamTestTaskEvent(root.ID(), "task-1", 1, "pending", nil, nil))
		appendEvent(t, root.ID(), EventTeamTask, teamTestTaskEvent(root.ID(), "task-1", 2, "completed", nil, nil))
		appendEvent(t, root.ID(), EventTeamTask, teamTestTaskEvent(root.ID(), "task-1", 4, "pending", nil, nil))
		appendEvent(t, root.ID(), EventTeamTask, teamTestTaskEvent(root.ID(), "task-2", 1, "pending", nil, nil))
		proj, err := mgr.Teams().TeamProjection(root.ID())
		if err != nil {
			t.Fatalf("projection: %v", err)
		}
		if proj.Failure != `team task "task-1" revision is not contiguous` {
			t.Fatalf("failure = %q", proj.Failure)
		}
		if !proj.Enabled {
			t.Fatalf("historical task event should enable Team mode when no explicit selection exists")
		}
		if len(proj.Tasks) != 1 || proj.Tasks[0].ID != "task-1" || proj.Tasks[0].Status != "completed" || proj.Tasks[0].Revision != 2 {
			t.Fatalf("tasks after failure = %+v", proj.Tasks)
		}
	})

	t.Run("mode after failure is still applied", func(t *testing.T) {
		root := teamTestRoot(t, mgr)
		appendEvent(t, root.ID(), EventTeamTask, teamTestTaskEvent(root.ID(), "task-1", 2, "pending", nil, nil))
		appendEvent(t, root.ID(), EventTeamMode, map[string]any{"enabled": true})
		appendEvent(t, root.ID(), EventTeamMode, map[string]any{"enabled": false})
		proj, err := mgr.Teams().TeamProjection(root.ID())
		if err != nil {
			t.Fatalf("projection: %v", err)
		}
		if proj.Enabled || proj.Failure != `team task "task-1" must begin at revision 1` || len(proj.Tasks) != 0 {
			t.Fatalf("projection = %+v", proj)
		}
	})

	t.Run("cycle graph failure", func(t *testing.T) {
		root := teamTestRoot(t, mgr)
		appendEvent(t, root.ID(), EventTeamTask, teamTestTaskEvent(root.ID(), "task-1", 1, "pending", nil, nil))
		appendEvent(t, root.ID(), EventTeamTask, teamTestTaskEvent(root.ID(), "task-2", 1, "pending", []string{"task-1"}, nil))
		appendEvent(t, root.ID(), EventTeamTask, teamTestTaskEvent(root.ID(), "task-1", 2, "pending", []string{"task-2"}, nil))
		proj, err := mgr.Teams().TeamProjection(root.ID())
		if err != nil {
			t.Fatalf("projection: %v", err)
		}
		if proj.Failure != `task dependency cycle includes "task-1"` {
			t.Fatalf("failure = %q", proj.Failure)
		}
		if len(proj.Tasks) != 2 || proj.Tasks[0].Revision != 1 {
			t.Fatalf("last valid tasks should remain after cycle failure: %+v", proj.Tasks)
		}
	})

	t.Run("corrupt board blocks all mutations", func(t *testing.T) {
		root := teamTestRoot(t, mgr)
		if err := mgr.Teams().TeamSetEnabled(root.ID(), true); err != nil {
			t.Fatalf("enable: %v", err)
		}
		created, err := mgr.Teams().TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{Subject: "ok", Description: "ok"})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		appendEvent(t, root.ID(), EventTeamTask, map[string]any{"version": 2, "teamId": root.ID(), "task": map[string]any{"id": "task-2", "revision": 1}})
		_, err = mgr.Teams().TeamCreateTask(root.ID(), tools.TeamCreateTaskRequest{Subject: "no", Description: "no"})
		teamTestErrCode(t, err, tools.TeamErrStateCorrupt)
		_, err = mgr.Teams().TeamListTasks(root.ID())
		teamTestErrCode(t, err, tools.TeamErrStateCorrupt)
		_, err = mgr.Teams().TeamGetTask(root.ID(), created.ID)
		teamTestErrCode(t, err, tools.TeamErrStateCorrupt)
		_, err = mgr.Teams().TeamUpdateTask(root.ID(), teamTestUpdate(created.ID, 1, "claim"))
		teamTestErrCode(t, err, tools.TeamErrStateCorrupt)
		proj, err := mgr.Teams().TeamProjection(root.ID())
		if err != nil {
			t.Fatalf("projection: %v", err)
		}
		if proj.Failure != "persisted Agent Teams team/task payload is invalid" || len(proj.Tasks) != 1 {
			t.Fatalf("projection = %+v", proj)
		}
	})
}

func TestTeamPromptAndToolChain(t *testing.T) {
	mgr := teamTestManager(t)
	root := teamTestRoot(t, mgr)
	child := teamTestChild(t, mgr, root.ID(), "builder")
	superRoot, err := mgr.CreateSessionRecord("super root", "super", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("create super session: %v", err)
	}

	countTeamDefs := func(defs []provider.ToolSchema) int {
		n := 0
		for _, def := range defs {
			if strings.HasPrefix(def.Function.Name, "team_task_") {
				n++
			}
		}
		return n
	}
	policyPart := func(parts []PromptPart) *PromptPart {
		for i := range parts {
			if parts[i].Label == "团队协作" {
				return &parts[i]
			}
		}
		return nil
	}

	checkPlan := func(t *testing.T, s *Session, wantTeam bool) {
		t.Helper()
		parts, defs, err := s.ContextPlan()
		if err != nil {
			t.Fatalf("ContextPlan: %v", err)
		}
		part := policyPart(parts)
		if wantTeam {
			if part == nil || !part.Injected || part.Text != "\n"+teamPolicy+"\n" {
				t.Fatalf("team policy part = %+v", part)
			}
			if got := countTeamDefs(defs); got != 4 {
				t.Fatalf("team tool schema count = %d, want 4", got)
			}
			for _, name := range tools.TeamToolNames() {
				found := false
				for _, def := range defs {
					if def.Function.Name == name {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("missing team tool schema %s", name)
				}
			}
		} else {
			if part != nil {
				t.Fatalf("unexpected team policy part: %+v", part)
			}
			if got := countTeamDefs(defs); got != 0 {
				t.Fatalf("team tool schema count = %d, want 0", got)
			}
		}
	}

	// Default (disabled) state for root and child.
	checkPlan(t, root, false)
	checkPlan(t, child, false)
	_, rootDefs, err := root.ContextPlan()
	if err != nil {
		t.Fatalf("root ContextPlan: %v", err)
	}
	foundSubagent := false
	for _, def := range rootDefs {
		if def.Function.Name == "subagent" {
			foundSubagent = true
		}
	}
	if !foundSubagent {
		t.Fatalf("root primary should still expose subagent tools when Team is disabled")
	}

	if err := mgr.Teams().TeamSetEnabled(root.ID(), true); err != nil {
		t.Fatalf("enable: %v", err)
	}
	checkPlan(t, root, true)
	checkPlan(t, child, true)
	checkPlan(t, superRoot, false)

	// Disabling removes Team tools and policy again for the next agent step.
	if err := mgr.Teams().TeamSetEnabled(root.ID(), false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	checkPlan(t, root, false)
	checkPlan(t, child, false)
	if err := mgr.Teams().TeamSetEnabled(root.ID(), true); err != nil {
		t.Fatalf("re-enable: %v", err)
	}

	// End-to-end through the real registered tools on root and child prompt builders.
	_, rootPB, _, err := root.preparePromptTools()
	if err != nil {
		t.Fatalf("root preparePromptTools: %v", err)
	}
	createTool := rootPB.Tools.Get("team_task_create")
	if createTool == nil {
		t.Fatalf("root prompt builder missing team_task_create")
	}
	res, err := createTool.Execute(context.Background(), map[string]interface{}{
		"subject":      "Wire team board",
		"description":  "End to end tool chain",
		"write_scopes": []interface{}{"./internal/"},
	})
	if err != nil || res == nil || strings.HasPrefix(res.Text, "Error:") {
		t.Fatalf("create tool result = %+v, err=%v", res, err)
	}
	var created tools.TeamTaskToolView
	if err := json.Unmarshal([]byte(res.Text), &created); err != nil {
		t.Fatalf("decode create result %q: %v", res.Text, err)
	}
	if created.ID != "task-1" || created.Revision != 1 || created.Status != "pending" || !created.Ready ||
		len(created.WriteScopes) != 1 || created.WriteScopes[0] != "internal" {
		t.Fatalf("created = %+v", created)
	}

	_, childPB, _, err := child.preparePromptTools()
	if err != nil {
		t.Fatalf("child preparePromptTools: %v", err)
	}
	updateTool := childPB.Tools.Get("team_task_update")
	if updateTool == nil {
		t.Fatalf("child prompt builder missing team_task_update")
	}
	res, err = updateTool.Execute(context.Background(), map[string]interface{}{
		"task_id": "task-1", "expected_revision": float64(1), "action": "claim",
	})
	if err != nil || res == nil || strings.HasPrefix(res.Text, "Error:") {
		t.Fatalf("claim tool result = %+v, err=%v", res, err)
	}
	var claimed tools.TeamTaskToolView
	if err := json.Unmarshal([]byte(res.Text), &claimed); err != nil {
		t.Fatalf("decode claim result %q: %v", res.Text, err)
	}
	if claimed.Revision != 2 || claimed.Status != "in_progress" || claimed.Owner != "builder" {
		t.Fatalf("claimed = %+v", claimed)
	}

	listTool := rootPB.Tools.Get("team_task_list")
	if listTool == nil {
		t.Fatalf("root prompt builder missing team_task_list")
	}
	res, err = listTool.Execute(context.Background(), map[string]interface{}{"owner": "builder"})
	if err != nil || res == nil || strings.HasPrefix(res.Text, "Error:") {
		t.Fatalf("list tool result = %+v, err=%v", res, err)
	}
	var listed struct {
		Tasks []tools.TeamTaskToolView `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(res.Text), &listed); err != nil {
		t.Fatalf("decode list result %q: %v", res.Text, err)
	}
	if len(listed.Tasks) != 1 || listed.Tasks[0].ID != "task-1" {
		t.Fatalf("listed = %+v", listed)
	}

	res, err = updateTool.Execute(context.Background(), map[string]interface{}{
		"task_id": "task-1", "expected_revision": float64(2), "action": "complete",
	})
	if err != nil || res == nil || strings.HasPrefix(res.Text, "Error:") {
		t.Fatalf("complete tool result = %+v, err=%v", res, err)
	}
	var completed tools.TeamTaskToolView
	if err := json.Unmarshal([]byte(res.Text), &completed); err != nil {
		t.Fatalf("decode complete result %q: %v", res.Text, err)
	}
	if completed.Revision != 3 || completed.Status != "completed" || completed.Owner != "builder" {
		t.Fatalf("completed = %+v", completed)
	}

	// Once disabled, the old builder snapshot still holds the tool, but the board rejects it.
	if err := mgr.Teams().TeamSetEnabled(root.ID(), false); err != nil {
		t.Fatalf("disable after chain: %v", err)
	}
	res, err = createTool.Execute(context.Background(), map[string]interface{}{"subject": "late", "description": "late"})
	if err != nil || res == nil || res.Text != "Error: TEAM_DISABLED: enable Agent Teams for this Session before using the task board" {
		t.Fatalf("disabled tool result = %+v, err=%v", res, err)
	}
}
