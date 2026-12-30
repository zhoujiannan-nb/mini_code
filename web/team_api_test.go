package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/user/mini_code/channels"
	"github.com/user/mini_code/session"
	"github.com/user/mini_code/tools"
)

func teamTestDecodeBody(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode response %q: %v", string(raw), err)
	}
	return out
}

// Sending the first message of a new session with team=true must create the
// session with Team mode already persisted, so the web UI's new-session toggle
// works without a separate Team POST.
func TestSendMessageTeamFlagCreatesTeamSession(t *testing.T) {
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	events := be.Hub().Subscribe("team-flag-test")
	defer be.Hub().Unsubscribe("team-flag-test")

	r, err := http.Post(api.URL+"/api/messages", "application/json",
		strings.NewReader(`{"content":"hello team","team":true}`))
	if err != nil {
		t.Fatalf("POST /api/messages: %v", err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /api/messages status = %d, want 202", r.StatusCode)
	}

	var sessionID string
	deadline := time.After(5 * time.Second)
	for sessionID == "" {
		select {
		case ev := <-events:
			if ev.Kind == channels.KindStatus && ev.Status == channels.StatusSessionCreated {
				sessionID = ev.SessionID
			}
		case <-deadline:
			t.Fatal("timed out waiting for session_created")
		}
	}

	var proj session.TeamProjectionView
	if err := getJSON(api.URL+"/api/sessions/"+sessionID+"/team", &proj); err != nil {
		t.Fatalf("GET team: %v", err)
	}
	if !proj.Enabled {
		t.Fatalf("new session team projection = %+v, want enabled", proj)
	}
	if !be.Mgr().Teams().TeamEnabled(sessionID) {
		t.Fatal("Team mode was not persisted for the new session")
	}
}

func TestChildrenAPIExposesAgentIdentity(t *testing.T) {
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	root, err := be.mgr.CreateSessionRecord("children-api", "build", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord: %v", err)
	}
	parentID := root.ID()
	child, err := be.mgr.CreateSessionRecord("修复 auth 模块", "work", t.TempDir(), &parentID)
	if err != nil {
		t.Fatalf("CreateSessionRecord child: %v", err)
	}
	child.Record().Metadata["agent_name"] = "auth-dev"
	child.Record().Metadata["agent_description"] = "修复 auth 模块"
	if err := be.mgr.GetStore().Update(child.Record()); err != nil {
		t.Fatalf("update child metadata: %v", err)
	}

	var children []SessionSummary
	if err := getJSON(api.URL+"/api/sessions/"+root.ID()+"/children", &children); err != nil {
		t.Fatalf("GET children: %v", err)
	}
	if len(children) != 1 {
		t.Fatalf("children = %+v, want 1", children)
	}
	got := children[0]
	if got.AgentName != "auth-dev" || got.AgentDesc != "修复 auth 模块" || got.Title != "修复 auth 模块" {
		t.Fatalf("child summary missing agent fields: %+v", got)
	}

	var detail struct {
		Session SessionSummary `json:"session"`
	}
	if err := getJSON(api.URL+"/api/sessions/"+child.ID(), &detail); err != nil {
		t.Fatalf("GET child session: %v", err)
	}
	if detail.Session.AgentName != "auth-dev" || detail.Session.AgentDesc != "修复 auth 模块" {
		t.Fatalf("child detail missing agent fields: %+v", detail.Session)
	}
}

func TestTeamAPI(t *testing.T) {
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	root, err := be.mgr.CreateSessionRecord("team-api", "build", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord: %v", err)
	}
	parentID := root.ID()
	child, err := be.mgr.CreateSessionRecord("team-api-child", "work", t.TempDir(), &parentID)
	if err != nil {
		t.Fatalf("CreateSessionRecord child: %v", err)
	}
	child.Record().Metadata["agent_name"] = "builder"
	if err := be.mgr.GetStore().Update(child.Record()); err != nil {
		t.Fatalf("update child metadata: %v", err)
	}
	// Initial projection is disabled with an empty task list.
	var proj session.TeamProjectionView
	if err := getJSON(api.URL+"/api/sessions/"+root.ID()+"/team", &proj); err != nil {
		t.Fatalf("GET team: %v", err)
	}
	if proj.Enabled || proj.Failure != "" || proj.Tasks == nil || len(proj.Tasks) != 0 {
		t.Fatalf("initial team projection = %+v", proj)
	}

	// Enable Team mode on the root Session.
	var enabled session.TeamProjectionView
	if err := postJSON(api.URL+"/api/sessions/"+root.ID()+"/team", map[string]any{"enabled": true}, &enabled); err != nil {
		t.Fatalf("POST enable: %v", err)
	}
	if !enabled.Enabled || len(enabled.Tasks) != 0 {
		t.Fatalf("enabled projection = %+v", enabled)
	}
	// Repeating the same selection is idempotent.
	if err := postJSON(api.URL+"/api/sessions/"+root.ID()+"/team", map[string]any{"enabled": true}, &enabled); err != nil {
		t.Fatalf("POST enable again: %v", err)
	}
	if !enabled.Enabled {
		t.Fatalf("idempotent enable projection = %+v", enabled)
	}

	// Create and claim a task through the Team service.
	created, err := be.mgr.Teams().TeamCreateTask(child.ID(), tools.TeamCreateTaskRequest{
		Subject:     "API task",
		Description: "visible through the host API",
		WriteScopes: []string{"./internal/api/"},
	})
	if err != nil {
		t.Fatalf("TeamCreateTask: %v", err)
	}
	claimed, err := be.mgr.Teams().TeamUpdateTask(child.ID(), tools.TeamUpdateTaskRequest{
		TaskID: created.ID, ExpectedRevision: 1, Action: "claim",
	})
	if err != nil {
		t.Fatalf("TeamUpdateTask claim: %v", err)
	}
	if claimed.Status != "in_progress" || claimed.Owner != "builder" || claimed.Revision != 2 {
		t.Fatalf("claimed view = %+v", claimed)
	}

	if err := getJSON(api.URL+"/api/sessions/"+root.ID()+"/team", &proj); err != nil {
		t.Fatalf("GET team after claim: %v", err)
	}
	if !proj.Enabled || proj.Failure != "" || len(proj.Tasks) != 1 {
		t.Fatalf("projection after claim = %+v", proj)
	}
	task := proj.Tasks[0]
	if task.ID != "task-1" || task.Revision != 2 || task.Status != "in_progress" || task.Subject != "API task" ||
		task.OwnerID != child.ID() || task.OwnerName != "builder" || task.Ready || len(task.BlockedBy) != 0 ||
		len(task.WriteScopes) != 1 || task.WriteScopes[0] != "internal/api" || len(task.WriteScopeWarnings) != 0 {
		t.Fatalf("projection task = %+v", task)
	}
	// Descendant sessions project the same root board.
	var childProj session.TeamProjectionView
	if err := getJSON(api.URL+"/api/sessions/"+child.ID()+"/team", &childProj); err != nil {
		t.Fatalf("GET child team: %v", err)
	}
	if !childProj.Enabled || len(childProj.Tasks) != 1 || childProj.Tasks[0].ID != "task-1" {
		t.Fatalf("child projection = %+v", childProj)
	}

	// Disabling keeps the tasks while removing the mode.
	if err := postJSON(api.URL+"/api/sessions/"+root.ID()+"/team", map[string]any{"enabled": false}, &enabled); err != nil {
		t.Fatalf("POST disable: %v", err)
	}
	if enabled.Enabled || len(enabled.Tasks) != 1 || enabled.Tasks[0].Status != "in_progress" {
		t.Fatalf("disabled projection = %+v", enabled)
	}
	if err := getJSON(api.URL+"/api/sessions/"+root.ID()+"/team", &proj); err != nil {
		t.Fatalf("GET team after disable: %v", err)
	}
	if proj.Enabled || len(proj.Tasks) != 1 {
		t.Fatalf("projection after disable = %+v", proj)
	}

	// Non-root sessions cannot change Team mode.
	resp, err := http.Post(api.URL+"/api/sessions/"+child.ID()+"/team", "application/json", strings.NewReader(`{"enabled":true}`))
	if err != nil {
		t.Fatalf("POST child team: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST child team status = %d", resp.StatusCode)
	}
	body := teamTestDecodeBody(t, resp)
	if msg, _ := body["error"].(string); msg != "change Team mode from the root Session" {
		t.Fatalf("POST child team error = %+v", body)
	}

	// Missing / malformed enabled field.
	for _, raw := range []string{`{}`, `{"enabled":"yes"}`, `not-json`} {
		resp, err := http.Post(api.URL+"/api/sessions/"+root.ID()+"/team", "application/json", strings.NewReader(raw))
		if err != nil {
			t.Fatalf("POST malformed %q: %v", raw, err)
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST malformed %q status = %d", raw, resp.StatusCode)
		}
		body := teamTestDecodeBody(t, resp)
		if msg, _ := body["error"].(string); msg != "invalid request body: enabled boolean is required" {
			t.Fatalf("POST malformed %q error = %+v", raw, body)
		}
	}

	// Unknown session ids return 404 for both methods.
	resp, err = http.Get(api.URL + "/api/sessions/nope/team")
	if err != nil {
		t.Fatalf("GET unknown team: %v", err)
	}
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET unknown team status = %d", resp.StatusCode)
	}
	teamTestDecodeBody(t, resp)

	resp, err = http.Post(api.URL+"/api/sessions/nope/team", "application/json", strings.NewReader(`{"enabled":true}`))
	if err != nil {
		t.Fatalf("POST unknown team: %v", err)
	}
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST unknown team status = %d", resp.StatusCode)
	}
	teamTestDecodeBody(t, resp)

	// Super sessions cannot enable Team mode.
	superSess, err := be.mgr.CreateSessionRecord("super-team", "super", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord super: %v", err)
	}
	resp, err = http.Post(api.URL+"/api/sessions/"+superSess.ID()+"/team", "application/json", strings.NewReader(`{"enabled":true}`))
	if err != nil {
		t.Fatalf("POST super team: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST super team status = %d", resp.StatusCode)
	}
	body = teamTestDecodeBody(t, resp)
	if msg, _ := body["error"].(string); msg != "Team mode is not available for this session" {
		t.Fatalf("POST super team error = %+v", body)
	}

	// Projection failures are surfaced in the host view while the endpoint stays 200.
	broken, err := be.mgr.CreateSessionRecord("team-api-broken", "build", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord broken: %v", err)
	}
	if _, err := be.mgr.GetStore().AppendEvent(broken.ID(), session.EventTeamMode, 0, map[string]any{"enabled": true}); err != nil {
		t.Fatalf("append valid mode: %v", err)
	}
	if _, err := be.mgr.GetStore().AppendEvent(broken.ID(), session.EventTeamMode, 0, map[string]any{"enabled": 1}); err != nil {
		t.Fatalf("append invalid mode: %v", err)
	}
	var brokenProj session.TeamProjectionView
	if err := getJSON(api.URL+"/api/sessions/"+broken.ID()+"/team", &brokenProj); err != nil {
		t.Fatalf("GET broken team: %v", err)
	}
	if !brokenProj.Enabled || brokenProj.Failure != "persisted Agent Teams team/mode payload is invalid" || len(brokenProj.Tasks) != 0 {
		t.Fatalf("broken projection = %+v", brokenProj)
	}
}
