package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeOmniEngine is just enough HTTP surface for the original-session tools.
type fakeOmniEngine struct {
	mu           sync.Mutex
	active       bool
	seq          int
	token        string
	started      map[string]any
	act          map[string]any
	actCount     int
	treeBody     map[string]any
	elementBody  map[string]any
	treeCalls    int
	elementCalls int
	treeCode     string
	treeErr      string
	elementCode  string
	elementErr   string
	truncated    bool
}

func (f *fakeOmniEngine) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/live/session/start":
		_ = json.NewDecoder(r.Body).Decode(&f.started)
		f.active = true
		if f.seq == 0 {
			f.seq = 7
			f.token = "1766000000.125"
		}
		_, _ = w.Write([]byte(`{"ok":true,"session_id":"omni-test","input_mode":"background"}`))
	case "/live/session/state":
		stream := map[string]any{
			"ready": f.active, "screen": false, "frame": []int{640, 480},
			"snapshot_ts": 1766000000.125, "snapshot_seq": f.seq,
			"input_mode": "background", "capture_backend": "wgc", "grid": true,
			"window": map[string]any{"hwnd": 123, "title": "Fake App", "proc": "fake.exe",
				"w": 640, "h": 480, "rect": []int{10, 20, 650, 500}},
		}
		out := map[string]any{"ok": true, "active": f.active,
			"link": map[string]any{"connected": true}}
		if f.active {
			out["stream"] = stream
		} else {
			out["stream"] = nil
		}
		_ = json.NewEncoder(w).Encode(out)
	case "/live/session/frame":
		if !f.active {
			http.Error(w, `{"ok":false,"error":"no session frame"}`, 404)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("X-Omni-Snapshot-Ts", f.token)
		w.Header().Set("X-Omni-Snapshot-Seq", jsonInt(f.seq))
		w.Header().Set("X-Omni-Frame-Width", "640")
		w.Header().Set("X-Omni-Frame-Height", "480")
		w.Header().Set("X-Omni-Window-Rect", "10,20,650,500")
		w.Header().Set("X-Omni-Window-Hwnd", "123")
		w.Header().Set("X-Omni-Input-Mode", "background")
		w.Header().Set("X-Omni-Capture-Backend", "wgc")
		_, _ = w.Write([]byte(strings.Repeat("\xff\xd8\xff", 100)))
	case "/live/session/tree":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body == nil {
			body = map[string]any{}
		}
		f.treeBody = body
		f.treeCalls++
		if f.treeCode != "" {
			out := map[string]any{"ok": false, "error": f.treeErr, "error_code": f.treeCode}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		details, _ := body["details"].(bool)
		out := map[string]any{
			"ok": true, "tree_id": "ax-test1", "hwnd": 123,
			"window": map[string]any{"hwnd": 123, "title": "Fake App", "proc": "fake.exe",
				"rect": []int{10, 20, 650, 500}},
			"text":          "e1 Window \"Fake App\"\n  e2 Button \"OK\" auto=okBtn\n  e3 Edit auto=nameBox",
			"element_count": 3, "truncated": f.truncated, "details": details,
			"max_depth": 3, "max_elements": 50, "capture_ms": 7, "input_mode": "background",
		}
		_ = json.NewEncoder(w).Encode(out)
	case "/live/session/element":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body == nil {
			body = map[string]any{}
		}
		f.elementBody = body
		f.elementCalls++
		if f.elementCode != "" {
			out := map[string]any{"ok": false, "error": f.elementErr, "error_code": f.elementCode,
				"tree_id": "ax-test1", "element_id": body["element_id"], "op": body["op"]}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		op, _ := body["op"].(string)
		action := "invoke"
		if op == "set_value" {
			action = "value"
		}
		out := map[string]any{
			"ok": true, "executed": true, "tree_id": "ax-test1",
			"element_id": body["element_id"], "op": op, "action": action,
			"element":    map[string]any{"id": body["element_id"], "type": "Button", "name": "OK"},
			"window":     map[string]any{"title": "Fake App", "proc": "fake.exe"},
			"input_mode": "background", "exec_ms": 4,
		}
		_ = json.NewEncoder(w).Encode(out)
	case "/live/session/act":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.act = body
		f.actCount++
		if body["snapshot_ts"] != f.token {
			_, _ = w.Write([]byte(`{"ok":false,"error":"snapshot stale"}`))
			return
		}
		f.seq++
		f.token = "1766000001.500"
		_, _ = w.Write([]byte(`{"ok":true,"executed":true,"dispatched":true,"action":"click","snapshot_seq":7}`))
	case "/live/session/stop":
		f.active = false
		_, _ = w.Write([]byte(`{"ok":true}`))
	default:
		http.NotFound(w, r)
	}
}

func jsonInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestOmniLookAndActEmbedScreenshotInContext(t *testing.T) {
	fake := &fakeOmniEngine{}
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer srv.Close()
	t.Setenv("OMNI_ENGINE_URL", srv.URL)

	look := NewOmniLookTool()
	res, err := look.Execute(context.Background(), map[string]any{"hwnd": float64(123), "max_side": float64(640)})
	if err != nil {
		t.Fatal(err)
	}
	if !res.HasMultimodal() || len(res.Parts) != 2 {
		t.Fatalf("look must return text + screenshot parts, got %#v", res)
	}
	if res.Parts[1].Type != "image_url" || res.Parts[1].ImageURL == nil ||
		!strings.HasPrefix(res.Parts[1].ImageURL.URL, "data:image/jpeg;base64,") {
		t.Fatalf("look image part is not an inline JPEG: %#v", res.Parts[1])
	}
	text := res.Parts[0].Text
	const marker = "Snapshot token: "
	at := strings.Index(text, marker)
	if at < 0 {
		t.Fatalf("look text missing token: %s", text)
	}
	token := strings.SplitN(text[at+len(marker):], "\n", 2)[0]
	if token != "1766000000.125" {
		t.Fatalf("token = %q", token)
	}
	if !strings.Contains(text, `capture backend "wgc"`) {
		t.Fatalf("look text did not use the frame's backend header: %s", text)
	}
	fake.mu.Lock()
	if got := fake.started["allow_system_input"]; got != false {
		t.Fatalf("look must force allow_system_input=false, got %#v", got)
	}
	if got := fake.started["grid"]; got != true {
		t.Fatalf("look must paint the coordinate grid, got %#v", got)
	}
	fake.mu.Unlock()

	act := NewOmniActTool()
	res2, err := act.Execute(context.Background(), map[string]any{
		"snapshot_token": token, "action": "click", "x": float64(320), "y": float64(240),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res2.HasMultimodal() || len(res2.Parts) != 2 {
		t.Fatalf("act must return the next screenshot in this context, got %#v", res2)
	}
	if !strings.Contains(res2.Parts[0].Text, "Next snapshot token: 1766000001.500") {
		t.Fatalf("act text did not carry the new token: %s", res2.Parts[0].Text)
	}
	fake.mu.Lock()
	body := fake.act
	fake.mu.Unlock()
	if body["snapshot_ts"] != token {
		t.Fatalf("act forwarded snapshot token %#v, want %q", body["snapshot_ts"], token)
	}
	inner, _ := body["action"].(map[string]any)
	if inner["action"] != "click" || inner["x"] != float64(320) || inner["y"] != float64(240) {
		t.Fatalf("act action body = %#v", inner)
	}

	// repeat is forwarded for a key batch; it is optional and absent by default.
	const nextMarker = "Next snapshot token: "
	nextAt := strings.Index(res2.Parts[0].Text, nextMarker)
	if nextAt < 0 {
		t.Fatalf("act text did not carry the next token: %s", res2.Parts[0].Text)
	}
	nextToken := strings.SplitN(res2.Parts[0].Text[nextAt+len(nextMarker):], "\n", 2)[0]
	res3, err := act.Execute(context.Background(), map[string]any{
		"snapshot_token": nextToken,
		"action":         "key", "key": "Up", "repeat": float64(3),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res3.HasMultimodal() {
		t.Fatalf("repeat act did not return the next screenshot: %#v", res3)
	}
	fake.mu.Lock()
	repeatBody := fake.act
	fake.mu.Unlock()
	repeatInner, _ := repeatBody["action"].(map[string]any)
	if repeatInner["repeat"] != float64(3) || repeatInner["key"] != "Up" {
		t.Fatalf("repeat action body = %#v", repeatInner)
	}
}

func TestOmniActRequiresTokenAndDoesNotSupportSystemMode(t *testing.T) {
	act := NewOmniActTool()
	res, err := act.Execute(context.Background(), map[string]any{"action": "click", "x": 1.0, "y": 2.0})
	if err != nil {
		t.Fatal(err)
	}
	if res.HasMultimodal() || !strings.Contains(res.Text, "missing snapshot_token") {
		t.Fatalf("missing token should be a text error, got %#v", res)
	}
	seen := map[string]bool{}
	for _, tool := range OmniTools() {
		if seen[tool.Name()] {
			t.Fatalf("duplicate Omni tool %s", tool.Name())
		}
		seen[tool.Name()] = true
	}
	for _, name := range []string{"omni_windows", "omni_look", "omni_act", "omni_tree", "omni_element", "omni_stop"} {
		if !seen[name] {
			t.Fatalf("missing %s", name)
		}
	}
}

func TestOmniTreeAndElementForwarding(t *testing.T) {
	fake := &fakeOmniEngine{}
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer srv.Close()
	t.Setenv("OMNI_ENGINE_URL", srv.URL)

	tree := NewOmniTreeTool()
	res, err := tree.Execute(context.Background(), map[string]any{
		"max_depth": float64(3), "max_elements": float64(50), "details": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.HasMultimodal() {
		t.Fatalf("omni_tree must return text only (no image tokens), got %#v", res)
	}
	text := res.Text
	for _, want := range []string{
		"tree_id: ax-test1",
		"elements: 3 (max_depth=3, max_elements=50, details=true, capture 7 ms)",
		`e1 Window "Fake App"`,
		`e2 Button "OK" auto=okBtn`,
		"omni_element",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("tree output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Pass details=true") {
		t.Fatalf("details=true must not tell the model to pass details=true: %s", text)
	}
	fake.mu.Lock()
	tb := fake.treeBody
	if tb["max_depth"] != float64(3) || tb["max_elements"] != float64(50) || tb["details"] != true {
		t.Fatalf("tree body forwarded = %#v", tb)
	}
	if fake.treeCalls != 1 {
		t.Fatalf("treeCalls = %d", fake.treeCalls)
	}
	fake.mu.Unlock()

	el := NewOmniElementTool()
	res2, err := el.Execute(context.Background(), map[string]any{
		"element_id": "e2", "tree_id": "ax-test1", "op": "invoke",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res2.HasMultimodal() {
		t.Fatalf("omni_element returns text only, got %#v", res2)
	}
	for _, want := range []string{
		"omni_element succeeded: e2 (Button \"OK\") op=invoke via UIA pattern invoke in 4 ms",
		"window \"Fake App\"",
		"Snapshot consumed",
	} {
		if !strings.Contains(res2.Text, want) {
			t.Fatalf("element output missing %q:\n%s", want, res2.Text)
		}
	}
	fake.mu.Lock()
	eb := fake.elementBody
	if eb["element_id"] != "e2" || eb["tree_id"] != "ax-test1" || eb["op"] != "invoke" {
		t.Fatalf("element body forwarded = %#v", eb)
	}
	if _, has := eb["text"]; has {
		t.Fatalf("invoke must not forward text: %#v", eb)
	}
	fake.mu.Unlock()

	// set_value forwards text, including an explicitly empty string.
	res3, err := el.Execute(context.Background(), map[string]any{
		"element_id": "e3", "op": "set_value", "text": "hello world",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res3.Text, "via UIA pattern value") {
		t.Fatalf("set_value output = %s", res3.Text)
	}
	fake.mu.Lock()
	eb = fake.elementBody
	if eb["op"] != "set_value" || eb["text"] != "hello world" {
		t.Fatalf("set_value body = %#v", eb)
	}
	if _, has := eb["tree_id"]; has {
		t.Fatalf("absent tree_id must not be forwarded: %#v", eb)
	}
	fake.mu.Unlock()
	if _, err := el.Execute(context.Background(), map[string]any{
		"element_id": "e3", "op": "set_value", "text": "",
	}); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	if v, has := fake.elementBody["text"]; !has || v != "" {
		t.Fatalf("empty set_value text must be forwarded as an empty string: %#v", fake.elementBody)
	}
	fake.mu.Unlock()
}

func TestOmniTreeAndElementValidationAndErrors(t *testing.T) {
	fake := &fakeOmniEngine{truncated: true}
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer srv.Close()
	t.Setenv("OMNI_ENGINE_URL", srv.URL)

	el := NewOmniElementTool()
	for _, tc := range []struct {
		name   string
		params map[string]any
		want   string
	}{
		{"missing id", map[string]any{}, "missing element_id"},
		{"unknown op", map[string]any{"element_id": "e1", "op": "hover"}, "unknown omni_element op"},
		{"set_value needs text", map[string]any{"element_id": "e1", "op": "set_value"}, "requires the text parameter"},
	} {
		res, err := el.Execute(context.Background(), tc.params)
		if err != nil {
			t.Fatal(err)
		}
		if res.HasMultimodal() || !strings.Contains(res.Text, tc.want) {
			t.Fatalf("%s: got %#v, want %q", tc.name, res, tc.want)
		}
	}
	fake.mu.Lock()
	if fake.elementCalls != 0 {
		t.Fatalf("invalid calls must not reach the engine, calls=%d", fake.elementCalls)
	}
	fake.mu.Unlock()

	tree := NewOmniTreeTool()
	res, err := tree.Execute(context.Background(), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"truncated: lower max_depth or raise max_elements", "Pass details=true on omni_tree"} {
		if !strings.Contains(res.Text, want) {
			t.Fatalf("default tree output missing %q:\n%s", want, res.Text)
		}
	}
	fake.mu.Lock()
	if _, has := fake.treeBody["details"]; has {
		t.Fatalf("default omni_tree should not forward details: %#v", fake.treeBody)
	}
	fake.mu.Unlock()

	// Engine-reported failures carry error_code and actionable hints.
	fake.mu.Lock()
	fake.treeCode, fake.treeErr = "WINDOW_CHANGED", "窗口已变化"
	fake.elementCode, fake.elementErr = "ELEMENT_STALE", "the UI changed since the tree snapshot"
	fake.mu.Unlock()
	res, _ = tree.Execute(context.Background(), map[string]any{})
	if !strings.Contains(res.Text, "error_code=WINDOW_CHANGED") || !strings.Contains(res.Text, "omni_windows / omni_look") {
		t.Fatalf("tree error output = %s", res.Text)
	}
	res, _ = el.Execute(context.Background(), map[string]any{"element_id": "e9"})
	if !strings.Contains(res.Text, "error_code=ELEMENT_STALE") || !strings.Contains(res.Text, "Call omni_tree again") {
		t.Fatalf("element error output = %s", res.Text)
	}
	fake.mu.Lock()
	fake.elementCode, fake.elementErr = "UNSUPPORTED_ACTION", "element has no invoke/toggle pattern"
	fake.mu.Unlock()
	res, _ = el.Execute(context.Background(), map[string]any{"element_id": "e9"})
	if !strings.Contains(res.Text, "error_code=UNSUPPORTED_ACTION") || !strings.Contains(res.Text, "omni_look + omni_act") {
		t.Fatalf("unsupported element output = %s", res.Text)
	}
	fake.mu.Lock()
	fake.elementCode, fake.elementErr = "NO_TREE_SNAPSHOT", "尚无无障碍树快照"
	fake.mu.Unlock()
	res, _ = el.Execute(context.Background(), map[string]any{"element_id": "e9"})
	if !strings.Contains(res.Text, "Call omni_tree first") {
		t.Fatalf("missing snapshot output = %s", res.Text)
	}
}
