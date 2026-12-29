package session

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/user/mini_code/config"
	"github.com/user/mini_code/provider"
)

type recordedSubagentRequest struct {
	isRoot bool
	role   string
	tools  map[string]bool
	texts  []string
}

// TestSubagentCollaborationEndToEnd drives the real Session.Prompt ->
// AgentLoop -> ToolRegistry -> SubagentService -> child Session.Prompt chain
// against a fake OpenAI-compatible streaming endpoint. It verifies that a
// parent model can delegate with the `subagent` tool, that the child runs its
// own model loop and settles, that the settlement notice is injected into the
// parent loop via `wait_agent`, that `list_agents` shows the child path, and
// that `send_message` wakes an idle child for a follow-up turn whose result is
// delivered back to the parent.
func TestSubagentCollaborationEndToEnd(t *testing.T) {
	var (
		mu             sync.Mutex
		rootCalls      int
		childCalls     int
		recorded       []recordedSubagentRequest
		handlerFailure string
	)

	fail := func(format string, args ...any) {
		mu.Lock()
		if handlerFailure == "" {
			handlerFailure = fmt.Sprintf(format, args...)
		}
		mu.Unlock()
	}

	reply := func(w http.ResponseWriter, content string) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSEChunk(w, fmt.Sprintf(`{"choices":[{"delta":{"content":%q},"finish_reason":"stop"}]}`, content))
		w.Write([]byte("data: [DONE]\n\n"))
	}
	callTool := func(w http.ResponseWriter, id, name string, args map[string]any) {
		raw, err := json.Marshal(args)
		if err != nil {
			fail("marshal tool args: %v", err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSEChunk(w, fmt.Sprintf(
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]},"finish_reason":"tool_calls"}]}`,
			id, name, string(raw)))
		w.Write([]byte("data: [DONE]\n\n"))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			fail("decode request: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		toolNames := map[string]bool{}
		for _, tl := range req.Tools {
			toolNames[tl.Function.Name] = true
		}
		texts := make([]string, 0, len(req.Messages))
		firstUser := ""
		for i, m := range req.Messages {
			text := rawTextContent(m.Content)
			if i == 1 && m.Role == "user" && firstUser == "" {
				firstUser = text
			}
			texts = append(texts, m.Role+": "+text)
		}
		isRoot := strings.Contains(firstUser, "Please delegate the review")

		mu.Lock()
		rec := recordedSubagentRequest{isRoot: isRoot, tools: toolNames, texts: append([]string(nil), texts...)}
		recorded = append(recorded, rec)
		var n int
		if isRoot {
			rootCalls++
			n = rootCalls
		} else {
			childCalls++
			n = childCalls
		}
		mu.Unlock()

		if !isRoot {
			switch n {
			case 1:
				reply(w, "CHILD_RESULT: reviewed 3 files")
			case 2:
				reply(w, "CHILD_FOLLOWUP: all tests pass")
			default:
				fail("unexpected child request #%d", n)
				reply(w, "unexpected")
			}
			return
		}

		switch n {
		case 1:
			callTool(w, "call_subagent_1", "subagent", map[string]any{
				"name":        "reviewer",
				"description": "review the patch",
				"prompt":      "Review the patch and report findings",
				"role":        "work",
			})
		case 2:
			callTool(w, "call_wait_1", "wait_agent", map[string]any{"timeout_ms": 10000})
		case 3:
			callTool(w, "call_list_1", "list_agents", map[string]any{})
		case 4:
			callTool(w, "call_send_1", "send_message", map[string]any{
				"agent":   "reviewer",
				"message": "please double-check the tests",
			})
		case 5:
			callTool(w, "call_wait_2", "wait_agent", map[string]any{"timeout_ms": 10000})
		case 6:
			reply(w, "PARENT_FINAL: review complete")
		default:
			fail("unexpected root request #%d", n)
			reply(w, "unexpected")
		}
	}))
	defer srv.Close()

	client, err := provider.NewModelClient(config.ModelConfig{
		Provider:      "vllm",
		BaseURL:       srv.URL,
		APIKey:        "test",
		ModelName:     "test-model",
		MaxTokens:     100,
		ContextWindow: 8192,
	})
	if err != nil {
		t.Fatalf("NewModelClient: %v", err)
	}
	defer client.Close()

	mgr, err := NewSessionManager(client, t.TempDir()+"/agent.db")
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	defer mgr.Close()
	mgr.SetCompactionEnabled(false)

	svc := NewSubagentService(mgr)
	mgr.SetSubagents(svc)

	root, err := mgr.CreateSessionRecord("root task", "build", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	content, _, err := root.Prompt(ctx, "Please delegate the review to a reviewer sub-agent and wait for its result.", nil, 12)
	if err != nil {
		t.Fatalf("root.Prompt: %v", err)
	}
	if content != "PARENT_FINAL: review complete" {
		t.Fatalf("root final content = %q", content)
	}

	mu.Lock()
	failure := handlerFailure
	recordedCopy := append([]recordedSubagentRequest(nil), recorded...)
	rootTotal, childTotal := rootCalls, childCalls
	mu.Unlock()
	if failure != "" {
		t.Fatalf("fake server: %s", failure)
	}
	if rootTotal != 6 || childTotal != 2 {
		t.Fatalf("requests: root=%d child=%d, want root=6 child=2", rootTotal, childTotal)
	}

	// Root tool surface must expose the multi-agent control tools.
	rootReq1 := findRecordedRoot(recordedCopy, 0)
	if rootReq1 == nil {
		t.Fatal("missing first root request")
	}
	for _, name := range []string{"subagent", "subagent_fork", "send_message", "list_agents", "interrupt_agent", "wait_agent"} {
		if !rootReq1.tools[name] {
			t.Errorf("root request tools missing %q; got %v", name, keysOf(rootReq1.tools))
		}
	}

	// Root request 3 (after wait_agent) must carry the injected settlement
	// notice with the child's real final answer.
	rootReq3 := findRecordedRoot(recordedCopy, 2)
	if rootReq3 == nil {
		t.Fatal("missing third root request")
	}
	req3Text := strings.Join(rootReq3.texts, "\n")
	for _, want := range []string{
		`<agent name="reviewer" state="completed" role="work">`,
		"CHILD_RESULT: reviewed 3 files",
	} {
		if !strings.Contains(req3Text, want) {
			t.Errorf("root request 3 missing %q;\n%s", want, req3Text)
		}
	}

	// The list_agents result on root request 4 must show the child path.
	rootReq4 := findRecordedRoot(recordedCopy, 3)
	if rootReq4 == nil {
		t.Fatal("missing fourth root request")
	}
	req4Text := strings.Join(rootReq4.texts, "\n")
	if !strings.Contains(req4Text, "- reviewer  [inactive]") || !strings.Contains(req4Text, `"review the patch"`) {
		t.Errorf("list_agents result missing reviewer row;\n%s", req4Text)
	}

	// The send_message result on root request 5 must confirm the wake.
	rootReq5 := findRecordedRoot(recordedCopy, 4)
	if rootReq5 == nil {
		t.Fatal("missing fifth root request")
	}
	if text := strings.Join(rootReq5.texts, "\n"); !strings.Contains(text, `Woke "reviewer" with this message`) {
		t.Errorf("send_message result missing wake confirmation;\n%s", text)
	}

	// Root request 6 must carry the follow-up settlement from the woken child.
	rootReq6 := findRecordedRoot(recordedCopy, 5)
	if rootReq6 == nil {
		t.Fatal("missing sixth root request")
	}
	if text := strings.Join(rootReq6.texts, "\n"); !strings.Contains(text, "CHILD_FOLLOWUP: all tests pass") {
		t.Errorf("root request 6 missing follow-up result;\n%s", text)
	}

	// The child must have run its own real loop with the worker prompt and
	// tools (no parent conversation).
	var childReqs []recordedSubagentRequest
	for _, r := range recordedCopy {
		if !r.isRoot {
			childReqs = append(childReqs, r)
		}
	}
	if len(childReqs) != 2 {
		t.Fatalf("child requests = %d, want 2", len(childReqs))
	}
	if !childReqs[0].tools["read"] || !childReqs[0].tools["pwsh"] {
		t.Errorf("child request missing worker tools; got %v", keysOf(childReqs[0].tools))
	}
	childFirst := strings.Join(childReqs[0].texts, "\n")
	if !strings.Contains(childFirst, "Review the patch and report findings") {
		t.Errorf("child request missing its goal;\n%s", childFirst)
	}
	if strings.Contains(childFirst, "Please delegate the review") {
		t.Errorf("child request leaked the parent conversation;\n%s", childFirst)
	}
	childSecond := strings.Join(childReqs[1].texts, "\n")
	if !strings.Contains(childSecond, "please double-check the tests") || !strings.Contains(childSecond, "lead") {
		t.Errorf("child follow-up request missing relayed message;\n%s", childSecond)
	}

	// Service view of the tree must match the real execution.
	rows := svc.List(root.ID())
	if len(rows) != 1 {
		t.Fatalf("svc.List rows = %+v, want 1 reviewer row", rows)
	}
	row := rows[0]
	if row.Path != "reviewer" || row.Name != "reviewer" || row.Role != "work" ||
		row.Description != "review the patch" || row.Status != "completed" ||
		!strings.Contains(row.Result, "CHILD_FOLLOWUP: all tests pass") {
		t.Errorf("unexpected agent row: %+v", row)
	}
	if row.ID == "" || row.ID == root.ID() {
		t.Errorf("unexpected child session id: %q", row.ID)
	}
	child, err := mgr.Get(row.ID)
	if err != nil || child == nil {
		t.Fatalf("child session missing: %v", err)
	}
	if child.ParentID() != root.ID() {
		t.Errorf("child parent = %q, want %q", child.ParentID(), root.ID())
	}
	if child.Status() != "completed" {
		t.Errorf("child status = %q, want completed", child.Status())
	}
}

func rawTextContent(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		return b.String()
	}
	return string(raw)
}

func findRecordedRoot(recs []recordedSubagentRequest, zeroBasedIndex int) *recordedSubagentRequest {
	n := 0
	for i := range recs {
		if !recs[i].isRoot {
			continue
		}
		if n == zeroBasedIndex {
			return &recs[i]
		}
		n++
	}
	return nil
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestSubagentNestedDelegationToolsEndToEnd(t *testing.T) {
	t.Setenv("MINICODE_SUBAGENT_MAX_DEPTH", "4")

	var (
		mu             sync.Mutex
		rootCalls      int
		reviewerCalls  int
		checkerCalls   int
		recorded       []recordedSubagentRequest
		handlerFailure string
		rootPrompt     = "ROOT_GOAL: delegate the review workflow."
	)
	fail := func(format string, args ...any) {
		mu.Lock()
		if handlerFailure == "" {
			handlerFailure = fmt.Sprintf(format, args...)
		}
		mu.Unlock()
	}
	reply := func(w http.ResponseWriter, content string) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSEChunk(w, fmt.Sprintf(`{"choices":[{"delta":{"content":%q},"finish_reason":"stop"}]}`, content))
		w.Write([]byte("data: [DONE]\n\n"))
	}
	callTool := func(w http.ResponseWriter, id, name string, args map[string]any) {
		raw, err := json.Marshal(args)
		if err != nil {
			fail("marshal tool args: %v", err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSEChunk(w, fmt.Sprintf(
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]},"finish_reason":"tool_calls"}]}`,
			id, name, string(raw)))
		w.Write([]byte("data: [DONE]\n\n"))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := decodeSubagentRequest(w, r, fail)
		if rec == nil {
			return
		}
		firstUser := ""
		if len(rec.texts) > 1 {
			firstUser = strings.TrimPrefix(rec.texts[1], "user: ")
		}
		switch {
		case strings.Contains(firstUser, "CHECKER_GOAL"):
			rec.role = "checker"
		case strings.Contains(firstUser, "ROOT_GOAL"):
			rec.role = "root"
		case strings.Contains(firstUser, "REVIEWER_GOAL"):
			rec.role = "reviewer"
		default:
			fail("unclassified request firstUser=%q", firstUser)
			reply(w, "unexpected")
			return
		}

		mu.Lock()
		recorded = append(recorded, *rec)
		var n int
		switch rec.role {
		case "root":
			rootCalls++
			n = rootCalls
		case "reviewer":
			reviewerCalls++
			n = reviewerCalls
		case "checker":
			checkerCalls++
			n = checkerCalls
		}
		mu.Unlock()

		switch rec.role {
		case "root":
			switch n {
			case 1:
				callTool(w, "call_root_1", "subagent", map[string]any{
					"name": "reviewer", "description": "review the patch",
					"prompt": "REVIEWER_GOAL review the patch", "role": "work",
				})
			case 2:
				callTool(w, "call_root_2", "wait_agent", map[string]any{"timeout_ms": 10000})
			case 3:
				callTool(w, "call_root_3", "list_agents", map[string]any{})
			case 4:
				reply(w, "ROOT_FINAL: nested done")
			default:
				fail("unexpected root call #%d", n)
				reply(w, "unexpected")
			}
		case "reviewer":
			switch n {
			case 1:
				callTool(w, "call_rev_1", "list_agents", map[string]any{})
			case 2:
				callTool(w, "call_rev_2", "subagent", map[string]any{
					"name": "checker", "description": "check edge cases",
					"prompt": "CHECKER_GOAL check edge cases", "role": "work",
				})
			case 3:
				callTool(w, "call_rev_3", "wait_agent", map[string]any{"timeout_ms": 10000})
			case 4:
				reply(w, "REVIEWER_FINAL: checker passed")
			default:
				fail("unexpected reviewer call #%d", n)
				reply(w, "unexpected")
			}
		case "checker":
			if n == 1 {
				reply(w, "CHECKER_FINAL: verified")
			} else {
				fail("unexpected checker call #%d", n)
				reply(w, "unexpected")
			}
		}
	}))
	defer srv.Close()

	client, err := provider.NewModelClient(config.ModelConfig{
		Provider: "vllm", BaseURL: srv.URL, APIKey: "test",
		ModelName: "test-model", MaxTokens: 100, ContextWindow: 8192,
	})
	if err != nil {
		t.Fatalf("NewModelClient: %v", err)
	}
	defer client.Close()
	mgr, err := NewSessionManager(client, t.TempDir()+"/agent.db")
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	defer mgr.Close()
	mgr.SetCompactionEnabled(false)
	svc := NewSubagentService(mgr)
	mgr.SetSubagents(svc)
	root, err := mgr.CreateSessionRecord("root nested task", "build", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	content, _, err := root.Prompt(ctx, rootPrompt, nil, 12)
	if err != nil {
		t.Fatalf("root.Prompt: %v", err)
	}
	if content != "ROOT_FINAL: nested done" {
		t.Fatalf("root final = %q", content)
	}

	mu.Lock()
	failure := handlerFailure
	recs := append([]recordedSubagentRequest(nil), recorded...)
	rc, revc, chc := rootCalls, reviewerCalls, checkerCalls
	mu.Unlock()
	if failure != "" {
		t.Fatalf("fake server: %s", failure)
	}
	if rc != 4 || revc != 4 || chc != 1 {
		t.Fatalf("calls root=%d reviewer=%d checker=%d, want 4/4/1", rc, revc, chc)
	}

	byRole := func(role string, idx int) *recordedSubagentRequest {
		k := 0
		for i := range recs {
			if recs[i].role == role {
				if k == idx {
					return &recs[i]
				}
				k++
			}
		}
		return nil
	}
	rev1 := byRole("reviewer", 0)
	if rev1 == nil {
		t.Fatal("missing reviewer request 1")
	}
	for _, name := range []string{"subagent", "subagent_fork", "send_message", "list_agents", "wait_agent", "interrupt_agent"} {
		if !rev1.tools[name] {
			t.Errorf("reviewer request missing delegation/control tool %q; got %v", name, keysOf(rev1.tools))
		}
	}
	rev2 := byRole("reviewer", 1)
	if rev2 == nil || !strings.Contains(strings.Join(rev2.texts, "\n"), "- reviewer  [running]") {
		t.Errorf("reviewer list_agents result missing running reviewer row: %+v", rev2)
	}
	rev4 := byRole("reviewer", 3)
	if rev4 == nil {
		t.Fatal("missing reviewer request 4")
	}
	for _, want := range []string{`<agent name="checker" state="completed" role="work">`, "CHECKER_FINAL: verified"} {
		if !strings.Contains(strings.Join(rev4.texts, "\n"), want) {
			t.Errorf("reviewer final request missing %q;\n%s", want, strings.Join(rev4.texts, "\n"))
		}
	}
	root4 := byRole("root", 3)
	if root4 == nil {
		t.Fatal("missing root request 4")
	}
	root4Text := strings.Join(root4.texts, "\n")
	for _, want := range []string{"reviewer/checker", "REVIEWER_FINAL: checker passed"} {
		if !strings.Contains(root4Text, want) {
			t.Errorf("root request 4 missing %q;\n%s", want, root4Text)
		}
	}

	rows := svc.List(root.ID())
	got := map[string]string{}
	for _, r := range rows {
		got[r.Path] = r.Status
	}
	if got["reviewer"] != "completed" || got["reviewer/checker"] != "completed" || len(rows) != 2 {
		t.Fatalf("tree rows = %+v, want reviewer and reviewer/checker completed", rows)
	}
}

