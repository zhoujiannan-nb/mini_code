package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/user/mini_code/config"
	"github.com/user/mini_code/provider"
	"github.com/user/mini_code/tools"
)

func newTestWorkerEnv(t *testing.T) (*SessionManager, *WorkerService) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "agent.db")
	mgr, err := NewSessionManager(nil, dbPath)
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	svc := NewWorkerService(mgr.GetStore(), mgr)
	mgr.SetWorkers(svc)
	t.Cleanup(func() { mgr.Close() })
	return mgr, svc
}

func buildPrompt(t *testing.T, s *Session) string {
	t.Helper()
	cfg, pb, _, err := s.preparePromptTools()
	if err != nil {
		t.Fatalf("preparePromptTools: %v", err)
	}
	s.mu.Lock()
	wd := s.record.WorkDir
	s.mu.Unlock()
	_ = cfg
	return pb.BuildSystemPrompt(wd, "")
}

func toolJSON(t *testing.T, s *Session) string {
	t.Helper()
	cfg, pb, _, err := s.preparePromptTools()
	if err != nil {
		t.Fatalf("preparePromptTools: %v", err)
	}
	b, err := json.Marshal(pb.GetFilteredDefinitions(cfg))
	if err != nil {
		t.Fatalf("marshal definitions: %v", err)
	}
	return string(b)
}

func TestWorkerCreateJoinAndCascadeDelete(t *testing.T) {
	mgr, svc := newTestWorkerEnv(t)
	a := mustSession(t, mgr, "会话A")
	b := mustSession(t, mgr, "会话B")

	w, err := svc.Create("gpu-bench", "跑 GPU 推理基准", a.WorkDir(), "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if fi, err := os.Stat(w.WorkDir); err != nil || !fi.IsDir() {
		t.Fatalf("shared workspace missing: %v", err)
	}

	if _, err := svc.Create("gpu-bench", "", a.WorkDir(), ""); err == nil {
		t.Fatal("Create with a duplicate name should fail")
	}

	if _, err := svc.Join(a.ID(), w.WorkerID); err != nil {
		t.Fatalf("Join a: %v", err)
	}
	if _, err := svc.Join(b.ID(), w.WorkerID); err != nil {
		t.Fatalf("Join b: %v", err)
	}
	if a.WorkDir() != w.WorkDir || b.WorkDir() != w.WorkDir {
		t.Fatalf("sessions did not share the workspace: %q %q want %q", a.WorkDir(), b.WorkDir(), w.WorkDir)
	}
	if id, name, dir := a.WorkerSnapshot(); id != w.WorkerID || name != "gpu-bench" || dir != w.WorkDir {
		t.Fatalf("session A membership = %q %q %q, want %q gpu-bench %q", id, name, dir, w.WorkerID, w.WorkDir)
	}

	if err := svc.UpdateSummary(w.WorkerID, "换主题:显存带宽"); err != nil {
		t.Fatalf("UpdateSummary: %v", err)
	}
	if rec, err := svc.Get(w.WorkerID); err != nil || rec.Summary != "换主题:显存带宽" {
		t.Fatalf("summary not persisted: %+v %v", rec, err)
	}

	if err := svc.Leave(b.ID()); err != nil {
		t.Fatalf("Leave: %v", err)
	}
	if b.WorkDir() != w.WorkDir {
		t.Fatalf("Leave changed the working directory to %q", b.WorkDir())
	}
	if id, _, _ := b.WorkerSnapshot(); id != WorkerOtherID {
		t.Fatalf("Leave re-filed worker id %q, want %q", id, WorkerOtherID)
	}

	n, err := svc.Delete(w.WorkerID)
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if n != 1 {
		t.Fatalf("Delete removed %d sessions, want 1", n)
	}
	if rec, err := mgr.GetStore().Get(a.ID()); err != nil || rec != nil {
		t.Fatalf("session A survived the worker delete: %+v %v", rec, err)
	}
	if rec, err := svc.Get(w.WorkerID); err != nil || rec != nil {
		t.Fatalf("worker survived: %+v %v", rec, err)
	}
	if _, err := os.Stat(w.WorkDir); err != nil {
		t.Fatalf("workspace was removed (it must be kept): %v", err)
	}
	if rec, err := mgr.GetStore().Get(b.ID()); err != nil || rec == nil {
		t.Fatalf("the detached session vanished: %+v %v", rec, err)
	}
}

