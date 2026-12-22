package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/user/mini_code/approval"
	"github.com/user/mini_code/channels"
	"github.com/user/mini_code/config"
	"github.com/user/mini_code/provider"
	"github.com/user/mini_code/session"
)

func newTestWorkerBackend(t *testing.T) (*fakeBackend, *httptest.Server) {
	t.Helper()
	be := newTestBackend(t)
	be.mgr.SetWorkers(session.NewWorkerService(be.mgr.GetStore(), be.mgr))
	srv := httptest.NewServer(NewServer(be))
	t.Cleanup(srv.Close)
	return be, srv
}

func workerReq(t *testing.T, method, url, body string, out interface{}) int {
	t.Helper()
	code, raw := doJSON(t, method, url, body)
	if out != nil {
		if err := json.Unmarshal([]byte(raw), out); err != nil {
			t.Fatalf("%s %s: decode %q: %v", method, url, raw, err)
		}
	}
	return code
}

func mustOK(t *testing.T, label string, code int, body string) {
	t.Helper()
	if code < 200 || code > 299 {
		t.Fatalf("%s: status %d, body %s", label, code, body)
	}
}

func TestWorkersAPIEndToEnd(t *testing.T) {
	be, srv := newTestWorkerBackend(t)
	base := t.TempDir()

	var created struct {
		WorkerID string `json:"worker_id"`
		Name     string `json:"name"`
		WorkDir  string `json:"work_dir"`
	}
	code, body := doJSON(t, "POST", srv.URL+"/api/workers", `{"name":"gpu-bench","summary":"显存与吞吐基准","base_dir":"`+jsonEscape(base)+`"}`)
	mustOK(t, "POST /api/workers", code, body)
	if strings.Contains(body, "note_ver") {
		t.Fatalf("removed note_ver leaked into create response: %s", body)
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("decode create: %v (%s)", err, body)
	}
	if created.WorkerID == "" || filepath.Dir(filepath.Clean(created.WorkDir)) != filepath.Clean(base) {
		t.Fatalf("unexpected create result: %+v", created)
	}

	sess, err := be.mgr.CreateSessionRecord("worker api", "build", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord: %v", err)
	}
	id := sess.ID()

	var before []SessionSummary
	workerReq(t, "GET", srv.URL+"/api/sessions", "", &before)
	if len(before) != 1 || before[0].WorkerID != session.WorkerOtherID {
		t.Fatalf("a fresh session should be born under 其他, got %+v", before)
	}

	if err := be.mgr.MoveToWorker(id, created.WorkerID); err != nil {
		t.Fatalf("move into worker: %v", err)
	}

	var inBucket []SessionSummary
	workerReq(t, "GET", srv.URL+"/api/sessions?worker="+created.WorkerID, "", &inBucket)
	if len(inBucket) != 1 || inBucket[0].WorkDir != filepath.Clean(created.WorkDir) {
		t.Fatalf("session did not move into the workspace: %+v", inBucket)
	}
	var unassigned []SessionSummary
	workerReq(t, "GET", srv.URL+"/api/sessions?worker=", "", &unassigned)
	if len(unassigned) != 0 {
		t.Fatalf("the session is still listed as unassigned: %+v", unassigned)
	}

	var list struct {
		Workers []struct {
			WorkerID string `json:"worker_id"`
			Sessions int    `json:"sessions"`
			Active   int    `json:"active"`
			Builtin  bool   `json:"builtin"`
			Reserved bool   `json:"reserved"`
		} `json:"workers"`
		Unassigned       int `json:"unassigned"`
		UnassignedActive int `json:"unassigned_active"`
	}
	workerReq(t, "GET", srv.URL+"/api/workers", "", &list)
	var mine, other int
	for _, wk := range list.Workers {
		switch {
		case wk.WorkerID == created.WorkerID:
			mine++
			if wk.Sessions != 1 || wk.Active != 0 || wk.Builtin || wk.Reserved {
				t.Fatalf("the created worker is reported wrong: %+v", wk)
			}
		case wk.WorkerID == "w-other":
			other++
			if wk.Sessions != 0 || wk.Builtin || !wk.Reserved {
				t.Fatalf("the fixed 其他 bucket is reported wrong: %+v", wk)
			}
		}
	}
	if mine != 1 || other != 1 || len(list.Workers) != 2 || list.Unassigned != 0 {
		t.Fatalf("worker list wrong: %+v", list)
	}

	code, body = doJSON(t, "POST", srv.URL+"/api/workers/"+created.WorkerID+"/note", `{"content":"统一用 bench.py 跑,结果写 results/"}`)
	if code >= 200 && code < 300 {
		t.Fatalf("removed worker note write endpoint still works: %d %s", code, body)
	}
	code, body = doJSON(t, "GET", srv.URL+"/api/workers/"+created.WorkerID+"/note", "")
	if strings.HasPrefix(strings.TrimSpace(body), "{") {
		t.Fatalf("removed worker note read endpoint still returns JSON: %d %s", code, body)
	}

	code, body = doJSON(t, "POST", srv.URL+"/api/workers/"+created.WorkerID+"/summary", `{"summary":"换成带宽测试"}`)
	mustOK(t, "POST summary", code, body)
	live, err := be.mgr.Get(id)
	if err != nil || live == nil {
		t.Fatalf("get session: %+v %v", live, err)
	}

	code, body = doJSON(t, "POST", srv.URL+"/api/workers/"+created.WorkerID+"/rename", `{"name":"带宽基准"}`)
	mustOK(t, "POST rename", code, body)
	if !strings.Contains(body, "带宽基准") {
		t.Fatalf("rename echoed the wrong name: %s", body)
	}
	if _, name, dir := live.WorkerSnapshot(); name != "带宽基准" || dir != filepath.Clean(created.WorkDir) {
		t.Fatalf("the session kept the old label: name=%q dir=%q", name, dir)
	}
	if fi, err := os.Stat(created.WorkDir); err != nil || !fi.IsDir() {
		t.Fatalf("renaming moved the workspace: %v", err)
	}
	code, body = doJSON(t, "POST", srv.URL+"/api/workers/w-other/rename", `{"name":"改名试试"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("renaming 其他 should be refused, got %d (%s)", code, body)
	}

	var del struct {
		DeletedSessions int `json:"deleted_sessions"`
	}
	code, body = doJSON(t, "DELETE", srv.URL+"/api/workers/"+created.WorkerID, "")
	mustOK(t, "DELETE worker", code, body)
	if err := json.Unmarshal([]byte(body), &del); err != nil {
		t.Fatalf("decode delete: %v (%s)", err, body)
	}
	if del.DeletedSessions != 1 {
		t.Fatalf("deleted %d sessions, want 1", del.DeletedSessions)
	}
	if rec, err := be.mgr.GetStore().Get(id); err != nil || rec != nil {
		t.Fatalf("the session survived the worker delete: %+v %v", rec, err)
	}
	if fi, err := os.Stat(created.WorkDir); err != nil || !fi.IsDir() {
		t.Fatalf("the workspace directory must survive the delete: %v", err)
	}
}

func TestArchiveAPIIsTheWorkerBucket(t *testing.T) {
	be, srv := newTestWorkerBackend(t)
	sess, err := be.mgr.CreateSessionRecord("legacy", "build", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord: %v", err)
	}
	id := sess.ID()

	code, body := doJSON(t, "POST", srv.URL+"/api/sessions/"+id+"/archive", `{"archived":true}`)
	mustOK(t, "POST archive", code, body)

	var visible []SessionSummary
	workerReq(t, "GET", srv.URL+"/api/sessions", "", &visible)
	if len(visible) != 0 {
		t.Fatalf("an archived session must stay out of the default list: %+v", visible)
	}
	var bucket []SessionSummary
	workerReq(t, "GET", srv.URL+"/api/sessions?archived=1", "", &bucket)
	if len(bucket) != 1 || bucket[0].WorkerID != session.WorkerArchivedID {
		t.Fatalf("archive did not map to the built-in bucket: %+v", bucket)
	}

	code, body = doJSON(t, "POST", srv.URL+"/api/sessions/"+id+"/archive", `{"archived":false}`)
	mustOK(t, "POST un-archive", code, body)
	workerReq(t, "GET", srv.URL+"/api/sessions", "", &visible)
	if len(visible) != 1 || visible[0].WorkerID != session.WorkerOtherID {
		t.Fatalf("restore did not return the session to 其他: %+v", visible)
	}
}

func TestRemovedWorkerNoteAndArchiveErrors(t *testing.T) {
	_, srv := newTestWorkerBackend(t)
	if code, body := doJSON(t, "POST", srv.URL+"/api/workers/nope/note", `{"content":"x"}`); code >= 200 && code < 300 {
		t.Fatalf("note write on an unknown worker succeeded: %s", body)
	}
	if code, body := doJSON(t, "GET", srv.URL+"/api/workers/w-other/note", ""); strings.HasPrefix(strings.TrimSpace(body), "{") {
		t.Fatalf("removed note read endpoint still returns JSON: %d %s", code, body)
	}
	if code, msg := doJSON(t, "POST", srv.URL+"/api/sessions/s-gone/archive", `{"archived":true}`); code != http.StatusNotFound {
		t.Errorf("/api/sessions/s-gone/archive: status = %d (%s), want 404", code, msg)
	}
}

func TestNewSessionCarriesWorker(t *testing.T) {
	_, srv := newTestWorkerBackend(t)
	base := t.TempDir()
	var created struct {
		WorkerID string `json:"worker_id"`
		WorkDir  string `json:"work_dir"`
	}
	code, body := doJSON(t, "POST", srv.URL+"/api/workers", `{"name":"web","summary":"前端","base_dir":"`+jsonEscape(base)+`"}`)
	mustOK(t, "POST /api/workers", code, body)
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}

	code, body = doJSON(t, "POST", srv.URL+"/api/messages", `{"content":"开工","worker_id":"`+created.WorkerID+`"}`)
	mustOK(t, "POST /api/messages", code, body)

	var got []SessionSummary
	for i := 0; i < 100; i++ {
		workerReq(t, "GET", srv.URL+"/api/sessions?worker="+created.WorkerID, "", &got)
		if len(got) == 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(got) != 1 {
		t.Fatalf("no session showed up in the worker bucket: %+v", got)
	}
	if got[0].WorkDir != filepath.Clean(created.WorkDir) {
		t.Fatalf("new session was created outside the workspace: %q want %q", got[0].WorkDir, created.WorkDir)
	}
}

const (
	noticeJoinMarker = "__MC_WORKER_JOIN__"
	noticeNoteMarker = "__MC_WORKER_NOTE__"
)

func TestWorkerNoteRemovedAndNeverInjected(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer modelSrv.Close()

	client, err := provider.NewModelClient(config.ModelConfig{
		Provider: "vllm", BaseURL: modelSrv.URL, APIKey: "test", ModelName: "test-model", MaxTokens: 100,
	})
	if err != nil {
		t.Fatalf("NewModelClient: %v", err)
	}
	mgr, err := session.NewSessionManager(client, filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	defer mgr.Close()
	mgr.SetWorkers(session.NewWorkerService(mgr.GetStore(), mgr))

	hub := channels.NewHub(mgr, "build", t.TempDir(), 5)
	hub.Attach(mgr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go hub.Run(ctx)

	srv := httptest.NewServer(NewServer(&fakeBackend{hub: hub, mgr: mgr, ap: approval.NewService(hub, mgr)}))
	defer srv.Close()

	awaitBody := func(what, want string) string {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			mu.Lock()
			for _, b := range bodies {
				if strings.Contains(b, want) {
					mu.Unlock()
					return b
				}
			}
			mu.Unlock()
			if time.Now().After(deadline) {
				t.Fatalf("%s: no model request contained %q", what, want)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	assertNoWorkerNotice := func(what, req string) {
		t.Helper()
		for _, banned := range []string{noticeJoinMarker, noticeNoteMarker, "<worker_notice>", "<convention>", "工作公约", "跑分统一用 bench.py"} {
			if strings.Contains(req, banned) {
				t.Fatalf("%s: model request still carries %q", what, banned)
			}
		}
	}

	code, body := doJSON(t, "POST", srv.URL+"/api/messages", `{"content":"随便问一句"}`)
	mustOK(t, "POST /api/messages", code, body)
	assertNoWorkerNotice("first task", awaitBody("first task", "随便问一句"))

	var list []SessionSummary
	for i := 0; i < 200; i++ {
		workerReq(t, "GET", srv.URL+"/api/sessions", "", &list)
		if len(list) >= 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(list) != 1 {
		t.Fatalf("expected the hub to create one session, got %+v", list)
	}
	id := list[0].SessionID

	base := t.TempDir()
	code, body = doJSON(t, "POST", srv.URL+"/api/workers", `{"name":"gpu","summary":"统一跑分脚本","base_dir":"`+jsonEscape(base)+`"}`)
	mustOK(t, "POST /api/workers", code, body)
	var created struct {
		WorkerID string `json:"worker_id"`
		WorkDir  string `json:"work_dir"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("decode create: %v (%s)", err, body)
	}
	if err := mgr.MoveToWorker(id, created.WorkerID); err != nil {
		t.Fatalf("join worker: %v", err)
	}

	code, body = doJSON(t, "POST", srv.URL+"/api/messages", `{"session_id":"`+id+`","content":"加入之后问一句"}`)
	mustOK(t, "POST /api/messages after join", code, body)
	assertNoWorkerNotice("task after join", awaitBody("task after join", "加入之后问一句"))

	note, _ := json.Marshal(map[string]string{"content": "新约定:跑分统一用 bench.py"})
	code, body = doJSON(t, "POST", srv.URL+"/api/workers/"+created.WorkerID+"/note", string(note))
	if code >= 200 && code < 300 {
		t.Fatalf("removed worker note write succeeded: %d %s", code, body)
	}
	code, body = doJSON(t, "GET", srv.URL+"/api/workers/"+created.WorkerID+"/note", "")
	if strings.HasPrefix(strings.TrimSpace(body), "{") {
		t.Fatalf("removed worker note read returned JSON: %d %s", code, body)
	}
	code, body = doJSON(t, "POST", srv.URL+"/api/messages", `{"session_id":"`+id+`","content":"新约定生效了吗"}`)
	mustOK(t, "POST /api/messages after the note attempt", code, body)
	req := awaitBody("task after note attempt", "新约定生效了吗")
	assertNoWorkerNotice("task after note attempt", req)

	var view struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
		Tokens int `json:"tokens"`
	}
	workerReq(t, "GET", srv.URL+"/api/sessions/"+id, "", &view)
	for _, m := range view.Messages {
		if strings.Contains(m.Content, noticeJoinMarker) || strings.Contains(m.Content, noticeNoteMarker) || strings.Contains(m.Content, "跑分统一用 bench.py") {
			t.Fatalf("worker note content leaked into the transcript: %+v", m)
		}
	}
	if view.Tokens <= 0 {
		t.Error("the token estimate went missing")
	}

	var parsed struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(req), &parsed); err != nil {
		t.Fatalf("decode model request: %v", err)
	}
	if len(parsed.Messages) == 0 || parsed.Messages[0].Role != "system" {
		t.Fatalf("first message should be the system prompt, got %q", parsed.Messages[0].Role)
	}
	sys := parsed.Messages[0].Content
	if strings.Contains(sys, noticeJoinMarker) || strings.Contains(sys, noticeNoteMarker) || strings.Contains(sys, "公约") {
		t.Error("the system prompt still carries worker content; it must stay byte-stable")
	}
}

