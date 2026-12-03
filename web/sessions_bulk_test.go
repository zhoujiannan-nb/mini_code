package web

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/user/mini_code/session"
)

type bulkReply struct {
	Action    string        `json:"action"`
	OK        []string      `json:"ok"`
	Failed    []bulkFailure `json:"failed"`
	OKCount   int           `json:"ok_count"`
	FailCount int           `json:"fail_count"`
}

func mkSession(t *testing.T, be *fakeBackend, title string) string {
	t.Helper()
	s, err := be.mgr.CreateSessionRecord(title, "build", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord(%s): %v", title, err)
	}
	return s.ID()
}

func TestDeleteOnlyArchivedSessions(t *testing.T) {
	be, srv := newTestWorkerBackend(t)
	id := mkSession(t, be, "未归档的会话")

	code, body := doJSON(t, "DELETE", srv.URL+"/api/sessions/"+id, "")
	if code != http.StatusBadRequest {
		t.Fatalf("delete of a non-archived session: status %d (%s), want 400", code, body)
	}
	if rec, err := be.mgr.GetStore().Get(id); err != nil || rec == nil {
		t.Fatalf("the session must survive the refused delete: %+v %v", rec, err)
	}

	code, body = doJSON(t, "POST", srv.URL+"/api/sessions/"+id+"/archive", `{"archived":true}`)
	mustOK(t, "archive before delete", code, body)
	code, body = doJSON(t, "DELETE", srv.URL+"/api/sessions/"+id, "")
	mustOK(t, "delete archived", code, body)
	if rec, err := be.mgr.GetStore().Get(id); err != nil || rec != nil {
		t.Fatalf("the archived session was not deleted: %+v %v", rec, err)
	}
}

func TestBulkArchiveAndDelete(t *testing.T) {
	be, srv := newTestWorkerBackend(t)
	a := mkSession(t, be, "甲")
	b := mkSession(t, be, "乙")
	c := mkSession(t, be, "丙")

	var r bulkReply
	code, body := doJSON(t, "POST", srv.URL+"/api/sessions/bulk",
		`{"action":"archive","session_ids":["`+a+`","`+b+`"]}`)
	mustOK(t, "bulk archive", code, body)
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("decode bulk archive: %v (%s)", err, body)
	}
	if r.OKCount != 2 || r.FailCount != 0 {
		t.Fatalf("bulk archive counts wrong: %+v", r)
	}
	var archived []SessionSummary
	workerReq(t, "GET", srv.URL+"/api/sessions?archived=1", "", &archived)
	if len(archived) != 2 {
		t.Fatalf("archived bucket should hold 2 sessions: %+v", archived)
	}
	var visible []SessionSummary
	workerReq(t, "GET", srv.URL+"/api/sessions", "", &visible)
	if len(visible) != 1 || visible[0].SessionID != c {
		t.Fatalf("only 丙 should stay visible: %+v", visible)
	}

	code, body = doJSON(t, "POST", srv.URL+"/api/sessions/bulk",
		`{"action":"delete","session_ids":["`+a+`","`+c+`"]}`)
	mustOK(t, "bulk delete mixed", code, body)
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("decode bulk delete: %v (%s)", err, body)
	}
	if r.OKCount != 1 || r.FailCount != 1 {
		t.Fatalf("bulk delete should delete 甲 and refuse 丙: %+v", r)
	}
	if len(r.Failed) != 1 || r.Failed[0].SessionID != c {
		t.Fatalf("the refused entry must be 丙: %+v", r.Failed)
	}
	if rec, err := be.mgr.GetStore().Get(a); err != nil || rec != nil {
		t.Fatalf("甲 was not deleted: %+v %v", rec, err)
	}
	if rec, err := be.mgr.GetStore().Get(c); err != nil || rec == nil {
		t.Fatalf("丙 must survive: %+v %v", rec, err)
	}

	code, body = doJSON(t, "POST", srv.URL+"/api/sessions/bulk",
		`{"action":"unarchive","session_ids":["`+b+`"]}`)
	mustOK(t, "bulk unarchive", code, body)
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("decode bulk unarchive: %v (%s)", err, body)
	}
	if r.OKCount != 1 {
		t.Fatalf("bulk unarchive counts wrong: %+v", r)
	}
	workerReq(t, "GET", srv.URL+"/api/sessions", "", &visible)
	if len(visible) != 2 {
		t.Fatalf("乙 should be back among the visible sessions: %+v", visible)
	}
	for _, s := range visible {
		if s.SessionID == b && s.WorkerID != session.WorkerOtherID {
			t.Fatalf("restored session landed in %q, want 其他", s.WorkerID)
		}
	}
}