func TestLegacyWorkerNoticeStripped(t *testing.T) {
	mgr, svc := newTestWorkerEnv(t)
	s := mustSession(t, mgr, "legacy-notice")
	w, err := svc.Create("api", "后端接口", s.WorkDir(), "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := svc.Join(s.ID(), w.WorkerID); err != nil {
		t.Fatalf("Join: %v", err)
	}
	legacy := provider.Message{
		Role:    "user",
		Content: "<worker_notice>worker「api」的公约已更新到 v1:\n<convention>\n旧约定:results/\n</convention></worker_notice>\n\n" + workerNoticeNote + w.WorkerID + ":1",
	}
	if !IsWorkerNotice(legacy) {
		t.Fatal("legacy worker notice must stay recognizable")
	}
	msgs := []provider.Message{
		{Role: "system", Content: "SYS"},
		{Role: "user", Content: "干活"},
		legacy,
		{Role: "assistant", Content: "ok"},
	}
	stripped := StripWorkerNotices(msgs)
	if got := countWorkerNotices(stripped); got != 0 {
		t.Fatalf("legacy notices survived stripping: %d", got)
	}
	if len(stripped) != 3 || stripped[0].Role != "system" || stripped[1].Content != "干活" || stripped[2].Role != "assistant" {
		t.Fatalf("stripping changed ordinary messages: %+v", stripped)
	}
	p := buildPrompt(t, s)
	if strings.Contains(p, "worker_notice") || strings.Contains(p, "<convention>") || strings.Contains(p, "公约") {
		t.Fatal("the system prompt still carries worker note content")
	}
	info := svc.ToolAPIFor(s.ID()).WorkerInfo()
	if strings.Contains(info, "公约") || strings.Contains(info, "note_read") {
		t.Fatalf("worker info still mentions notes: %q", info)
	}
	for _, out := range []string{svc.ToolAPIFor(s.ID()).Join(w.WorkerID), svc.ToolAPIFor(s.ID()).Create("other", "", "")} {
		if strings.Contains(out, "公约") || strings.Contains(out, "<convention>") {
			t.Fatalf("tool output still carries worker notes: %q", out)
		}
	}
}

func TestLegacyWorkerNoticeNeverReachesModel(t *testing.T) {
	var last atomic.Value
	ts := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		last.Store(string(b))
		rw.Header().Set("Content-Type", "text/event-stream")
		rw.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n"))
		rw.Write([]byte("data: [DONE]\n\n"))
	}))
	defer ts.Close()
	client, err := provider.NewModelClient(config.ModelConfig{
		Provider: "vllm", BaseURL: ts.URL, APIKey: "test",
		ModelName: "test-model", MaxTokens: 100, ContextWindow: 4096,
	})
	if err != nil {
		t.Fatalf("NewModelClient: %v", err)
	}
	defer client.Close()
	loop := NewAgentLoop(client, 3, tools.NewToolRegistry(), nil, nil, nil, nil, nil)
	loop.compactionOn = false
	legacy := provider.Message{
		Role:    "user",
		Content: "<worker_notice>旧公约全文:results/</worker_notice>\n\n" + workerNoticeNote + "w-old:1",
	}
	history := []provider.Message{
		{Role: "system", Content: "SYS"},
		{Role: "user", Content: "旧任务"},
		legacy,
		{Role: "assistant", Content: "旧回答"},
	}
	res, err := loop.Run(context.Background(), "SYS", "新任务", history)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := countWorkerNotices(res.Messages); got != 0 {
		t.Fatalf("Run kept %d legacy notices", got)
	}
	raw, _ := last.Load().(string)
	if raw == "" {
		t.Fatal("the fake model received no request")
	}
	for _, banned := range []string{workerNoticeNote, workerNoticeJoin, "results/", "<convention>"} {
		if strings.Contains(raw, banned) {
			t.Fatalf("legacy worker notice leaked to the model (%q): %s", banned, raw)
		}
	}
}

func countWorkerNotices(messages []provider.Message) int {
	n := 0
	for _, m := range messages {
		if IsWorkerNotice(m) {
			n++
		}
	}
	return n
}