func TestSubagentCrossBranchAndLeadMessagingEndToEnd(t *testing.T) {
	t.Setenv("MINICODE_SUBAGENT_MAX_DEPTH", "1")

	var (
		mu             sync.Mutex
		rootCalls      int
		fixerCalls     int
		reviewerCalls  int
		recorded       []recordedSubagentRequest
		handlerFailure string
		rootPrompt     = "ROOT_GOAL: launch fixer and reviewer."
	)
	fail := func(format string, args ...any) {
		mu.Lock()
		if handlerFailure == "" {
			handlerFailure = fmt.Sprintf(format, args...)
		}
		mu.Unlock()
	}
	reply := func(w http.ResponseWriter, content string) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSEChunk(w, fmt.Sprintf(`{"choices":[{"delta":{"content":%q},"finish_reason":"stop"}]}`, content))
		w.Write([]byte("data: [DONE]\n\n"))
	}
	callTool := func(w http.ResponseWriter, id, name string, args map[string]any) {
		raw, err := json.Marshal(args)
		if err != nil {
			fail("marshal tool args: %v", err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSEChunk(w, fmt.Sprintf(
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]},"finish_reason":"tool_calls"}]}`,
			id, name, string(raw)))
		w.Write([]byte("data: [DONE]\n\n"))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := decodeSubagentRequest(w, r, fail)
		if rec == nil {
			return
		}
		firstUser := ""
		if len(rec.texts) > 1 {
			firstUser = strings.TrimPrefix(rec.texts[1], "user: ")
		}
		switch {
		case strings.Contains(firstUser, "ROOT_GOAL"):
			rec.role = "root"
		case strings.Contains(firstUser, "FIXER_GOAL"):
			rec.role = "fixer"
		case strings.Contains(firstUser, "REVIEWER_GOAL"):
			rec.role = "reviewer"
		default:
			fail("unclassified request firstUser=%q", firstUser)
			reply(w, "unexpected")
			return
		}

		mu.Lock()
		recorded = append(recorded, *rec)
		var n int
		switch rec.role {
		case "root":
			rootCalls++
			n = rootCalls
		case "fixer":
			fixerCalls++
			n = fixerCalls
		case "reviewer":
			reviewerCalls++
			n = reviewerCalls
		}
		mu.Unlock()

		allText := strings.Join(rec.texts, "\n")
		switch rec.role {
		case "root":
			switch n {
			case 1:
				callTool(w, "call_root_fixer", "subagent", map[string]any{
					"name": "fixer", "description": "fix the issue",
					"prompt": "FIXER_GOAL fix the reported issue", "role": "work",
				})
			case 2:
				callTool(w, "call_root_reviewer", "subagent", map[string]any{
					"name": "reviewer", "description": "review the patch",
					"prompt": "REVIEWER_GOAL review the patch", "role": "work",
				})
			default:
				if strings.Contains(allText, "LEAD_REPORT_MARKER") &&
					strings.Contains(allText, "FIXER_DONE_MARKER") &&
					strings.Contains(allText, "REVIEWER_DONE_MARKER") {
					reply(w, "ROOT_FINAL: collaboration complete")
					return
				}
				callTool(w, fmt.Sprintf("call_root_wait_%d", n), "wait_agent", map[string]any{"timeout_ms": 10000})
			}
		case "fixer":
			if n == 1 {
				callTool(w, "call_fixer_wait", "wait_agent", map[string]any{"timeout_ms": 10000})
				return
			}
			if !strings.Contains(allText, "CROSS_BRANCH_PING") {
				fail("fixer request #%d missing cross-branch message;\n%s", n, allText)
			}
			reply(w, "FIXER_DONE_MARKER: handled ping")
		case "reviewer":
			switch n {
			case 1:
				callTool(w, "call_rev_to_fixer", "send_message", map[string]any{
					"agent": "fixer", "message": "CROSS_BRANCH_PING: edge case found",
				})
			case 2:
				callTool(w, "call_rev_to_lead", "send_message", map[string]any{
					"agent": "lead", "message": "LEAD_REPORT_MARKER: reviewer found an issue",
				})
			case 3:
				reply(w, "REVIEWER_DONE_MARKER: review complete")
			default:
				fail("unexpected reviewer call #%d", n)
				reply(w, "unexpected")
			}
		}
	}))
	defer srv.Close()

	client, err := provider.NewModelClient(config.ModelConfig{
		Provider: "vllm", BaseURL: srv.URL, APIKey: "test",
		ModelName: "test-model", MaxTokens: 100, ContextWindow: 8192,
	})
	if err != nil {
		t.Fatalf("NewModelClient: %v", err)
	}
	defer client.Close()
	mgr, err := NewSessionManager(client, t.TempDir()+"/agent.db")
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	defer mgr.Close()
	mgr.SetCompactionEnabled(false)
	svc := NewSubagentService(mgr)
	mgr.SetSubagents(svc)
	root, err := mgr.CreateSessionRecord("root collab task", "build", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	content, _, err := root.Prompt(ctx, rootPrompt, nil, 12)
	if err != nil {
		t.Fatalf("root.Prompt: %v", err)
	}
	if content != "ROOT_FINAL: collaboration complete" {
		t.Fatalf("root final = %q", content)
	}

	mu.Lock()
	failure := handlerFailure
	recs := append([]recordedSubagentRequest(nil), recorded...)
	rootTotal, fx, rv := rootCalls, fixerCalls, reviewerCalls
	mu.Unlock()
	if failure != "" {
		t.Fatalf("fake server: %s", failure)
	}
	if rootTotal < 3 || fx < 2 || rv != 3 {
		t.Fatalf("calls root=%d fixer=%d reviewer=%d, want root>=3 fixer>=2 reviewer=3", rootTotal, fx, rv)
	}

	var rootFinal *recordedSubagentRequest
	var fixerReqs, reviewerReqs []recordedSubagentRequest
	for i := range recs {
		switch recs[i].role {
		case "root":
			rootFinal = &recs[i]
		case "fixer":
			fixerReqs = append(fixerReqs, recs[i])
		case "reviewer":
			reviewerReqs = append(reviewerReqs, recs[i])
		}
	}
	if rootFinal == nil {
		t.Fatal("missing root final request")
	}
	finalText := strings.Join(rootFinal.texts, "\n")
	for _, want := range []string{
		`sent you a message:`,
		"LEAD_REPORT_MARKER: reviewer found an issue",
		`<agent name="fixer" state="completed" role="work">`,
		"FIXER_DONE_MARKER: handled ping",
		`<agent name="reviewer" state="completed" role="work">`,
		"REVIEWER_DONE_MARKER: review complete",
	} {
		if !strings.Contains(finalText, want) {
			t.Errorf("root final request missing %q;\n%s", want, finalText)
		}
	}
	if len(fixerReqs) < 2 {
		t.Fatalf("fixer requests = %d, want >= 2", len(fixerReqs))
	}
	fixerSecond := strings.Join(fixerReqs[1].texts, "\n")
	for _, want := range []string{`Agent "reviewer" sent you a message:`, "CROSS_BRANCH_PING: edge case found"} {
		if !strings.Contains(fixerSecond, want) {
			t.Errorf("fixer follow-up request missing %q;\n%s", want, fixerSecond)
		}
	}
	if len(reviewerReqs) != 3 {
		t.Fatalf("reviewer requests = %d, want 3", len(reviewerReqs))
	}
	for _, r := range []recordedSubagentRequest{fixerReqs[0], reviewerReqs[0]} {
		for _, name := range []string{"send_message", "list_agents", "wait_agent", "interrupt_agent"} {
			if !r.tools[name] {
				t.Errorf("depth-1 sub-agent missing control tool %q; got %v", name, keysOf(r.tools))
			}
		}
		if r.tools["subagent"] || r.tools["subagent_fork"] {
			t.Errorf("depth-1 sub-agent must not get delegation tools at default maxDepth=1; got %v", keysOf(r.tools))
		}
	}

	rows := svc.List(root.ID())
	status := map[string]string{}
	for _, row := range rows {
		status[row.Path] = row.Status
	}
	if len(rows) != 2 || status["fixer"] != "completed" || status["reviewer"] != "completed" {
		t.Fatalf("tree rows = %+v, want fixer and reviewer completed", rows)
	}
}

func TestSubagentInterruptToolEndToEnd(t *testing.T) {
	var (
		mu             sync.Mutex
		rootCalls      int
		recorded       []recordedSubagentRequest
		handlerFailure string
	)
	slowStarted := make(chan struct{}, 1)
	fail := func(format string, args ...any) {
		mu.Lock()
		if handlerFailure == "" {
			handlerFailure = fmt.Sprintf(format, args...)
		}
		mu.Unlock()
	}
	reply := func(w http.ResponseWriter, content string) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSEChunk(w, fmt.Sprintf(`{"choices":[{"delta":{"content":%q},"finish_reason":"stop"}]}`, content))
		w.Write([]byte("data: [DONE]\n\n"))
	}
	callTool := func(w http.ResponseWriter, id, name string, args map[string]any) {
		raw, err := json.Marshal(args)
		if err != nil {
			fail("marshal tool args: %v", err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSEChunk(w, fmt.Sprintf(
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]},"finish_reason":"tool_calls"}]}`,
			id, name, string(raw)))
		w.Write([]byte("data: [DONE]\n\n"))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := decodeSubagentRequest(w, r, fail)
		if rec == nil {
			return
		}
		firstUser := ""
		if len(rec.texts) > 1 {
			firstUser = strings.TrimPrefix(rec.texts[1], "user: ")
		}
		if strings.Contains(firstUser, "SLOW_GOAL") {
			rec.role = "slow"
		} else if strings.Contains(firstUser, "ROOT_GOAL") {
			rec.role = "root"
		} else {
			fail("unclassified request firstUser=%q", firstUser)
			reply(w, "unexpected")
			return
		}
		if rec.role == "slow" {
			// Hold the child's model turn open until interrupt_agent cancels
			// the child's run context.
			select {
			case slowStarted <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				fail("slow child request was not cancelled by interrupt_agent")
			}
			return
		}

		mu.Lock()
		recorded = append(recorded, *rec)
		rootCalls++
		n := rootCalls
		mu.Unlock()

		switch n {
		case 1:
			callTool(w, "call_root_slow", "subagent", map[string]any{
				"name": "slow", "description": "slow background task",
				"prompt": "SLOW_GOAL wait until interrupted", "role": "work",
			})
		case 2:
			select {
			case <-slowStarted:
			case <-time.After(3 * time.Second):
				fail("slow child never started its model request")
			}
			callTool(w, "call_root_interrupt", "interrupt_agent", map[string]any{"agent": "slow"})
		case 3:
			callTool(w, "call_root_wait", "wait_agent", map[string]any{"timeout_ms": 10000})
		case 4:
			reply(w, "ROOT_FINAL: interrupted")
		default:
			fail("unexpected root call #%d", n)
			reply(w, "unexpected")
		}
	}))
	defer srv.Close()

	client, err := provider.NewModelClient(config.ModelConfig{
		Provider: "vllm", BaseURL: srv.URL, APIKey: "test",
		ModelName: "test-model", MaxTokens: 100, ContextWindow: 8192,
	})
	if err != nil {
		t.Fatalf("NewModelClient: %v", err)
	}
	defer client.Close()
	mgr, err := NewSessionManager(client, t.TempDir()+"/agent.db")
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	defer mgr.Close()
	mgr.SetCompactionEnabled(false)
	svc := NewSubagentService(mgr)
	mgr.SetSubagents(svc)
	root, err := mgr.CreateSessionRecord("root interrupt task", "build", t.TempDir(), nil)
	if err != nil {
		t.Fatalf("CreateSessionRecord: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	content, _, err := root.Prompt(ctx, "ROOT_GOAL: spawn a slow agent and interrupt it.", nil, 12)
	if err != nil {
		t.Fatalf("root.Prompt: %v", err)
	}
	if content != "ROOT_FINAL: interrupted" {
		t.Fatalf("root final = %q", content)
	}

	mu.Lock()
	failure := handlerFailure
	recs := append([]recordedSubagentRequest(nil), recorded...)
	total := rootCalls
	mu.Unlock()
	if failure != "" {
		t.Fatalf("fake server: %s", failure)
	}
	if total != 4 {
		t.Fatalf("root calls = %d, want 4", total)
	}
	rootReq := func(idx int) *recordedSubagentRequest {
		if idx < 0 || idx >= len(recs) {
			return nil
		}
		return &recs[idx]
	}
	if r3 := rootReq(2); r3 == nil || !strings.Contains(strings.Join(r3.texts, "\n"), `Interrupt requested for agent "slow"`) {
		t.Errorf("root request 3 missing interrupt confirmation: %+v", r3)
	}
	r4 := rootReq(3)
	if r4 == nil {
		t.Fatal("missing root request 4")
	}
	r4Text := strings.Join(r4.texts, "\n")
	for _, want := range []string{
		`<agent name="slow" state="canceled" role="work">`,
		"It was stopped before finishing.",
	} {
		if !strings.Contains(r4Text, want) {
			t.Errorf("root final request missing %q;\n%s", want, r4Text)
		}
	}

	rows := svc.List(root.ID())
	if len(rows) != 1 || rows[0].Path != "slow" || rows[0].Status != "canceled" {
		t.Fatalf("tree rows = %+v, want one canceled slow row", rows)
	}
}

func decodeSubagentRequest(w http.ResponseWriter, r *http.Request, fail func(string, ...any)) *recordedSubagentRequest {
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail("decode request: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return nil
	}
	toolNames := map[string]bool{}
	for _, tl := range req.Tools {
		toolNames[tl.Function.Name] = true
	}
	texts := make([]string, 0, len(req.Messages))
	for _, m := range req.Messages {
		texts = append(texts, m.Role+": "+rawTextContent(m.Content))
	}
	return &recordedSubagentRequest{tools: toolNames, texts: texts}
}