func TestBulkRefusesRunningSessions(t *testing.T) {
	be, srv := newTestWorkerBackend(t)
	id := mkSession(t, be, "跑着的")
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	be.hub.RegisterExternalTask(id, cancel)

	var r bulkReply
	code, body := doJSON(t, "POST", srv.URL+"/api/sessions/bulk",
		`{"action":"archive","session_ids":["`+id+`"]}`)
	mustOK(t, "bulk archive running", code, body)
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	if r.OKCount != 0 || r.FailCount != 1 {
		t.Fatalf("a running session must be refused: %+v", r)
	}
	be.hub.UnregisterExternalTask(id)

	code, body = doJSON(t, "POST", srv.URL+"/api/sessions/bulk",
		`{"action":"archive","session_ids":["`+id+`"]}`)
	mustOK(t, "bulk archive after stop", code, body)
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	if r.OKCount != 1 {
		t.Fatalf("after the task stopped the archive should pass: %+v", r)
	}
}

func TestBulkValidatesRequest(t *testing.T) {
	_, srv := newTestWorkerBackend(t)
	for _, body := range []string{
		`{"action":"nope","session_ids":["x"]}`,
		`{"action":"archive","session_ids":[]}`,
		`{"action":"archive"}`,
	} {
		if code, msg := doJSON(t, "POST", srv.URL+"/api/sessions/bulk", body); code != http.StatusBadRequest {
			t.Errorf("bulk %s: status %d (%s), want 400", body, code, msg)
		}
	}
	var r bulkReply
	code, body := doJSON(t, "POST", srv.URL+"/api/sessions/bulk", `{"action":"delete","session_ids":["s-gone"]}`)
	mustOK(t, "bulk delete unknown", code, body)
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	if r.OKCount != 0 || r.FailCount != 1 {
		t.Fatalf("unknown session must be reported as failed: %+v", r)
	}
}

func TestUnarchiveOnlyFromArchivedBucket(t *testing.T) {
	be, srv := newTestWorkerBackend(t)
	base := t.TempDir()
	code, body := doJSON(t, "POST", srv.URL+"/api/workers", `{"name":"项目线","summary":"","base_dir":"`+jsonEscape(base)+`"}`)
	mustOK(t, "create worker", code, body)
	var created struct {
		WorkerID string `json:"worker_id"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	id := mkSession(t, be, "在工作区里的")
	if err := be.mgr.MoveToWorker(id, created.WorkerID); err != nil {
		t.Fatalf("move into worker: %v", err)
	}

	code, body = doJSON(t, "POST", srv.URL+"/api/sessions/"+id+"/archive", `{"archived":false}`)
	if code != http.StatusBadRequest {
		t.Fatalf("unarchive of a worker session: status %d (%s), want 400", code, body)
	}
	rec, err := be.mgr.GetStore().Get(id)
	if err != nil || rec == nil || rec.WorkerID != created.WorkerID {
		t.Fatalf("the session must stay in its worker: %+v %v", rec, err)
	}
}

func TestOtherBucketCannotBeDeletedWhole(t *testing.T) {
	_, srv := newTestWorkerBackend(t)
	if code, body := doJSON(t, "DELETE", srv.URL+"/api/workers/"+session.WorkerOtherID, ""); code != http.StatusBadRequest {
		t.Fatalf("deleting 其他 whole: status %d (%s), want 400", code, body)
	}
}