func TestWorkersToolRegisteredForEveryRootSession(t *testing.T) {
	mgr, svc := newTestWorkerEnv(t)
	unattached := mustSession(t, mgr, "unattached")
	attached := mustSession(t, mgr, "attached")

	defsBefore := toolJSON(t, unattached)
	if strings.Contains(defsBefore, `"workers"`) {
		t.Fatal("the workers tool must not be on the dsh tool surface")
	}
	w, err := svc.Create("web", "前端工作", attached.WorkDir(), "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := svc.Join(attached.ID(), w.WorkerID); err != nil {
		t.Fatalf("Join: %v", err)
	}
	if after := toolJSON(t, attached); after != defsBefore {
		t.Fatal("joining a worker changed the tool schema (prefix cache broken)")
	}
	parentID := attached.ID()
	child, err := mgr.CreateSessionRecord("child", "work", attached.WorkDir(), &parentID)
	if err != nil {
		t.Fatalf("CreateSessionRecord: %v", err)
	}
	if strings.Contains(toolJSON(t, child), `"workers"`) {
		t.Fatal("a sub-agent session was given the workers tool")
	}
}

func TestWorkerNoteToolingRemoved(t *testing.T) {
	mgr, svc := newTestWorkerEnv(t)
	s := mustSession(t, mgr, "gate")
	w, err := svc.Create("api", "后端接口", s.WorkDir(), "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := svc.Join(s.ID(), w.WorkerID); err != nil {
		t.Fatalf("Join: %v", err)
	}
	typ := reflect.TypeOf(svc.ToolAPIFor(s.ID()))
	for _, method := range []string{"NoteRead", "NoteWrite"} {
		if _, ok := typ.MethodByName(method); ok {
			t.Fatalf("WorkerToolAPI still exposes a %s method", method)
		}
	}
	if defs := toolJSON(t, s); strings.Contains(defs, "note_read") || strings.Contains(defs, "note_write") {
		t.Fatalf("a tool schema still advertises note actions:\n%s", defs)
	}
	if p := buildPrompt(t, s); strings.Contains(p, "note_read") || strings.Contains(p, "note_write") || strings.Contains(p, "公约") {
		t.Fatalf("the system prompt still mentions worker notes:\n%s", p)
	}
	cfg, _, _, err := s.preparePromptTools()
	if err != nil {
		t.Fatalf("preparePromptTools: %v", err)
	}
	ap := &recordingApprover{reason: "user denied"}
	mgr.SetApprover(ap)
	gate := s.gateFor(cfg)
	for _, action := range []string{"list", "history", "messages"} {
		if allow, msg := gate(context.Background(), "workers", map[string]interface{}{"action": action}); !allow {
			t.Fatalf("workers(%s) was denied: %q", action, msg)
		}
	}
	if ap.called != 0 {
		t.Fatalf("workers tool triggered %d approvals, want 0", ap.called)
	}
	api := svc.ToolAPIFor(s.ID())
	if !strings.Contains(api.List(), w.WorkerID) {
		t.Fatalf("list should include the worker: %q", api.List())
	}
	if rec, _ := svc.Get(w.WorkerID); rec == nil || rec.Name != "api" {
		t.Fatalf("the worker row is wrong: %+v", rec)
	}
}

func TestWorkerBucketsAndArchiveMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "agent.db")
	store, err := NewSessionStore(dbPath)
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	legacy := NewSessionRecord("old archived", "build", "", "")
	if err := store.Create(legacy); err != nil {
		t.Fatalf("Create legacy: %v", err)
	}
	if _, err := store.db.Execute(`UPDATE sessions SET metadata = '{"archived":true}' WHERE session_id = ?`, legacy.SessionID); err != nil {
		t.Fatalf("flag archived: %v", err)
	}
	plain := NewSessionRecord("plain", "build", "", "")
	if err := store.Create(plain); err != nil {
		t.Fatalf("Create plain: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := NewSessionStore(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { reopened.Close() })

	bucket, err := reopened.GetWorker(WorkerArchivedID)
	if err != nil || bucket == nil {
		t.Fatalf("built-in archived bucket was not created: %+v %v", bucket, err)
	}
	if !bucket.Builtin {
		t.Fatal("the archived bucket must be marked builtin")
	}
	rec, err := reopened.Get(legacy.SessionID)
	if err != nil || rec == nil || rec.WorkerID != WorkerArchivedID {
		t.Fatalf("legacy archived session not moved into the bucket: %+v %v", rec, err)
	}

	inBucket, err := reopened.ListBucketSummaries(WorkerArchivedID, 10, 0)
	if err != nil || len(inBucket) != 1 {
		t.Fatalf("archived bucket query returned %+v (%v)", inBucket, err)
	}
	all, err := reopened.ListSessionSummaries(10, 0)
	if err != nil || len(all) != 1 || all[0].SessionID != plain.SessionID {
		t.Fatalf("default list must show only the visible session, got %+v (%v)", all, err)
	}
	other, err := reopened.ListBucketSummaries(WorkerOtherID, 10, 0)
	if err != nil || len(other) != 1 || other[0].SessionID != plain.SessionID {
		t.Fatalf("其他 bucket should hold the re-filed session, got %+v (%v)", other, err)
	}
	unassigned, err := reopened.ListBucketSummaries(WorkerUnassignedID, 10, 0)
	if err != nil || len(unassigned) != 0 {
		t.Fatalf("unassigned bucket must be empty after the refile, got %+v (%v)", unassigned, err)
	}
}

func TestWorkerMembershipOnRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "agent.db")
	mgr, err := NewSessionManager(nil, dbPath)
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	svc := NewWorkerService(mgr.GetStore(), mgr)
	mgr.SetWorkers(svc)

	s := mustSession(t, mgr, "restart")
	w, err := svc.Create("notes", "笔记", s.WorkDir(), "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := svc.Join(s.ID(), w.WorkerID); err != nil {
		t.Fatalf("Join: %v", err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("Close manager: %v", err)
	}

	mgr2, err := NewSessionManager(nil, dbPath)
	if err != nil {
		t.Fatalf("reopen manager: %v", err)
	}
	defer mgr2.Close()
	svc2 := NewWorkerService(mgr2.GetStore(), mgr2)
	mgr2.SetWorkers(svc2)

	loaded, err := mgr2.Get(s.ID())
	if err != nil {
		t.Fatalf("reload session: %v", err)
	}
	if id, name, dir := loaded.WorkerSnapshot(); id != w.WorkerID || name != "notes" || dir != w.WorkDir {
		t.Fatalf("reloaded membership = %q %q %q, want %q notes %q", id, name, dir, w.WorkerID, w.WorkDir)
	}
	if rec, err := svc2.Get(w.WorkerID); err != nil || rec == nil || rec.Summary != "笔记" {
		t.Fatalf("reloaded worker row = %+v %v", rec, err)
	}
}