func jsonEscape(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b[1 : len(b)-1])
}

func TestWorkersListBusyCounts(t *testing.T) {
	be, srv := newTestWorkerBackend(t)
	base := t.TempDir()

	code, body := doJSON(t, "POST", srv.URL+"/api/workers", `{"name":"忙的那个","summary":""}`)
	mustOK(t, "create worker", code, body)
	var created struct {
		WorkerID string `json:"worker_id"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}

	inWorker, err := be.mgr.CreateSessionRecord("in worker", "build", base, nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord: %v", err)
	}
	free, err := be.mgr.CreateSessionRecord("free", "build", base, nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord: %v", err)
	}
	pid := free.ID()
	kid, err := be.mgr.CreateSessionRecord("kid", "build", base, &pid)
	if err != nil {
		t.Fatalf("child session: %v", err)
	}
	if err := be.mgr.MoveToWorker(inWorker.ID(), created.WorkerID); err != nil {
		t.Fatalf("move into worker: %v", err)
	}

	busy := func() (map[string]int, int) {
		t.Helper()
		var v struct {
			Workers []struct {
				WorkerID string `json:"worker_id"`
				Active   int    `json:"active"`
			} `json:"workers"`
			UnassignedActive int `json:"unassigned_active"`
		}
		workerReq(t, "GET", srv.URL+"/api/workers", "", &v)
		out := make(map[string]int, len(v.Workers))
		for _, wk := range v.Workers {
			out[wk.WorkerID] = wk.Active
		}
		return out, v.UnassignedActive
	}

	if got, freeN := busy(); got[created.WorkerID] != 0 || freeN != 0 {
		t.Fatalf("idle buckets reported busy: %+v / 未分配 %d", got, freeN)
	}

	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	be.hub.RegisterExternalTask(inWorker.ID(), cancel)
	if got, freeN := busy(); got[created.WorkerID] != 1 || freeN != 0 {
		t.Fatalf("busy worker bucket: %+v / 未分配 %d", got, freeN)
	}
	be.hub.UnregisterExternalTask(inWorker.ID())

	_, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	be.hub.RegisterExternalTask(kid.ID(), cancel2)
	if got, freeN := busy(); got[session.WorkerOtherID] != 1 || got[created.WorkerID] != 0 || freeN != 0 {
		t.Fatalf("sub-agent task not counted for its parent's 其他 bucket: %+v / 未分配 %d", got, freeN)
	}
}

func TestWorkersDeleteRemovesSessionsIncludingARunningOne(t *testing.T) {
	be, srv := newTestWorkerBackend(t)
	base := t.TempDir()

	code, body := doJSON(t, "POST", srv.URL+"/api/workers", `{"name":"要删的区","summary":""}`)
	mustOK(t, "create worker", code, body)
	var created struct {
		WorkerID string `json:"worker_id"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}

	mk := func(title string, parent *string) string {
		t.Helper()
		s, err := be.mgr.CreateSessionRecord(title, "build", base, parent)
		if err != nil {
			t.Fatalf("CreateSessionRecord(%s): %v", title, err)
		}
		return s.ID()
	}
	s1 := mk("跑着的会话", nil)
	s2 := mk("闲着的会话", nil)
	pid := s1
	kid := mk("子 agent", &pid)
	for _, sid := range []string{s1, s2} {
		if err := be.mgr.MoveToWorker(sid, created.WorkerID); err != nil {
			t.Fatalf("move %s: %v", sid, err)
		}
	}
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	be.hub.RegisterExternalTask(s1, cancel)

	cl := &http.Client{Timeout: 8 * time.Second}
	req, err := http.NewRequest(http.MethodDelete, srv.URL+"/api/workers/"+created.WorkerID, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatalf("delete worker: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete worker: status %d, body %s", resp.StatusCode, raw)
	}
	var gone struct {
		DeletedSessions int `json:"deleted_sessions"`
	}
	if err := json.Unmarshal(raw, &gone); err != nil {
		t.Fatalf("decode delete reply %q: %v", raw, err)
	}
	if gone.DeletedSessions != 2 {
		t.Fatalf("deleted_sessions = %d, want the 2 root sessions of the worker", gone.DeletedSessions)
	}

	for _, q := range []string{"", "?worker=", "?worker=" + created.WorkerID} {
		var left []SessionSummary
		workerReq(t, "GET", srv.URL+"/api/sessions"+q, "", &left)
		for _, s := range left {
			if s.SessionID == s1 || s.SessionID == s2 || s.SessionID == kid {
				t.Fatalf("session %s survived the worker delete (list %q): %+v", s.SessionID, q, left)
			}
		}
	}
}