func TestStaleSessionIDErrorsNotPanics(t *testing.T) {
	_, svc := newTestWorkerEnv(t)
	w, err := svc.Create("stale", "残留 id 回归", t.TempDir(), "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	const gone = "s-does-not-exist"
	if _, err := svc.Join(gone, w.WorkerID); err == nil {
		t.Error("Join 对不存在的会话应返回错误")
	}
	if err := svc.Leave(gone); err == nil {
		t.Error("Leave 对不存在的会话应返回错误")
	}
	if err := svc.Move(gone, w.WorkerID); err == nil {
		t.Error("Move 对不存在的会话应返回错误")
	}
	if err := svc.Move(gone, WorkerArchivedID); err == nil {
		t.Error("Move(内置分桶) 对不存在的会话应返回错误")
	}
}

func TestWorkerNameValidation(t *testing.T) {
	_, svc := newTestWorkerEnv(t)
	base := t.TempDir()
	for _, bad := range []string{"a/b", "..\\evil", "带\n换行", "尾随\t制表", ".", "..", "con:名"} {
		if _, err := svc.Create(bad, "", base, ""); err == nil {
			t.Errorf("Create(%q) 应被拒绝", bad)
		}
	}
	for _, good := range []string{"gpu-bench", "文档整理", "v1.2 复盘", "a b"} {
		if _, err := svc.Create(good, "", base, ""); err != nil {
			t.Errorf("Create(%q) 不该被拒绝: %v", good, err)
		}
	}
}

func TestPurgeLegacyWorkerNotes(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "agent.db")
	store, err := NewSessionStore(dbPath)
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	cols := func() map[string]bool {
		t.Helper()
		rows, err := store.db.FetchAll("PRAGMA table_info(workers)")
		if err != nil {
			t.Fatalf("table_info: %v", err)
		}
		have := map[string]bool{}
		for _, row := range rows {
			have[asString(row["name"])] = true
		}
		return have
	}
	fresh := cols()
	for _, banned := range []string{"note", "note_ver", "note_path"} {
		if fresh[banned] {
			t.Fatalf("fresh workers table should not create %q", banned)
		}
	}
	dir := t.TempDir()
	notePath := filepath.Join(dir, "worker.md")
	if err := os.WriteFile(notePath, []byte("# 老 worker · 工作公约\n\n产物放 dist/\n"), 0644); err != nil {
		t.Fatalf("write legacy note: %v", err)
	}
	for _, q := range []string{
		`DROP TABLE workers`,
		`CREATE TABLE workers (
			worker_id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			summary TEXT NOT NULL DEFAULT '',
			work_dir TEXT NOT NULL DEFAULT '',
			note TEXT NOT NULL DEFAULT '',
			note_ver INTEGER NOT NULL DEFAULT 0,
			note_path TEXT NOT NULL DEFAULT '',
			builtin INTEGER NOT NULL DEFAULT 0,
			created_at TEXT,
			updated_at TEXT)`,
	} {
		if _, err := store.db.Execute(q); err != nil {
			t.Fatalf("reshape workers table: %v", err)
		}
	}
	if _, err := store.db.Execute(
		`INSERT INTO workers (worker_id, name, summary, work_dir, note, note_ver, note_path, builtin, created_at, updated_at)
		 VALUES ('w-old', '老 worker', '旧摘要', ?, '旧公约全文', 3, ?, 0, '', '')`, dir, notePath); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}

	store.purgeLegacyWorkerNotes()

	row, err := store.db.FetchOne("SELECT note, note_ver, note_path FROM workers WHERE worker_id = 'w-old'")
	if err != nil || row == nil {
		t.Fatalf("read legacy row: %+v %v", row, err)
	}
	if asString(row["note"]) != "" || asInt(row["note_ver"]) != 0 || asString(row["note_path"]) != "" {
		t.Fatalf("legacy worker note data survived cleanup: %+v", row)
	}
	if fi, err := os.Stat(notePath); err != nil || fi.IsDir() {
		t.Fatalf("cleanup must not delete legacy note files: %v", err)
	}
	rec, err := store.GetWorker("w-old")
	if err != nil || rec == nil || rec.Name != "老 worker" || rec.Summary != "旧摘要" || rec.WorkDir != dir {
		t.Fatalf("worker row was damaged by cleanup: %+v %v", rec, err)
	}
	store.purgeLegacyWorkerNotes()
	if row, err := store.db.FetchOne("SELECT note, note_ver, note_path FROM workers WHERE worker_id = 'w-old'"); err != nil || row == nil || asString(row["note"]) != "" || asInt(row["note_ver"]) != 0 || asString(row["note_path"]) != "" {
		t.Fatalf("re-running cleanup changed the row: %+v %v", row, err)
	}
}

func TestWorkerNoticeOncePerRun(t *testing.T) {
	mgr, svc := newTestWorkerEnv(t)
	s := mustSession(t, mgr, "once-per-run")
	w, err := svc.Create("api", "后端接口", s.WorkDir(), "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := svc.Join(s.ID(), w.WorkerID); err != nil {
		t.Fatalf("Join: %v", err)
	}
	var requests int64
	ts := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&requests, 1)
		rw.Header().Set("Content-Type", "text/event-stream")
		if n <= 2 {
			fmt.Fprintf(rw, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_%d\",\"type\":\"function\",\"function\":{\"name\":\"probetool\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n", n)
		} else {
			rw.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n"))
		}
		rw.Write([]byte("data: [DONE]\n\n"))
	}))
	defer ts.Close()

	client, err := provider.NewModelClient(config.ModelConfig{
		Provider: "vllm", BaseURL: ts.URL, APIKey: "test",
		ModelName: "test-model", MaxTokens: 100, ContextWindow: 4096,
	})
	if err != nil {
		t.Fatalf("NewModelClient: %v", err)
	}
	defer client.Close()
	reg := tools.NewToolRegistry()
	reg.Register(&probeTool{})
	loop := NewAgentLoop(client, 5, reg, nil, nil, nil, nil, nil)
	loop.compactionOn = false

	res, err := loop.Run(context.Background(), "SYS", "干活", nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	calls := int(atomic.LoadInt64(&requests))
	if calls < 3 {
		t.Fatalf("the fake model answered %d requests; this test needs a multi-turn task", calls)
	}
	if n := countWorkerNotices(res.Messages); n != 0 {
		t.Fatalf("a %d-request task injected %d worker notices, want 0", calls, n)
	}
}

func TestWorkerOtherIsFixed(t *testing.T) {
	mgr, svc := newTestWorkerEnv(t)
	rec, err := svc.Get(WorkerOtherID)
	if err != nil || rec == nil {
		t.Fatalf("the 其他 worker is missing: %+v (%v)", rec, err)
	}
	if rec.Name != WorkerOtherName || rec.Builtin || rec.WorkDir != "" {
		t.Fatalf("the 其他 row is wrong: %+v", rec)
	}
	if !IsReservedWorker(WorkerOtherID) {
		t.Fatal("IsReservedWorker should recognise 其他")
	}
	s := mustSession(t, mgr, "流浪会话")
	own := s.WorkDir()
	joined, err := svc.Join(s.ID(), WorkerOtherID)
	if err != nil {
		t.Fatalf("joining 其他: %v", err)
	}
	if joined.WorkDir != "" {
		t.Fatalf("其他 must not carry a shared dir: %+v", joined)
	}
	if s.WorkDir() != own {
		t.Fatalf("a session in 其他 keeps its own dir, got %q want %q", s.WorkDir(), own)
	}
	if out := svc.ToolAPIFor(s.ID()).Join(WorkerOtherID); !strings.Contains(out, "不设共享目录") {
		t.Fatalf("join(其他) result: %q", out)
	}
	if out := svc.ToolAPIFor(s.ID()).WorkerInfo(); !strings.Contains(out, own) || strings.Contains(out, "工作目录:\n") {
		t.Fatalf("info(其他) result: %q", out)
	}
	if _, err := svc.Delete(WorkerOtherID); err == nil {
		t.Fatal("the fixed 其他 worker was deletable")
	}
	if _, err := svc.Create(WorkerOtherName, "再来一个", own, ""); err == nil {
		t.Fatal("a second worker named 其他 was created")
	}
	base := mustSession(t, mgr, "base")
	if out := svc.ToolAPIFor(base.ID()).List(); !strings.Contains(out, fmt.Sprintf("worker 名额 1/%d", MaxWorkers)) {
		t.Fatalf("list with room left: %q", out)
	}
	for i := 1; i < MaxWorkers; i++ {
		if _, err := svc.Create(fmt.Sprintf("line-%d", i), "", base.WorkDir(), ""); err != nil {
			t.Fatalf("create #%d: %v", i, err)
		}
	}
	if _, err := svc.Create("one-too-many", "", base.WorkDir(), ""); err == nil {
		t.Fatalf("worker #%d should have been refused", MaxWorkers+1)
	}
	if out := svc.ToolAPIFor(base.ID()).List(); !strings.Contains(out, "名额已满") ||
		!strings.Contains(out, fmt.Sprintf("worker 名额 %d/%d", MaxWorkers, MaxWorkers)) {
		t.Fatalf("list at the cap: %q", out)
	}
	if q := quotaLine(MaxWorkers, MaxWorkers); !strings.Contains(q, "已满") {
		t.Fatalf("quota line when full: %q", q)
	}
	if q := quotaLine(2, MaxWorkers); !strings.Contains(q, fmt.Sprintf("还剩 %d/%d", MaxWorkers-2, MaxWorkers)) {
		t.Fatalf("quota line with room: %q", q)
	}
}

func TestWorkerMaxWorkersConfigurable(t *testing.T) {
	mgr, svc := newTestWorkerEnv(t)
	base := mustSession(t, mgr, "base")
	svc.SetMaxWorkers(3)
	for i := 1; i <= 2; i++ {
		if _, err := svc.Create(fmt.Sprintf("cfg-%d", i), "", base.WorkDir(), ""); err != nil {
			t.Fatalf("create #%d: %v", i, err)
		}
	}
	if _, err := svc.Create("cfg-overflow", "", base.WorkDir(), ""); err == nil {
		t.Fatal("worker beyond configured cap should be refused")
	}
	out := svc.ToolAPIFor(base.ID()).List()
	if !strings.Contains(out, "worker 名额 3/3") {
		t.Fatalf("list with configured cap: %q", out)
	}
	svc.SetMaxWorkers(8)
	if _, err := svc.Create("cfg-extra", "", base.WorkDir(), ""); err != nil {
		t.Fatalf("create after raising cap: %v", err)
	}
	svc.SetMaxWorkers(0)
	if n := svc.maxLimit(); n != MaxWorkers {
		t.Fatalf("invalid cap should fall back to default, got %d", n)
	}
}

func TestWorkerRename(t *testing.T) {
	mgr, svc := newTestWorkerEnv(t)
	a := mustSession(t, mgr, "会话A")
	w, err := svc.Create("gpu-bench", "跑 GPU 推理基准", a.WorkDir(), "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := svc.Join(a.ID(), w.WorkerID); err != nil {
		t.Fatalf("Join: %v", err)
	}
	if err := svc.Rename(w.WorkerID, "显卡推理基准"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	rec, err := svc.Get(w.WorkerID)
	if err != nil || rec == nil || rec.Name != "显卡推理基准" {
		t.Fatalf("the row kept its old name: %+v (%v)", rec, err)
	}
	if rec.WorkDir != w.WorkDir {
		t.Fatalf("renaming must not move the workspace: %q -> %q", w.WorkDir, rec.WorkDir)
	}
	if _, name, dir := a.WorkerSnapshot(); name != "显卡推理基准" || dir != w.WorkDir {
		t.Fatalf("the session label was not relabeled: name=%q dir=%q", name, dir)
	}
	info := svc.ToolAPIFor(a.ID()).WorkerInfo()
	if !strings.Contains(info, "本会话属于 worker「显卡推理基准」") {
		t.Fatalf("the session still reports the old label: %q", info)
	}
	other, err := mgr.CreateSessionRecord("会话B", "build", a.WorkDir(), nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord: %v", err)
	}
	if _, err := svc.Join(other.ID(), w.WorkerID); err != nil {
		t.Fatalf("Join(2nd): %v", err)
	}
	if err := svc.Rename(w.WorkerID, "推理基准 v2"); err != nil {
		t.Fatalf("Rename #2: %v", err)
	}
	sess, err := mgr.Get(other.ID())
	if err != nil || sess == nil {
		t.Fatalf("Get: %v", err)
	}
	if _, name, _ := sess.WorkerSnapshot(); name != "推理基准 v2" {
		t.Fatalf("the second session kept the old label: %q", name)
	}
	if err := svc.Rename(w.WorkerID, "  "); err == nil {
		t.Fatal("an empty name was accepted")
	}
	if err := svc.Rename(w.WorkerID, strings.Repeat("长", MaxWorkerNameRunes+1)); err == nil {
		t.Fatal("an oversized name was accepted")
	}
	if _, err := svc.Create("别的线", "", a.WorkDir(), ""); err != nil {
		t.Fatalf("Create(2): %v", err)
	}
	if err := svc.Rename(w.WorkerID, "别的线"); err == nil {
		t.Fatal("a duplicate name was accepted")
	}
	if err := svc.Rename(WorkerOtherID, "改名试试"); err == nil {
		t.Fatal("the fixed 其他 worker was renamed")
	}
	if err := svc.Rename(WorkerArchivedID, "改名试试"); err == nil {
		t.Fatal("a built-in bucket was renamed")
	}
	if err := svc.Rename(w.WorkerID, "a/b"); err == nil {
		t.Fatal("a name with a path separator was accepted")
	}
	if err := svc.Rename(w.WorkerID, "推理基准 v2"); err != nil {
		t.Fatalf("renaming to the same name should be silent: %v", err)
	}
}
